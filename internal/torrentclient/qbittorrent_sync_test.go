// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package torrentclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nuxencs/seasonpackarr/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQbitSync_UsesIncrementalDeltasAndSkipsUnchanged(t *testing.T) {
	t.Parallel()

	var (
		mu            sync.Mutex
		syncCalls     []string
		infoCalls     int
		step          int
		syncResponses = []string{
			`{"rid":1,"full_update":true,"torrents":{"h1":{"name":"Show.S01E01.1080p-GRP","category":"tv","tags":"keep","dlspeed":0},"h2":{"name":"Show.S01E02.1080p-GRP","category":"tv","tags":"keep","dlspeed":0}}}`,
			// Dynamic field only: name/category/tags unchanged.
			`{"rid":2,"torrents":{"h1":{"dlspeed":500000,"upspeed":12000}}}`,
			// Add h3 (complete new torrent includes added_on), remove h2, clear h1 category.
			`{"rid":3,"torrents":{"h1":{"category":""},"h3":{"added_on":1700000003,"name":"Show.S01E03.1080p-GRP","category":"tv","tags":"keep"}},"torrents_removed":["h2"]}`,
		}
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "test-session"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/sync/maindata":
			syncCalls = append(syncCalls, r.URL.Query().Get("rid"))
			idx := min(step, len(syncResponses)-1)
			step++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(syncResponses[idx]))
		case "/api/v2/torrents/info":
			infoCalls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	client, err := newQbitClient(t.Context(), &domain.Client{
		Type:     "qbittorrent",
		Host:     server.URL,
		Username: "admin",
		Password: "secret",
	})
	require.NoError(t, err)

	// Call 1: initial full sync.
	first, v1, changed, err := client.GetTorrentsSince(t.Context(), 0)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.NotZero(t, v1)
	assert.ElementsMatch(t, []Torrent{
		{Hash: "h1", Name: "Show.S01E01.1080p-GRP"},
		{Hash: "h2", Name: "Show.S01E02.1080p-GRP"},
	}, first)

	// Call 2: only dlspeed/upspeed changed -> version unchanged, changed=false.
	second, v2, changed, err := client.GetTorrentsSince(t.Context(), v1)
	require.NoError(t, err)
	assert.False(t, changed, "speed-only delta must not mark inventory changed")
	assert.Equal(t, v1, v2)
	assert.Nil(t, second)

	// Call 3: h3 added, h2 removed -> changed=true, version increments.
	third, v3, changed, err := client.GetTorrentsSince(t.Context(), v2)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Greater(t, v3, v2)
	assert.ElementsMatch(t, []Torrent{
		{Hash: "h1", Name: "Show.S01E01.1080p-GRP"},
		{Hash: "h3", Name: "Show.S01E03.1080p-GRP"},
	}, third)

	mu.Lock()
	assert.Equal(t, []string{"0", "1", "2"}, syncCalls)
	assert.Zero(t, infoCalls, "healthy sync/maindata never calls torrents/info")
	mu.Unlock()
}

func TestQbitSync_AppliesScopeAndSubcategories(t *testing.T) {
	t.Parallel()

	var (
		mu            sync.Mutex
		useSubcats    bool
		apiVersion    = "2.11.4"
		step          int
		syncResponses = []string{
			`{"rid":1,"full_update":true,"torrents":{
				"h1":{"name":"Show.S01E01","category":"tv","tags":"keep"},
				"h2":{"name":"Show.S01E02","category":"tv/hd","tags":""},
				"h3":{"name":"Show.S01E03","category":"tv","tags":"noreuse"},
				"h4":{"name":"Movie.2024","category":"movies","tags":"other"}
			}}`,
			// Dynamic change on excluded torrent leaves scoped list unchanged.
			`{"rid":2,"torrents":{"h4":{"name":"Movie.2024.Renamed"}}}`,
			// No torrent changes, but preferences flip use_subcategories to true.
			`{"rid":3}`,
		}
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/app/webapiVersion":
			_, _ = w.Write([]byte(apiVersion))
		case "/api/v2/app/preferences":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"use_subcategories": useSubcats})
		case "/api/v2/sync/maindata":
			idx := min(step, len(syncResponses)-1)
			step++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(syncResponses[idx]))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	client, err := newQbitClient(t.Context(), &domain.Client{
		Type: "qbittorrent",
		Host: server.URL,
		Inventory: domain.InventoryScope{
			IncludeCategories: []string{"tv"},
			ExcludeTags:       []string{"noreuse"},
		},
	})
	require.NoError(t, err)

	// Subcategories off: only exact "tv" matches (h3 excluded by tag).
	first, v1, changed, err := client.GetTorrentsSince(t.Context(), 0)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, []Torrent{{Hash: "h1", Name: "Show.S01E01"}}, first)

	// Change outside scope: scoped list unchanged -> changed=false.
	_, v2, changed, err := client.GetTorrentsSince(t.Context(), v1)
	require.NoError(t, err)
	assert.False(t, changed, "change to out-of-scope torrent keeps version unchanged")
	assert.Equal(t, v1, v2)

	// Flip subcategories on: tv/hd now joins the scope.
	mu.Lock()
	useSubcats = true
	mu.Unlock()
	third, v3, changed, err := client.GetTorrentsSince(t.Context(), v2)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Greater(t, v3, v2)
	assert.ElementsMatch(t, []Torrent{
		{Hash: "h1", Name: "Show.S01E01"},
		{Hash: "h2", Name: "Show.S01E02"},
	}, third)
}

func TestQbitSync_FallsBackOnSharedSession(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		syncResponses []string
		callsBeforeFB int
	}{
		"high rid on initial full update": {
			syncResponses: []string{
				`{"rid":58552,"full_update":true,"torrents":{"h1":{"name":"Show.S01E01"}}}`,
			},
			callsBeforeFB: 1,
		},
		"full update with non-1 rid on delta": {
			syncResponses: []string{
				`{"rid":1,"full_update":true,"torrents":{"h1":{"name":"Show.S01E01"}}}`,
				`{"rid":3,"full_update":true,"torrents":{"h1":{"name":"Show.S01E01"}}}`,
			},
			callsBeforeFB: 2,
		},
		"consecutive full updates with rid 1": {
			syncResponses: []string{
				`{"rid":1,"full_update":true,"torrents":{"h1":{"name":"Show.S01E01"}}}`,
				`{"rid":1,"full_update":true,"torrents":{"h1":{"name":"Show.S01E01"}}}`,
				`{"rid":1,"full_update":true,"torrents":{"h1":{"name":"Show.S01E01"}}}`,
			},
			callsBeforeFB: 3,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				syncCalls atomic.Int32
				infoCalls atomic.Int32
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/sync/maindata":
					idx := int(syncCalls.Add(1)) - 1
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(tt.syncResponses[min(idx, len(tt.syncResponses)-1)]))
				case "/api/v2/torrents/info":
					infoCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`[{"hash":"h1","name":"Show.S01E01"}]`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)

			client, err := newQbitClient(t.Context(), &domain.Client{Type: "qbittorrent", Host: server.URL})
			require.NoError(t, err)

			for range tt.callsBeforeFB {
				torrents, err := client.GetTorrents(t.Context())
				require.NoError(t, err)
				assert.Equal(t, []Torrent{{Hash: "h1", Name: "Show.S01E01"}}, torrents)
			}
			assert.Zero(t, infoCalls.Load(), "the shared-session snapshot itself serves that read")

			// Next read must use torrents/info and never call sync/maindata again.
			torrents, err := client.GetTorrents(t.Context())
			require.NoError(t, err)
			assert.Equal(t, []Torrent{{Hash: "h1", Name: "Show.S01E01"}}, torrents)
			assert.Equal(t, int32(tt.callsBeforeFB), syncCalls.Load())
			assert.Equal(t, int32(1), infoCalls.Load())
		})
	}
}

func TestQbitSync_KeepsSyncAfterServerRestart(t *testing.T) {
	t.Parallel()

	responses := []string{
		`{"rid":1,"full_update":true,"torrents":{"h1":{"name":"Show.S01E01"}}}`,
		// Server restarted: full_update=true with rid=1 stays on sync/maindata.
		`{"rid":1,"full_update":true,"torrents":{"h1":{"name":"Show.S01E01"},"h2":{"name":"Show.S01E02"}}}`,
		// Incremental delta resets the consecutive full-update counter.
		`{"rid":2}`,
		// A later restart still stays on sync/maindata.
		`{"rid":1,"full_update":true,"torrents":{"h1":{"name":"Show.S01E01"},"h2":{"name":"Show.S01E02"}}}`,
		`{"rid":2}`,
	}
	var syncCalls, infoCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/sync/maindata":
			idx := int(syncCalls.Add(1)) - 1
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(responses[min(idx, len(responses)-1)]))
		case "/api/v2/torrents/info":
			infoCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	client, err := newQbitClient(t.Context(), &domain.Client{Type: "qbittorrent", Host: server.URL})
	require.NoError(t, err)

	_, v1, _, err := client.GetTorrentsSince(t.Context(), 0)
	require.NoError(t, err)
	second, v2, changed, err := client.GetTorrentsSince(t.Context(), v1)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Len(t, second, 2)
	_, v3, changed, err := client.GetTorrentsSince(t.Context(), v2)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, v2, v3)
	// Second restart after a delta still keeps sync active.
	_, v4, changed, err := client.GetTorrentsSince(t.Context(), v3)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, v3, v4)
	_, v5, changed, err := client.GetTorrentsSince(t.Context(), v4)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, v4, v5)
	assert.Equal(t, int32(5), syncCalls.Load())
	assert.Zero(t, infoCalls.Load())
}

func TestQbitSync_FallsBackWhenUnsupported(t *testing.T) {
	t.Parallel()

	var syncCalls, infoCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/sync/maindata":
			syncCalls.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/api/v2/torrents/info":
			infoCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"hash":"h1","name":"Show.S01E01"}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	client, err := newQbitClient(t.Context(), &domain.Client{Type: "qbittorrent", Host: server.URL})
	require.NoError(t, err)

	for range 2 {
		torrents, err := client.GetTorrents(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []Torrent{{Hash: "h1", Name: "Show.S01E01"}}, torrents)
	}
	assert.Equal(t, int32(1), syncCalls.Load(), "404 disables sync after the first attempt")
	assert.Equal(t, int32(2), infoCalls.Load())
}

func TestQbitSync_ErrorOmitsHostPath(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/api/v2/auth/login") {
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "test-session"})
			_, _ = w.Write([]byte("Ok."))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	client, err := newQbitClient(t.Context(), &domain.Client{
		Type:     "qbittorrent",
		Host:     server.URL + "/qbit/SECRET-KEY",
		Username: "admin",
		Password: "secret",
	})
	require.NoError(t, err)

	_, err = client.GetTorrents(t.Context())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET-KEY")
	assert.Contains(t, err.Error(), strings.TrimPrefix(server.URL, "http://")+"/[redacted]/api/v2/sync/maindata")
}

// TestQbitSync_KeepsPendingChangeAfterPreferenceError verifies that a transient
// app/preferences error after a metadata delta does not lose the invalidation
// when the next sync is empty or speed-only.
func TestQbitSync_KeepsPendingChangeAfterPreferenceError(t *testing.T) {
	t.Parallel()

	var (
		mu        sync.Mutex
		failPrefs bool
		step      int
		responses = []string{
			`{"rid":1,"full_update":true,"torrents":{"h1":{"name":"Show.S01E01","category":"tv","tags":""}}}`,
			// Add h2 to the scoped category while preferences fail.
			`{"rid":2,"torrents":{"h2":{"added_on":1700000002,"name":"Show.S01E02","category":"tv","tags":""}}}`,
			// Empty delta after preferences recover: h2 must still appear.
			`{"rid":3}`,
		}
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/app/webapiVersion":
			_, _ = w.Write([]byte("2.11.4"))
		case "/api/v2/app/preferences":
			if failPrefs {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"use_subcategories":false}`))
		case "/api/v2/sync/maindata":
			idx := min(step, len(responses)-1)
			step++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(responses[idx]))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	client, err := newQbitClient(t.Context(), &domain.Client{
		Type:      "qbittorrent",
		Host:      server.URL,
		Inventory: domain.InventoryScope{IncludeCategories: []string{"tv"}},
	})
	require.NoError(t, err)

	// Initial sync populates the cache with h1.
	first, v1, changed, err := client.GetTorrentsSince(t.Context(), 0)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, []Torrent{{Hash: "h1", Name: "Show.S01E01"}}, first)

	// Delta adds h2, but app/preferences fails.
	mu.Lock()
	failPrefs = true
	mu.Unlock()
	_, _, _, err = client.GetTorrentsSince(t.Context(), v1)
	require.Error(t, err)

	// Preferences recover and next sync is an empty delta: cache must rebuild and return h2.
	mu.Lock()
	failPrefs = false
	mu.Unlock()
	recovered, v2, changed, err := client.GetTorrentsSince(t.Context(), v1)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Greater(t, v2, v1)
	assert.ElementsMatch(t, []Torrent{
		{Hash: "h1", Name: "Show.S01E01"},
		{Hash: "h2", Name: "Show.S01E02"},
	}, recovered)
}

func TestQbitSync_SharedSessionIsolatesScopesAndTracksVersions(t *testing.T) {
	t.Parallel()

	var (
		mu         sync.Mutex
		loginCalls int
		syncCalls  []string
		step       int
		responses  = []string{
			`{"rid":1,"full_update":true,"torrents":{
				"hd1":{"name":"Show.S01E01.1080p-GRP","category":"tv-hd","tags":"type:tv"},
				"uhd1":{"name":"Show.S01E01.2160p-GRP","category":"tv-uhd","tags":"type:tv"}
			}}`,
			// Incremental empty delta when second scope reads right after first.
			`{"rid":2}`,
			// Add a new 4K torrent only: tv-uhd changes, tv-hd stays unchanged.
			`{"rid":3,"torrents":{"uhd2":{"added_on":1700000003,"name":"Show.S01E02.2160p-GRP","category":"tv-uhd","tags":"type:tv"}}}`,
			// Empty delta for hd check.
			`{"rid":4}`,
			// After hdScope is pruned, a new HD torrent arrives before hdScope is recreated.
			`{"rid":5,"torrents":{"hd2":{"added_on":1700000005,"name":"Show.S01E02.1080p-GRP","category":"tv-hd","tags":"type:tv"}}}`,
			// Empty delta after hdScope is re-activated.
			`{"rid":6}`,
		}
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/auth/login":
			loginCalls++
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "shared-sid"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/app/webapiVersion":
			_, _ = w.Write([]byte("2.15.0"))
		case "/api/v2/sync/maindata":
			syncCalls = append(syncCalls, r.URL.Query().Get("rid"))
			idx := min(step, len(responses)-1)
			step++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(responses[idx]))
		case "/api/v2/app/preferences":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"auto_tmm_enabled":true,"save_path":"/downloads"}`))
		case "/api/v2/torrents/categories":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tv-hd":{"name":"tv-hd","savePath":"/downloads/hd"},"tv-uhd":{"name":"tv-uhd","savePath":"/downloads/uhd"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	hdScope := domain.InventoryScope{IncludeCategories: []string{"tv-hd"}}
	uhdScope := domain.InventoryScope{IncludeCategories: []string{"tv-uhd"}}
	hd, err := newQbitClient(t.Context(), &domain.Client{
		Type:      "qbittorrent",
		Host:      server.URL,
		Username:  "admin",
		Password:  "secret",
		Import:    domain.ImportPolicy{Category: "tv-hd", Tags: []string{"hd"}},
		Inventory: hdScope,
	})
	require.NoError(t, err)

	bound := hd.Bind(domain.ImportPolicy{Category: "tv-uhd", Tags: []string{"4k"}}, uhdScope)
	uhd, ok := bound.(*qbitClient)
	require.True(t, ok)
	assert.Same(t, hd.sync, uhd.sync, "bound view shares the underlying SyncManager")

	// ImportDestination honors each bound view's own ImportPolicy.
	hdDest, err := hd.ImportDestination(t.Context())
	require.NoError(t, err)
	uhdDest, err := uhd.ImportDestination(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "/downloads/hd", hdDest.Root())
	assert.Equal(t, "/downloads/uhd", uhdDest.Root())

	// First sync on hd populates SyncSnapshot with one full update.
	hdList, hdV1, hdChanged, err := hd.GetTorrentsSince(t.Context(), 0)
	require.NoError(t, err)
	assert.True(t, hdChanged)
	assert.Equal(t, []Torrent{{Hash: "hd1", Name: "Show.S01E01.1080p-GRP"}}, hdList)

	// First sync on uhd uses incremental rid=1 on the same SyncManager and filters tv-uhd.
	uhdList, uhdV1, uhdChanged, err := uhd.GetTorrentsSince(t.Context(), 0)
	require.NoError(t, err)
	assert.True(t, uhdChanged)
	assert.Equal(t, []Torrent{{Hash: "uhd1", Name: "Show.S01E01.2160p-GRP"}}, uhdList)

	// Delta adds uhd2 -> uhd changes and increments its version.
	uhdList2, uhdV2, uhdChanged2, err := uhd.GetTorrentsSince(t.Context(), uhdV1)
	require.NoError(t, err)
	assert.True(t, uhdChanged2)
	assert.Greater(t, uhdV2, uhdV1)
	assert.ElementsMatch(t, []Torrent{
		{Hash: "uhd1", Name: "Show.S01E01.2160p-GRP"},
		{Hash: "uhd2", Name: "Show.S01E02.2160p-GRP"},
	}, uhdList2)

	// hd sees metaVersion changed, re-filters tv-hd, finds identical list -> unchanged!
	hdList2, hdV2, hdChanged2, err := hd.GetTorrentsSince(t.Context(), hdV1)
	require.NoError(t, err)
	assert.False(t, hdChanged2, "unrelated torrent added in another scope must keep hd version unchanged")
	assert.Equal(t, hdV1, hdV2)
	assert.Nil(t, hdList2)

	// Pruning drops removed scopes while retaining active scopes.
	hd.PruneScopes(map[string]struct{}{uhdScope.Key(): {}})
	hd.sync.mu.Lock()
	assert.NotContains(t, hd.sync.scopes, hdScope.Key())
	assert.Contains(t, hd.sync.scopes, uhdScope.Key())
	hd.sync.mu.Unlock()

	// An old in-flight view whose scope was pruned still gets accurate torrents without re-caching the removed scope.
	hdOld, hdOldVer, hdOldChanged, err := hd.GetTorrentsSince(t.Context(), hdV1)
	require.NoError(t, err)
	assert.True(t, hdOldChanged)
	assert.Zero(t, hdOldVer, "pruned scope returns unversioned result without caching")
	assert.ElementsMatch(t, []Torrent{
		{Hash: "hd1", Name: "Show.S01E01.1080p-GRP"},
		{Hash: "hd2", Name: "Show.S01E02.1080p-GRP"},
	}, hdOld)
	hd.sync.mu.Lock()
	assert.NotContains(t, hd.sync.scopes, hdScope.Key(), "removed scope must not be re-inserted into sync cache")
	hd.sync.mu.Unlock()

	// Re-adding hdScope in a later reload recreates its cache with a strictly newer version > hdV1.
	hd.PruneScopes(map[string]struct{}{hdScope.Key(): {}, uhdScope.Key(): {}})
	hdList3, hdV3, hdChanged3, err := hd.GetTorrentsSince(t.Context(), hdV1)
	require.NoError(t, err)
	assert.True(t, hdChanged3, "recreated scope must not match a pre-prune version token")
	assert.Greater(t, hdV3, hdV1)
	assert.ElementsMatch(t, []Torrent{
		{Hash: "hd1", Name: "Show.S01E01.1080p-GRP"},
		{Hash: "hd2", Name: "Show.S01E02.1080p-GRP"},
	}, hdList3)

	mu.Lock()
	assert.Equal(t, 1, loginCalls, "bound views share one login session")
	assert.Equal(t, []string{"0", "1", "2", "3", "4", "5"}, syncCalls, "only one rid=0 full sync ran across both scopes")
	mu.Unlock()
}

func TestQbitSync_SharedSessionFallbackDisablesForAllViews(t *testing.T) {
	t.Parallel()

	var syncCalls, infoCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/sync/maindata":
			syncCalls.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/api/v2/torrents/info":
			infoCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"hash":"h1","name":"Show.S01E01"}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	hd, err := newQbitClient(t.Context(), &domain.Client{Type: "qbittorrent", Host: server.URL, Username: "u", Password: "p"})
	require.NoError(t, err)
	uhd := hd.Bind(domain.ImportPolicy{Category: "tv-uhd"}, domain.InventoryScope{})

	got1, err := hd.GetTorrents(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []Torrent{{Hash: "h1", Name: "Show.S01E01"}}, got1)

	got2, err := uhd.GetTorrents(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []Torrent{{Hash: "h1", Name: "Show.S01E01"}}, got2)

	assert.Equal(t, int32(1), syncCalls.Load(), "once sync disables on one view, sibling views go straight to torrents/info")
	assert.Equal(t, int32(2), infoCalls.Load())
}
