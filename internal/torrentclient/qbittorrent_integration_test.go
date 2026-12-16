// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

//go:build integration

package torrentclient

import (
	stderrors "errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/daemontest"
	"github.com/nuxencs/seasonpackarr/internal/domain"

	"github.com/Masterminds/semver/v3"
	"github.com/autobrr/go-qbittorrent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQbitDaemon_ImportsCompletePack(t *testing.T) {
	importDir := requireDaemon(t, envQbitHost)
	c := newQbitDaemonClient(t, domain.ImportPolicy{SavePath: importDir, Tags: []string{"seasonpackarr"}})
	pack := daemontest.WriteCompletePack(t, importDir, daemontest.PackName(t))

	importQbitPack(t, c, importRequest(pack, importDir, true))

	tor, active := waitQbitActive(t, c, pack.Hashes.Legacy)
	assert.True(t, active, "import left the torrent in state %s, but it must start", tor.State)
	requireListedPack(t, c, pack, importDir)
	requireFileReadLoad(t, c, pack.Hashes.Legacy, importDir)
}

func TestQbitDaemon_ResumesPartialPack(t *testing.T) {
	importDir := requireDaemon(t, envQbitHost)
	c := newQbitDaemonClient(t, domain.ImportPolicy{SavePath: importDir})
	pack := daemontest.WritePartialPack(t, importDir, daemontest.PackName(t), 1)

	importQbitPack(t, c, importRequest(pack, importDir, false))

	tor, active := waitQbitActive(t, c, pack.Hashes.Legacy)
	assert.True(t, active, "qBittorrent did not start the torrent after its check: state=%s", tor.State)
	assertPartialProgress(t, tor.Progress, 1)
}

// TestQbitDaemon_RecoversMisclassifiedCompletePack sends a partial pack as
// complete. The paused skip-check add reports missingFiles, and recheck, stop,
// start must let qBittorrent check and start it. Without stop, the torrent
// stays stopped after the check because the FilesChecked stop condition remains.
func TestQbitDaemon_RecoversMisclassifiedCompletePack(t *testing.T) {
	importDir := requireDaemon(t, envQbitHost)
	c := newQbitDaemonClient(t, domain.ImportPolicy{SavePath: importDir})
	pack := daemontest.WritePartialPack(t, importDir, daemontest.PackName(t), 1)

	report := importQbitPack(t, c, importRequest(pack, importDir, true))
	require.Contains(t, importStageNames(report), ImportStageRecheck, "the missingFiles fallback must run")

	tor, active := waitQbitActive(t, c, pack.Hashes.Legacy)
	assert.True(t, active, "torrent not active after the fallback: state=%s", tor.State)
	assertPartialProgress(t, tor.Progress, 1)
}

// TestQbitDaemon_DownloadsMissingEpisodes checks the core promise against a
// real download: the client gets only the missing episode from the seeder, and
// the reused episodes stay hardlinks of their source files.
func TestQbitDaemon_DownloadsMissingEpisodes(t *testing.T) {
	importDir := requireDaemon(t, envQbitHost)
	s := daemontest.NewSeeder(t)
	c := newQbitDaemonClient(t, domain.ImportPolicy{SavePath: importDir})
	host, err := url.Parse(os.Getenv(envQbitHost))
	require.NoError(t, err)

	tests := []struct {
		name    string
		missing int
	}{
		{name: "first episode missing", missing: 1},
		{name: "last episode missing", missing: daemontest.PackEpisodes},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := daemontest.PackName(t)
			seeded := s.Seed(t, name)
			pack := daemontest.WriteLinkedPack(t, importDir, name, tt.missing)
			require.Equal(t, seeded.Hashes, pack.Hashes, "the seeder and the import must have the same torrent")

			importQbitPack(t, c, importRequest(pack, importDir, false))
			tor, active := waitQbitActive(t, c, pack.Hashes.Legacy)
			require.True(t, active, "qBittorrent did not start the torrent after its check: state=%s", tor.State)
			assertPartialProgress(t, tor.Progress, daemontest.PackEpisodes-1)

			prefs, err := qbitDaemonAPI(t, c).GetAppPreferencesCtx(t.Context())
			require.NoError(t, err)
			peer := daemontest.PeerAddress(t, host.Hostname(), prefs.ListenPort)
			tor, complete := daemontest.WaitSeededDownload(t, s, pack.Hashes.Legacy, peer, readQbitTorrent(t, c, pack.Hashes.Legacy),
				func(tor qbittorrent.Torrent) bool {
					// libtorrent adds payload to the downloaded count once per second,
					// so the count can lag behind the progress.
					return tor.Progress >= 1 && tor.Downloaded >= daemontest.PackEpisodeSize
				})
			require.True(t, complete, "download did not complete: state=%s progress=%.2f", tor.State, tor.Progress)
			assertDownloadedPack(t, importDir, pack, tt.missing, tor.Downloaded)
		})
	}
}

// TestQbitDaemon_ReadsSavePathAfterMove: qBittorrent changes save_path when
// the move job ends, and the adapter reads it from torrents/info.
func TestQbitDaemon_ReadsSavePathAfterMove(t *testing.T) {
	importDir := requireDaemon(t, envQbitHost)
	c := newQbitDaemonClient(t, domain.ImportPolicy{SavePath: importDir})
	moved := daemontest.WriteCompletePack(t, importDir, daemontest.PackName(t, "moved"))
	kept := daemontest.WriteCompletePack(t, importDir, daemontest.PackName(t, "kept"))
	for _, pack := range []daemontest.Pack{moved, kept} {
		importQbitPack(t, c, importRequest(pack, importDir, true))
		tor, active := waitQbitActive(t, c, pack.Hashes.Legacy)
		require.True(t, active, "import left %s in state %s", pack.Name, tor.State)
	}

	requireSavePathAfterMove(t, c, moved, kept, importDir, func(hash, dir string) error {
		return qbitDaemonAPI(t, c).SetLocationCtx(t.Context(), []string{hash}, dir)
	})
}

func TestQbitDaemon_ImportDestinationFollowsPreferences(t *testing.T) {
	importDir := requireDaemon(t, envQbitHost)
	category := fmt.Sprintf("seasonpackarr-integration-%d", time.Now().UnixNano())
	categoryPath := filepath.Join(importDir, "category")
	c := newQbitDaemonClient(t, domain.ImportPolicy{Category: category, ContentLayout: "subfolder"})
	raw := qbitDaemonAPI(t, c)

	original, err := raw.GetAppPreferences()
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, raw.SetPreferences(map[string]any{
			"auto_tmm_enabled":                  original.AutoTmmEnabled,
			"use_category_paths_in_manual_mode": original.UseCategoryPathsInManualMode,
			"save_path":                         original.SavePath,
		}), "restore preferences")
		assert.NoError(t, raw.RemoveCategories([]string{category}), "remove category")
	})
	require.NoError(t, raw.SetPreferences(map[string]any{"save_path": importDir}))
	require.NoError(t, raw.CreateCategory(category, categoryPath))

	tests := []struct {
		name               string
		autoTMM            bool
		manualCategoryPath bool
		want               string
	}{
		{name: "automatic management", autoTMM: true, want: categoryPath},
		{name: "manual global path", want: importDir},
		{name: "manual category path", manualCategoryPath: true, want: categoryPath},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, raw.SetPreferences(map[string]any{
				"auto_tmm_enabled":                  tt.autoTMM,
				"use_category_paths_in_manual_mode": tt.manualCategoryPath,
			}))
			if tt.manualCategoryPath {
				// qBittorrent before 4.5 ignores this preference and uses the
				// default save path, which the manual global path case covers.
				prefs, err := raw.GetAppPreferences()
				require.NoError(t, err)
				if !prefs.UseCategoryPathsInManualMode {
					t.Skip("daemon does not support category paths in manual mode")
				}
			}

			destination, err := c.ImportDestination(t.Context())
			require.NoError(t, err)
			require.Equal(t, normalizePath(tt.want), destination.Root())
		})
	}
}

// TestQbitDaemon_ImportDestinationMatchesCategoryPath imports with a
// category-only policy and Auto TMM on, into a category without its own save
// path. The pack is on disk at the import root, as the hardlinks would be.
// qBittorrent must use that root as the save path and find every episode
// there. It runs with subcategories off and on, where the daemon accepts it.
func TestQbitDaemon_ImportDestinationMatchesCategoryPath(t *testing.T) {
	importDir := requireDaemon(t, envQbitHost)
	probe := newQbitDaemonClient(t, domain.ImportPolicy{SavePath: importDir})
	raw := qbitDaemonAPI(t, probe)
	original, err := raw.GetAppPreferences()
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, raw.SetPreferences(map[string]any{
			"auto_tmm_enabled":  original.AutoTmmEnabled,
			"save_path":         original.SavePath,
			"use_subcategories": original.UseSubcategories,
		}), "restore preferences")
	})
	require.NoError(t, raw.SetPreferences(map[string]any{"auto_tmm_enabled": true, "save_path": importDir}))

	for _, subcategories := range []bool{false, true} {
		t.Run(fmt.Sprintf("subcategories %t", subcategories), func(t *testing.T) {
			require.NoError(t, raw.SetPreferences(map[string]any{"use_subcategories": subcategories}))
			suffix := time.Now().UnixNano()
			parent := fmt.Sprintf("seasonpackarr parent %d", suffix)
			require.NoError(t, raw.CreateCategory(parent, filepath.Join(importDir, "parentpath")))
			t.Cleanup(func() { assert.NoError(t, raw.RemoveCategories([]string{parent}), "remove category") })

			tests := []struct{ name, category string }{
				{"space", fmt.Sprintf("tv sonarr %d", suffix)},
				{"non-ASCII", fmt.Sprintf("Séries %d", suffix)},
				{"colon", fmt.Sprintf("tv:anime %d", suffix)},
				{"each invalid character", fmt.Sprintf(`a:b?c"d*e<f>g|h %d`, suffix)},
				{"invalid character at the end", fmt.Sprintf("tv %d:", suffix)},
				{"subcategory of parent with path", parent + "/child"},
				{"subcategory of implicit parent", fmt.Sprintf("tv:x %d/child", suffix)},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					require.NoError(t, raw.CreateCategory(tt.category, ""))
					// qBittorrent can create the parent of a subcategory. Removing a missing category is no error.
					parentOf, _, _ := strings.CutLast(tt.category, "/")
					t.Cleanup(func() { assert.NoError(t, raw.RemoveCategories([]string{tt.category, parentOf}), "remove categories") })
					c := newQbitDaemonClient(t, domain.ImportPolicy{Category: tt.category})
					destination, err := c.ImportDestination(t.Context())
					require.NoError(t, err)
					root := destination.Root()
					rel, err := filepath.Rel(importDir, root)
					require.NoError(t, err)
					require.True(t, filepath.IsLocal(rel), "import root %q leaves %q", root, importDir)

					pack := daemontest.WriteCompletePack(t, root, daemontest.PackName(t))
					importQbitPack(t, c, importRequest(pack, root, true))

					tor, active := waitQbitActive(t, c, pack.Hashes.Legacy)
					t.Logf("category %q: import root %q, qBittorrent save path %q", tt.category, root, tor.SavePath)
					assert.Equal(t, root, filepath.Clean(tor.SavePath), "qBittorrent must save where the hardlinks are")
					assert.True(t, active, "torrent not active: state=%s", tor.State)
					assertPartialProgress(t, tor.Progress, daemontest.PackEpisodes)
				})
			}
		})
	}
}

// TestQbitDaemon_ImportDestinationRefusesUnsafeCategoryName: a real category
// with white space at an end, or with a .. that leaves the default save path,
// gets 459 from a category-only import. Before the refusal, qBittorrent saved
// such a torrent in another folder than the hardlinks, or the hardlinks left
// the default save path.
func TestQbitDaemon_ImportDestinationRefusesUnsafeCategoryName(t *testing.T) {
	importDir := requireDaemon(t, envQbitHost)
	probe := newQbitDaemonClient(t, domain.ImportPolicy{SavePath: importDir})
	raw := qbitDaemonAPI(t, probe)
	original, err := raw.GetAppPreferences()
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, raw.SetPreferences(map[string]any{"auto_tmm_enabled": original.AutoTmmEnabled, "save_path": original.SavePath}), "restore preferences")
	})
	require.NoError(t, raw.SetPreferences(map[string]any{"auto_tmm_enabled": true, "save_path": importDir}))

	suffix := time.Now().UnixNano()
	for _, category := range []string{
		fmt.Sprintf(" tv %d", suffix),
		fmt.Sprintf("tv %d ", suffix),
		"..",
		fmt.Sprintf("x %d/../..", suffix),
	} {
		t.Run(fmt.Sprintf("%q", category), func(t *testing.T) {
			require.NoError(t, raw.CreateCategory(category, ""))
			parentOf, _, _ := strings.Cut(category, "/")
			t.Cleanup(func() { assert.NoError(t, raw.RemoveCategories([]string{category, parentOf}), "remove categories") })
			c := newQbitDaemonClient(t, domain.ImportPolicy{Category: category})

			_, err := c.ImportDestination(t.Context())
			require.Error(t, err)
			assert.Equal(t, domain.StatusImportConfigError, ImportStatusCode(err), err)
		})
	}
}

// TestQbitDaemon_ReadsOnlyInventoryScope checks the server-side category and
// tag filters, the merge of a torrent in two results, the local excludes on
// the qBittorrent tag list, and the lookup of an added torrent outside the scope.
func TestQbitDaemon_ReadsOnlyInventoryScope(t *testing.T) {
	importDir := requireDaemon(t, envQbitHost)
	suffix := time.Now().UnixNano()
	scoped := fmt.Sprintf("seasonpackarr-scoped-%d", suffix)
	outside := fmt.Sprintf("seasonpackarr-outside-%d", suffix)
	tag := fmt.Sprintf("seasonpackarr-scope-%d", suffix)
	// A second tag makes qBittorrent list the tags as "a, b".
	otherTag := fmt.Sprintf("seasonpackarr-other-%d", suffix)
	unscoped := newQbitDaemonClient(t, domain.ImportPolicy{SavePath: importDir, Category: scoped, Tags: []string{otherTag, tag}})
	raw := qbitDaemonAPI(t, unscoped)
	t.Cleanup(func() {
		assert.NoError(t, raw.RemoveCategories([]string{scoped, outside}), "remove categories")
		assert.NoError(t, raw.DeleteTags([]string{tag, otherTag}), "remove tags")
	})
	require.NoError(t, raw.CreateCategory(scoped, ""))
	require.NoError(t, raw.CreateCategory(outside, ""))

	scope := domain.InventoryScope{IncludeCategories: []string{scoped}, IncludeTags: []string{tag}}
	scopedClient := newQbitDaemonScopedClient(t, domain.ImportPolicy{SavePath: importDir, Category: outside}, scope)
	scopedPack := daemontest.WriteCompletePack(t, importDir, daemontest.PackName(t, "scoped"))
	outsidePack := daemontest.WriteCompletePack(t, importDir, daemontest.PackName(t, "outside"))

	importQbitPack(t, unscoped, importRequest(scopedPack, importDir, true))
	// The scoped client finds the added torrent, although its category is outside the scope.
	importQbitPack(t, scopedClient, importRequest(outsidePack, importDir, true))

	listed, err := scopedClient.GetTorrents(t.Context())
	require.NoError(t, err)
	var hashes []string
	for _, torrent := range listed {
		hashes = append(hashes, strings.ToLower(torrent.Hash))
	}
	assert.Equal(t, []string{strings.ToLower(scopedPack.Hashes.Legacy)}, hashes,
		"the torrent in the category and tag results shows once, and the torrent outside the scope is not read")
	requireListedPack(t, unscoped, outsidePack, importDir)

	for name, scope := range map[string]domain.InventoryScope{
		"exclude category": {ExcludeCategories: []string{scoped}},
		"exclude tag":      {ExcludeTags: []string{tag}},
	} {
		t.Run(name, func(t *testing.T) {
			listed, err := newQbitDaemonScopedClient(t, domain.ImportPolicy{SavePath: importDir}, scope).GetTorrents(t.Context())
			require.NoError(t, err)
			hashes := make(map[string]bool)
			for _, torrent := range listed {
				hashes[strings.ToLower(torrent.Hash)] = true
			}
			assert.False(t, hashes[strings.ToLower(scopedPack.Hashes.Legacy)], "the excluded torrent is dropped")
			assert.True(t, hashes[strings.ToLower(outsidePack.Hashes.Legacy)], "an exclude-only scope keeps the other torrents")
		})
	}
}

// TestQbitDaemon_InventoryScopeFollowsSubcategories: qBittorrent adds the
// "parent/child" torrents to an include read of "parent" only when
// subcategories are on. An exclude matches the exact name in both cases.
// Before 4.6, the Web API cannot turn subcategories on, and they are off by
// default. From 5.2, subcategories are always on.
func TestQbitDaemon_InventoryScopeFollowsSubcategories(t *testing.T) {
	importDir := requireDaemon(t, envQbitHost)
	parent := fmt.Sprintf("seasonpackarr-parent-%d", time.Now().UnixNano())
	child := parent + "/child"
	unscoped := newQbitDaemonClient(t, domain.ImportPolicy{SavePath: importDir, Category: child})
	raw := qbitDaemonAPI(t, unscoped)
	original, err := raw.GetAppPreferences()
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, raw.SetPreferences(map[string]any{"use_subcategories": original.UseSubcategories}), "restore preferences")
		assert.NoError(t, raw.RemoveCategories([]string{child, parent}), "remove categories")
	})
	require.NoError(t, raw.CreateCategory(parent, ""))
	require.NoError(t, raw.CreateCategory(child, ""))
	pack := daemontest.WriteCompletePack(t, importDir, daemontest.PackName(t))
	importQbitPack(t, unscoped, importRequest(pack, importDir, true))

	included := newQbitDaemonScopedClient(t, domain.ImportPolicy{SavePath: importDir}, domain.InventoryScope{IncludeCategories: []string{parent}})
	excluded := newQbitDaemonScopedClient(t, domain.ImportPolicy{SavePath: importDir}, domain.InventoryScope{ExcludeCategories: []string{parent}})
	lists := func(t *testing.T, c *qbitClient) bool {
		t.Helper()
		listed, err := c.GetTorrents(t.Context())
		require.NoError(t, err)
		return slices.ContainsFunc(listed, func(torrent Torrent) bool { return strings.EqualFold(torrent.Hash, pack.Hashes.Legacy) })
	}

	alwaysOn, err := raw.RequiresMinVersion(semver.MustParse("2.15.1"))
	if err != nil && !stderrors.Is(err, qbittorrent.ErrUnsupportedVersion) {
		require.NoError(t, err)
	}
	for _, subcategories := range []bool{false, true} {
		t.Run(fmt.Sprintf("subcategories %t", subcategories), func(t *testing.T) {
			require.NoError(t, raw.SetPreferences(map[string]any{"use_subcategories": subcategories}))
			prefs, err := raw.GetAppPreferences()
			require.NoError(t, err)
			if (alwaysOn || prefs.UseSubcategories) != subcategories {
				t.Skipf("daemon cannot set use_subcategories to %t through the Web API", subcategories)
			}

			assert.Equal(t, subcategories, lists(t, included), "an include of %s reads %s only with subcategories", parent, child)
			assert.True(t, lists(t, excluded), "an exclude of %s keeps %s", parent, child)
		})
	}
}

func newQbitDaemonClient(t *testing.T, policy domain.ImportPolicy) *qbitClient {
	t.Helper()
	return newQbitDaemonScopedClient(t, policy, domain.InventoryScope{})
}

func newQbitDaemonScopedClient(t *testing.T, policy domain.ImportPolicy, scope domain.InventoryScope) *qbitClient {
	t.Helper()
	c, err := newQbitClient(t.Context(), &domain.Client{
		Host:      os.Getenv(envQbitHost),
		Username:  os.Getenv(envQbitUser),
		Password:  os.Getenv(envQbitPass),
		Import:    policy,
		Inventory: scope,
	})
	require.NoError(t, err)
	return c
}

// qbitDaemonAPI returns the full Web API client for setup and teardown calls
// that the adapter does not use.
func qbitDaemonAPI(t *testing.T, c *qbitClient) *qbittorrent.Client {
	t.Helper()
	safe, ok := c.c.(safeQbitAPI)
	require.True(t, ok, "adapter does not wrap its Web API client for safe errors")
	raw, ok := safe.api.(*qbittorrent.Client)
	require.True(t, ok, "adapter does not wrap a Web API client")
	return raw
}

// importQbitPack imports through the adapter and removes the torrent, not its
// data, at cleanup. qBittorrent 5.2 rejects a duplicate add, so a torrent left
// behind fails the next run.
func importQbitPack(t *testing.T, c *qbitClient, req ImportRequest) ImportReport {
	t.Helper()
	raw := qbitDaemonAPI(t, c)
	t.Cleanup(func() {
		assert.NoError(t, raw.DeleteTorrents([]string{req.LegacyHash}, false), "remove torrent")
		daemontest.AssertRemoved(t, req.LegacyHash, func() (bool, error) {
			found, err := raw.GetTorrents(qbittorrent.TorrentFilterOptions{Hashes: []string{req.LegacyHash}})
			return len(found) > 0, err
		})
	})
	report, err := c.Import(t.Context(), req)
	require.NoError(t, err)
	return report
}

// waitQbitActive waits for qBittorrent to start the torrent after its add-time
// check. It returns the last state so callers can report it.
func waitQbitActive(t *testing.T, c *qbitClient, hash string) (qbittorrent.Torrent, bool) {
	t.Helper()
	tor, active := daemontest.WaitFor(t.Context(), readQbitTorrent(t, c, hash), func(tor qbittorrent.Torrent) bool {
		return isActiveTorrentState(tor.State)
	})
	t.Logf("qBittorrent state=%s progress=%.2f", tor.State, tor.Progress)
	return tor, active
}

// readQbitTorrent returns a daemontest.WaitFor read function that stops the test when the
// torrent is missing.
func readQbitTorrent(t *testing.T, c *qbitClient, hash string) func() qbittorrent.Torrent {
	return func() qbittorrent.Torrent {
		found, ok, err := c.lookupTorrent(t.Context(), hash)
		require.NoError(t, err)
		require.True(t, ok, "torrent %s is missing", hash)
		return found
	}
}
