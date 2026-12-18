// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

// Package inventory owns the connection, the inventory, and the parsed
// torrent names of each configured client, and the scan of the source folders.
// No other package walks a source folder.
package inventory

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/logger"
	"github.com/nuxencs/seasonpackarr/internal/release"
	"github.com/nuxencs/seasonpackarr/internal/torrentclient"

	"github.com/autobrr/rls"
)

const (
	// validity is how long a stored inventory answers reads without a client read.
	validity = 30 * time.Second
	// parallelParseThreshold is the minimum number of uncached torrent names
	// needed before Store.scan fans rls.ParseString across worker goroutines.
	parallelParseThreshold = 64
	// maxParseWorkers caps parallel release parsing so large cold builds scale
	// across cores without saturating heap allocation.
	maxParseWorkers = 16
	// parseBatchSize is the number of names each worker claims per atomic step.
	parseBatchSize = 16
)

// ErrUnknownClient is the error of a client name that the config snapshot does not have.
var ErrUnknownClient = errors.New("client is not configured")

// ConnectFunc makes a torrent client adapter from a client config.
type ConnectFunc func(ctx context.Context, client *domain.Client) (torrentclient.TorrentClient, error)

// Store holds the connection, the inventory, and the parsed names of each
// client. It is safe for concurrent use.
type Store struct {
	connect ConnectFunc
	log     logger.Logger

	mu          sync.Mutex
	connections map[string]connection
	// shared holds one reusable session (and SyncManager, if any) per ConnectionKey
	// for adapters that implement torrentclient.SharedTorrentClient.
	shared map[torrentclient.ConnectionKey]*sharedSession
	// connecting deduplicates concurrent connects to the same ConnectionKey.
	connecting map[torrentclient.ConnectionKey]*connectAttempt
	// inventories caches the torrent inventory per (ConnectionKey, scope) so
	// clients on the same connection and scope share one 30s TTL slot.
	inventories map[inventorySlotKey]*slot
	parsed      map[parsedNamesKey]parsedNames
	// folderScans holds the last finished scan of each source folder path that a scan tried. Clients with the same
	// path share it.
	folderScans map[string]folderScan
	// fullScanEnded is the end of the last scan of all folders, zero before the first one.
	fullScanEnded time.Time
	// namedFolders holds the source folders of the config of the last clean-up, and is nil before the first one. A
	// scan that ends after a clean-up stores no result for a folder that the clean-up dropped.
	namedFolders map[string]struct{}
	// scanning lets one scan run at a time. It is a channel and not a mutex, so synctest sees a waiting scan as blocked.
	scanning chan struct{}
	// reloaded tells the scan schedule about a clean-up, so it scans each new folder at once.
	reloaded chan struct{}
	// parseEpisodeName is release.ParseEpisodeName. A test can count the parses.
	parseEpisodeName func(path string) (*rls.Release, bool)
	// cleanUps counts the clean-ups. A read or connect that overlaps a clean-up
	// adds no stale parsed-name or shared-session key removed by the clean-up.
	cleanUps uint64
	// activeConnKeys holds the ConnectionKeys of the config of the last clean-up,
	// and is nil before the first one.
	activeConnKeys map[torrentclient.ConnectionKey]struct{}
	// nextConnID assigns a unique non-zero ID to each connected adapter so
	// versioned incremental reads never compare versions across two adapters.
	nextConnID uint64
}

type sharedSession struct {
	id      uint64
	adapter torrentclient.SharedTorrentClient
}

type connectAttempt struct {
	done         chan struct{}
	err          error
	callerCtxErr bool
}

type connection struct {
	id      uint64
	config  domain.Client
	adapter torrentclient.TorrentClient
	shared  *sharedSession
}

// inventorySlotKey identifies one torrent inventory cache slot: the authenticated
// connection and the inventory scope. SourceFolders and ImportPolicy do not affect
// the torrent list read from the client.
type inventorySlotKey struct {
	connKey torrentclient.ConnectionKey
	scope   string
}

func inventorySlotKeyFor(client domain.Client) inventorySlotKey {
	return inventorySlotKey{
		connKey: torrentclient.ConnectionKeyOf(client),
		scope:   client.Inventory.Key(),
	}
}

// slot holds the inventory of one (ConnectionKey, scope) for one fuzzy matching
// setting. A discard removes the slot from the store, so a read that started
// before the discard cannot store its result.
type slot struct {
	fuzzy domain.FuzzyMatching
	// read lets one client read run at a time. It is a channel and not a
	// mutex, so synctest sees a caller that waits for a read as blocked.
	read chan struct{}

	// Store.mu guards these fields.
	inventory *Inventory
	expiresAt time.Time
}

// parsedNamesKey gives each inventory scope of an endpoint its own parsed
// names, so the scan of one scope cannot drop the names of another.
type parsedNamesKey struct {
	endpoint torrentclient.Endpoint
	scope    string
}

func parsedNamesKeyFor(client domain.Client) parsedNamesKey {
	return parsedNamesKey{endpoint: torrentclient.EndpointOf(client), scope: client.Inventory.Key()}
}

// parsedNames holds the parsed torrent names and last immutable season index
// of one inventory scope on one endpoint. They survive a discard, because
// parsing and indexing are the costly parts of a read. Each changed read
// replaces them with the names it saw, so they never keep the names of removed
// torrents.
type parsedNames struct {
	fuzzy     domain.FuzzyMatching
	names     map[string]parsedName
	torrents  []torrentclient.Torrent
	seasons   map[release.SeasonKey][]Entry
	version   uint64
	adapterID uint64
}

type parsedName struct {
	release *rls.Release
	// season depends on the fuzzy matching settings.
	season release.SeasonKey
}

// New returns an empty store. Production passes torrentclient.New as connect.
func New(connect ConnectFunc, log logger.Logger) *Store {
	return &Store{
		connect:     connect,
		log:         log,
		connections: make(map[string]connection),
		shared:      make(map[torrentclient.ConnectionKey]*sharedSession),
		connecting:  make(map[torrentclient.ConnectionKey]*connectAttempt),
		inventories: make(map[inventorySlotKey]*slot),
		parsed:      make(map[parsedNamesKey]parsedNames),
		folderScans: make(map[string]folderScan),
		scanning:    make(chan struct{}, 1),
		reloaded:    make(chan struct{}, 1),

		parseEpisodeName: release.ParseEpisodeName,
	}
}

// Client is a connected client of one config snapshot.
type Client struct {
	store     *Store
	name      string
	snapshot  domain.Config
	config    domain.Client
	fuzzy     domain.FuzzyMatching
	adapter   torrentclient.TorrentClient
	adapterID uint64
}

// Client returns a connected handle for the client name in cfg. It reuses the
// connection when the client config did not change, and shares one underlying
// session across clients with the same ConnectionKey when the adapter supports
// torrentclient.SharedTorrentClient. A connection failure wraps the error of
// the connect function.
func (s *Store) Client(ctx context.Context, name string, cfg domain.Config) (*Client, error) {
	config, ok := cfg.Clients[name]
	if !ok || config == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknownClient, name)
	}

	connKey := torrentclient.ConnectionKeyOf(*config)
	for {
		s.mu.Lock()
		if cached, ok := s.connections[name]; ok && cached.config.Equal(*config) {
			s.mu.Unlock()
			return s.newClientHandle(name, cfg, cached), nil
		}
		if sess, ok := s.shared[connKey]; ok {
			cached := connection{
				id:      sess.id,
				config:  config.Clone(),
				adapter: sess.adapter.Bind(config.Import, config.Inventory),
				shared:  sess,
			}
			s.connections[name] = cached
			s.mu.Unlock()
			return s.newClientHandle(name, cfg, cached), nil
		}
		if attempt, ok := s.connecting[connKey]; ok {
			s.mu.Unlock()
			select {
			case <-attempt.done:
				if attempt.err != nil && !attempt.callerCtxErr {
					return nil, attempt.err
				}
				continue
			case <-ctx.Done():
				return nil, fmt.Errorf("failed to create torrent client: %w", ctx.Err())
			}
		}
		cleanUps := s.cleanUps
		attempt := &connectAttempt{done: make(chan struct{})}
		s.connecting[connKey] = attempt
		s.mu.Unlock()

		cached, err := s.connectAndStore(ctx, name, config, connKey, cleanUps, attempt)
		if err != nil {
			return nil, err
		}
		return s.newClientHandle(name, cfg, cached), nil
	}
}

func (s *Store) connectAndStore(ctx context.Context, name string, config *domain.Client, connKey torrentclient.ConnectionKey, cleanUps uint64, attempt *connectAttempt) (connection, error) {
	var (
		adapter torrentclient.TorrentClient
		err     error
		stored  bool
	)
	defer func() {
		if !stored {
			s.mu.Lock()
			delete(s.connecting, connKey)
			close(attempt.done)
			s.mu.Unlock()
		}
	}()

	// Connect without the lock, because a login can take long.
	adapter, err = s.connect(ctx, config)
	if err != nil {
		wrapped := fmt.Errorf("failed to create torrent client: %w", err)
		attempt.err = wrapped
		attempt.callerCtxErr = ctx.Err() != nil
		return connection{}, wrapped
	}

	s.mu.Lock()
	s.nextConnID++
	id := s.nextConnID
	// If a clean-up ran while this connect was in flight and dropped connKey,
	// return the handle to this caller without caching the removed session.
	droppedDuringConnect := s.cleanUps != cleanUps
	if droppedDuringConnect {
		_, stillActive := s.activeConnKeys[connKey]
		droppedDuringConnect = !stillActive
	}
	var cached connection
	if shared, ok := adapter.(torrentclient.SharedTorrentClient); ok {
		sess := &sharedSession{id: id, adapter: shared}
		if !droppedDuringConnect {
			s.shared[connKey] = sess
		}
		cached = connection{
			id:      id,
			config:  config.Clone(),
			adapter: shared.Bind(config.Import, config.Inventory),
			shared:  sess,
		}
	} else {
		cached = connection{
			id:      id,
			config:  config.Clone(),
			adapter: adapter,
		}
	}
	if !droppedDuringConnect {
		s.connections[name] = cached
	}
	delete(s.connecting, connKey)
	close(attempt.done)
	stored = true
	s.mu.Unlock()
	return cached, nil
}

func (s *Store) newClientHandle(name string, cfg domain.Config, cached connection) *Client {
	return &Client{
		store:     s,
		name:      name,
		snapshot:  cfg,
		config:    cached.config,
		fuzzy:     cfg.FuzzyMatching,
		adapter:   cached.adapter,
		adapterID: cached.id,
	}
}

// Name returns the client name in the config.
func (c *Client) Name() string {
	return c.name
}

// Snapshot returns the config snapshot that the handle was made from, so a
// caller uses the settings that belong to this connection. Callers must not
// change it.
func (c *Client) Snapshot() domain.Config {
	return c.snapshot
}

// Discard drops the inventory slot used by this client handle, even if a
// config reload removed the client's name binding while this handle was held.
// A read in progress returns its result to its caller, but does not store it.
func (c *Client) Discard() {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	delete(c.store.inventories, inventorySlotKeyFor(c.config))
}

// Adapter returns the torrent client adapter, for file reads and the import.
func (c *Client) Adapter() torrentclient.TorrentClient {
	return c.adapter
}

// Inventory returns the stored inventory of the client while it is valid, or
// reads the client. One read runs at a time for each client, and the callers
// that wait for it get its result. An error is the error of the client read,
// also when the source folders have files, because each import needs the
// client. The inventory adds the files of the last finished scan of each
// source folder of the client, and does no filesystem work for them.
func (c *Client) Inventory(ctx context.Context) (*Inventory, error) {
	for {
		current, inv := c.store.slotFor(c)
		if inv != nil {
			return c.store.withFiles(inv, c), nil
		}
		inv, replaced, err := c.store.readSlot(ctx, c, current)
		if !replaced {
			if err != nil {
				return nil, err
			}
			return c.store.withFiles(inv, c), nil
		}
	}
}

// readSlot reads the client into current, unless a read that it waited for
// stored a valid inventory. It reports replaced when a discard or a changed
// config replaced current during the wait.
func (s *Store) readSlot(ctx context.Context, c *Client, current *slot) (*Inventory, bool, error) {
	current.read <- struct{}{}
	defer func() { <-current.read }()

	key := inventorySlotKeyFor(c.config)
	if inv, stored := s.storedInventory(key, current); inv != nil || !stored {
		return inv, !stored, nil
	}
	inv, err := s.scan(ctx, c, current)
	return inv, false, err
}

// slotFor returns the slot of c, and its inventory while it is valid.
func (s *Store) slotFor(c *Client) (*slot, *Inventory) {
	key := inventorySlotKeyFor(c.config)
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.inventories[key]
	if current == nil || current.fuzzy != c.fuzzy {
		current = &slot{fuzzy: c.fuzzy, read: make(chan struct{}, 1)}
		s.inventories[key] = current
	}
	return current, current.validInventory()
}

// storedInventory reports whether the store still holds current, and its
// inventory while it is valid.
func (s *Store) storedInventory(key inventorySlotKey, current *slot) (*Inventory, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inventories[key] != current {
		return nil, false
	}
	return current.validInventory(), true
}

// validInventory needs Store.mu.
func (sl *slot) validInventory() *Inventory {
	if sl.inventory != nil && time.Now().Before(sl.expiresAt) {
		return sl.inventory
	}
	return nil
}

func (s *Store) scan(ctx context.Context, c *Client, current *slot) (*Inventory, error) {
	key := parsedNamesKeyFor(c.config)
	s.mu.Lock()
	cleanUps := s.cleanUps
	var (
		prevOwn      parsedNames
		sinceVersion uint64
	)
	if own, ok := s.parsed[key]; ok && own.fuzzy == c.fuzzy {
		prevOwn = own
		if own.adapterID != 0 && own.adapterID == c.adapterID && own.seasons != nil {
			sinceVersion = own.version
		}
	}
	s.mu.Unlock()

	var (
		torrents []torrentclient.Torrent
		version  uint64
		changed  = true
		err      error
	)
	if versioned, ok := c.adapter.(torrentclient.VersionedTorrentClient); ok {
		torrents, version, changed, err = versioned.GetTorrentsSince(ctx, sinceVersion)
	} else {
		torrents, err = c.adapter.GetTorrents(ctx)
	}
	if err != nil {
		return nil, err
	}
	// The validity starts at the client answer, not after the parse.
	expiresAt := time.Now().Add(validity)

	// Incremental adapter reported no change since sinceVersion: return a new
	// Inventory handle sharing the immutable seasons map with zero rebuild work.
	if !changed && prevOwn.seasons != nil {
		inv := &Inventory{seasons: prevOwn.seasons, torrents: len(prevOwn.torrents)}
		s.mu.Lock()
		defer s.mu.Unlock()
		current.inventory = inv
		current.expiresAt = expiresAt
		return inv, nil
	}

	// Full read returned the exact same torrent list as the last scan for this
	// key and fuzzy setting: reuse the immutable seasons map and parsed names.
	if prevOwn.seasons != nil && slices.Equal(torrents, prevOwn.torrents) {
		inv := &Inventory{seasons: prevOwn.seasons, torrents: len(torrents)}
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.parsed[key]; ok || s.cleanUps == cleanUps {
			updated := prevOwn
			if version != 0 {
				updated.version = version
				updated.adapterID = c.adapterID
			} else {
				updated.version = 0
				updated.adapterID = 0
			}
			s.parsed[key] = updated
		}
		current.inventory = inv
		current.expiresAt = expiresAt
		return inv, nil
	}

	previous := s.previousNames(key, c.fuzzy)
	resolved := make([]parsedName, len(torrents))
	var (
		missing      []string
		missingIndex map[string]int
		missingPos   []int
	)
	for i, t := range torrents {
		if parsed, ok := lookupParsedName(previous, t.Name); ok {
			resolved[i] = parsed
			continue
		}
		// Cross-seeds repeat a name in the same scan; deduplicate before parsing
		// so every copy shares one *rls.Release pointer even when parsed in parallel.
		if missingIndex == nil {
			missingIndex = make(map[string]int)
		}
		if _, seen := missingIndex[t.Name]; !seen {
			missingIndex[t.Name] = len(missing)
			missing = append(missing, t.Name)
		}
		missingPos = append(missingPos, i)
	}
	if len(missing) > 0 {
		parsedMissing := parseMissingNames(missing, c.fuzzy)
		for _, pos := range missingPos {
			resolved[pos] = parsedMissing[missingIndex[torrents[pos].Name]]
		}
	}

	names := make(map[string]parsedName, len(torrents))
	seasonHint := len(prevOwn.seasons)
	if seasonHint == 0 {
		seasonHint = len(torrents) / 12
	}
	counts := make(map[release.SeasonKey]int, seasonHint)
	for i, t := range torrents {
		parsed := resolved[i]
		names[t.Name] = parsed
		counts[parsed.season]++
	}

	// Carve every season slice from one contiguous backing array so a rebuild
	// does not allocate growing slices for every season bucket.
	entries := make([]Entry, len(torrents))
	seasons := make(map[release.SeasonKey][]Entry, len(counts))
	offset := 0
	for season, count := range counts {
		seasons[season] = entries[offset : offset : offset+count]
		offset += count
	}
	for i, t := range torrents {
		parsed := resolved[i]
		seasons[parsed.season] = append(seasons[parsed.season], Entry{Torrent: t, Release: parsed.release})
	}
	inv := &Inventory{seasons: seasons, torrents: len(torrents)}

	snapshotTorrents := slices.Clone(torrents)
	var adapterID uint64
	if version != 0 {
		adapterID = c.adapterID
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Parsed names stay valid after a discard, so store them then too.
	if _, ok := s.parsed[key]; ok || s.cleanUps == cleanUps {
		s.parsed[key] = parsedNames{
			fuzzy:     c.fuzzy,
			names:     names,
			torrents:  snapshotTorrents,
			seasons:   seasons,
			version:   version,
			adapterID: adapterID,
		}
	}
	// A discard during the read removed current from the store, so no later call sees this inventory.
	current.inventory = inv
	current.expiresAt = expiresAt
	return inv, nil
}

func lookupParsedName(previous []map[string]parsedName, name string) (parsedName, bool) {
	for _, earlier := range previous {
		if parsed, ok := earlier[name]; ok {
			return parsed, true
		}
	}
	return parsedName{}, false
}

func parseMissingNames(names []string, fuzzy domain.FuzzyMatching) []parsedName {
	out := make([]parsedName, len(names))
	workers := min(runtime.GOMAXPROCS(0), maxParseWorkers, len(names)/parseBatchSize)
	if len(names) < parallelParseThreshold || workers <= 1 {
		for i, name := range names {
			r := new(rls.ParseString(name))
			out[i] = parsedName{release: r, season: release.SeasonKeyOf(r, fuzzy)}
		}
		return out
	}

	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for {
				start := int(next.Add(parseBatchSize) - parseBatchSize)
				if start >= len(names) {
					return
				}
				end := min(start+parseBatchSize, len(names))
				for i := start; i < end; i++ {
					r := new(rls.ParseString(names[i]))
					out[i] = parsedName{release: r, season: release.SeasonKeyOf(r, fuzzy)}
				}
			}
		})
	}
	wg.Wait()
	return out
}

// previousNames returns the parsed names of key first, then those of the
// other scopes of its endpoint, so a name in two scopes is parsed once.
func (s *Store) previousNames(key parsedNamesKey, fuzzy domain.FuzzyMatching) []map[string]parsedName {
	s.mu.Lock()
	defer s.mu.Unlock()
	var previous []map[string]parsedName
	if own, ok := s.parsed[key]; ok && own.fuzzy == fuzzy {
		previous = append(previous, own.names)
	}
	for other, names := range s.parsed {
		if other != key && other.endpoint == key.endpoint && names.fuzzy == fuzzy {
			previous = append(previous, names.names)
		}
	}
	return previous
}

// DiscardClient drops the inventory slot used by the client name. A read in
// progress returns its result to its caller, but does not store it.
func (s *Store) DiscardClient(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if conn, ok := s.connections[name]; ok {
		delete(s.inventories, inventorySlotKeyFor(conn.config))
	}
}

// DiscardEndpoint drops the inventory of each client on endpoint, because an
// import through one client changes what the others see. A read in progress
// returns its result to its caller, but does not store it.
func (s *Store) DiscardEndpoint(endpoint torrentclient.Endpoint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.inventories, func(key inventorySlotKey, _ *slot) bool {
		return key.connKey.Endpoint() == endpoint
	})
}

// Entry is one entry of an inventory: a torrent of the client, or a file of a source folder.
type Entry struct {
	// Torrent is the zero value for a file entry.
	Torrent torrentclient.Torrent
	// File is the path of a file of a source folder, and is empty for a torrent entry. A file entry has no hash.
	File string
	// Release is shared by reads and by the clients of one endpoint or source folder. Callers must not change it.
	Release *rls.Release
}

// IsFile reports whether the entry is a file of a source folder.
func (e Entry) IsFile() bool {
	return e.File != ""
}

// Name returns the torrent name, or the path of a file entry, for the log lines.
func (e Entry) Name() string {
	if e.IsFile() {
		return e.File
	}
	return e.Torrent.Name
}

// Inventory is a read-only view of the torrents of one client read and the files of the last scans of its source
// folders, grouped by season. Its methods yield copies of the entries and no slice, so one caller cannot change what
// another sees, and a lookup copies no group.
type Inventory struct {
	seasons  map[release.SeasonKey][]Entry
	torrents int // the torrents in the read, for the startup log
	// folderSeasons holds the file entries of each source folder of the client, grouped by season.
	folderSeasons []map[release.SeasonKey][]Entry
}

// SameSeason yields the entries of the season key, the torrent entries before the file entries. A file in two source
// folders of the client, one below the other, comes once. The caller must build the key with the fuzzy matching
// settings of the Client that gave the inventory (Client.Snapshot), because the read grouped the entries with those
// settings.
func (inv *Inventory) SameSeason(key release.SeasonKey) iter.Seq[Entry] {
	// The lookup is inside the iterator, so SameSeason stays small enough to
	// inline and a range over it allocates nothing.
	return func(yield func(Entry) bool) {
		for _, e := range inv.seasons[key] {
			if !yield(e) {
				return
			}
		}
		if len(inv.folderSeasons) == 0 {
			return
		}
		inv.sameSeasonFiles(key, yield)
	}
}

func (inv *Inventory) sameSeasonFiles(key release.SeasonKey, yield func(Entry) bool) {
	var seen map[string]struct{}
	if len(inv.folderSeasons) > 1 {
		seen = make(map[string]struct{})
	}
	for _, folder := range inv.folderSeasons {
		for _, e := range folder[key] {
			if seen != nil {
				if _, ok := seen[e.File]; ok {
					continue
				}
				seen[e.File] = struct{}{}
			}
			if !yield(e) {
				return
			}
		}
	}
}

// SeasonGroups yields the entries of each season, in no fixed order. Each group is the SameSeason of its key: the
// torrent entries before the file entries, and a file once. A caller can range over one group more than once.
func (inv *Inventory) SeasonGroups() iter.Seq[iter.Seq[Entry]] {
	return func(yield func(iter.Seq[Entry]) bool) {
		// With no file, a group is its torrent slice, so the range needs no key set and no merge.
		if len(inv.folderSeasons) == 0 {
			for _, group := range inv.seasons {
				if !yield(slices.Values(group)) {
					return
				}
			}
			return
		}
		yielded := make(map[release.SeasonKey]struct{}, len(inv.seasons))
		for key := range inv.seasons {
			yielded[key] = struct{}{}
			if !yield(inv.SameSeason(key)) {
				return
			}
		}
		// A season with files and no torrent is in no torrent group.
		for _, folder := range inv.folderSeasons {
			for key := range folder {
				if _, ok := yielded[key]; ok {
					continue
				}
				yielded[key] = struct{}{}
				if !yield(inv.SameSeason(key)) {
					return
				}
			}
		}
	}
}
