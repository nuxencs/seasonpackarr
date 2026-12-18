// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package inventory

import (
	"context"
	"errors"
	"iter"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/logger/loggertest"
	"github.com/nuxencs/seasonpackarr/internal/torrentclient"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStore_ReusesConnectionOfUnchangedConfig(t *testing.T) {
	connector := &fakeConnector{adapter: &fakeAdapter{}}
	store := newTestStore(connector)
	client := &domain.Client{Type: "qbittorrent", Host: "qbit", Import: domain.ImportPolicy{Tags: []string{"tv"}}}
	cfg := configWith(map[string]*domain.Client{"default": client})

	first, err := store.Client(t.Context(), "default", cfg)
	require.NoError(t, err)
	unchanged := client.Clone()
	second, err := store.Client(t.Context(), "default", configWith(map[string]*domain.Client{"default": &unchanged}))
	require.NoError(t, err)
	assert.Same(t, connector.adapter, first.Adapter())
	assert.Same(t, first.Adapter(), second.Adapter())
	assert.Equal(t, 1, connector.connectCount(), "an unchanged config uses its connection again")

	changed := client.Clone()
	changed.Import.Tags = []string{"tv", "4k"}
	_, err = store.Client(t.Context(), "default", configWith(map[string]*domain.Client{"default": &changed}))
	require.NoError(t, err)
	assert.Equal(t, 2, connector.connectCount(), "a changed config connects again")
}

// A stage reads its settings from the handle, so it cannot use the client of
// one snapshot with the settings of another.
func TestClient_GivesSnapshotThatItWasMadeFrom(t *testing.T) {
	store := newTestStore(&fakeConnector{adapter: &fakeAdapter{}})
	client := &domain.Client{Type: "qbittorrent", Host: "qbit"}
	first := configWith(map[string]*domain.Client{"default": client})
	first.SmartModeThreshold = 0.5
	second := configWith(map[string]*domain.Client{"default": client})
	second.SmartModeThreshold = 0.75
	second.FuzzyMatching.SkipYearCompare = true

	firstHandle, err := store.Client(t.Context(), "default", first)
	require.NoError(t, err)
	secondHandle, err := store.Client(t.Context(), "default", second)
	require.NoError(t, err)

	assert.Equal(t, "default", firstHandle.Name())
	assert.Equal(t, first, firstHandle.Snapshot(), "a later snapshot does not change an earlier handle")
	assert.Equal(t, second, secondHandle.Snapshot())
}

func torrentNames(entries iter.Seq[Entry]) []string {
	var names []string
	for e := range entries {
		names = append(names, e.Torrent.Name)
	}
	return names
}

func TestInventory_SameSeasonReturnsEntriesOfTheSeason(t *testing.T) {
	adapter := &fakeAdapter{torrents: []torrentclient.Torrent{
		{Name: "Series.S01E01.1080p.WEB-DL-GRP", Hash: "a"},
		{Name: "Series.S01E02.2160p.WEB-DL-OTHER", Hash: "b"},
		{Name: "Other.Show.S01E01.1080p.WEB-DL-GRP", Hash: "c"},
	}}
	store := newTestStore(&fakeConnector{adapter: adapter})
	inv := readInventory(t, newTestClient(t, store, "default", &domain.Client{}, domain.FuzzyMatching{}))

	same := inv.SameSeason(seasonOf("Series.S01.1080p.WEB-DL-GRP"))
	assert.ElementsMatch(t, []string{"Series.S01E01.1080p.WEB-DL-GRP", "Series.S01E02.2160p.WEB-DL-OTHER"}, torrentNames(same))
	for e := range same {
		assert.Equal(t, "Series", e.Release.Title, "an entry holds the parsed release of its torrent")
	}
	assert.Empty(t, slices.Collect(inv.SameSeason(seasonOf("Missing.S01.1080p.WEB-DL-GRP"))))
}

// The candidate check ranges over one season for each request, so the range must stay free of allocations.
func TestInventory_SameSeasonRangeAllocatesNothing(t *testing.T) {
	adapter := &fakeAdapter{torrents: []torrentclient.Torrent{
		{Name: "Series.S01E01.1080p.WEB-DL-GRP"},
		{Name: "Series.S01E02.1080p.WEB-DL-GRP"},
	}}
	inv := readInventory(t, newTestClient(t, newTestStore(&fakeConnector{adapter: adapter}), "default", &domain.Client{}, domain.FuzzyMatching{}))
	key := seasonOf("Series.S01.1080p.WEB-DL-GRP")

	count := 0
	allocations := testing.AllocsPerRun(100, func() {
		for range inv.SameSeason(key) {
			count++
		}
	})
	require.Positive(t, count, "the season has entries")
	assert.Zero(t, allocations)
}

func TestInventory_CallerCannotChangeIt(t *testing.T) {
	adapter := &fakeAdapter{torrents: []torrentclient.Torrent{{Name: "Series.S01E01.1080p.WEB-DL-GRP"}}}
	store := newTestStore(&fakeConnector{adapter: adapter})
	client := newTestClient(t, store, "default", &domain.Client{}, domain.FuzzyMatching{})
	key := seasonOf("Series.S01.1080p.WEB-DL-GRP")

	for e := range readInventory(t, client).SameSeason(key) {
		e.Torrent.Name = ""
	}
	for group := range readInventory(t, client).SeasonGroups() {
		for e := range group {
			e.Torrent.Name = ""
		}
	}

	again := slices.Collect(readInventory(t, client).SameSeason(key))
	require.Len(t, again, 1)
	assert.Equal(t, "Series.S01E01.1080p.WEB-DL-GRP", again[0].Torrent.Name)
	assert.Equal(t, 1, adapter.readCount(), "the reads after the first come from the stored inventory")
}

func TestStore_SeparatesConnectionAndReadFailures(t *testing.T) {
	connectErr, readErr := errors.New("login refused"), errors.New("timeout")
	cfg := configWith(map[string]*domain.Client{"default": {}})

	_, err := newTestStore(&fakeConnector{err: connectErr}).Client(t.Context(), "default", cfg)
	require.ErrorIs(t, err, connectErr)
	assert.EqualError(t, err, "failed to create torrent client: login refused")

	_, err = newTestStore(&fakeConnector{}).Client(t.Context(), "missing", cfg)
	require.ErrorIs(t, err, ErrUnknownClient)

	adapter := &fakeAdapter{getTorrents: func(context.Context) ([]torrentclient.Torrent, error) { return nil, readErr }}
	client, err := newTestStore(&fakeConnector{adapter: adapter}).Client(t.Context(), "default", cfg)
	require.NoError(t, err, "a read failure is not a connection failure")
	_, err = client.Inventory(t.Context())
	require.ErrorIs(t, err, readErr)
}

func TestInventory_GroupsEntriesBySeason(t *testing.T) {
	adapter := &fakeAdapter{torrents: []torrentclient.Torrent{
		{Name: "Series.S01E01.1080p.WEB-DL-GRP"},
		{Name: "Series.S01E02.1080p.WEB-DL-GRP"},
		{Name: "Other.Show.S01E01.1080p.WEB-DL-GRP"},
	}}
	store := newTestStore(&fakeConnector{adapter: adapter})
	inv := readInventory(t, newTestClient(t, store, "default", &domain.Client{}, domain.FuzzyMatching{}))

	var groups [][]string
	for group := range inv.SeasonGroups() {
		names := torrentNames(group)
		slices.Sort(names)
		groups = append(groups, names)
	}
	assert.ElementsMatch(t, [][]string{
		{"Series.S01E01.1080p.WEB-DL-GRP", "Series.S01E02.1080p.WEB-DL-GRP"},
		{"Other.Show.S01E01.1080p.WEB-DL-GRP"},
	}, groups)
}

func TestInventory_IsValidFor30Seconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		adapter := &fakeAdapter{torrents: []torrentclient.Torrent{{Name: "Series.S01E01.1080p.WEB-DL-GRP"}}}
		store := newTestStore(&fakeConnector{adapter: adapter})
		client := newTestClient(t, store, "default", &domain.Client{}, domain.FuzzyMatching{})

		first := readInventory(t, client)
		time.Sleep(30*time.Second - time.Nanosecond)
		assert.Same(t, first, readInventory(t, client), "the inventory is valid before 30 seconds")
		assert.Equal(t, 1, adapter.readCount())

		time.Sleep(time.Nanosecond)
		assert.NotSame(t, first, readInventory(t, client), "the inventory expires after 30 seconds")
		assert.Equal(t, 2, adapter.readCount())
	})
}

func TestInventory_ChangedClientConfigOrFuzzyMatchingReadsAgain(t *testing.T) {
	adapter := &fakeAdapter{torrents: []torrentclient.Torrent{{Name: "Series.S01E01.1080p.WEB-DL-GRP"}}}
	store := newTestStore(&fakeConnector{adapter: adapter})
	client := &domain.Client{Type: "qbittorrent", Host: "qbit", Import: domain.ImportPolicy{Category: "one"}}

	readInventory(t, newTestClient(t, store, "default", client, domain.FuzzyMatching{}))
	unchanged := client.Clone()
	readInventory(t, newTestClient(t, store, "default", &unchanged, domain.FuzzyMatching{}))
	require.Equal(t, 1, adapter.readCount(), "an unchanged config uses the stored inventory")

	importOnly := client.Clone()
	importOnly.Import.Category = "two"
	readInventory(t, newTestClient(t, store, "default", &importOnly, domain.FuzzyMatching{}))
	require.Equal(t, 1, adapter.readCount(), "changing only import policy reuses the stored inventory")

	scoped := importOnly.Clone()
	scoped.Inventory.IncludeCategories = []string{"two"}
	readInventory(t, newTestClient(t, store, "default", &scoped, domain.FuzzyMatching{}))
	require.Equal(t, 2, adapter.readCount(), "a changed inventory scope reads again")

	readInventory(t, newTestClient(t, store, "default", &scoped, domain.FuzzyMatching{SkipYearCompare: true}))
	require.Equal(t, 3, adapter.readCount(), "changed fuzzy matching settings read again")
}

func TestInventory_OneReadAtATimeForEachClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		proceed := make(chan struct{})
		adapter := &fakeAdapter{getTorrents: func(context.Context) ([]torrentclient.Torrent, error) {
			<-proceed
			return []torrentclient.Torrent{{Name: "Series.S01E01.1080p.WEB-DL-GRP"}}, nil
		}}
		otherAdapter := &fakeAdapter{}
		store := New(func(_ context.Context, client *domain.Client) (torrentclient.TorrentClient, error) {
			if client.Host == "other" {
				return otherAdapter, nil
			}
			return adapter, nil
		}, loggertest.New())
		client := newTestClient(t, store, "default", &domain.Client{}, domain.FuzzyMatching{})
		other := newTestClient(t, store, "other", &domain.Client{Host: "other"}, domain.FuzzyMatching{})

		results := make([]*Inventory, 3)
		var wg sync.WaitGroup
		for i := range results {
			wg.Go(func() {
				inv, err := client.Inventory(t.Context())
				assert.NoError(t, err)
				results[i] = inv
			})
		}
		synctest.Wait()
		assert.Equal(t, 1, adapter.readCount(), "the other callers wait for the first read")
		readInventory(t, other)
		assert.Equal(t, 1, otherAdapter.readCount(), "another client reads during the read of this client")

		close(proceed)
		wg.Wait()
		assert.Equal(t, 1, adapter.readCount())
		require.NotNil(t, results[0])
		assert.Same(t, results[0], results[1], "the callers that wait get the same result")
		assert.Same(t, results[0], results[2], "the callers that wait get the same result")
	})
}

func TestInventory_DiscardDuringReadStoresNoResult(t *testing.T) {
	const name = "Series.S01E01.1080p.WEB-DL-GRP"
	tests := map[string]func(*Store){
		"client":   func(s *Store) { s.DiscardClient("default") },
		"endpoint": func(s *Store) { s.DiscardEndpoint(torrentclient.EndpointOf(domain.Client{Host: "qbit"})) },
	}
	for discard, run := range tests {
		t.Run(discard, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, proceed := make(chan struct{}), make(chan struct{})
				blockFirst := sync.OnceFunc(func() { close(started); <-proceed })
				adapter := &fakeAdapter{getTorrents: func(context.Context) ([]torrentclient.Torrent, error) {
					blockFirst()
					return []torrentclient.Torrent{{Name: name}}, nil
				}}
				store := newTestStore(&fakeConnector{adapter: adapter})
				client := newTestClient(t, store, "default", &domain.Client{Host: "qbit"}, domain.FuzzyMatching{})

				read := func(done chan<- *Inventory) {
					inv, err := client.Inventory(t.Context())
					assert.NoError(t, err)
					done <- inv
				}
				overlapped, waiter := make(chan *Inventory, 1), make(chan *Inventory, 1)
				go read(overlapped)
				<-started
				go read(waiter)
				synctest.Wait()
				run(store)
				close(proceed)

				inv := <-overlapped
				require.NotNil(t, inv)
				assert.Len(t, slices.Collect(inv.SameSeason(seasonOf(name))), 1, "the caller gets the result of its read")
				waited := <-waiter
				assert.NotSame(t, inv, waited, "a caller that waited gets no inventory from before the discard")
				assert.Equal(t, 2, adapter.readCount(), "the caller that waited read again")
				assert.Same(t, waited, readInventory(t, client), "the read after the discard stored its inventory")
				assert.Equal(t, 2, adapter.readCount())
			})
		})
	}
}

func TestInventory_DiscardEndpointKeepsOtherEndpoints(t *testing.T) {
	adapter := &fakeAdapter{torrents: []torrentclient.Torrent{{Name: "Series.S01E01.1080p.WEB-DL-GRP"}}}
	store := newTestStore(&fakeConnector{adapter: adapter})
	hd := newTestClient(t, store, "hd", &domain.Client{
		Host:      "qbit",
		Import:    domain.ImportPolicy{Category: "hd"},
		Inventory: domain.InventoryScope{IncludeCategories: []string{"hd"}},
	}, domain.FuzzyMatching{})
	alias := newTestClient(t, store, "uhd", &domain.Client{
		Type:      "qbittorrent",
		Host:      "qbit",
		Import:    domain.ImportPolicy{Category: "uhd"},
		Inventory: domain.InventoryScope{IncludeCategories: []string{"uhd"}},
	}, domain.FuzzyMatching{})
	other := newTestClient(t, store, "other", &domain.Client{Host: "other"}, domain.FuzzyMatching{})
	for _, client := range []*Client{hd, alias, other} {
		readInventory(t, client)
	}
	require.Equal(t, 3, adapter.readCount())

	store.DiscardEndpoint(torrentclient.EndpointOf(domain.Client{Host: "qbit"}))
	for _, client := range []*Client{hd, alias, other} {
		readInventory(t, client)
	}
	assert.Equal(t, 5, adapter.readCount(), "a discard drops each client on the endpoint, also with a type alias")

	store.DiscardClient("hd")
	for _, client := range []*Client{hd, alias, other} {
		readInventory(t, client)
	}
	assert.Equal(t, 6, adapter.readCount(), "a discard of one scoped client keeps another scope on the same endpoint")
}

func TestInventory_ParsedNamesSurviveADiscard(t *testing.T) {
	const name = "Series.S01E01.1080p.WEB-DL-GRP"
	adapter := &fakeAdapter{torrents: []torrentclient.Torrent{{Name: name}}}
	store := newTestStore(&fakeConnector{adapter: adapter})
	client := &domain.Client{Host: "qbit", Import: domain.ImportPolicy{Category: "hd"}}
	alias := client.Clone()
	alias.Import.Category = "uhd"
	handle := newTestClient(t, store, "hd", client, domain.FuzzyMatching{})

	original := releaseOf(t, readInventory(t, handle), name)
	store.DiscardEndpoint(torrentclient.EndpointOf(*client))
	assert.Same(t, original, releaseOf(t, readInventory(t, handle), name), "the read after a discard parses no known name")
	assert.Equal(t, 2, adapter.readCount(), "the discard dropped the inventory")

	store.DiscardClient("hd")
	aliasHandle := newTestClient(t, store, "uhd", &alias, domain.FuzzyMatching{})
	assert.Same(t, original, releaseOf(t, readInventory(t, aliasHandle), name),
		"a client of the same endpoint and scope reuses the parsed names")

	fuzzy := newTestClient(t, store, "hd", client, domain.FuzzyMatching{SkipYearCompare: true})
	assert.NotSame(t, original, releaseOf(t, readInventory(t, fuzzy), name), "changed fuzzy matching parses the names again")
}

func TestInventory_NameInTwoScopesOfOneEndpointIsParsedOnce(t *testing.T) {
	const (
		hdName     = "Series.S01E01.1080p.WEB-DL-GRP"
		uhdName    = "Series.S01E01.2160p.WEB-DL-GRP"
		sharedName = "Other.S01E01.1080p.WEB-DL-GRP"
	)
	hd := &domain.Client{
		Type: "qbittorrent", Host: "qbit",
		Inventory: domain.InventoryScope{IncludeCategories: []string{"tv-hd", "cross-seed"}},
	}
	uhd := hd.Clone()
	uhd.Inventory.IncludeCategories = []string{"tv-uhd", "cross-seed"}
	hdAdapter := &fakeAdapter{torrents: []torrentclient.Torrent{{Name: hdName}, {Name: sharedName}}}
	uhdAdapter := &fakeAdapter{torrents: []torrentclient.Torrent{{Name: uhdName}, {Name: sharedName}}}
	adapters := map[string]torrentclient.TorrentClient{"tv-hd": hdAdapter, "tv-uhd": uhdAdapter}
	store := New(func(_ context.Context, client *domain.Client) (torrentclient.TorrentClient, error) {
		return adapters[client.Inventory.IncludeCategories[0]], nil
	}, loggertest.New())
	hdClient := newTestClient(t, store, "sonarr-hd", hd, domain.FuzzyMatching{})
	uhdClient := newTestClient(t, store, "sonarr-uhd", &uhd, domain.FuzzyMatching{})

	hdInventory := readInventory(t, hdClient)
	uhdInventory := readInventory(t, uhdClient)
	assert.Same(t, releaseOf(t, hdInventory, sharedName), releaseOf(t, uhdInventory, sharedName), "a name in both scopes is parsed once")

	store.DiscardClient("sonarr-hd")
	assert.Same(t, releaseOf(t, hdInventory, hdName), releaseOf(t, readInventory(t, hdClient), hdName),
		"the read of another scope keeps the parsed names of this scope")
}

func TestInventory_NameThatRepeatsInOneScanIsParsedOnce(t *testing.T) {
	const name = "Series.S01E01.1080p.WEB-DL-GRP"
	adapter := &fakeAdapter{torrents: []torrentclient.Torrent{{Name: name, Hash: "a"}, {Name: name, Hash: "b"}}}
	store := newTestStore(&fakeConnector{adapter: adapter})

	crossSeeds := slices.Collect(readInventory(t, newTestClient(t, store, "default", &domain.Client{}, domain.FuzzyMatching{})).SameSeason(seasonOf(name)))
	require.Len(t, crossSeeds, 2)
	assert.Same(t, crossSeeds[0].Release, crossSeeds[1].Release)
}

func TestInventory_ParallelColdParseKeepsSharedReleasePointers(t *testing.T) {
	const repeated = "Show.0000.S01E01.1080p.WEB-DL.DDP5.1.H.264-GRP"
	torrents := make([]torrentclient.Torrent, 0, parallelParseThreshold*3)
	torrents = append(torrents, torrentclient.Torrent{Hash: "dup-1", Name: repeated})
	for i := range parallelParseThreshold * 2 {
		torrents = append(torrents, torrentclient.Torrent{
			Hash: string(rune('a'+i%26)) + "-" + string(rune('0'+i%10)),
			Name: "Show." + string(rune('A'+i/20)) + ".S01E" + string(rune('0'+(i%9)+1)) + ".1080p.WEB-DL-GRP",
		})
	}
	torrents = append(torrents, torrentclient.Torrent{Hash: "dup-2", Name: repeated})

	store := newTestStore(&fakeConnector{adapter: &fakeAdapter{torrents: torrents}})
	inv := readInventory(t, newTestClient(t, store, "default", &domain.Client{}, domain.FuzzyMatching{}))

	crossSeeds := slices.Collect(inv.SameSeason(seasonOf(repeated)))
	require.Len(t, crossSeeds, 2)
	assert.Equal(t, []string{"dup-1", "dup-2"}, []string{crossSeeds[0].Torrent.Hash, crossSeeds[1].Torrent.Hash})
	assert.Same(t, crossSeeds[0].Release, crossSeeds[1].Release, "parallel cold parse must still share one *rls.Release per unique name")
}

type fakeVersionedAdapter struct {
	fakeAdapter
	version   uint64
	unchanged bool
	sinceSeen []uint64
}

func (f *fakeVersionedAdapter) GetTorrentsSince(_ context.Context, sinceVersion uint64) ([]torrentclient.Torrent, uint64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sinceSeen = append(f.sinceSeen, sinceVersion)
	f.reads++
	if f.unchanged && sinceVersion != 0 && sinceVersion == f.version {
		return nil, f.version, false, nil
	}
	return f.torrents, f.version, true, nil
}

func TestInventory_ReusesSeasonsWhenVersionedAdapterReportsUnchanged(t *testing.T) {
	const firstName = "Series.S01E01.1080p.WEB-DL-GRP"
	const secondName = "Series.S01E02.1080p.WEB-DL-GRP"
	adapter := &fakeVersionedAdapter{
		fakeAdapter: fakeAdapter{torrents: []torrentclient.Torrent{{Hash: "a", Name: firstName}}},
		version:     1,
	}
	store := newTestStore(&fakeConnector{adapter: adapter})
	client := newTestClient(t, store, "default", &domain.Client{}, domain.FuzzyMatching{})

	inv1 := readInventory(t, client)
	require.Equal(t, []string{firstName}, torrentNames(inv1.SameSeason(seasonOf(firstName))))
	r1 := releaseOf(t, inv1, firstName)

	// Next refresh reports unchanged -> new Inventory wrapper reusing the same seasons map.
	adapter.unchanged = true
	store.DiscardClient("default")
	inv2 := readInventory(t, client)
	assert.NotSame(t, inv1, inv2)
	assert.Same(t, r1, releaseOf(t, inv2, firstName))
	assert.Equal(t, []uint64{0, 1}, adapter.sinceSeen)

	// Adapter reports a new version with an added torrent -> seasons rebuilds with both torrents.
	adapter.unchanged = false
	adapter.version = 2
	adapter.torrents = append(adapter.torrents, torrentclient.Torrent{Hash: "b", Name: secondName})
	store.DiscardClient("default")
	inv3 := readInventory(t, client)
	assert.Equal(t, []string{firstName, secondName}, torrentNames(inv3.SameSeason(seasonOf(firstName))))
	assert.Same(t, r1, releaseOf(t, inv3, firstName))
	assert.Equal(t, []uint64{0, 1, 1}, adapter.sinceSeen)
}

func TestStore_SharesSessionAcrossClientsWithSameConnectionKey(t *testing.T) {
	const name = "Series.S01E01.1080p.WEB-DL-GRP"
	scope := domain.InventoryScope{IncludeTags: []string{"type:tv"}}
	session := &fakeSharedSession{
		torrentsByKey: map[string][]torrentclient.Torrent{
			scope.Key(): {{Hash: "a", Name: name}},
		},
		versionByKey: map[string]uint64{
			scope.Key(): 1,
		},
	}
	connects := 0
	store := New(func(_ context.Context, client *domain.Client) (torrentclient.TorrentClient, error) {
		connects++
		if client.Password == "other-pass" {
			return &fakeSharedSession{}, nil
		}
		return session, nil
	}, loggertest.New())

	hdCfg := &domain.Client{
		Type: "qbittorrent", Host: "qbit", Port: 8080, Username: "admin", Password: "secret",
		Import:    domain.ImportPolicy{Category: "tv-hd"},
		Inventory: scope,
	}
	uhdCfg := &domain.Client{
		Host: "http://QBIT:8080/", Username: "admin", Password: "secret",
		Import:    domain.ImportPolicy{Category: "tv-uhd"},
		Inventory: scope,
	}
	cfg := configWith(map[string]*domain.Client{"default": hdCfg, "default-4k": uhdCfg})

	hd, err := store.Client(t.Context(), "default", cfg)
	require.NoError(t, err)
	uhd, err := store.Client(t.Context(), "default-4k", cfg)
	require.NoError(t, err)
	assert.Equal(t, 1, connects, "clients with the same ConnectionKey share one connect")
	assert.Equal(t, hd.adapterID, uhd.adapterID, "bound views share the session ID")
	assert.Equal(t, "tv-hd", hd.Adapter().(*fakeSharedView).policy.Category)
	assert.Equal(t, "tv-uhd", uhd.Adapter().(*fakeSharedView).policy.Category)

	// Shared slot: reading default warms default-4k.
	inv1 := readInventory(t, hd)
	inv2 := readInventory(t, uhd)
	assert.Same(t, inv1, inv2, "clients with the same ConnectionKey and scope share one inventory slot")
	assert.Equal(t, 1, session.readCount())

	// After discard, default-4k refreshes with sinceVersion=1 from the shared session and skips rebuild when unchanged.
	session.unchangedByKey = map[string]bool{scope.Key(): true}
	store.DiscardClient("default")
	inv3 := readInventory(t, uhd)
	assert.Equal(t, 2, session.readCount())
	assert.Equal(t, []uint64{0, 1}, session.sinceSeen)
	assert.Same(t, releaseOf(t, inv1, name), releaseOf(t, inv3, name))

	// Changing only ImportPolicy rebinds onto the existing shared session with no extra connect.
	updatedHD := hdCfg.Clone()
	updatedHD.Import.Category = "tv-hd-new"
	hd2, err := store.Client(t.Context(), "default", configWith(map[string]*domain.Client{"default": &updatedHD}))
	require.NoError(t, err)
	assert.Equal(t, 1, connects)
	assert.Equal(t, "tv-hd-new", hd2.Adapter().(*fakeSharedView).policy.Category)

	// Different credentials on the same host open a separate session.
	otherAuth := hdCfg.Clone()
	otherAuth.Password = "other-pass"
	_, err = store.Client(t.Context(), "other", configWith(map[string]*domain.Client{"other": &otherAuth}))
	require.NoError(t, err)
	assert.Equal(t, 2, connects)
}

func TestStore_DeduplicatesConcurrentConnectsOnSameConnectionKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, proceed := make(chan struct{}), make(chan struct{})
		connects := 0
		session := &fakeSharedSession{}
		store := New(func(context.Context, *domain.Client) (torrentclient.TorrentClient, error) {
			connects++
			close(started)
			<-proceed
			return session, nil
		}, loggertest.New())

		cfg := configWith(map[string]*domain.Client{
			"default":    {Type: "qbittorrent", Host: "qbit", Port: 8080, Import: domain.ImportPolicy{Category: "tv-hd"}},
			"default-4k": {Type: "qbittorrent", Host: "qbit", Port: 8080, Import: domain.ImportPolicy{Category: "tv-uhd"}},
		})

		var (
			wg      sync.WaitGroup
			hd, uhd *Client
			err1    error
			err2    error
		)
		wg.Go(func() { hd, err1 = store.Client(t.Context(), "default", cfg) })
		<-started
		wg.Go(func() { uhd, err2 = store.Client(t.Context(), "default-4k", cfg) })

		// A third caller with a canceled context stops waiting promptly without canceling the connect.
		cancelCtx, cancel := context.WithCancel(t.Context())
		cancel()
		_, cancelErr := store.Client(cancelCtx, "default-4k", cfg)
		require.ErrorIs(t, cancelErr, context.Canceled)

		synctest.Wait()
		assert.Equal(t, 1, connects, "concurrent callers share one in-flight connect")
		close(proceed)
		wg.Wait()

		require.NoError(t, err1)
		require.NoError(t, err2)
		assert.Equal(t, 1, connects)
		assert.Equal(t, hd.adapterID, uhd.adapterID)
	})
}

func TestStore_SharesConnectFailureAcrossWaitingCallersAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, proceed := make(chan struct{}), make(chan struct{})
		connects := 0
		connectErr := errors.New("connection refused")
		store := New(func(context.Context, *domain.Client) (torrentclient.TorrentClient, error) {
			connects++
			if connects == 1 {
				close(started)
				<-proceed
				return nil, connectErr
			}
			return &fakeSharedSession{}, nil
		}, loggertest.New())

		cfg := configWith(map[string]*domain.Client{
			"default":    {Type: "qbittorrent", Host: "qbit", Port: 8080, Import: domain.ImportPolicy{Category: "tv-hd"}},
			"default-4k": {Type: "qbittorrent", Host: "qbit", Port: 8080, Import: domain.ImportPolicy{Category: "tv-uhd"}},
		})

		var (
			wg         sync.WaitGroup
			err1, err2 error
		)
		wg.Go(func() { _, err1 = store.Client(t.Context(), "default", cfg) })
		<-started
		wg.Go(func() { _, err2 = store.Client(t.Context(), "default-4k", cfg) })
		synctest.Wait()
		close(proceed)
		wg.Wait()

		require.ErrorIs(t, err1, connectErr)
		require.ErrorIs(t, err2, connectErr)
		assert.Equal(t, 1, connects, "waiters share the failed attempt instead of retrying serially")

		// A later request recovers once the client comes back.
		recovered, err := store.Client(t.Context(), "default", cfg)
		require.NoError(t, err)
		require.NotNil(t, recovered)
		assert.Equal(t, 2, connects)
	})

	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		connects := 0
		store := New(func(ctx context.Context, _ *domain.Client) (torrentclient.TorrentClient, error) {
			connects++
			if connects == 1 {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &fakeSharedSession{}, nil
		}, loggertest.New())

		cfg := configWith(map[string]*domain.Client{
			"default":    {Type: "qbittorrent", Host: "qbit", Port: 8080, Import: domain.ImportPolicy{Category: "tv-hd"}},
			"default-4k": {Type: "qbittorrent", Host: "qbit", Port: 8080, Import: domain.ImportPolicy{Category: "tv-uhd"}},
		})

		firstCtx, cancelFirst := context.WithCancel(t.Context())
		var (
			wg         sync.WaitGroup
			err1, err2 error
			uhd        *Client
		)
		wg.Go(func() { _, err1 = store.Client(firstCtx, "default", cfg) })
		<-started
		wg.Go(func() { uhd, err2 = store.Client(t.Context(), "default-4k", cfg) })
		synctest.Wait()
		cancelFirst()
		wg.Wait()

		require.ErrorIs(t, err1, context.Canceled)
		require.NoError(t, err2, "a healthy waiter retries when the connecting caller's context was canceled")
		require.NotNil(t, uhd)
		assert.Equal(t, 2, connects)
	})
}

func TestInventory_SharesSlotAcrossClientsWithSameConnectionAndScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const name = "Series.S01E01.1080p.WEB-DL-GRP"
		started, proceed := make(chan struct{}), make(chan struct{})
		adapter := &fakeAdapter{getTorrents: func(context.Context) ([]torrentclient.Torrent, error) {
			close(started)
			<-proceed
			return []torrentclient.Torrent{{Name: name, Hash: "h1"}}, nil
		}}
		store := newTestStore(&fakeConnector{adapter: adapter})
		hd := newTestClient(t, store, "default", &domain.Client{Host: "qbit", Import: domain.ImportPolicy{Category: "tv-hd"}}, domain.FuzzyMatching{})
		uhd := newTestClient(t, store, "default-4k", &domain.Client{Type: "qbittorrent", Host: "http://QBIT:80/", Import: domain.ImportPolicy{Category: "tv-uhd"}}, domain.FuzzyMatching{})

		var (
			wg         sync.WaitGroup
			inv1, inv2 *Inventory
		)
		wg.Go(func() {
			var err error
			inv1, err = hd.Inventory(t.Context())
			assert.NoError(t, err)
		})
		<-started
		wg.Go(func() {
			var err error
			inv2, err = uhd.Inventory(t.Context())
			assert.NoError(t, err)
		})
		synctest.Wait()
		assert.Equal(t, 1, adapter.readCount(), "concurrent reads for sibling clients wait on one shared scan")
		close(proceed)
		wg.Wait()

		assert.Same(t, inv1, inv2)
		assert.Equal(t, 1, adapter.readCount())
	})
}
