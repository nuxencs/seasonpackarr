// Copyright (c) 2023 - 2025, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package torrentclient

import (
	"context"
	stderrors "errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/placement"

	"github.com/Masterminds/semver/v3"
	"github.com/autobrr/go-qbittorrent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeQbitAPI struct {
	addOptions map[string]string
	addBytes   []byte

	categories  map[string]qbittorrent.Category
	defaultSave string
	categoryErr error
	defaultErr  error
	preferences qbittorrent.AppPreferences
	prefsErr    error

	lookupSeq []qbittorrent.Torrent
	lookupIdx int
	lookups   [][]string

	// inventory answers reads without hashes, filtered as qBittorrent does.
	// Without lookupSeq, it also answers reads with hashes.
	inventoryMu    sync.Mutex
	inventory      []qbittorrent.Torrent
	inventoryReads []qbittorrent.TorrentFilterOptions
	hashReads      [][]string
	// hashReadErrByHash fails each hash read that holds one of its hashes.
	hashReadErrByHash   map[string]error
	inventoryDelay      time.Duration
	inventoryErr        map[string]error
	activeInventoryRead int
	maxInventoryReads   int
	// apiVersion is the WebAPI version. Empty means a current version. Before 2.8.4, reads ignore the tag filter.
	apiVersion string
	versionErr error

	recheckCalls [][]string
	stopCalls    [][]string
	resumeCalls  [][]string

	fileMu         sync.Mutex
	filesByHash    map[string]qbittorrent.TorrentFiles
	fileErrByHash  map[string]error
	fileDelay      time.Duration
	activeFileRead int
	maxFileReads   int
}

func (f *fakeQbitAPI) GetTorrentsCtx(_ context.Context, o qbittorrent.TorrentFilterOptions) ([]qbittorrent.Torrent, error) {
	if len(o.Hashes) == 0 {
		f.inventoryMu.Lock()
		if err := f.inventoryErr[o.Category]; err != nil {
			f.inventoryMu.Unlock()
			return nil, err
		}
		f.inventoryReads = append(f.inventoryReads, o)
		f.activeInventoryRead++
		f.maxInventoryReads = max(f.maxInventoryReads, f.activeInventoryRead)
		f.inventoryMu.Unlock()
		time.Sleep(f.inventoryDelay)
		f.inventoryMu.Lock()
		f.activeInventoryRead--
		f.inventoryMu.Unlock()
		if !f.supportsTagFilter() {
			o.Tag = ""
		}
		return slices.DeleteFunc(slices.Clone(f.inventory), func(t qbittorrent.Torrent) bool { return !qbitFilterMatches(o, t) }), nil
	}
	if len(f.lookupSeq) == 0 {
		f.inventoryMu.Lock()
		defer f.inventoryMu.Unlock()
		f.hashReads = append(f.hashReads, slices.Clone(o.Hashes))
		for _, hash := range o.Hashes {
			if err := f.hashReadErrByHash[hash]; err != nil {
				return nil, err
			}
		}
		return slices.DeleteFunc(slices.Clone(f.inventory), func(t qbittorrent.Torrent) bool {
			return !slices.ContainsFunc(o.Hashes, func(hash string) bool { return strings.EqualFold(hash, t.Hash) })
		}), nil
	}
	f.lookups = append(f.lookups, append([]string(nil), o.Hashes...))
	idx := f.lookupIdx
	if idx >= len(f.lookupSeq) {
		idx = len(f.lookupSeq) - 1
	}
	f.lookupIdx++
	if !qbitFilterMatches(o, f.lookupSeq[idx]) {
		return nil, nil
	}
	return []qbittorrent.Torrent{f.lookupSeq[idx]}, nil
}

func (f *fakeQbitAPI) supportsTagFilter() bool {
	return f.apiVersion == "" || !semver.MustParse(f.apiVersion).LessThan(semver.MustParse("2.8.4"))
}

func (f *fakeQbitAPI) RequiresMinVersionCtx(_ context.Context, minVersion *semver.Version) (bool, error) {
	if f.versionErr != nil {
		return false, f.versionErr
	}
	if f.apiVersion != "" && semver.MustParse(f.apiVersion).LessThan(minVersion) {
		return false, qbittorrent.ErrUnsupportedVersion
	}
	return true, nil
}

// qbitFilterMatches applies the category and tag filters of torrents/info: both must match when both are set.
func qbitFilterMatches(o qbittorrent.TorrentFilterOptions, t qbittorrent.Torrent) bool {
	if o.Category != "" && o.Category != t.Category {
		return false
	}
	return o.Tag == "" || slices.ContainsFunc(strings.Split(t.Tags, ","), func(tag string) bool { return strings.TrimSpace(tag) == o.Tag })
}

func (f *fakeQbitAPI) GetFilesInformationCtx(_ context.Context, hash string) (*qbittorrent.TorrentFiles, error) {
	f.fileMu.Lock()
	f.activeFileRead++
	f.maxFileReads = max(f.maxFileReads, f.activeFileRead)
	files := f.filesByHash[hash]
	err := f.fileErrByHash[hash]
	delay := f.fileDelay
	f.fileMu.Unlock()

	time.Sleep(delay)

	f.fileMu.Lock()
	f.activeFileRead--
	f.fileMu.Unlock()
	if err != nil {
		return nil, err
	}
	return &files, nil
}

func (f *fakeQbitAPI) AddTorrentFromMemoryCtx(_ context.Context, buf []byte, options map[string]string) (*qbittorrent.TorrentAddResponse, error) {
	f.addBytes = append([]byte(nil), buf...)
	f.addOptions = make(map[string]string, len(options))
	maps.Copy(f.addOptions, options)
	return &qbittorrent.TorrentAddResponse{}, nil
}

func (f *fakeQbitAPI) GetCategoriesCtx(_ context.Context) (map[string]qbittorrent.Category, error) {
	return f.categories, f.categoryErr
}

func (f *fakeQbitAPI) GetDefaultSavePathCtx(_ context.Context) (string, error) {
	return f.defaultSave, f.defaultErr
}

func (f *fakeQbitAPI) GetAppPreferencesCtx(_ context.Context) (qbittorrent.AppPreferences, error) {
	return f.preferences, f.prefsErr
}

func (f *fakeQbitAPI) RecheckCtx(_ context.Context, hashes []string) error {
	f.recheckCalls = append(f.recheckCalls, append([]string(nil), hashes...))
	return nil
}

func (f *fakeQbitAPI) StopCtx(_ context.Context, hashes []string) error {
	f.stopCalls = append(f.stopCalls, append([]string(nil), hashes...))
	return nil
}

func (f *fakeQbitAPI) ResumeCtx(_ context.Context, hashes []string) error {
	f.resumeCalls = append(f.resumeCalls, append([]string(nil), hashes...))
	return nil
}

func newTestQbitClient(api *fakeQbitAPI, policy domain.ImportPolicy) *qbitClient {
	return &qbitClient{
		c:            api,
		policy:       policy,
		findTimeout:  time.Second,
		pollInterval: time.Millisecond,
	}
}

func TestQbitGetFiles_UsesBoundedOrderedReads(t *testing.T) {
	t.Parallel()

	api := &fakeQbitAPI{
		inventory: []qbittorrent.Torrent{
			{Hash: "one", SavePath: "/tv/one"},
			{Hash: "two", SavePath: "/tv/two"},
			{Hash: "three", SavePath: "/tv/three"},
			{Hash: "four", SavePath: "/tv/four"},
			{Hash: "five", SavePath: "/tv/five"},
			{Hash: "six", SavePath: "/tv/six"},
		},
		filesByHash: map[string]qbittorrent.TorrentFiles{
			"one":   {{Name: "one.mkv", Size: 1}},
			"two":   {{Name: "two.mkv", Size: 2}},
			"three": {{Name: "three.mkv", Size: 3}},
			"five":  {{Name: "five.mkv", Size: 5}},
			"six":   {{Name: "six.mkv", Size: 6}},
		},
		fileErrByHash: map[string]error{"four": stderrors.New("not found")},
		fileDelay:     10 * time.Millisecond,
	}
	client := newTestQbitClient(api, domain.ImportPolicy{})
	hashes := []string{"one", "two", "three", "four", "five", "six"}

	results := client.GetFiles(t.Context(), hashes)
	require.Len(t, results, len(hashes))
	for index, hash := range hashes {
		require.Equal(t, hash, results[index].Hash)
	}
	require.Equal(t, []File{{Name: "one.mkv", Size: 1}}, results[0].Files)
	require.Error(t, results[3].Err)
	require.Equal(t, qbitFileReadWorkers, api.maxFileReads)
	assert.Equal(t, [][]string{hashes}, api.hashReads, "one torrents/info request for more hashes than workers, fewer than qbitInfoHashesPerRead")
}

// torrents/files has no save path, so GetFiles reads it from torrents/info in
// the same call: one request for up to qbitInfoHashesPerRead hashes.
func TestQbitGetFiles_ReturnsSavePathOfOneInfoRead(t *testing.T) {
	t.Parallel()

	api := &fakeQbitAPI{
		inventory: []qbittorrent.Torrent{
			{Hash: "aaaa", SavePath: "/tv/moved"},
			{Hash: "bbbb", SavePath: "/tv"},
			{Hash: "cccc", SavePath: "/other"},
		},
		filesByHash: map[string]qbittorrent.TorrentFiles{
			"AAAA": {{Name: "Show.S01E01.mkv", Size: 1}},
			"bbbb": {{Name: "Show.S01E02.mkv", Size: 2}},
		},
	}
	client := newTestQbitClient(api, domain.ImportPolicy{})

	results := client.GetFiles(t.Context(), []string{"AAAA", "bbbb"})

	require.Equal(t, []FileResult{
		{Hash: "AAAA", SavePath: "/tv/moved", Files: []File{{Name: "Show.S01E01.mkv", Size: 1}}},
		{Hash: "bbbb", SavePath: "/tv", Files: []File{{Name: "Show.S01E02.mkv", Size: 2}}},
	}, results)
	assert.Equal(t, [][]string{{"AAAA", "bbbb"}}, api.hashReads, "one torrents/info request for fewer hashes than qbitInfoHashesPerRead")
}

func TestQbitGetFiles_ReportsHashMissingFromInfoRead(t *testing.T) {
	t.Parallel()

	api := &fakeQbitAPI{
		inventory: []qbittorrent.Torrent{{Hash: "kept", SavePath: "/tv"}},
		filesByHash: map[string]qbittorrent.TorrentFiles{
			"kept":    {{Name: "Show.S01E01.mkv", Size: 1}},
			"removed": {{Name: "Show.S01E02.mkv", Size: 2}},
		},
	}
	client := newTestQbitClient(api, domain.ImportPolicy{})

	results := client.GetFiles(t.Context(), []string{"removed", "kept"})

	require.Len(t, results, 2)
	assert.Equal(t, "removed", results[0].Hash)
	assert.ErrorContains(t, results[0].Err, "torrent not found")
	assert.Equal(t, FileResult{Hash: "kept", SavePath: "/tv", Files: []File{{Name: "Show.S01E01.mkv", Size: 1}}}, results[1])
}

func TestQbitGetFiles_ExpandsInfoReadError(t *testing.T) {
	t.Parallel()

	errBoom := stderrors.New("boom")
	api := &fakeQbitAPI{
		hashReadErrByHash: map[string]error{"two": errBoom},
		filesByHash:       map[string]qbittorrent.TorrentFiles{"one": {{Name: "one.mkv", Size: 1}}},
	}
	client := newTestQbitClient(api, domain.ImportPolicy{})

	results := client.GetFiles(t.Context(), []string{"one", "two"})

	require.Len(t, results, 2)
	for index, hash := range []string{"one", "two"} {
		assert.Equal(t, hash, results[index].Hash)
		assert.ErrorIs(t, results[index].Err, errBoom)
	}
	assert.Zero(t, api.maxFileReads, "no file read without a save path")
}

// A long hash filter can pass the request-line limit of a reverse proxy, and
// one failed read must not fail the hashes of the other chunks.
func TestQbitGetFiles_ReadsSavePathsInChunks(t *testing.T) {
	t.Parallel()

	errBoom := stderrors.New("boom")
	api := &fakeQbitAPI{
		filesByHash:       map[string]qbittorrent.TorrentFiles{},
		hashReadErrByHash: map[string]error{"hash-150": errBoom},
	}
	hashes := make([]string, 2*qbitInfoHashesPerRead+1)
	for index := range hashes {
		hash := fmt.Sprintf("hash-%03d", index)
		hashes[index] = hash
		api.inventory = append(api.inventory, qbittorrent.Torrent{Hash: hash, SavePath: "/tv"})
		api.filesByHash[hash] = qbittorrent.TorrentFiles{{Name: hash + ".mkv", Size: 1}}
	}
	// The client can report a hash in another case than the caller sends.
	hashes[120] = strings.ToUpper(hashes[120])
	client := newTestQbitClient(api, domain.ImportPolicy{})

	results := client.GetFiles(t.Context(), hashes)

	require.Len(t, api.hashReads, 3)
	assert.Equal(t, hashes[:qbitInfoHashesPerRead], api.hashReads[0])
	assert.Equal(t, hashes[qbitInfoHashesPerRead:2*qbitInfoHashesPerRead], api.hashReads[1])
	assert.Equal(t, hashes[2*qbitInfoHashesPerRead:], api.hashReads[2])
	require.Len(t, results, len(hashes))
	for index, result := range results {
		assert.Equal(t, hashes[index], result.Hash)
		if index >= qbitInfoHashesPerRead && index < 2*qbitInfoHashesPerRead {
			assert.ErrorIs(t, result.Err, errBoom, "hash %d is in the failed chunk", index)
			continue
		}
		assert.NoError(t, result.Err, "hash %d is in a chunk that the client read", index)
		assert.Equal(t, "/tv", result.SavePath)
	}
}

func TestQbitBuildTorrentAddOptions(t *testing.T) {
	t.Run("adds a complete pack stopped with skip check", func(t *testing.T) {
		q := newTestQbitClient(&fakeQbitAPI{}, domain.ImportPolicy{Category: "tv-hd"})
		prepared, err := q.buildTorrentAddOptions(true)
		require.NoError(t, err)

		require.Equal(t, "tv-hd", prepared["category"])
		require.Equal(t, "true", prepared["paused"])
		require.Equal(t, "true", prepared["stopped"])
		require.Equal(t, "true", prepared["skip_checking"])
		_, hasStopCondition := prepared["stopCondition"]
		require.False(t, hasStopCondition)
		_, hasSave := prepared["savepath"]
		require.False(t, hasSave)
		_, hasLayout := prepared["contentLayout"]
		require.False(t, hasLayout)
	})

	t.Run("adds a partial pack started with a normal check", func(t *testing.T) {
		q := newTestQbitClient(&fakeQbitAPI{}, domain.ImportPolicy{Category: "tv-hd"})
		prepared, err := q.buildTorrentAddOptions(false)
		require.NoError(t, err)

		require.Equal(t, "false", prepared["paused"])
		require.Equal(t, "false", prepared["stopped"])
		require.Equal(t, "None", prepared["stopCondition"])
		_, hasSkip := prepared["skip_checking"]
		require.False(t, hasSkip, "a partial pack must be hash checked")
	})

	t.Run("uses explicit content layout", func(t *testing.T) {
		q := newTestQbitClient(&fakeQbitAPI{}, domain.ImportPolicy{Category: "tv-hd", ContentLayout: "subfolder"})
		prepared, err := q.buildTorrentAddOptions(true)
		require.NoError(t, err)
		require.Equal(t, string(qbittorrent.ContentLayoutSubfolderCreate), prepared["contentLayout"])
	})

	t.Run("sets download path", func(t *testing.T) {
		q := newTestQbitClient(&fakeQbitAPI{}, domain.ImportPolicy{Category: "tv-hd", DownloadPath: "/data/incomplete"})
		prepared, err := q.buildTorrentAddOptions(true)
		require.NoError(t, err)
		require.Equal(t, "/data/incomplete", prepared["downloadPath"])
		require.Equal(t, "true", prepared["useDownloadPath"])
	})

	t.Run("trims category", func(t *testing.T) {
		q := newTestQbitClient(&fakeQbitAPI{}, domain.ImportPolicy{Category: " tv-hd "})
		prepared, err := q.buildTorrentAddOptions(true)
		require.NoError(t, err)
		assert.Equal(t, "tv-hd", prepared["category"])
		assert.NotContains(t, prepared, "tags")
	})

	t.Run("joins tags", func(t *testing.T) {
		q := newTestQbitClient(&fakeQbitAPI{}, domain.ImportPolicy{Category: "tv-hd", Tags: []string{" a ", "", "b"}})
		prepared, err := q.buildTorrentAddOptions(true)
		require.NoError(t, err)
		require.Equal(t, "a,b", prepared["tags"])
	})

	t.Run("rejects invalid layout", func(t *testing.T) {
		q := newTestQbitClient(&fakeQbitAPI{}, domain.ImportPolicy{Category: "tv-hd", ContentLayout: "bad"})
		_, err := q.buildTorrentAddOptions(true)
		require.Error(t, err)
		require.Equal(t, domain.StatusImportConfigError, ImportStatusCode(err))
	})
}

func TestQbitImportDestination_ResolvesPolicyAndDaemonPaths(t *testing.T) {
	tests := []struct {
		name        string
		policy      domain.ImportPolicy
		categories  map[string]qbittorrent.Category
		defaultSave string
		categoryErr error
		defaultErr  error
		preferences qbittorrent.AppPreferences
		prefsErr    error
		want        string
		wantErr     bool
	}{
		{
			name:   "explicit save path wins",
			policy: domain.ImportPolicy{SavePath: "/data/tv-hd"},
			want:   normalizePath("/data/tv-hd"),
		},
		{
			name:       "absolute category save path",
			policy:     domain.ImportPolicy{Category: "tv-hd"},
			categories: map[string]qbittorrent.Category{"tv-hd": {Name: "tv-hd", SavePath: "/data/tv-hd"}},
			preferences: qbittorrent.AppPreferences{
				AutoTmmEnabled: true,
			},
			want: normalizePath("/data/tv-hd"),
		},
		{
			name:        "empty category save path uses implicit category directory",
			policy:      domain.ImportPolicy{Category: "tv-hd"},
			categories:  map[string]qbittorrent.Category{"tv-hd": {Name: "tv-hd", SavePath: ""}},
			defaultSave: "/downloads",
			preferences: qbittorrent.AppPreferences{
				AutoTmmEnabled: true,
			},
			want: normalizePath("/downloads/tv-hd"),
		},
		{
			name:   "implicit subcategory path uses parent category path",
			policy: domain.ImportPolicy{Category: "tv/hd"},
			categories: map[string]qbittorrent.Category{
				"tv":    {Name: "tv", SavePath: "/downloads/television"},
				"tv/hd": {Name: "tv/hd", SavePath: ""},
			},
			preferences: qbittorrent.AppPreferences{
				AutoTmmEnabled: true,
			},
			want: normalizePath("/downloads/television/hd"),
		},
		{
			name:        "relative category save path joined onto default",
			policy:      domain.ImportPolicy{Category: "tv-hd"},
			categories:  map[string]qbittorrent.Category{"tv-hd": {Name: "tv-hd", SavePath: "tv-hd"}},
			defaultSave: "/downloads",
			preferences: qbittorrent.AppPreferences{
				AutoTmmEnabled: true,
			},
			want: normalizePath("/downloads/tv-hd"),
		},
		{
			name:        "manual mode uses default save path",
			policy:      domain.ImportPolicy{Category: "tv-hd"},
			categories:  map[string]qbittorrent.Category{"tv-hd": {Name: "tv-hd", SavePath: "/data/tv-hd"}},
			defaultSave: "/downloads",
			want:        normalizePath("/downloads"),
		},
		{
			name:       "manual mode can use category save path",
			policy:     domain.ImportPolicy{Category: "tv-hd"},
			categories: map[string]qbittorrent.Category{"tv-hd": {Name: "tv-hd", SavePath: "/data/tv-hd"}},
			preferences: qbittorrent.AppPreferences{
				UseCategoryPathsInManualMode: true,
			},
			want: normalizePath("/data/tv-hd"),
		},
		{
			name:        "category read error",
			policy:      domain.ImportPolicy{Category: "tv-hd"},
			categoryErr: stderrors.New("boom"),
			wantErr:     true,
		},
		{
			name:       "missing category",
			policy:     domain.ImportPolicy{Category: "tv-hd"},
			categories: map[string]qbittorrent.Category{},
			wantErr:    true,
		},
		{
			name:       "empty resolved destination",
			policy:     domain.ImportPolicy{Category: "tv-hd"},
			categories: map[string]qbittorrent.Category{"tv-hd": {Name: "tv-hd", SavePath: ""}},
			wantErr:    true,
		},
		{
			name:       "default save path read error",
			policy:     domain.ImportPolicy{Category: "tv-hd"},
			categories: map[string]qbittorrent.Category{"tv-hd": {Name: "tv-hd", SavePath: "/data/tv-hd"}},
			defaultErr: stderrors.New("boom"),
			wantErr:    true,
		},
		{
			name:       "preference read error",
			policy:     domain.ImportPolicy{Category: "tv-hd", ContentLayout: "subfolder"},
			categories: map[string]qbittorrent.Category{"tv-hd": {Name: "tv-hd", SavePath: "/data/tv-hd"}},
			prefsErr:   stderrors.New("boom"),
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := newTestQbitClient(&fakeQbitAPI{
				categories:  tt.categories,
				defaultSave: tt.defaultSave,
				categoryErr: tt.categoryErr,
				defaultErr:  tt.defaultErr,
				preferences: tt.preferences,
				prefsErr:    tt.prefsErr,
			}, tt.policy)

			destination, err := q.ImportDestination(t.Context())
			if tt.wantErr {
				require.Error(t, err)
				require.Equal(t, domain.StatusImportConfigError, ImportStatusCode(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, placement.PackFolderDestination(tt.want), destination)
		})
	}
}

// TestQbitImportDestination_ImplicitCategoryPathMatchesQbit checks the folder
// of a category without its own save path against the rules of qBittorrent
// (Session::categorySavePath): the characters :?"*<>| become one space, and a
// subcategory follows its parent from 5.0 with subcategories on, and always
// from 5.2. The WebAPI versions are those of the supported releases.
func TestQbitImportDestination_ImplicitCategoryPathMatchesQbit(t *testing.T) {
	const (
		qbit439 = "2.8.2"
		qbit467 = "2.9.3"
		qbit514 = "2.11.4"
		qbit524 = "2.15.1"
	)
	parent := qbittorrent.Category{Name: "tv", SavePath: "/data/television"}
	tests := []struct {
		name          string
		category      string
		apiVersion    string
		subcategories bool
		want          string
	}{
		{name: "plain name", category: "tv-hd", want: "/downloads/tv-hd"},
		{name: "space", category: "tv sonarr", want: "/downloads/tv sonarr"},
		{name: "non-ASCII", category: "Séries", want: "/downloads/Séries"},
		{name: "colon", category: "tv:anime", want: "/downloads/tv anime"},
		{name: "each invalid character", category: `a:b?c"d*e<f>g|h`, want: "/downloads/a b c d e f g h"},
		{name: "run of invalid characters", category: "tv:?|anime", want: "/downloads/tv anime"},
		{name: "colon on 4.3.9", category: "tv:anime", apiVersion: qbit439, want: "/downloads/tv anime"},
		{name: "subcategory on 4.3.9", category: "tv/hd", apiVersion: qbit439, want: "/downloads/tv/hd"},
		{name: "subcategory on 4.6.7 with subcategories", category: "tv/hd", apiVersion: qbit467, subcategories: true, want: "/downloads/tv/hd"},
		{name: "subcategory on 5.1.4", category: "tv/hd", apiVersion: qbit514, want: "/downloads/tv/hd"},
		{name: "subcategory on 5.1.4 with subcategories", category: "tv/hd", apiVersion: qbit514, subcategories: true, want: "/data/television/hd"},
		{name: "subcategory on 5.2.4", category: "tv/hd", apiVersion: qbit524, want: "/data/television/hd"},
		{name: "subcategory with colon on 5.2.4", category: "tv/hd:x", apiVersion: qbit524, want: "/data/television/hd x"},
		{name: "subcategory of implicit parent with colon", category: "tv:a/hd", apiVersion: qbit524, want: "/downloads/tv a/hd"},
		{name: "colon at the end keeps the space", category: "tv:", apiVersion: qbit467, want: "/downloads/tv "},
		{name: "colon at the end on 4.3.9", category: "tv:", apiVersion: qbit439, want: "/downloads/tv"},
		{name: "colon at the end of the parent", category: "tv:/hd", apiVersion: qbit439, want: "/downloads/tv /hd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := newTestQbitClient(&fakeQbitAPI{
				categories: map[string]qbittorrent.Category{
					parent.Name: parent,
					tt.category: {Name: tt.category},
				},
				defaultSave: "/downloads",
				preferences: qbittorrent.AppPreferences{AutoTmmEnabled: true, UseSubcategories: tt.subcategories},
				apiVersion:  tt.apiVersion,
			}, domain.ImportPolicy{Category: tt.category})

			destination, err := q.ImportDestination(t.Context())
			require.NoError(t, err)
			assert.Equal(t, placement.PackFolderDestination(filepath.Clean(filepath.FromSlash(tt.want))), destination)
		})
	}
}

// TestQbitImportDestination_ReadsVersionOnlyBelowParentSavePath: the version
// decides the folder of a subcategory only when an ancestor has its own save
// path. A failed version read must not fail the other subcategories.
func TestQbitImportDestination_ReadsVersionOnlyBelowParentSavePath(t *testing.T) {
	newClient := func(parentPath string) *qbitClient {
		return newTestQbitClient(&fakeQbitAPI{
			categories: map[string]qbittorrent.Category{
				"tv":      {Name: "tv", SavePath: parentPath},
				"tv/a":    {Name: "tv/a"},
				"tv/a/hd": {Name: "tv/a/hd"},
			},
			defaultSave: "/downloads",
			preferences: qbittorrent.AppPreferences{AutoTmmEnabled: true},
			versionErr:  stderrors.New("connection refused"),
		}, domain.ImportPolicy{Category: "tv/a/hd"})
	}

	destination, err := newClient("").ImportDestination(t.Context())
	require.NoError(t, err)
	assert.Equal(t, placement.PackFolderDestination(normalizePath("/downloads/tv/a/hd")), destination)

	_, err = newClient("/data/television").ImportDestination(t.Context())
	require.ErrorContains(t, err, "could not read qbittorrent WebAPI version")
	assert.Equal(t, domain.StatusImportConfigError, ImportStatusCode(err))
}

// TestQbitImportDestination_RefusesUnsafeCategoryName: a category-only import
// refuses two names with 459 before it makes a hardlink. A name with a space at
// the start or end goes to another folder in qBittorrent, because the add
// sends the name without the space. A name with .. gives a folder that leaves
// the path that the name extends: the default save path, or the save path of
// the nearest ancestor category. A .. that stays below that path keeps its
// folder, and so does each name outside a category-only import.
func TestQbitImportDestination_RefusesUnsafeCategoryName(t *testing.T) {
	const qbit439, qbit524 = "2.8.2", "2.15.1"
	tests := []struct {
		name       string
		category   string
		policy     domain.ImportPolicy
		manualMode bool // Auto TMM off, so the default save path applies
		apiVersion string
		want       string
		wantErr    string
	}{
		{name: "space at the start", category: " tv", wantErr: "starts or ends with white space"},
		{name: "space at the end", category: "tv ", wantErr: "starts or ends with white space"},
		{name: "space at the end in manual mode", category: "tv ", manualMode: true, want: "/downloads"},
		{name: "space at the end with a download path", category: "tv ", policy: domain.ImportPolicy{DownloadPath: "/incomplete", ContentLayout: "subfolder"}, want: "/downloads/tv"},
		{name: "dot dot", category: "..", wantErr: "leaves /downloads"},
		{name: "dot dot below a name", category: "x/../..", apiVersion: qbit439, wantErr: "leaves /downloads"},
		{name: "dot dot that stays below the default save path", category: "x/..", apiVersion: qbit439, want: "/downloads"},
		{name: "dot dot below a parent with a path", category: "tv/..", apiVersion: qbit524, wantErr: "leaves /data/television"},
		// Before the qBittorrent category rules, this was /data, the folder above the parent path.
		{name: "dot dot below a parent with a path before 5.0", category: "tv/..", apiVersion: qbit439, want: "/downloads"},
		{name: "dot dot below an implicit subcategory", category: "x/y/..", apiVersion: qbit524, want: "/downloads/x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := tt.policy
			policy.Category = tt.category
			q := newTestQbitClient(&fakeQbitAPI{
				categories: map[string]qbittorrent.Category{
					"tv":        {Name: "tv", SavePath: "/data/television"},
					tt.category: {Name: tt.category},
				},
				defaultSave: "/downloads",
				preferences: qbittorrent.AppPreferences{AutoTmmEnabled: !tt.manualMode},
				apiVersion:  tt.apiVersion,
			}, policy)

			destination, err := q.ImportDestination(t.Context())
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Equal(t, domain.StatusImportConfigError, ImportStatusCode(err))
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, filepath.Clean(filepath.FromSlash(tt.want)), destination.Root())
		})
	}
}

// TestQbitImportDestination_DownloadPathKeepsCategoryFolder: a policy with a
// download path sends the save path to qBittorrent, so the folder stays as in
// earlier versions, below the parent and with the raw name, on each version.
func TestQbitImportDestination_DownloadPathKeepsCategoryFolder(t *testing.T) {
	for _, apiVersion := range []string{"2.8.2", "2.9.3", "2.11.4", "2.15.1"} {
		t.Run(apiVersion, func(t *testing.T) {
			q := newTestQbitClient(&fakeQbitAPI{
				categories: map[string]qbittorrent.Category{
					"tv":      {Name: "tv", SavePath: "/data/television"},
					"tv/hd:x": {Name: "tv/hd:x"},
				},
				apiVersion: apiVersion,
			}, domain.ImportPolicy{Category: "tv/hd:x", DownloadPath: "/incomplete", ContentLayout: "subfolder"})

			destination, err := q.ImportDestination(t.Context())
			require.NoError(t, err)
			assert.Equal(t, placement.PackFolderDestination(normalizePath("/data/television/hd:x")), destination)
		})
	}
}

func TestQbitImportDestination_UsesConfiguredContentLayout(t *testing.T) {
	q := newTestQbitClient(&fakeQbitAPI{}, domain.ImportPolicy{
		SavePath:      "/data/tv-hd",
		ContentLayout: "nosubfolder",
	})

	destination, err := q.ImportDestination(t.Context())
	require.NoError(t, err)
	require.Equal(t, placement.FlatDestination(normalizePath("/data/tv-hd")), destination)
}

func TestQbitImportDestination_UsesClientDefaultContentLayout(t *testing.T) {
	q := newTestQbitClient(&fakeQbitAPI{
		preferences: qbittorrent.AppPreferences{TorrentContentLayout: "NoSubfolder"},
	}, domain.ImportPolicy{SavePath: "/data/tv-hd"})

	destination, err := q.ImportDestination(t.Context())
	require.NoError(t, err)
	require.Equal(t, placement.FlatDestination(normalizePath("/data/tv-hd")), destination)
}

// TestQbitImport_RechecksMissingFilesWithoutWaiting guards the complete-pack
// fallback: a recheck on a stopped torrent leaves a FilesChecked stop condition
// that only stop clears, and the adapter must not wait for the check.
func TestQbitImport_RechecksMissingFilesWithoutWaiting(t *testing.T) {
	const hash = "abcdef"
	api := &fakeQbitAPI{
		lookupSeq: []qbittorrent.Torrent{
			{Hash: hash, InfohashV1: hash, State: qbittorrent.TorrentStateMissingFiles},
			{Hash: hash, InfohashV1: hash, State: qbittorrent.TorrentStateCheckingDl},
		},
	}
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "tv-hd", Tags: []string{"seasonpackarr"}})

	_, err := q.Import(t.Context(), ImportRequest{TorrentBytes: []byte("torrent"), LegacyHash: hash, HasV1: true, SavePath: "/data/tv-hd", DataComplete: true})
	require.NoError(t, err)

	require.NotEmpty(t, api.addBytes)
	require.Equal(t, "true", api.addOptions["skip_checking"])
	require.Equal(t, "true", api.addOptions["paused"])
	_, hasSavePath := api.addOptions["savepath"]
	require.False(t, hasSavePath)
	require.Equal(t, "tv-hd", api.addOptions["category"])
	require.Equal(t, "seasonpackarr", api.addOptions["tags"])
	require.Equal(t, [][]string{{hash}}, api.recheckCalls)
	require.Equal(t, [][]string{{hash}}, api.stopCalls)
	require.Equal(t, [][]string{{hash}}, api.resumeCalls)
	require.Len(t, api.lookups, 1, "the adapter must not poll the recheck")
}

func TestQbitImport_SetsAutomaticManagementOption(t *testing.T) {
	const hash = "abcdef"
	tests := []struct {
		name            string
		policy          domain.ImportPolicy
		wantSavePath    string
		wantSavePresent bool
		wantAutoTMM     string
		wantAutoPresent bool
	}{
		{
			name:   "category only leaves path and management to qbittorrent",
			policy: domain.ImportPolicy{Category: "tv-hd"},
		},
		{
			name:            "explicit save path disables automatic management",
			policy:          domain.ImportPolicy{Category: "tv-hd", SavePath: "/data/tv-hd"},
			wantSavePath:    "/data/tv-hd",
			wantSavePresent: true,
			wantAutoTMM:     "false",
			wantAutoPresent: true,
		},
		{
			name:            "explicit download path pins final path and disables automatic management",
			policy:          domain.ImportPolicy{Category: "tv-hd", DownloadPath: "/data/incomplete"},
			wantSavePath:    "/data/tv-hd",
			wantSavePresent: true,
			wantAutoTMM:     "false",
			wantAutoPresent: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := &fakeQbitAPI{
				lookupSeq: []qbittorrent.Torrent{{Hash: hash, InfohashV1: hash, State: qbittorrent.TorrentStateDownloading}},
			}
			q := newTestQbitClient(api, tt.policy)

			_, err := q.Import(t.Context(), ImportRequest{TorrentBytes: []byte("torrent"), LegacyHash: hash, HasV1: true, SavePath: "/data/tv-hd"})
			require.NoError(t, err)
			gotSavePath, savePresent := api.addOptions["savepath"]
			require.Equal(t, tt.wantSavePresent, savePresent)
			require.Equal(t, tt.wantSavePath, gotSavePath)
			gotAutoTMM, autoPresent := api.addOptions["autoTMM"]
			require.Equal(t, tt.wantAutoPresent, autoPresent)
			require.Equal(t, tt.wantAutoTMM, gotAutoTMM)
		})
	}
}

// TestQbitImport_WaitsForCheckingToSettle is the regression guard for the bug the
// live partial-pack test surfaced: after a paused skip-check add, qBittorrent
// reports checkingResumeData (with a misleading 100% progress) before flipping
// to missingFiles. waitForTorrent must skip the transient checking state and
// observe missingFiles, so the recheck actually runs.
func TestQbitImport_WaitsForCheckingToSettle(t *testing.T) {
	const hash = "abcdef"
	api := &fakeQbitAPI{
		lookupSeq: []qbittorrent.Torrent{
			{Hash: hash, InfohashV1: hash, State: qbittorrent.TorrentStateCheckingResumeData},
			{Hash: hash, InfohashV1: hash, State: qbittorrent.TorrentStateMissingFiles},
			{Hash: hash, InfohashV1: hash, State: qbittorrent.TorrentStateCheckingDl},
			{Hash: hash, InfohashV1: hash, State: qbittorrent.TorrentStatePausedDl},
		},
	}
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "tv-hd"})

	report, err := q.Import(t.Context(), ImportRequest{TorrentBytes: []byte("torrent"), LegacyHash: hash, HasV1: true, SavePath: "/data/tv-hd", DataComplete: true})
	require.NoError(t, err)
	require.Len(t, api.recheckCalls, 1, "recheck must run once missingFiles is observed")
	require.Len(t, api.resumeCalls, 1)
	require.Equal(t, []ImportStage{
		ImportStageConfig,
		ImportStageAdd,
		ImportStageFind,
		ImportStageRecheck,
		ImportStageResume,
	}, importStageNames(report))
}

// TestQbitImport_PartialPackReturnsWhileChecking is the regression guard for
// the autobrr timeout: a partial pack must not wait for qBittorrent's check,
// which can take minutes. qBittorrent starts the torrent after the check.
func TestQbitImport_PartialPackReturnsWhileChecking(t *testing.T) {
	const hash = "abcdef"
	api := &fakeQbitAPI{
		lookupSeq: []qbittorrent.Torrent{
			{Hash: hash, InfohashV1: hash, State: qbittorrent.TorrentStateCheckingResumeData},
			{Hash: hash, InfohashV1: hash, State: qbittorrent.TorrentStateCheckingDl},
		},
	}
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "tv-hd"})

	report, err := q.Import(t.Context(), ImportRequest{TorrentBytes: []byte("torrent"), LegacyHash: hash, HasV1: true, SavePath: "/data/tv-hd"})
	require.NoError(t, err)
	require.Len(t, api.lookups, 1, "a partial pack must return on first appearance")
	require.Empty(t, api.recheckCalls)
	require.Empty(t, api.resumeCalls)
	_, hasSkip := api.addOptions["skip_checking"]
	require.False(t, hasSkip)
	require.Equal(t, "false", api.addOptions["stopped"])
	require.Equal(t, []ImportStage{
		ImportStageConfig,
		ImportStageAdd,
		ImportStageFind,
	}, importStageNames(report))
}

func TestQbitImport_PartialPackResumesStoppedTorrent(t *testing.T) {
	const hash = "abcdef"
	api := &fakeQbitAPI{
		lookupSeq: []qbittorrent.Torrent{
			{Hash: hash, InfohashV1: hash, State: qbittorrent.TorrentStateStoppedDl},
		},
	}
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "tv-hd"})

	_, err := q.Import(t.Context(), ImportRequest{TorrentBytes: []byte("torrent"), LegacyHash: hash, HasV1: true, SavePath: "/data/tv-hd"})
	require.NoError(t, err)
	require.Equal(t, [][]string{{hash}}, api.resumeCalls)
}

func TestQbitImport_SkipsResumeWhenAlreadyActive(t *testing.T) {
	const hash = "abcdef"
	api := &fakeQbitAPI{
		lookupSeq: []qbittorrent.Torrent{
			{Hash: hash, InfohashV1: hash, State: qbittorrent.TorrentStateDownloading},
		},
	}
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "tv-hd"})

	report, err := q.Import(t.Context(), ImportRequest{TorrentBytes: []byte("torrent"), LegacyHash: hash, HasV1: true, SavePath: "/data/tv-hd"})
	require.NoError(t, err)
	require.Equal(t, []ImportStage{
		ImportStageConfig,
		ImportStageAdd,
		ImportStageFind,
	}, importStageNames(report))
	require.Empty(t, api.recheckCalls)
	require.Empty(t, api.resumeCalls, "already-active torrent must not be resumed")
}

func TestQbitImport_UsesV2HashForPureV2Torrent(t *testing.T) {
	const (
		legacyHash = "1111111111111111111111111111111111111111"
		v2Hash     = "2222222222222222222222222222222222222222222222222222222222222222"
	)
	api := &fakeQbitAPI{
		lookupSeq: []qbittorrent.Torrent{
			{Hash: v2Hash, InfohashV2: v2Hash, State: qbittorrent.TorrentStatePausedDl},
		},
	}
	q := newTestQbitClient(api, domain.ImportPolicy{SavePath: "/data/tv-hd"})

	_, err := q.Import(t.Context(), ImportRequest{
		TorrentBytes: []byte("torrent"),
		SavePath:     "/data/tv-hd",
		LegacyHash:   legacyHash,
		V2Hash:       v2Hash,
		HasV1:        false,
	})
	require.NoError(t, err)
	require.NotEmpty(t, api.lookups)
	require.Equal(t, []string{v2Hash}, api.lookups[0])
	require.Equal(t, [][]string{{v2Hash}}, api.resumeCalls)
}

func TestQbitImport_RejectsMissingHashBeforeAdd(t *testing.T) {
	api := &fakeQbitAPI{}
	q := newTestQbitClient(api, domain.ImportPolicy{SavePath: "/data/tv-hd"})

	report, err := q.Import(t.Context(), ImportRequest{TorrentBytes: []byte("torrent"), HasV1: true, SavePath: "/data/tv-hd"})
	require.Error(t, err)
	require.Equal(t, domain.StatusImportConfigError, ImportStatusCode(err))
	require.Equal(t, []ImportStage{ImportStageConfig}, importStageNames(report))
	require.Empty(t, api.addBytes)
}

func TestQbitGetTorrents_ReadsEveryTorrentWithoutScope(t *testing.T) {
	api := &fakeQbitAPI{inventory: []qbittorrent.Torrent{
		{Hash: "a", Name: "Show.S01E01", SavePath: "/tv", Category: "tv"},
		{Hash: "b", Name: "Movie", SavePath: "/movies", Category: "movies"},
	}}
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "tv"})

	torrents, err := q.GetTorrents(t.Context())

	require.NoError(t, err)
	assert.Equal(t, []Torrent{
		{Hash: "a", Name: "Show.S01E01"},
		{Hash: "b", Name: "Movie"},
	}, torrents)
	assert.Equal(t, []qbittorrent.TorrentFilterOptions{{}}, api.inventoryReads, "an empty scope sends one unfiltered read")
}

func TestQbitGetTorrents_MergesScopedReadsByHash(t *testing.T) {
	api := &fakeQbitAPI{inventory: []qbittorrent.Torrent{
		{Hash: "a", Name: "Show.S01E01", SavePath: "/tv", Category: "tv", Tags: "keep, other"},
		{Hash: "b", Name: "Show.S01E02", SavePath: "/tv", Category: "tv.cross-seed"},
		{Hash: "c", Name: "Movie", SavePath: "/movies", Category: "movies"},
		{Hash: "d", Name: "Show.S02E01", SavePath: "/movies", Category: "movies", Tags: "keep"},
	}}
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "tv"})
	q.scope = domain.InventoryScope{IncludeCategories: []string{"tv", "tv.cross-seed"}, IncludeTags: []string{"keep"}}

	torrents, err := q.GetTorrents(t.Context())

	require.NoError(t, err)
	assert.Equal(t, []Torrent{
		{Hash: "a", Name: "Show.S01E01"},
		{Hash: "b", Name: "Show.S01E02"},
		{Hash: "d", Name: "Show.S02E01"},
	}, torrents, "a torrent in two results shows once, and torrents outside the scope are not read")
	assert.ElementsMatch(t, []qbittorrent.TorrentFilterOptions{
		{Category: "tv"},
		{Category: "tv.cross-seed"},
		{Tag: "keep"},
	}, api.inventoryReads, "one server-side read for each include value")
}

// TestQbitGetTorrents_AppliesTagScopeBeforeQbit44: qBittorrent 4.3 ignores the
// tag filter of torrents/info and returns every torrent.
func TestQbitGetTorrents_AppliesTagScopeBeforeQbit44(t *testing.T) {
	api := &fakeQbitAPI{apiVersion: "2.8.2", inventory: []qbittorrent.Torrent{
		{Hash: "a", Name: "Show.S01E01", SavePath: "/tv", Category: "tv", Tags: "keep, other"},
		{Hash: "b", Name: "Movie", SavePath: "/movies", Category: "movies"},
		{Hash: "c", Name: "Show.S02E01", SavePath: "/movies", Category: "movies", Tags: "other, keep"},
		{Hash: "e", Name: "Show.S03E01", SavePath: "/tv", Category: "tv", Tags: "noreuse"},
	}}
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "tv"})
	q.scope = domain.InventoryScope{IncludeCategories: []string{"tv"}, IncludeTags: []string{"keep"}, ExcludeTags: []string{"noreuse"}}

	torrents, err := q.GetTorrents(t.Context())

	require.NoError(t, err)
	assert.Equal(t, []Torrent{
		{Hash: "a", Name: "Show.S01E01"},
		{Hash: "c", Name: "Show.S02E01"},
	}, torrents)
	assert.ElementsMatch(t, []qbittorrent.TorrentFilterOptions{{Category: "tv"}, {}}, api.inventoryReads,
		"categories stay on the server, which includes subcategories, and one unfiltered read supplies the tags")
}

func TestQbitGetTorrents_DropsExcludesAfterIncludeReads(t *testing.T) {
	api := &fakeQbitAPI{inventory: []qbittorrent.Torrent{
		{Hash: "a", Name: "Show.S01E01", SavePath: "/tv", Category: "tv-hd", Tags: "tv"},
		{Hash: "b", Name: "Show.S01E01.2160p", SavePath: "/tv", Category: "tv-4k", Tags: "tv"},
		{Hash: "c", Name: "Show.S01E02", SavePath: "/tv", Category: "tv-hd", Tags: "tv, noreuse"},
		{Hash: "d", Name: "Movie", SavePath: "/movies", Category: "movies"},
	}}
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "tv-hd"})
	q.scope = domain.InventoryScope{IncludeTags: []string{"tv"}, ExcludeCategories: []string{"tv-4k"}, ExcludeTags: []string{"noreuse"}}

	torrents, err := q.GetTorrents(t.Context())

	require.NoError(t, err)
	assert.Equal(t, []Torrent{{Hash: "a", Name: "Show.S01E01"}}, torrents, "an exclude wins over an include")
	assert.Equal(t, []qbittorrent.TorrentFilterOptions{{Tag: "tv"}}, api.inventoryReads, "excludes send no read")
}

func TestQbitGetTorrents_ExcludeOnlyReadsEveryTorrent(t *testing.T) {
	api := &fakeQbitAPI{inventory: []qbittorrent.Torrent{
		{Hash: "a", Name: "Show.S01E01", SavePath: "/tv", Category: "tv"},
		{Hash: "b", Name: "Movie", SavePath: "/movies", Category: "movies"},
		{Hash: "c", Name: "Movie.2", SavePath: "/movies", Tags: "noreuse"},
		{Hash: "d", Name: "Show.S02E01"},
		{Hash: "e", Name: "Movie.3", SavePath: "/movies", Category: "movies/4k"},
	}}
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "tv"})
	q.scope = domain.InventoryScope{ExcludeCategories: []string{"movies"}, ExcludeTags: []string{"noreuse"}}

	torrents, err := q.GetTorrents(t.Context())

	require.NoError(t, err)
	assert.Equal(t, []Torrent{
		{Hash: "a", Name: "Show.S01E01"},
		{Hash: "d", Name: "Show.S02E01"},
		{Hash: "e", Name: "Movie.3"},
	}, torrents, "torrents without a category stay, and an exclude matches the exact category name only")
	assert.Equal(t, []qbittorrent.TorrentFilterOptions{{}}, api.inventoryReads)
}

func TestQbitGetTorrents_SendsBoundedParallelIncludeReads(t *testing.T) {
	categories := []string{"one", "two", "three", "four", "five", "six"}
	api := &fakeQbitAPI{inventoryDelay: 10 * time.Millisecond}
	for _, category := range categories {
		api.inventory = append(api.inventory, qbittorrent.Torrent{Hash: category, Name: category, Category: category, Tags: "shared"})
	}
	// The tag read returns all torrents again, so the merge must drop them.
	api.inventory[0].Tags = "first"
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "one"})
	q.scope = domain.InventoryScope{IncludeTags: []string{"shared"}, IncludeCategories: categories}

	torrents, err := q.GetTorrents(t.Context())

	require.NoError(t, err)
	var hashes []string
	for _, torrent := range torrents {
		hashes = append(hashes, torrent.Hash)
	}
	assert.Equal(t, categories, hashes, "the results merge in the order of the reads")
	assert.Len(t, api.inventoryReads, len(categories)+1)
	assert.Greater(t, api.maxInventoryReads, 1, "the reads run in parallel")
	assert.LessOrEqual(t, api.maxInventoryReads, qbitInventoryReadWorkers)
}

// TestQbitGetTorrents_ReportsFailedReadNotCancellation: a failed read stops
// the queued reads, and the error names the failure, not the cancellation of
// a read that comes before it in the filter order.
func TestQbitGetTorrents_ReportsFailedReadNotCancellation(t *testing.T) {
	categories := []string{"one", "two", "three", "four", "five", "six"}
	api := &fakeQbitAPI{inventoryErr: map[string]error{"one": stderrors.New("boom")}}
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "one"})
	q.scope = domain.InventoryScope{IncludeCategories: categories}
	q.inventoryReadWorkers = 1

	_, err := q.GetTorrents(t.Context())

	require.Error(t, err)
	assert.ErrorContains(t, err, "boom")
	assert.NotErrorIs(t, err, context.Canceled)
	assert.Empty(t, api.inventoryReads, "the reads after the failure do not run")
}

func TestQbitImport_FindsAddedTorrentOutsideScope(t *testing.T) {
	const hash = "1111111111111111111111111111111111111111"
	api := &fakeQbitAPI{lookupSeq: []qbittorrent.Torrent{
		{Hash: hash, Category: "tv-import", State: qbittorrent.TorrentStatePausedDl},
	}}
	q := newTestQbitClient(api, domain.ImportPolicy{Category: "tv-import"})
	q.scope = domain.InventoryScope{IncludeCategories: []string{"tv-completed"}, IncludeTags: []string{"keep"}}

	_, err := q.Import(t.Context(), ImportRequest{
		TorrentBytes: []byte("torrent"),
		SavePath:     "/data/tv-import",
		LegacyHash:   hash,
		HasV1:        true,
		DataComplete: true,
	})

	require.NoError(t, err)
	assert.Equal(t, [][]string{{hash}}, api.resumeCalls)
	assert.Empty(t, api.inventoryReads)
}

// TestQbitGetTorrents_ErrorOmitsHostPath: go-qbittorrent puts the request URL
// into its errors, and the path of a qui proxy address is a key. The error goes
// to the log, the API response, and the notification.
func TestQbitGetTorrents_ErrorOmitsHostPath(t *testing.T) {
	// go-qbittorrent retries a failed connection for seconds, but not a 500.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	// go-qbittorrent cleans the path, so the URL in an error can differ from the configured text.
	for _, path := range []string{
		"/proxy/SECRET-KEY",
		"/proxy/SECRET-KEY/",
		"/proxy//SECRET-KEY",
		"/proxy/./SECRET-KEY",
		"/x/../proxy/SECRET-KEY",
		"/proxy/SECRET-KEY?x=1",
		"/proxy/SECRET-KEY#fragment",
	} {
		t.Run(path, func(t *testing.T) {
			client, err := newQbitClient(t.Context(), &domain.Client{Type: "qbittorrent", Host: server.URL + path})
			require.NoError(t, err, "a client without credentials sends no login request")

			_, err = client.GetTorrents(t.Context())

			require.Error(t, err)
			assert.NotContains(t, err.Error(), "SECRET-KEY")
			assert.Contains(t, err.Error(), strings.TrimPrefix(server.URL, "http://")+"/[redacted]/api/v2/torrents/info",
				"the address without the path stays for diagnosis")
			assert.Contains(t, err.Error(), "status: 500", "the cause stays for diagnosis")
		})
	}
}

// TestNewQbitClient_HostErrorOmitsHost: a host that does not parse can still
// hold a proxy key or a password.
func TestNewQbitClient_HostErrorOmitsHost(t *testing.T) {
	for _, host := range []string{"http://localhost:abc/proxy/SECRET-KEY", "http://user:SECRET KEY@localhost"} {
		t.Run(host, func(t *testing.T) {
			_, err := newQbitClient(t.Context(), &domain.Client{Type: "qbittorrent", Host: host})

			require.Error(t, err)
			assert.NotContains(t, err.Error(), "SECRET")
		})
	}
}

func TestQbitAddressRedactor(t *testing.T) {
	tests := []struct {
		name, host, text, want string
	}{
		{
			name: "proxy path",
			host: "http://localhost:7476/proxy/SECRET-KEY",
			text: `get: http://localhost:7476/proxy/SECRET-KEY/api/v2/app: Get "http://localhost:7476/proxy/SECRET-KEY/api/v2/app": EOF`,
			want: `get: http://localhost:7476/[redacted]/api/v2/app: Get "http://localhost:7476/[redacted]/api/v2/app": EOF`,
		},
		{
			name: "user info as written and as net/http shows it",
			host: "https://user:pass@qbit.example:8080",
			text: `get: https://user:pass@qbit.example:8080/api/v2/app: Get "https://user:***@qbit.example:8080/api/v2/app": EOF`,
			want: `get: https://qbit.example:8080/[redacted]/api/v2/app: Get "https://qbit.example:8080/[redacted]/api/v2/app": EOF`,
		},
		{
			name: "request query and fragment",
			host: "http://localhost:7476/proxy/SECRET-KEY",
			text: `get http://localhost:7476/proxy/SECRET-KEY/api/v2/torrents/info?token=SECRET-QUERY#SECRET-PART failed`,
			want: `get http://localhost:7476/[redacted]/api/v2/torrents/info failed`,
		},
		{
			name: "address with only a query",
			host: "http://localhost:8080?token=SECRET-QUERY",
			text: `get http://localhost:8080/api/v2/app?token=SECRET-QUERY failed`,
			want: `get http://localhost:8080/[redacted]/api/v2/app failed`,
		},
		{
			name: "address without a request path",
			host: "http://localhost:7476/proxy/SECRET-KEY",
			text: `dial http://localhost:7476/proxy/SECRET-KEY failed`,
			want: `dial http://localhost:7476/[redacted] failed`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			redact := qbitAddressRedactor(tt.host)
			require.NotNil(t, redact)
			assert.Equal(t, tt.want, redact(tt.text))
		})
	}

	for _, host := range []string{"http://localhost:8080", "http://localhost:8080/"} {
		assert.Nil(t, qbitAddressRedactor(host), "%s has no secret part", host)
	}
}

func TestQbitClient_BindSharesSessionWithDistinctPolicyAndScope(t *testing.T) {
	t.Parallel()

	var (
		mu         sync.Mutex
		loginCalls int
		infoCalls  []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/auth/login":
			loginCalls++
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "shared-sid"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/app/preferences":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"auto_tmm_enabled":true,"save_path":"/downloads"}`))
		case "/api/v2/torrents/categories":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tv-hd":{"name":"tv-hd","savePath":"/downloads/hd"},"tv-uhd":{"name":"tv-uhd","savePath":"/downloads/uhd"}}`))
		case "/api/v2/torrents/info":
			category := r.URL.Query().Get("category")
			infoCalls = append(infoCalls, category)
			w.Header().Set("Content-Type", "application/json")
			switch category {
			case "tv-hd":
				_, _ = w.Write([]byte(`[{"hash":"hd1","name":"Show.S01E01.1080p-GRP","category":"tv-hd"}]`))
			case "tv-uhd":
				_, _ = w.Write([]byte(`[{"hash":"uhd1","name":"Show.S01E01.2160p-GRP","category":"tv-uhd"}]`))
			default:
				_, _ = w.Write([]byte(`[]`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	hd, err := newQbitClient(t.Context(), &domain.Client{
		Type:      "qbittorrent",
		Host:      server.URL,
		Username:  "admin",
		Password:  "secret",
		Import:    domain.ImportPolicy{Category: "tv-hd", Tags: []string{"hd"}},
		Inventory: domain.InventoryScope{IncludeCategories: []string{"tv-hd"}},
	})
	require.NoError(t, err)

	tags := []string{"4k"}
	includeCategories := []string{"tv-uhd"}
	bound := hd.Bind(
		domain.ImportPolicy{Category: "tv-uhd", Tags: tags},
		domain.InventoryScope{IncludeCategories: includeCategories},
	)
	tags[0] = "mutated-tag"
	includeCategories[0] = "mutated-category"

	uhd, ok := bound.(*qbitClient)
	require.True(t, ok)

	hdDest, err := hd.ImportDestination(t.Context())
	require.NoError(t, err)
	uhdDest, err := uhd.ImportDestination(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "/downloads/hd", hdDest.Root())
	assert.Equal(t, "/downloads/uhd", uhdDest.Root())
	assert.Equal(t, []string{"4k"}, uhd.policy.Tags, "Bind clones tags so caller mutations do not leak")

	hdTorrents, err := hd.GetTorrents(t.Context())
	require.NoError(t, err)
	uhdTorrents, err := uhd.GetTorrents(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []Torrent{{Hash: "hd1", Name: "Show.S01E01.1080p-GRP"}}, hdTorrents)
	assert.Equal(t, []Torrent{{Hash: "uhd1", Name: "Show.S01E01.2160p-GRP"}}, uhdTorrents)

	mu.Lock()
	assert.Equal(t, 1, loginCalls, "bound views share one login session")
	assert.Equal(t, []string{"tv-hd", "tv-uhd"}, infoCalls)
	mu.Unlock()
}
