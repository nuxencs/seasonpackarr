// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package torrentclient

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/errtrace"
	"github.com/nuxencs/seasonpackarr/internal/placement"

	"github.com/Masterminds/semver/v3"
	"github.com/autobrr/go-qbittorrent"
)

const (
	qbitFileReadWorkers = 4
	// qbitInventoryReadWorkers limits the parallel torrents/info reads of a scope with several include values.
	qbitInventoryReadWorkers = 4
	// qbitInfoHashesPerRead keeps the hash filter in the torrents/info URL near 4.3 KB
	// for v1 hashes, below the 8 KB request-line limit of common reverse proxies.
	qbitInfoHashesPerRead = 100
)

// qbitAPI is the subset of *qbittorrent.Client the adapter uses. It exists so
// the import machinery can be unit-tested against a fake without a live client.
type qbitAPI interface {
	GetTorrentsCtx(ctx context.Context, o qbittorrent.TorrentFilterOptions) ([]qbittorrent.Torrent, error)
	GetFilesInformationCtx(ctx context.Context, hash string) (*qbittorrent.TorrentFiles, error)
	AddTorrentFromMemoryCtx(ctx context.Context, buf []byte, options map[string]string) (*qbittorrent.TorrentAddResponse, error)
	GetCategoriesCtx(ctx context.Context) (map[string]qbittorrent.Category, error)
	GetDefaultSavePathCtx(ctx context.Context) (string, error)
	GetAppPreferencesCtx(ctx context.Context) (qbittorrent.AppPreferences, error)
	RecheckCtx(ctx context.Context, hashes []string) error
	StopCtx(ctx context.Context, hashes []string) error
	ResumeCtx(ctx context.Context, hashes []string) error
	RequiresMinVersionCtx(ctx context.Context, minVersion *semver.Version) (bool, error)
}

// qbitTagFilterVersion is the WebAPI version of qBittorrent 4.4.0. Older
// versions ignore the tag filter of torrents/info and return every torrent.
var qbitTagFilterVersion = semver.MustParse("2.8.4")

var (
	// qbitParentCategoryPathVersion is the WebAPI version of qBittorrent 5.0.
	// From it, the implicit path of a subcategory follows its parent category
	// when subcategories are on. Older versions always use <default>/<full name>.
	qbitParentCategoryPathVersion = semver.MustParse("2.11.0")
	// qbitAlwaysSubcategoriesVersion is the WebAPI version of qBittorrent 5.2,
	// which always uses subcategories and no longer reports use_subcategories.
	qbitAlwaysSubcategoriesVersion = semver.MustParse("2.15.0")
	// qbitKeepsPathSpaceVersion is the WebAPI version of qBittorrent 4.4. Older
	// versions trim the save path, so the space that replaces a character at
	// the end of a category name is lost.
	qbitKeepsPathSpaceVersion = semver.MustParse("2.8.4")
	// qbitInvalidPathChars are the characters that qBittorrent replaces with one
	// space in an implicit category path (Utils::Fs::toValidPath).
	qbitInvalidPathChars = regexp.MustCompile(`[:?"*<>|]+`)
)

type qbitClient struct {
	c      qbitAPI
	sync   *qbitSync
	policy domain.ImportPolicy
	// scope limits GetTorrents only. The lookup of the added torrent ignores it.
	scope domain.InventoryScope
	// inventoryReadWorkers overrides qbitInventoryReadWorkers, so benchmarks can compare serial reads.
	inventoryReadWorkers int

	// timeouts are fields so tests can shrink them to milliseconds.
	findTimeout  time.Duration
	pollInterval time.Duration
}

func newQbitClient(ctx context.Context, client *domain.Client) (*qbitClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	address, err := httpAddress(*client)
	if err != nil {
		return nil, fmt.Errorf("failed to build address: %w", err)
	}
	host := address.String()

	c := qbittorrent.NewClient(qbittorrent.Config{
		Host:     host,
		Username: client.Username,
		Password: client.Password,
		APIKey:   client.APIKey,
	})
	api := safeQbitAPI{api: c, redact: qbitAddressRedactor(host)}

	if err := c.LoginCtx(ctx); err != nil {
		return nil, errtrace.WithStack(fmt.Errorf("failed to login to qbittorrent: %w", api.safe(err)))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var syncState *qbitSync
	if canUseQbitSync(client, address) {
		syncState = newQbitSync(c, api.safe)
	}

	return &qbitClient{
		c:            api,
		sync:         syncState,
		policy:       client.Import,
		scope:        client.Inventory,
		findTimeout:  15 * time.Second,
		pollInterval: 250 * time.Millisecond,
	}, nil
}

// Bind returns a lightweight qBittorrent adapter sharing the underlying API
// session and incremental SyncManager with q while applying policy and scope.
func (q *qbitClient) Bind(policy domain.ImportPolicy, scope domain.InventoryScope) TorrentClient {
	policy.Tags = slices.Clone(policy.Tags)
	return &qbitClient{
		c:                    q.c,
		sync:                 q.sync,
		policy:               policy,
		scope:                scope.Clone(),
		inventoryReadWorkers: q.inventoryReadWorkers,
		findTimeout:          q.findTimeout,
		pollInterval:         q.pollInterval,
	}
}

// PruneScopes drops cached per-scope torrent slices from the shared SyncManager
// for scopes that no configured client on this connection still uses.
func (q *qbitClient) PruneScopes(active map[string]struct{}) {
	if q.sync == nil {
		return
	}
	q.sync.pruneScopes(active)
}

// canUseQbitSync reports whether the client configuration is likely to own its
// own qBittorrent WebUI sync session. A credential-less URL with a non-empty
// path (such as a qui proxy key path "/proxy/<key>") shares the proxy's
// upstream session with the proxy's own poller, so sync/maindata cannot stay
// incremental and would bypass the proxy's cached torrents/info endpoint.
func canUseQbitSync(client *domain.Client, address *url.URL) bool {
	if client.Username != "" || client.Password != "" || client.APIKey != "" {
		return true
	}
	return strings.Trim(address.Path, "/") == ""
}

// qbitAddressRedactor returns a function that hides what follows the host in
// each URL of the client address: the path, which is the key of a qui proxy
// address, the user info, and the query. The request path stays for diagnosis,
// without its query. It returns nil when the address has no such part.
func qbitAddressRedactor(host string) func(string) string {
	u, err := url.Parse(host)
	if err != nil || (strings.Trim(u.Path, "/") == "" && u.User == nil && u.RawQuery == "" && u.Fragment == "") {
		return nil
	}
	base := u.Scheme + "://" + u.Host
	// The pattern matches by host, not by the configured text: go-qbittorrent
	// cleans the path, and net/http shows the password as "***".
	address := regexp.MustCompile(`(?i)` + regexp.QuoteMeta(u.Scheme) + `://(?:[^/\s"]*@)?` + regexp.QuoteMeta(u.Host) + `[^\s"]*`)
	return func(text string) string {
		return address.ReplaceAllStringFunc(text, func(found string) string {
			if _, request, ok := strings.Cut(found, "/api/v2/"); ok {
				if end := strings.IndexAny(request, "?#"); end >= 0 {
					request = request[:end]
				}
				return base + "/[redacted]/api/v2/" + request
			}
			return base + "/[redacted]"
		})
	}
}

// safeQbitAPI removes the secret parts of the client address from every error
// of the wrapped client. go-qbittorrent puts the request URL into its error
// text, and the adapter errors go to the log, the API response, and the
// notification.
type safeQbitAPI struct {
	api    qbitAPI
	redact func(string) string
}

// safe returns the text only when it hides something, so that no wrapped error
// can show the address.
func (s safeQbitAPI) safe(err error) error {
	if err == nil || s.redact == nil {
		return err
	}
	text := err.Error()
	if safe := s.redact(text); safe != text {
		return errors.New(safe)
	}
	return err
}

func (s safeQbitAPI) GetTorrentsCtx(ctx context.Context, o qbittorrent.TorrentFilterOptions) ([]qbittorrent.Torrent, error) {
	torrents, err := s.api.GetTorrentsCtx(ctx, o)
	return torrents, s.safe(err)
}

func (s safeQbitAPI) GetFilesInformationCtx(ctx context.Context, hash string) (*qbittorrent.TorrentFiles, error) {
	files, err := s.api.GetFilesInformationCtx(ctx, hash)
	return files, s.safe(err)
}

func (s safeQbitAPI) AddTorrentFromMemoryCtx(ctx context.Context, buf []byte, options map[string]string) (*qbittorrent.TorrentAddResponse, error) {
	response, err := s.api.AddTorrentFromMemoryCtx(ctx, buf, options)
	return response, s.safe(err)
}

func (s safeQbitAPI) GetCategoriesCtx(ctx context.Context) (map[string]qbittorrent.Category, error) {
	categories, err := s.api.GetCategoriesCtx(ctx)
	return categories, s.safe(err)
}

func (s safeQbitAPI) GetDefaultSavePathCtx(ctx context.Context) (string, error) {
	path, err := s.api.GetDefaultSavePathCtx(ctx)
	return path, s.safe(err)
}

func (s safeQbitAPI) GetAppPreferencesCtx(ctx context.Context) (qbittorrent.AppPreferences, error) {
	preferences, err := s.api.GetAppPreferencesCtx(ctx)
	return preferences, s.safe(err)
}

func (s safeQbitAPI) RecheckCtx(ctx context.Context, hashes []string) error {
	return s.safe(s.api.RecheckCtx(ctx, hashes))
}

func (s safeQbitAPI) StopCtx(ctx context.Context, hashes []string) error {
	return s.safe(s.api.StopCtx(ctx, hashes))
}

func (s safeQbitAPI) ResumeCtx(ctx context.Context, hashes []string) error {
	return s.safe(s.api.ResumeCtx(ctx, hashes))
}

func (s safeQbitAPI) RequiresMinVersionCtx(ctx context.Context, minVersion *semver.Version) (bool, error) {
	ok, err := s.api.RequiresMinVersionCtx(ctx, minVersion)
	return ok, s.safe(err)
}

// qbitTorrentMeta holds the torrent fields that affect inventory membership or
// release matching. Changes to dynamic transfer fields (speeds, progress, ratio)
// leave this value unchanged and avoid rebuilding the scoped inventory.
type qbitTorrentMeta struct {
	name     string
	category string
	tags     string
}

// qbitScopeCache holds the last filtered torrent list and monotonic version
// for one InventoryScope sharing a qbitSync session.
type qbitScopeCache struct {
	torrents    []Torrent
	version     uint64
	metaVersion uint64
	subcats     bool
	valid       bool
}

// qbitSync tracks qBittorrent torrents incrementally via sync/maindata so each
// inventory refresh after the first fetches only deltas. Multiple qbitClient
// views on the same ConnectionKey share one qbitSync and filter the single
// SyncSnapshot locally for their own InventoryScope. If the server does not
// support sync/maindata or shares its upstream sync session with another poller,
// qbitSync disables itself and qbitClient falls back to torrents/info.
type qbitSync struct {
	mu       sync.Mutex
	sm       *qbittorrent.SyncManager
	redact   func(error) error
	disabled bool

	// cbMu guards state written by SyncManager callbacks, which execute inside
	// SyncManager's singleflight goroutine and can outlive a canceled caller ctx.
	cbMu                   sync.Mutex
	initialized            bool
	resetPending           bool
	leftOut                bool
	sawFull                bool
	consecutiveFullUpdates int
	sharedSession          bool
	pendingFull            bool
	metaVersion            uint64
	prevMeta               map[string]qbitTorrentMeta

	// scopes caches filtered torrents and monotonic versions per InventoryScope.Key().
	// nextVersion is monotonic across the lifetime of qbitSync so a pruned and
	// recreated scope never reuses a version token held by inventory.Store.
	// activeScopes tracks the scopes kept by the last pruneScopes call so an old
	// in-flight view cannot re-insert a removed scope into scopes.
	// Guarded by mu.
	scopes       map[string]*qbitScopeCache
	activeScopes map[string]struct{}
	nextVersion  uint64
}

func newQbitSync(client *qbittorrent.Client, redact func(error) error) *qbitSync {
	s := &qbitSync{redact: redact}
	opts := qbittorrent.SyncOptions{
		AutoSync:    false,
		DynamicSync: false,
		BeforeFullUpdate: func(_ context.Context, update *qbittorrent.MainData) error {
			s.cbMu.Lock()
			defer s.cbMu.Unlock()
			s.pendingFull = true
			s.sawFull = true
			if s.resetPending {
				s.resetPending = false
				return nil
			}
			// A fresh dedicated qBittorrent session returns rid=1 on rid=0 and
			// after a server restart. A higher rid on a full update means
			// another poller is sharing the upstream sync session. Two
			// consecutive full updates after initialization (with no delta in
			// between) mean the endpoint does not preserve sync state across
			// requests, so fall back to torrents/info.
			if (!s.initialized && update.Rid > 1) || (s.initialized && update.Rid != 1) {
				s.sharedSession = true
				return nil
			}
			if s.initialized {
				s.consecutiveFullUpdates++
				if s.consecutiveFullUpdates >= 2 {
					s.sharedSession = true
				}
			}
			return nil
		},
		OnSyncUpdate: func(u qbittorrent.SyncUpdate) {
			s.cbMu.Lock()
			defer s.cbMu.Unlock()
			if s.pendingFull {
				s.rebuildMetaLocked(u.Snapshot)
				s.pendingFull = false
				s.metaVersion++
				return
			}
			changed := false
			if len(u.Changes.TorrentsRemoved) > 0 {
				for _, hash := range u.Changes.TorrentsRemoved {
					delete(s.prevMeta, hash)
				}
				changed = true
			}
			for _, hash := range u.Changes.Torrents {
				t, ok := u.Snapshot.Torrent(hash)
				if !ok {
					continue
				}
				meta := qbitTorrentMeta{name: t.Name, category: t.Category, tags: t.Tags}
				if old, existed := s.prevMeta[hash]; !existed || old != meta {
					s.prevMeta[hash] = meta
					changed = true
				}
			}
			if changed {
				s.metaVersion++
			}
		},
		OnTorrentsLeftOut: func(_ []string) {
			s.cbMu.Lock()
			s.resetPending = true
			s.leftOut = true
			s.cbMu.Unlock()
		},
	}
	s.sm = client.NewSyncManager(opts)
	return s
}

func (s *qbitSync) rebuildMetaLocked(snap *qbittorrent.SyncSnapshot) {
	if snap == nil {
		s.prevMeta = nil
		return
	}
	torrents := snap.Torrents()
	meta := make(map[string]qbitTorrentMeta, len(torrents))
	for _, t := range torrents {
		meta[t.Hash] = qbitTorrentMeta{name: t.Name, category: t.Category, tags: t.Tags}
	}
	s.prevMeta = meta
}

func (s *qbitSync) disableLocked() {
	s.disabled = true
	s.sm = nil
	s.scopes = nil
	s.activeScopes = nil
	s.cbMu.Lock()
	s.prevMeta = nil
	s.cbMu.Unlock()
}

func (s *qbitSync) pruneScopes(active map[string]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make(map[string]struct{}, len(active))
	for key := range active {
		copied[key] = struct{}{}
	}
	s.activeScopes = copied
	maps.DeleteFunc(s.scopes, func(key string, _ *qbitScopeCache) bool {
		_, ok := copied[key]
		return !ok
	})
}

// sync refreshes the SyncManager and returns the scoped torrents. usedSync is
// false when sync/maindata is disabled or unsupported so the caller falls back
// to torrents/info.
func (s *qbitSync) sync(ctx context.Context, q *qbitClient, sinceVersion uint64) (torrents []Torrent, version uint64, changed, usedSync bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disabled || s.sm == nil {
		return nil, 0, false, false, nil
	}

	for attempt := range 2 {
		if syncErr := s.sm.Sync(ctx); syncErr != nil {
			if isQbitSyncUnsupported(syncErr) {
				s.disableLocked()
				return nil, 0, false, false, nil
			}
			// SyncManager resets rid to 0 on sync error, so the next successful
			// sync asks for a full update whose rid continues from the server count.
			s.cbMu.Lock()
			s.resetPending = true
			s.leftOut = false
			s.cbMu.Unlock()
			return nil, 0, false, true, errtrace.WithStack(fmt.Errorf("failed to get torrents: %w", s.redact(syncErr)))
		}
		s.cbMu.Lock()
		leftOut := s.leftOut
		s.leftOut = false
		s.cbMu.Unlock()
		if !leftOut || attempt == 1 {
			break
		}
	}

	snap := s.sm.SnapshotUnchecked()
	s.cbMu.Lock()
	if s.initialized && !s.sawFull {
		s.consecutiveFullUpdates = 0
	}
	s.sawFull = false
	s.initialized = true
	shared := s.sharedSession
	if s.pendingFull {
		s.rebuildMetaLocked(snap)
		s.pendingFull = false
		s.metaVersion++
	}
	metaVersion := s.metaVersion
	s.cbMu.Unlock()

	includeSubcats := false
	if len(q.scope.IncludeCategories) > 0 {
		includeSubcats, err = q.subcategoriesEnabled(ctx)
		if err != nil {
			if shared {
				s.disableLocked()
			}
			return nil, 0, false, true, err
		}
	}

	if shared {
		// Use the full snapshot we already fetched for this call, then release
		// SyncManager so subsequent reads use torrents/info directly.
		filtered := q.filterSyncSnapshot(snap, includeSubcats)
		s.disableLocked()
		return filtered, 0, true, true, nil
	}

	scopeKey := q.scope.Key()
	if s.activeScopes != nil {
		if _, active := s.activeScopes[scopeKey]; !active {
			// Serve old views without caching a scope that clean-up removed.
			return q.filterSyncSnapshot(snap, includeSubcats), 0, true, true, nil
		}
	}
	if s.scopes == nil {
		s.scopes = make(map[string]*qbitScopeCache)
	}
	sc := s.scopes[scopeKey]
	if sc == nil {
		sc = &qbitScopeCache{}
		s.scopes[scopeKey] = sc
	}

	if !sc.valid || metaVersion != sc.metaVersion || includeSubcats != sc.subcats {
		next := q.filterSyncSnapshot(snap, includeSubcats)
		if !sc.valid || !slices.Equal(sc.torrents, next) {
			sc.torrents = next
			s.nextVersion++
			sc.version = s.nextVersion
		}
		sc.metaVersion = metaVersion
		sc.subcats = includeSubcats
		sc.valid = true
	}

	if sinceVersion != 0 && sinceVersion == sc.version {
		return nil, sc.version, false, true, nil
	}
	return sc.torrents, sc.version, true, true, nil
}

// isQbitSyncUnsupported reports whether a sync/maindata error indicates that
// the endpoint does not exist or is not implemented on the server/proxy.
func isQbitSyncUnsupported(err error) bool {
	if errors.Is(err, qbittorrent.ErrUnexpectedStatus) {
		msg := err.Error()
		return strings.Contains(msg, "status code: 404") || strings.Contains(msg, "status code: 405")
	}
	return strings.Contains(err.Error(), "status: 501")
}

// GetTorrents reads the inventory. On direct qBittorrent endpoints it uses
// incremental sync/maindata deltas and falls back to torrents/info when sync
// is unavailable or shares an upstream session.
func (q *qbitClient) GetTorrents(ctx context.Context) ([]Torrent, error) {
	if q.sync != nil {
		torrents, _, _, usedSync, err := q.sync.sync(ctx, q, 0)
		if usedSync {
			if err != nil {
				return nil, err
			}
			return slices.Clone(torrents), nil
		}
	}
	return q.getTorrentsInfo(ctx)
}

// GetTorrentsSince implements VersionedTorrentClient so inventory.Store can
// skip rebuilding its season map when an incremental sync reports no change to
// the scoped torrent set.
func (q *qbitClient) GetTorrentsSince(ctx context.Context, sinceVersion uint64) ([]Torrent, uint64, bool, error) {
	if q.sync != nil {
		torrents, version, changed, usedSync, err := q.sync.sync(ctx, q, sinceVersion)
		if usedSync {
			return torrents, version, changed, err
		}
	}
	torrents, err := q.getTorrentsInfo(ctx)
	return torrents, 0, true, err
}

// getTorrentsInfo reads the inventory via torrents/info. qBittorrent filters
// the includes, and the adapter drops the excludes after the read, because
// torrents/info has no exclude filter. torrents/info takes one category and
// one tag, and both together must match, so each include value is one read.
// The reads run in parallel and merge by hash in a fixed order.
func (q *qbitClient) getTorrentsInfo(ctx context.Context) ([]Torrent, error) {
	if !q.scope.IsSet() {
		return q.readInventory(ctx, []qbittorrent.TorrentFilterOptions{{}})
	}

	filters := make([]qbittorrent.TorrentFilterOptions, 0, len(q.scope.IncludeCategories)+len(q.scope.IncludeTags))
	for _, category := range q.scope.IncludeCategories {
		filters = append(filters, qbittorrent.TorrentFilterOptions{Category: category})
	}
	switch {
	case !q.scope.HasIncludes():
		filters = append(filters, qbittorrent.TorrentFilterOptions{})
	case len(q.scope.IncludeTags) == 0:
		// Include categories only: the category reads are complete.
	case q.supportsTagFilter(ctx):
		for _, tag := range q.scope.IncludeTags {
			filters = append(filters, qbittorrent.TorrentFilterOptions{Tag: tag})
		}
	default:
		// The category reads stay on the server, because its filter includes subcategories.
		filters = append(filters, qbittorrent.TorrentFilterOptions{})
	}
	return q.readInventory(ctx, filters)
}

func (q *qbitClient) filterSyncSnapshot(snap *qbittorrent.SyncSnapshot, includeSubcats bool) []Torrent {
	if snap == nil || snap.Len() == 0 {
		return nil
	}
	all := snap.Torrents()
	torrents := make([]Torrent, 0, len(all))
	for _, t := range all {
		if !q.scopeMatches(t, includeSubcats) {
			continue
		}
		torrents = append(torrents, Torrent{Hash: t.Hash, Name: t.Name})
	}
	return torrents
}

func (q *qbitClient) scopeMatches(t *qbittorrent.Torrent, includeSubcats bool) bool {
	if !q.scope.IsSet() {
		return true
	}
	if q.scope.ExcludesCategory(t.Category) || qbitHasTag(t.Tags, q.scope.ExcludesTag) {
		return false
	}
	if !q.scope.HasIncludes() {
		return true
	}
	if qbitCategoryIncluded(q.scope.IncludeCategories, t.Category, includeSubcats) {
		return true
	}
	return len(q.scope.IncludeTags) > 0 && qbitHasTag(t.Tags, q.scope.IncludesTag)
}

func qbitCategoryIncluded(includes []string, category string, includeSubcats bool) bool {
	for _, inc := range includes {
		if category == inc {
			return true
		}
		if includeSubcats && len(category) > len(inc) && category[len(inc)] == '/' && strings.HasPrefix(category, inc) {
			return true
		}
	}
	return false
}

// subcategoriesEnabled reports whether qBittorrent includes subcategories when
// selecting an include category. WebAPI 2.15+ (qBittorrent 5.2+) always enables
// subcategories; older versions follow app/preferences use_subcategories.
func (q *qbitClient) subcategoriesEnabled(ctx context.Context) (bool, error) {
	always, err := q.c.RequiresMinVersionCtx(ctx, qbitAlwaysSubcategoriesVersion)
	if err != nil && !errors.Is(err, qbittorrent.ErrUnsupportedVersion) {
		return false, errtrace.WithStack(fmt.Errorf("failed to get torrents: %w", err))
	}
	if always {
		return true, nil
	}
	prefs, err := q.c.GetAppPreferencesCtx(ctx)
	if err != nil {
		return false, errtrace.WithStack(fmt.Errorf("failed to get torrents: %w", err))
	}
	return prefs.UseSubcategories, nil
}

// supportsTagFilter reports whether torrents/info filters by tag. A failed
// version read also falls back to a local tag filter: the result stays correct, only larger.
func (q *qbitClient) supportsTagFilter(ctx context.Context) bool {
	supported, _ := q.c.RequiresMinVersionCtx(ctx, qbitTagFilterVersion)
	return supported
}

// readInventory sends the reads, keeps each hash once, and drops the torrents
// outside the scope. An unfiltered read in a scope with includes supplies the
// include tags on qBittorrent 4.3.
func (q *qbitClient) readInventory(ctx context.Context, filters []qbittorrent.TorrentFilterOptions) ([]Torrent, error) {
	results, err := q.readFilters(ctx, filters)
	if err != nil {
		return nil, err
	}

	torrents := make([]Torrent, 0, len(results[0]))
	// One read cannot repeat a hash, so only several reads need the merge.
	var seen map[string]bool
	if len(filters) > 1 {
		seen = make(map[string]bool)
	}
	for index, ts := range results {
		unfiltered := filters[index].Category == "" && filters[index].Tag == ""
		for _, t := range ts {
			if q.scope.IsSet() {
				if unfiltered && q.scope.HasIncludes() && !qbitHasTag(t.Tags, q.scope.IncludesTag) {
					continue
				}
				if q.scope.ExcludesCategory(t.Category) || qbitHasTag(t.Tags, q.scope.ExcludesTag) {
					continue
				}
			}
			if seen != nil {
				if seen[t.Hash] {
					continue
				}
				seen[t.Hash] = true
			}
			torrents = append(torrents, Torrent{Hash: t.Hash, Name: t.Name})
		}
	}
	return torrents, nil
}

// readFilters sends one torrents/info read for each filter, with at most
// qbitInventoryReadWorkers at a time, in the order of filters. The first
// failure stops the reads that have not started, and its error is the result.
func (q *qbitClient) readFilters(ctx context.Context, filters []qbittorrent.TorrentFilterOptions) ([][]qbittorrent.Torrent, error) {
	readCtx, stop := context.WithCancel(ctx)
	defer stop()
	var (
		failOnce sync.Once
		failed   error
	)
	results := make([][]qbittorrent.Torrent, len(filters))
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(cmp.Or(q.inventoryReadWorkers, qbitInventoryReadWorkers), len(filters)) {
		workers.Go(func() {
			for index := range jobs {
				if readCtx.Err() != nil {
					continue
				}
				ts, err := q.c.GetTorrentsCtx(readCtx, filters[index])
				if err != nil {
					failOnce.Do(func() {
						failed = errtrace.WithStack(fmt.Errorf("failed to get torrents: %w", err))
						stop()
					})
					continue
				}
				results[index] = ts
			}
		})
	}

sendJobs:
	for index := range filters {
		select {
		case jobs <- index:
		case <-readCtx.Done():
			break sendJobs
		}
	}
	close(jobs)
	workers.Wait()

	if failed != nil {
		return nil, failed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

// qbitHasTag reports whether match accepts one of the tags of a torrent.
// qBittorrent lists tags as "a, b". It runs for each torrent of the inventory,
// and strings.SplitSeq here moved its state to the heap on each call, so it uses strings.Cut.
func qbitHasTag(tags string, match func(string) bool) bool {
	for rest := tags; rest != ""; {
		var tag string
		tag, rest, _ = strings.Cut(rest, ",")
		if tag = strings.TrimSpace(tag); tag != "" && match(tag) {
			return true
		}
	}
	return false
}

// GetFiles reads the save paths with torrents/info, one request for each chunk
// of qbitInfoHashesPerRead hashes, because torrents/files has no path. Then it
// reads the files of each found hash with a bounded worker pool.
func (q *qbitClient) GetFiles(ctx context.Context, hashes []string) []FileResult {
	results := make([]FileResult, len(hashes))
	if len(hashes) == 0 {
		return results
	}

	savePaths := q.readSavePaths(ctx, hashes)
	var pending []int
	for index, hash := range hashes {
		read, ok := savePaths[strings.ToLower(hash)]
		switch {
		case !ok:
			results[index] = FileResult{Hash: hash, Err: fmt.Errorf("qbittorrent: torrent not found: %s", hash)}
		case read.err != nil:
			results[index] = FileResult{Hash: hash, Err: read.err}
		default:
			results[index].SavePath = read.path
			pending = append(pending, index)
		}
	}

	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(qbitFileReadWorkers, len(pending)) {
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case index, ok := <-jobs:
					if !ok {
						return
					}
					results[index] = q.getFiles(ctx, hashes[index], results[index].SavePath)
				}
			}
		})
	}

sendJobs:
	for _, index := range pending {
		select {
		case jobs <- index:
		case <-ctx.Done():
			break sendJobs
		}
	}
	close(jobs)
	workers.Wait()
	for index, result := range results {
		if result.Hash == "" {
			results[index] = FileResult{Hash: hashes[index], Err: ctx.Err()}
		}
	}
	return results
}

// savePathRead is the save path of one hash, or the error of its failed request.
type savePathRead struct {
	path string
	err  error
}

// readSavePaths returns the read of each found hash and of each hash in a failed
// request, keyed by the lowercase hash. A failed request fails only its own chunk.
func (q *qbitClient) readSavePaths(ctx context.Context, hashes []string) map[string]savePathRead {
	reads := make(map[string]savePathRead, len(hashes))
	for chunk := range slices.Chunk(uniqueFoldedHashes(hashes), qbitInfoHashesPerRead) {
		torrents, err := q.readSavePathChunk(ctx, chunk)
		if err != nil {
			for _, hash := range chunk {
				reads[strings.ToLower(hash)] = savePathRead{err: err}
			}
			continue
		}
		for _, t := range torrents {
			reads[strings.ToLower(t.Hash)] = savePathRead{path: t.SavePath}
		}
	}
	return reads
}

func (q *qbitClient) readSavePathChunk(ctx context.Context, hashes []string) ([]qbittorrent.Torrent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	torrents, err := q.c.GetTorrentsCtx(ctx, qbittorrent.TorrentFilterOptions{Hashes: hashes})
	if err != nil {
		return nil, errtrace.WithStack(fmt.Errorf("failed to get save paths: %w", err))
	}
	return torrents, nil
}

func (q *qbitClient) getFiles(ctx context.Context, hash, savePath string) FileResult {
	torrentFiles, err := q.c.GetFilesInformationCtx(ctx, hash)
	if err != nil {
		return FileResult{Hash: hash, Err: errtrace.WithStack(fmt.Errorf("failed to get files: %w", err))}
	}
	if err := ctx.Err(); err != nil {
		return FileResult{Hash: hash, Err: err}
	}

	files := make([]File, 0, len(*torrentFiles))
	for _, file := range *torrentFiles {
		files = append(files, File{Name: file.Name, Size: file.Size})
	}
	return FileResult{Hash: hash, SavePath: savePath, Files: files}
}

// ImportDestination resolves the final import destination for this qBittorrent client.
// An explicit savePath wins. Category-only policy follows qBittorrent's Auto TMM
// and manual category-path preferences.
func (q *qbitClient) ImportDestination(ctx context.Context) (placement.Destination, error) {
	if err := ctx.Err(); err != nil {
		return placement.Destination{}, err
	}
	categoryOnly := strings.TrimSpace(q.policy.SavePath) == "" && strings.TrimSpace(q.policy.DownloadPath) == ""
	contentLayout := strings.TrimSpace(q.policy.ContentLayout)

	var preferences qbittorrent.AppPreferences
	if categoryOnly || contentLayout == "" {
		var err error
		preferences, err = q.c.GetAppPreferencesCtx(ctx)
		if err != nil {
			return placement.Destination{}, importErr(ImportStageConfig, errtrace.WithStack(fmt.Errorf("could not read qbittorrent preferences: %w", err)))
		}
		if err := ctx.Err(); err != nil {
			return placement.Destination{}, err
		}
	}

	var actualPath string
	// keepSpace keeps white space at the end of a path that copies the
	// qBittorrent category rules, because qBittorrent 4.4 and newer keep it.
	keepSpace := false
	if q.policy.SavePath != "" {
		actualPath = q.policy.SavePath
	} else {
		categories, err := q.c.GetCategoriesCtx(ctx)
		if err != nil {
			return placement.Destination{}, importErr(ImportStageConfig, errtrace.WithStack(fmt.Errorf("could not read qbittorrent categories: %w", err)))
		}
		if err := ctx.Err(); err != nil {
			return placement.Destination{}, err
		}

		_, ok := categories[q.policy.Category]
		if !ok {
			return placement.Destination{}, importErr(ImportStageConfig, fmt.Errorf("qbit category %q was not found in qbittorrent", q.policy.Category))
		}

		useCategoryPath := !categoryOnly || preferences.AutoTmmEnabled || preferences.UseCategoryPathsInManualMode
		if !useCategoryPath {
			defaultSavePath, err := q.c.GetDefaultSavePathCtx(ctx)
			if err != nil {
				return placement.Destination{}, importErr(ImportStageConfig, errtrace.WithStack(fmt.Errorf("could not read qbittorrent default save path: %w", err)))
			}
			if err := ctx.Err(); err != nil {
				return placement.Destination{}, err
			}
			actualPath = defaultSavePath
		} else {
			// A policy with a download path sends the save path itself, so it
			// keeps the folder of earlier versions: below the parent, raw name.
			var err error
			rules := categoryPathRules{followParent: true}
			if categoryOnly {
				if rules, err = q.qbitCategoryPathRules(ctx, q.policy.Category, categories, preferences); err != nil {
					return placement.Destination{}, err
				}
			}
			actualPath, err = q.resolveCategorySavePath(ctx, q.policy.Category, categories, rules)
			if err != nil {
				return placement.Destination{}, err
			}
			keepSpace = categoryOnly
		}
	}

	if strings.TrimSpace(actualPath) == "" {
		return placement.Destination{}, importErr(ImportStageConfig, errors.New("resolved qbittorrent destination is empty"))
	}

	if contentLayout == "" {
		contentLayout = preferences.TorrentContentLayout
	}

	resolvedLayout, _, err := resolveContentLayout(contentLayout)
	if err != nil {
		return placement.Destination{}, importErr(ImportStageConfig, err)
	}

	root := normalizePath(actualPath)
	if keepSpace {
		root = filepath.Clean(filepath.FromSlash(actualPath))
	}
	if resolvedLayout == qbittorrent.ContentLayoutSubfolderNone {
		return placement.FlatDestination(root), nil
	}

	return placement.PackFolderDestination(root), nil
}

// categoryPathRules build the path of a category without its own save path.
type categoryPathRules struct {
	followParent bool // a subcategory goes below the path of its parent category
	validPath    bool // each run of :?"*<>| in a name becomes one space
	trimPath     bool // white space at the ends of the save path goes away
}

// qbitCategoryPathRules returns the rules of Session::categorySavePath of the
// connected qBittorrent, so the hardlinks go where qBittorrent looks.
func (q *qbitClient) qbitCategoryPathRules(ctx context.Context, categoryName string, categories map[string]qbittorrent.Category, preferences qbittorrent.AppPreferences) (categoryPathRules, error) {
	rules := categoryPathRules{validPath: true}
	// The add sends the name without this white space, so qBittorrent would
	// use the folder of another category.
	if strings.TrimSpace(categoryName) != categoryName {
		return rules, importErr(ImportStageConfig, fmt.Errorf("qbittorrent category %q starts or ends with white space, which seasonpackarr removes when it adds the torrent; rename the category in qBittorrent and in import.category", categoryName))
	}
	if strings.TrimSpace(categories[categoryName].SavePath) != "" {
		return rules, nil
	}
	var err error
	// The parent walk changes the path only below an ancestor with its own
	// save path, so only then does the version need a read.
	if hasAncestorSavePath(categoryName, categories) {
		if rules.followParent, err = q.followsParentCategory(ctx, preferences); err != nil {
			return rules, err
		}
	}
	if implicit := qbitInvalidPathChars.ReplaceAllString(categoryName, " "); strings.TrimRightFunc(implicit, unicode.IsSpace) != implicit {
		keepsSpace, err := q.webAPIAtLeast(ctx, qbitKeepsPathSpaceVersion)
		if err != nil {
			return rules, err
		}
		rules.trimPath = !keepsSpace
	}
	return rules, nil
}

func hasAncestorSavePath(categoryName string, categories map[string]qbittorrent.Category) bool {
	for name := categoryName; ; {
		parent, _, found := strings.CutLast(name, "/")
		if !found {
			return false
		}
		if strings.TrimSpace(categories[parent].SavePath) != "" {
			return true
		}
		name = parent
	}
}

// resolveCategorySavePath returns the save path of a torrent of the category
// under Auto TMM, built with the given rules.
func (q *qbitClient) resolveCategorySavePath(ctx context.Context, categoryName string, categories map[string]qbittorrent.Category, rules categoryPathRules) (string, error) {
	defaultSavePath := func() (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		path, err := q.c.GetDefaultSavePathCtx(ctx)
		if err != nil {
			return "", importErr(ImportStageConfig, errtrace.WithStack(fmt.Errorf("could not read qbittorrent default save path: %w", err)))
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return path, nil
	}

	// resolve returns the base of a category, the default save path or the
	// nearest save path of the category or an ancestor, and the implicit path
	// that the names give below it.
	var resolve func(string) (string, string, error)
	resolve = func(name string) (string, string, error) {
		if name == "" {
			base, err := defaultSavePath()
			return base, "", err
		}

		categorySavePath := strings.TrimSpace(categories[name].SavePath)
		if categorySavePath != "" {
			if filepath.IsAbs(filepath.FromSlash(categorySavePath)) {
				return categorySavePath, "", nil
			}
			basePath, err := defaultSavePath()
			if err != nil {
				return "", "", err
			}
			return filepath.Join(basePath, categorySavePath), "", nil
		}

		parent, child := "", name
		if rules.followParent {
			if before, after, found := strings.CutLast(name, "/"); found {
				parent, child = before, after
			}
		}

		base, implicit, err := resolve(parent)
		if err != nil {
			return "", "", err
		}
		if rules.validPath {
			child = qbitInvalidPathChars.ReplaceAllString(child, " ")
		}
		return base, filepath.Join(implicit, child), nil
	}

	base, implicit, err := resolve(categoryName)
	if err != nil {
		return "", err
	}
	// A name with .. can give a folder above the path that it extends. Hardlink
	// target paths are safety-critical, so the import refuses such a name.
	if rules.validPath && (implicit == ".." || strings.HasPrefix(implicit, ".."+string(filepath.Separator))) {
		return "", importErr(ImportStageConfig, fmt.Errorf("qbittorrent category %q gives a folder that leaves %s; rename the category or give it its own save path in qBittorrent", categoryName, base))
	}
	path := filepath.Join(base, implicit)
	if rules.trimPath {
		path = strings.TrimSpace(path)
	}
	return path, nil
}

// followsParentCategory reports whether qBittorrent builds the implicit path of
// a subcategory below the path of its parent category.
func (q *qbitClient) followsParentCategory(ctx context.Context, preferences qbittorrent.AppPreferences) (bool, error) {
	always, err := q.webAPIAtLeast(ctx, qbitAlwaysSubcategoriesVersion)
	if err != nil || always {
		return always, err
	}
	if !preferences.UseSubcategories {
		return false, nil
	}
	return q.webAPIAtLeast(ctx, qbitParentCategoryPathVersion)
}

// webAPIAtLeast reports whether the WebAPI version is version or newer. The
// client keeps the version after the first read.
func (q *qbitClient) webAPIAtLeast(ctx context.Context, version *semver.Version) (bool, error) {
	ok, err := q.c.RequiresMinVersionCtx(ctx, version)
	if err != nil && !errors.Is(err, qbittorrent.ErrUnsupportedVersion) {
		return false, importErr(ImportStageConfig, errtrace.WithStack(fmt.Errorf("could not read qbittorrent WebAPI version: %w", err)))
	}
	return ok, nil
}

// Import adds the parsed season pack to qBittorrent and returns without waiting
// for a hash check. A complete pack is added stopped with the hash check
// skipped, then started once qBittorrent confirms its files. A partial pack is
// added started with a normal check, so qBittorrent checks the hardlinked data
// and then downloads the missing pieces by itself. The returned report
// identifies how long each client operation took.
func (q *qbitClient) Import(ctx context.Context, req ImportRequest) (ImportReport, error) {
	var report ImportReport
	started := time.Now()
	if err := ctx.Err(); err != nil {
		return report, err
	}
	opts, err := q.buildTorrentAddOptions(req.DataComplete)
	if err != nil {
		report.record(ImportStageConfig, started)
		return report, err
	}

	resolvedSavePath := strings.TrimSpace(req.SavePath)
	if resolvedSavePath == "" {
		report.record(ImportStageConfig, started)
		return report, importErr(ImportStageConfig, errors.New("resolved qbittorrent save path is empty"))
	}

	// Category-only policy leaves path selection and Auto TMM to qBittorrent.
	// An explicit save or download path opts into a pinned destination and the
	// client's normal Auto TMM opt-out behavior.
	if strings.TrimSpace(q.policy.SavePath) != "" || strings.TrimSpace(q.policy.DownloadPath) != "" {
		opts["savepath"] = resolvedSavePath
		opts["autoTMM"] = "false"
	}

	lookupHash := req.LegacyHash
	if !req.HasV1 {
		lookupHash = req.V2Hash
	}
	if strings.TrimSpace(lookupHash) == "" {
		report.record(ImportStageConfig, started)
		return report, importErr(ImportStageConfig, errors.New("resolved qbittorrent info hash is empty"))
	}

	report.record(ImportStageConfig, started)

	started = time.Now()
	if _, err := q.c.AddTorrentFromMemoryCtx(ctx, req.TorrentBytes, opts); err != nil {
		report.record(ImportStageAdd, started)
		return report, importErr(ImportStageAdd, fmt.Errorf("failed to add torrent to qbittorrent: %w", err))
	}
	report.record(ImportStageAdd, started)

	started = time.Now()
	// only the stopped skip-check add of a complete pack must settle
	added, err := q.waitForTorrent(ctx, lookupHash, req.DataComplete)
	report.record(ImportStageFind, started)
	if err != nil {
		return report, importErr(ImportStageFind, err)
	}

	// a started add can still be checking; qBittorrent starts it after the check
	if isActiveTorrentState(added.State) || isCheckingState(added.State) {
		return report, nil
	}

	// Only a complete skip-check add can report missingFiles, when a file changed
	// after the processor checked it. A recheck on a stopped torrent sets the
	// FilesChecked stop condition, and only stop clears it. Recheck, stop, then
	// start lets qBittorrent check and start the torrent without a wait here.
	if added.State == qbittorrent.TorrentStateMissingFiles {
		started = time.Now()
		if err := q.c.RecheckCtx(ctx, []string{added.Hash}); err != nil {
			report.record(ImportStageRecheck, started)
			return report, importErr(ImportStageRecheck, fmt.Errorf("failed to recheck torrent: %w", err))
		}
		if err := q.c.StopCtx(ctx, []string{added.Hash}); err != nil {
			report.record(ImportStageRecheck, started)
			return report, importErr(ImportStageRecheck, fmt.Errorf("failed to clear recheck stop condition: %w", err))
		}
		report.record(ImportStageRecheck, started)
	}

	started = time.Now()
	if err := q.c.ResumeCtx(ctx, []string{added.Hash}); err != nil {
		report.record(ImportStageResume, started)
		return report, importErr(ImportStageResume, fmt.Errorf("failed to resume torrent: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return report, importErr(ImportStageResume, err)
	}
	report.record(ImportStageResume, started)

	return report, nil
}

// buildTorrentAddOptions maps the client's import policy onto qBittorrent add
// parameters. A complete pack is added stopped with the hash check skipped. A
// partial pack is added started with a normal check and no stop condition, so
// global "add stopped" preferences cannot leave it stopped after the check.
// Unset overrides are omitted so qBittorrent keeps its own defaults.
func (q *qbitClient) buildTorrentAddOptions(dataComplete bool) (map[string]string, error) {
	contentLayout, hasLayout, err := resolveContentLayout(q.policy.ContentLayout)
	if err != nil {
		return nil, importErr(ImportStageConfig, err)
	}

	opts := &qbittorrent.TorrentAddOptions{
		SkipHashCheck: dataComplete,
		Paused:        dataComplete,
	}

	category, tags := qbitImportCategoryAndTags(q.policy)
	opts.Category = category
	if len(tags) > 0 {
		opts.Tags = strings.Join(tags, ",")
	}
	if q.policy.DownloadPath != "" {
		opts.DownloadPath = strings.TrimSpace(q.policy.DownloadPath)
	}
	if hasLayout {
		opts.ContentLayout = contentLayout
	}

	params := opts.Prepare()
	if !dataComplete {
		// qBittorrent 4.5+ applies its global stop condition when this is unset.
		params["stopCondition"] = "None"
	}
	return params, nil
}

// qbitImportCategoryAndTags returns the category and the tags that the add sends: trimmed, with blank tags dropped.
// InventorySelectsImports compares the same values, so the scope warning matches the add.
func qbitImportCategoryAndTags(policy domain.ImportPolicy) (category string, tags []string) {
	for _, tag := range policy.Tags {
		if tag = strings.TrimSpace(tag); tag != "" {
			tags = append(tags, tag)
		}
	}
	return strings.TrimSpace(policy.Category), tags
}

// contentLayouts maps each value of import.contentLayout to the layout that the add sends.
var contentLayouts = map[string]qbittorrent.ContentLayout{
	"subfolder":   qbittorrent.ContentLayoutSubfolderCreate,
	"nosubfolder": qbittorrent.ContentLayoutSubfolderNone,
	"original":    qbittorrent.ContentLayoutOriginal,
}

// validateQbitConfig is the import rule of qBittorrent.
func validateQbitConfig(_ string, client domain.Client) error {
	imp := client.Import
	if imp.Category == "" && imp.SavePath == "" {
		return errors.New("must configure import.category or import.savePath")
	}
	// Stricter than resolveContentLayout, which trims and lower-cases. The config load lower-cases before this check.
	if _, ok := contentLayouts[imp.ContentLayout]; imp.ContentLayout != "" && !ok {
		return fmt.Errorf("import.contentLayout %q is invalid - use %s",
			imp.ContentLayout, orList(slices.Sorted(maps.Keys(contentLayouts))))
	}
	return nil
}

func resolveContentLayout(mode string) (qbittorrent.ContentLayout, bool, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		return "", false, nil
	}
	layout, ok := contentLayouts[mode]
	if !ok {
		return "", false, fmt.Errorf("unsupported content layout %q", mode)
	}
	return layout, true, nil
}

// waitForTorrent waits for the added torrent to appear. With settle set, it also
// waits for the state to leave the transient checking states. This matters for
// a stopped skip-check add: qBittorrent briefly reports checkingResumeData (with
// a misleading 100% progress) before flipping to missingFiles when data is
// actually missing, and returning on first appearance would miss that. A
// started add with a normal check must not settle, because its check can take
// longer than the caller's request timeout.
func (q *qbitClient) waitForTorrent(ctx context.Context, hash string, settle bool) (qbittorrent.Torrent, error) {
	ctx, cancel := context.WithTimeout(ctx, q.findTimeout)
	defer cancel()

	var found qbittorrent.Torrent
	err := pollUntil(ctx, q.pollInterval, func() (bool, error) {
		t, ok, err := q.lookupTorrent(ctx, hash)
		if err != nil {
			return false, err
		}
		if !ok || (settle && isCheckingState(t.State)) {
			return false, nil
		}
		found = t
		return true, nil
	})
	if err != nil {
		return qbittorrent.Torrent{}, err
	}
	return found, nil
}

// isCheckingState reports whether the torrent is still in a transient
// checking/allocating/moving state that hasn't stabilised yet.
func isCheckingState(state qbittorrent.TorrentState) bool {
	switch state {
	case qbittorrent.TorrentStateCheckingDl, qbittorrent.TorrentStateCheckingUp,
		qbittorrent.TorrentStateCheckingResumeData, qbittorrent.TorrentStateMoving,
		qbittorrent.TorrentStateAllocating:
		return true
	default:
		return false
	}
}

func (q *qbitClient) lookupTorrent(ctx context.Context, hash string) (qbittorrent.Torrent, bool, error) {
	if err := ctx.Err(); err != nil {
		return qbittorrent.Torrent{}, false, err
	}
	torrents, err := q.c.GetTorrentsCtx(ctx, qbittorrent.TorrentFilterOptions{Hashes: []string{hash}})
	if err != nil {
		return qbittorrent.Torrent{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return qbittorrent.Torrent{}, false, err
	}

	for _, t := range torrents {
		if strings.EqualFold(t.Hash, hash) || strings.EqualFold(t.InfohashV1, hash) || strings.EqualFold(t.InfohashV2, hash) {
			return t, true, nil
		}
	}

	if len(torrents) == 1 {
		return torrents[0], true, nil
	}

	return qbittorrent.Torrent{}, false, nil
}

func isActiveTorrentState(state qbittorrent.TorrentState) bool {
	switch state {
	case qbittorrent.TorrentStateDownloading, qbittorrent.TorrentStateUploading,
		qbittorrent.TorrentStateStalledDl, qbittorrent.TorrentStateStalledUp,
		qbittorrent.TorrentStateForcedDl, qbittorrent.TorrentStateForcedUp,
		qbittorrent.TorrentStateQueuedDl, qbittorrent.TorrentStateQueuedUp,
		qbittorrent.TorrentStateMetaDl:
		return true
	default:
		return false
	}
}
