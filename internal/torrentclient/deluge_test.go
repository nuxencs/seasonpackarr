// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package torrentclient

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/placement"

	"github.com/autobrr/go-deluge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDelugeAPI struct {
	connectCalls int
	connectErr   error
	closeCalls   int

	torrents      map[string]*deluge.TorrentStatus
	torrentsErr   error
	torrentsErrs  []error // one for each call, before torrentsErr
	torrentCalls  int
	gotTorrentIDs []string
	sessionHashes []string
	sessionErr    error
	sessionCalls  int
	status        *deluge.TorrentStatus
	statuses      []*deluge.TorrentStatus
	statusAt      int

	addedName    string
	addedContent string
	addedOptions *deluge.Options
	addedHash    string
	addErr       error
	addCalls     int
	resumed      []string
}

type fakeDelugeLabelAPI struct {
	labels    []string
	setLabels []string
	addLabels []string
}

func (f *fakeDelugeLabelAPI) GetLabels(context.Context) ([]string, error) { return f.labels, nil }

func (f *fakeDelugeLabelAPI) SetTorrentLabel(_ context.Context, _, label string) error {
	f.setLabels = append(f.setLabels, label)
	return nil
}

func (f *fakeDelugeLabelAPI) AddLabel(_ context.Context, label string) error {
	f.addLabels = append(f.addLabels, label)
	return nil
}

func (f *fakeDelugeAPI) Connect(context.Context) error {
	f.connectCalls++
	return f.connectErr
}

func (f *fakeDelugeAPI) Close() error {
	f.closeCalls++
	return nil
}

func (f *fakeDelugeAPI) SessionState(context.Context) ([]string, error) {
	f.sessionCalls++
	return f.sessionHashes, f.sessionErr
}

func (f *fakeDelugeAPI) TorrentsStatus(_ context.Context, _ deluge.TorrentState, ids []string) (map[string]*deluge.TorrentStatus, error) {
	f.torrentCalls++
	f.gotTorrentIDs = append([]string(nil), ids...)
	if len(f.torrentsErrs) > 0 {
		err := f.torrentsErrs[0]
		f.torrentsErrs = f.torrentsErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	return f.torrents, f.torrentsErr
}

func (f *fakeDelugeAPI) TorrentStatus(context.Context, string) (*deluge.TorrentStatus, error) {
	if len(f.statuses) == 0 {
		return f.status, nil
	}
	index := f.statusAt
	if index >= len(f.statuses) {
		index = len(f.statuses) - 1
	}
	f.statusAt++
	return f.statuses[index], nil
}

func (f *fakeDelugeAPI) AddTorrentFile(_ context.Context, name, content string, options *deluge.Options) (string, error) {
	f.addCalls++
	f.addedName = name
	f.addedContent = content
	f.addedOptions = options
	return f.addedHash, f.addErr
}

func (f *fakeDelugeAPI) ResumeTorrents(_ context.Context, ids ...string) error {
	f.resumed = append(f.resumed, ids...)
	return nil
}

func newTestDelugeClient(api *fakeDelugeAPI, policy domain.ImportPolicy) *delugeClient {
	return &delugeClient{
		delugeSession: &delugeSession{c: api},
		policy:        policy,
		pollInterval:  time.Millisecond,
	}
}

func TestEnsureDelugeLabel(t *testing.T) {
	t.Parallel()

	plugin := &fakeDelugeLabelAPI{}
	require.NoError(t, ensureDelugeLabel(t.Context(), plugin, "hash", "seasonpackarr"))
	require.Equal(t, []string{"seasonpackarr"}, plugin.addLabels)
	require.Equal(t, []string{"seasonpackarr"}, plugin.setLabels)
}

func TestDelugeImport_AppliesLowercaseLabel(t *testing.T) {
	t.Parallel()

	api := &fakeDelugeAPI{
		addedHash: "returned-hash",
		status:    &deluge.TorrentStatus{State: string(deluge.StateSeeding), Progress: 100},
	}
	plugin := &fakeDelugeLabelAPI{}
	client := newTestDelugeClient(api, domain.ImportPolicy{
		SavePath: "/downloads/tv",
		Tags:     []string{"SeasonPackArr"},
	})
	client.label = func(context.Context) (delugeLabelAPI, error) { return plugin, nil }

	_, err := client.Import(t.Context(), ImportRequest{
		TorrentBytes: []byte("torrent bytes"),
		SavePath:     "/downloads/tv",
		LegacyHash:   "legacy-hash",
		HasV1:        true,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"seasonpackarr"}, plugin.setLabels)
}

// TestDelugeImport_RejectsInvalidLabelBeforeAdd: the unexported constructors
// skip Validate, and a label error after the add would leave the torrent in the client.
func TestDelugeImport_RejectsInvalidLabelBeforeAdd(t *testing.T) {
	t.Parallel()

	api := &fakeDelugeAPI{addedHash: "returned-hash"}
	client := newTestDelugeClient(api, domain.ImportPolicy{SavePath: "/downloads/tv", Tags: []string{"tv shows"}})
	client.label = func(context.Context) (delugeLabelAPI, error) { return &fakeDelugeLabelAPI{}, nil }

	_, err := client.Import(t.Context(), ImportRequest{
		TorrentBytes: []byte("torrent bytes"),
		SavePath:     "/downloads/tv",
		LegacyHash:   "legacy-hash",
		HasV1:        true,
	})

	require.ErrorContains(t, err, "import label")
	assert.Equal(t, domain.StatusImportConfigError, ImportStatusCode(err))
	assert.Zero(t, api.addCalls)
}

func TestBuildDelugeSettings(t *testing.T) {
	t.Parallel()

	t.Run("uses daemon default port", func(t *testing.T) {
		t.Parallel()
		settings, err := buildDelugeSettings(&domain.Client{
			Host:     "deluge",
			Username: "localclient",
			Password: "secret",
		})
		require.NoError(t, err)
		require.Equal(t, "deluge", settings.Hostname)
		require.Equal(t, uint(delugeDefaultPort), settings.Port)
		require.Equal(t, "localclient", settings.Login)
		require.Equal(t, "secret", settings.Password)
	})

	t.Run("uses configured port", func(t *testing.T) {
		t.Parallel()
		settings, err := buildDelugeSettings(&domain.Client{Host: "192.0.2.1", Port: 60000})
		require.NoError(t, err)
		require.Equal(t, uint(60000), settings.Port)
	})

	// The library dials "<Hostname>:<Port>", so the host keeps its spelling.
	for host, want := range map[string]string{" deluge ": "deluge", "[::1]": "[::1]", "[fe80::1%eth0]": "[fe80::1%eth0]"} {
		t.Run("keeps host spelling "+host, func(t *testing.T) {
			t.Parallel()
			settings, err := buildDelugeSettings(&domain.Client{Host: host})
			require.NoError(t, err)
			require.Equal(t, want, settings.Hostname)
			require.Equal(t, uint(delugeDefaultPort), settings.Port)
		})
	}

	for _, client := range []*domain.Client{
		{},
		{Host: "https://deluge.example.com"},
		{Host: "deluge", Port: 65536},
	} {
		_, err := buildDelugeSettings(client)
		require.Error(t, err)
	}
}

// newListingDelugeAPI returns a fake daemon with two torrents. Only one of them
// reports files, and they use different save path fields.
func newListingDelugeAPI() *fakeDelugeAPI {
	return &fakeDelugeAPI{
		torrents: map[string]*deluge.TorrentStatus{
			"bbbb": {Hash: "bbbb", Name: "Show.S01E02", DownloadLocation: "/downloads/", SavePath: "/legacy-downloads"},
			"aaaa": {
				Hash:     "aaaa",
				Name:     "Show.S01E01",
				SavePath: "/legacy-downloads",
				Files: []deluge.File{
					{Path: "Show.S01/Show.S01E01.mkv", Size: 100},
					{Path: "Show.S01/Show.S01E02.mkv", Size: 200},
				},
			},
		},
	}
}

func TestDelugeGetTorrents(t *testing.T) {
	t.Parallel()

	api := newListingDelugeAPI()
	client := newTestDelugeClient(api, domain.ImportPolicy{})

	torrents, err := client.GetTorrents(t.Context())
	require.NoError(t, err)
	require.Equal(t, []Torrent{
		{Hash: "aaaa", Name: "Show.S01E01"},
		{Hash: "bbbb", Name: "Show.S01E02"},
	}, torrents)
	require.Equal(t, 1, api.torrentCalls, "GetTorrents uses one status call")
}

// TestDelugeGetTorrents_ReconnectsAfterLostConnection: go-deluge keeps one
// connection and never dials again. Without a new connection, a daemon restart
// makes every request fail until seasonpackarr restarts.
func TestDelugeGetTorrents_ReconnectsAfterLostConnection(t *testing.T) {
	t.Parallel()

	api := newListingDelugeAPI()
	api.torrentsErrs = []error{io.ErrUnexpectedEOF}
	client := newTestDelugeClient(api, domain.ImportPolicy{})

	torrents, err := client.GetTorrents(t.Context())

	require.NoError(t, err)
	assert.Len(t, torrents, 2)
	assert.Equal(t, 1, api.closeCalls, "the lost connection must not leak")
	assert.Equal(t, 1, api.connectCalls)
	assert.Equal(t, 2, api.torrentCalls)
}

// TestDelugeClose_NextCallConnectsAgain: the server closes a client that the
// config no longer has, but a running request can still hold it.
func TestDelugeClose_NextCallConnectsAgain(t *testing.T) {
	t.Parallel()

	api := newListingDelugeAPI()
	client := newTestDelugeClient(api, domain.ImportPolicy{})

	require.NoError(t, client.Close())
	assert.Equal(t, 1, api.closeCalls)
	assert.Zero(t, api.connectCalls)

	torrents, err := client.GetTorrents(t.Context())
	require.NoError(t, err)
	assert.Len(t, torrents, 2)
	assert.Equal(t, 1, api.connectCalls, "a request after Close must not use the closed connection")
}

// TestDelugeGetTorrents_KeepsConnectionOnRPCError: the daemon answered, so the
// connection is intact and a second request would get the same answer.
func TestDelugeGetTorrents_KeepsConnectionOnRPCError(t *testing.T) {
	t.Parallel()

	api := newListingDelugeAPI()
	api.torrentsErrs = []error{deluge.RPCError{ExceptionType: "InvalidTorrentError"}}
	client := newTestDelugeClient(api, domain.ImportPolicy{})

	_, err := client.GetTorrents(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, api.torrentCalls)
	assert.Zero(t, api.connectCalls)

	_, err = client.GetTorrents(t.Context())
	require.NoError(t, err)
	assert.Zero(t, api.connectCalls)
}

// TestDelugeGetTorrents_ConnectsAgainUntilDaemonReturns: a request on a closed
// go-deluge connection panics, so no request runs before a connect succeeds.
func TestDelugeGetTorrents_ConnectsAgainUntilDaemonReturns(t *testing.T) {
	t.Parallel()

	errDown := errors.New("connection refused")
	api := newListingDelugeAPI()
	api.torrentsErrs = []error{io.ErrUnexpectedEOF}
	api.connectErr = errDown
	client := newTestDelugeClient(api, domain.ImportPolicy{})

	_, err := client.GetTorrents(t.Context())
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)

	_, err = client.GetTorrents(t.Context())
	require.ErrorIs(t, err, errDown)
	require.Equal(t, 1, api.torrentCalls, "no request on the closed connection")

	api.connectErr = nil
	torrents, err := client.GetTorrents(t.Context())
	require.NoError(t, err)
	assert.Len(t, torrents, 2)
	assert.Equal(t, 3, api.connectCalls)
	assert.Equal(t, 3, api.closeCalls)
}

func TestDelugeGetFiles_ReturnsFilesPerRequestedHash(t *testing.T) {
	t.Parallel()

	api := newListingDelugeAPI()
	client := newTestDelugeClient(api, domain.ImportPolicy{})

	results := client.GetFiles(t.Context(), []string{"AAAA", "bbbb", "missing"})
	require.Len(t, results, 3)
	require.NoError(t, results[0].Err)
	require.Equal(t, "AAAA", results[0].Hash)
	assert.Equal(t, "/legacy-downloads", results[0].SavePath, "save_path is the fallback without download_location")
	require.Equal(t, []File{
		{Name: "Show.S01/Show.S01E01.mkv", Size: 100},
		{Name: "Show.S01/Show.S01E02.mkv", Size: 200},
	}, results[0].Files)
	require.NoError(t, results[1].Err)
	assert.Equal(t, "/downloads", results[1].SavePath, "download_location wins over save_path")
	require.Error(t, results[2].Err)
	require.Equal(t, 1, api.torrentCalls, "GetFiles uses one status call for every hash")
	require.Equal(t, []string{"AAAA", "bbbb", "missing"}, api.gotTorrentIDs)
}

func TestDelugeGetFiles_ExpandsWholeCallError(t *testing.T) {
	t.Parallel()

	errBoom := errors.New("boom")
	client := newTestDelugeClient(&fakeDelugeAPI{torrentsErr: errBoom}, domain.ImportPolicy{})
	results := client.GetFiles(t.Context(), []string{"one", "two"})

	require.Len(t, results, 2)
	for index, hash := range []string{"one", "two"} {
		require.Equal(t, hash, results[index].Hash)
		require.ErrorIs(t, results[index].Err, errBoom)
	}
}

func TestDelugeGetFiles_RejectsEmptyV1Status(t *testing.T) {
	t.Parallel()

	client := newTestDelugeClient(&fakeDelugeAPI{
		torrents: map[string]*deluge.TorrentStatus{"missing": {}},
	}, domain.ImportPolicy{})

	results := client.GetFiles(t.Context(), []string{"missing"})
	require.Len(t, results, 1)
	require.Error(t, results[0].Err)
}

func TestDelugeGetFiles_V1FiltersUnknownAndDuplicateHashes(t *testing.T) {
	t.Parallel()

	api := &fakeDelugeAPI{
		sessionHashes: []string{"known"},
		torrents: map[string]*deluge.TorrentStatus{
			"known": {Hash: "known", Files: []deluge.File{{Path: "episode.mkv", Size: 100}}},
		},
	}
	client := newTestDelugeClient(api, domain.ImportPolicy{})
	client.v1 = true

	results := client.GetFiles(t.Context(), []string{"KNOWN", "known", "missing"})

	require.Len(t, results, 3)
	require.NoError(t, results[0].Err)
	require.NoError(t, results[1].Err)
	require.Error(t, results[2].Err)
	require.Equal(t, 1, api.sessionCalls)
	require.Equal(t, 1, api.torrentCalls)
	require.Equal(t, []string{"KNOWN"}, api.gotTorrentIDs)
}

func TestDelugeImportDestination(t *testing.T) {
	t.Parallel()

	client := newTestDelugeClient(&fakeDelugeAPI{}, domain.ImportPolicy{SavePath: "/downloads/tv"})
	destination, err := client.ImportDestination(t.Context())
	require.NoError(t, err)
	require.Equal(t, placement.PackFolderDestination(normalizePath("/downloads/tv")), destination)

	client.policy.SavePath = ""
	_, err = client.ImportDestination(t.Context())
	require.Error(t, err)
	require.Equal(t, domain.StatusImportConfigError, ImportStatusCode(err))
}

// TestDelugeImport_ResumesWithoutWaitingForCheck is the regression guard for
// the autobrr timeout: libtorrent's check can take minutes, so a checking
// torrent counts as started once the resume takes effect.
func TestDelugeImport_ResumesWithoutWaitingForCheck(t *testing.T) {
	t.Parallel()

	api := &fakeDelugeAPI{
		addedHash: "returned-hash",
		statuses: []*deluge.TorrentStatus{
			{State: string(deluge.StatePaused)},
			{State: string(deluge.StateChecking)},
			{State: string(deluge.StateSeeding)},
		},
	}
	client := newTestDelugeClient(api, domain.ImportPolicy{SavePath: "/downloads/tv"})
	torrentBytes := []byte("torrent bytes")

	report, err := client.Import(t.Context(), ImportRequest{
		TorrentBytes: torrentBytes,
		SavePath:     "/downloads/tv",
		LegacyHash:   "legacy-hash",
		HasV1:        true,
	})
	require.NoError(t, err)
	require.Equal(t, []ImportStage{
		ImportStageConfig,
		ImportStageAdd,
		ImportStageResume,
	}, importStageNames(report))
	require.Equal(t, "legacy-hash.torrent", api.addedName)
	require.Equal(t, base64.StdEncoding.EncodeToString(torrentBytes), api.addedContent)
	require.NotNil(t, api.addedOptions)
	require.Equal(t, "/downloads/tv", *api.addedOptions.DownloadLocation)
	require.True(t, *api.addedOptions.AddPaused)
	require.Equal(t, []string{"returned-hash"}, api.resumed)
	require.Equal(t, 2, api.statusAt)
}

// TestDelugeImport_DoesNotRepeatAddOnLostConnection: the daemon can have the
// torrent although the response did not arrive, so only the next request
// connects again.
func TestDelugeImport_DoesNotRepeatAddOnLostConnection(t *testing.T) {
	t.Parallel()

	api := newListingDelugeAPI()
	api.addErr = io.ErrUnexpectedEOF
	client := newTestDelugeClient(api, domain.ImportPolicy{SavePath: "/downloads/tv"})

	_, err := client.Import(t.Context(), ImportRequest{
		TorrentBytes: []byte("torrent bytes"),
		SavePath:     "/downloads/tv",
		LegacyHash:   "legacy-hash",
		HasV1:        true,
	})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Equal(t, 1, api.addCalls)
	assert.Zero(t, api.connectCalls)

	_, err = client.GetTorrents(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, api.connectCalls)
	assert.Equal(t, 1, api.torrentCalls)
}

func TestDelugeImport_RejectsPureV2Torrent(t *testing.T) {
	t.Parallel()

	client := newTestDelugeClient(&fakeDelugeAPI{}, domain.ImportPolicy{SavePath: "/downloads/tv"})
	_, err := client.Import(t.Context(), ImportRequest{SavePath: "/downloads/tv", V2Hash: "v2-hash"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "v1 or hybrid")
	require.Equal(t, domain.StatusImportConfigError, ImportStatusCode(err))
}

func TestDelugeImport_DoesNotMutateExistingV2Torrent(t *testing.T) {
	t.Parallel()

	api := &fakeDelugeAPI{
		addErr: deluge.RPCError{
			ExceptionType:    "AddTorrentError",
			ExceptionMessage: "Torrent already in session (legacy-hash).",
		},
		status: &deluge.TorrentStatus{State: string(deluge.StateSeeding), Progress: 100},
	}
	client := newTestDelugeClient(api, domain.ImportPolicy{SavePath: "/downloads/tv"})

	_, err := client.Import(t.Context(), ImportRequest{
		TorrentBytes: []byte("torrent bytes"),
		SavePath:     "/downloads/tv",
		LegacyHash:   "legacy-hash",
		HasV1:        true,
	})
	require.NoError(t, err)
	require.Empty(t, api.resumed)
}

func TestDelugeImport_DoesNotMutateExistingV1Torrent(t *testing.T) {
	t.Parallel()

	api := &fakeDelugeAPI{
		status: &deluge.TorrentStatus{State: string(deluge.StateSeeding), Progress: 100},
	}
	client := newTestDelugeClient(api, domain.ImportPolicy{SavePath: "/downloads/tv"})

	_, err := client.Import(t.Context(), ImportRequest{
		TorrentBytes: []byte("torrent bytes"),
		SavePath:     "/downloads/tv",
		LegacyHash:   "legacy-hash",
		HasV1:        true,
	})
	require.NoError(t, err)
	require.Empty(t, api.resumed)
}

func TestDelugeClient_BindSharesSerializedSessionWithDistinctPolicy(t *testing.T) {
	t.Parallel()

	api := &fakeDelugeAPI{
		torrents: map[string]*deluge.TorrentStatus{
			"h1": {Hash: "h1", Name: "Show.S01E01.1080p-GRP"},
		},
	}
	hd := newTestDelugeClient(api, domain.ImportPolicy{SavePath: "/downloads/hd", Tags: []string{"hd"}})
	tags := []string{"uhd"}
	bound := hd.Bind(domain.ImportPolicy{SavePath: "/downloads/uhd", Tags: tags}, domain.InventoryScope{})
	tags[0] = "mutated"

	uhd, ok := bound.(*delugeClient)
	require.True(t, ok)
	assert.Same(t, hd.delugeSession, uhd.delugeSession, "bound view shares the underlying serialized Deluge session")

	hdDest, err := hd.ImportDestination(t.Context())
	require.NoError(t, err)
	uhdDest, err := uhd.ImportDestination(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "/downloads/hd", hdDest.Root())
	assert.Equal(t, "/downloads/uhd", uhdDest.Root())
	assert.Equal(t, []string{"uhd"}, uhd.policy.Tags)

	// Closing through the root marks the shared session lost so sibling views reconnect safely.
	require.NoError(t, hd.Close())
	torrents, err := uhd.GetTorrents(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []Torrent{{Hash: "h1", Name: "Show.S01E01.1080p-GRP"}}, torrents)
	assert.Equal(t, 1, api.connectCalls, "sibling view reconnects the shared session after Close")
}
