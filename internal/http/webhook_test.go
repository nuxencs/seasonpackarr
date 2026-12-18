// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package http

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	stdhttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/autobrr"
	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/logger"
	"github.com/nuxencs/seasonpackarr/internal/logger/loggertest"
	"github.com/nuxencs/seasonpackarr/internal/notification"
	"github.com/nuxencs/seasonpackarr/internal/seasonpack"
	"github.com/nuxencs/seasonpackarr/internal/torrentclient"
	"github.com/nuxencs/seasonpackarr/internal/torrentclient/torrentclienttest"
	"github.com/nuxencs/seasonpackarr/internal/torrents"

	"github.com/autobrr/go-torrent/bencode"
	"github.com/autobrr/go-torrent/metainfo"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCandidateEndpoint_LogsStructuredCompatibilityMismatch(t *testing.T) {
	previousLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(previousLevel) })

	log := loggertest.New()
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2, threshold: 0.5, log: log})
	f.torrentClient.Torrents[0].Name = "Lifecycle.S01E01.1080p.BluRay.H.264-RlsGrp"
	cfg := f.config.Snapshot()
	cfg.FuzzyMatching.SimplifyWebCompare = true
	f.config.Store(cfg)

	response := f.postJSON(t, "/api/candidate", map[string]any{
		"name":       f.releaseName,
		"clientname": "default",
	})
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), response.Code)

	logs := log.Events(t)
	mismatch := logs.Require(t, "client release is not compatible")
	require.Equal(t, "compatibility_mismatch", mismatch["reason"])
	require.Equal(t, "source", mismatch["field"])
	require.Equal(t, "WEB-DL", mismatch["want"])
	require.Equal(t, "BluRay", mismatch["got"])
	require.Equal(t, "Lifecycle.S01E01.1080p.BluRay.H.264-RlsGrp", mismatch["client_release"])
}

func TestCandidateEndpoint_LogsEachMatchingClientReleaseAtDebug(t *testing.T) {
	previousLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(previousLevel) })

	log := loggertest.New()
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2, threshold: 0.5, log: log})

	response := f.postJSON(t, "/api/candidate", map[string]any{
		"name":       f.releaseName,
		"clientname": "default",
	})
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), response.Code)

	logs := log.Events(t)
	for episode := 1; episode <= 2; episode++ {
		clientRelease := fmt.Sprintf("Lifecycle.S01E%02d.1080p.WEB-DL.H.264-RlsGrp", episode)
		matched := logs.RequireField(t, "client release passed candidate gate", "client_release", clientRelease)
		require.Equal(t, "debug", matched["level"])
	}
}

func TestMatchEndpoint_LogsUnmatchedTorrentEpisode(t *testing.T) {
	previousLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(previousLevel) })

	log := loggertest.New()
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 1, threshold: 0.5, log: log})

	response := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), response.Code)

	logs := log.Events(t)
	unmatched := logs.Require(t, "torrent episode is not reusable")
	require.Equal(t, "Lifecycle.S01E02.1080p.WEB-DL.H.264-RlsGrp.mkv", filepath.Base(unmatched["torrent_path"].(string)))
	require.Equal(t, "source_episode_not_found", unmatched["reason"])

	summary := logs.Require(t, "season pack import plan built")
	require.Equal(t, float64(1), summary["reusable_episodes"])
	require.Equal(t, float64(2), summary["total_episodes"])
	require.Equal(t, float64(1), summary["unmatched_episodes"])
	require.Equal(t, float64(50), summary["coverage_percent"])
	require.Equal(t, float64(50), summary["threshold_percent"])
}

func TestMatchEndpoint_LogsReasonWhenNoEpisodeIsReusable(t *testing.T) {
	previousLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(previousLevel) })

	log := loggertest.New()
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0, log: log})
	// The file is on disk with the size that the client declares, so the size
	// differs only from the size in the torrent.
	episodeFile := f.torrentClient.FilesByHash["ep1"][0].Name
	require.NoError(t, os.WriteFile(filepath.Join(f.sourceDir, episodeFile), []byte("00"), 0o644))
	f.torrentClient.FilesByHash["ep1"][0].Size = 2

	response := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusFailedMatchToTorrentEps.Code(), response.Code)

	logs := log.Events(t)
	unmatched := logs.Require(t, "torrent episode is not reusable")
	require.Equal(t, "compatibility_mismatch", unmatched["reason"])
	require.Equal(t, []any{map[string]any{
		"field": "size",
		"want":  float64(1),
		"got":   float64(2),
	}}, unmatched["mismatches"])
	rejection := logs.Require(t, "season pack rejected")
	require.Equal(t, "info", rejection["level"])
	require.Equal(t, "could not match episodes to files in pack", rejection["error"])
}

// TestMatchEndpoint_DropsSourceThatIsNotOnDisk: the client lists an episode
// whose file is not a regular file with the declared size. The match must not
// count it, because the import cannot hardlink it (issue #358).
func TestMatchEndpoint_DropsSourceThatIsNotOnDisk(t *testing.T) {
	tests := []struct {
		name   string
		fault  func(t *testing.T, path string)
		reason string
		sizes  map[string]any // the size fields of the log line
	}{
		{
			name:   "missing",
			fault:  func(t *testing.T, path string) { require.NoError(t, os.Remove(path)) },
			reason: "missing",
		},
		{
			// A running episode download: the file is shorter than the client declares.
			name:   "another size",
			fault:  func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, []byte("12345"), 0o644)) },
			reason: "size_mismatch",
			sizes:  map[string]any{"want_size": float64(1), "got_size": float64(5)},
		},
		{
			name: "not a regular file",
			fault: func(t *testing.T, path string) {
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Mkdir(path, 0o755))
			},
			reason: "not_regular_file",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := newTraceLogger(t)
			f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2, threshold: 0.5, log: log})
			episodeFile := f.torrentClient.FilesByHash["ep2"][0].Name
			source := filepath.Join(f.sourceDir, episodeFile)
			tt.fault(t, source)

			response := f.postJSON(t, "/api/match", f.packPayload())
			require.Equal(t, domain.StatusSuccessfulMatch.Code(), response.Code, response.Body.String())

			logs := log.Events(t)
			dropped := logs.RequireField(t, "client episode file is not reusable", "source", source)
			assert.Equal(t, "info", dropped["level"])
			assert.Equal(t, tt.reason, dropped["reason"])
			assert.NotContains(t, dropped, "error")
			for _, field := range []string{"want_size", "got_size"} {
				assert.Equal(t, tt.sizes[field], dropped[field], field)
			}

			unmatched := logs.Require(t, "torrent episode is not reusable")
			assert.Equal(t, episodeFile, filepath.Base(unmatched["torrent_path"].(string)))
			assert.Equal(t, "source_episode_not_found", unmatched["reason"])

			summary := logs.Require(t, "season pack import plan built")
			assert.Equal(t, float64(1), summary["reusable_episodes"])
			assert.Equal(t, float64(2), summary["total_episodes"])
		})
	}
}

// TestMatchEndpoint_LogsErrorWhenSourceCheckFails: the file check fails for a
// cause other than a file that does not exist. Here the save path of the
// client is a file. The line must hold the error, so an operator can tell this
// from a path that is not there.
func TestMatchEndpoint_LogsErrorWhenSourceCheckFails(t *testing.T) {
	log := newTraceLogger(t)
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0, log: log})
	episodeFile := f.torrentClient.FilesByHash["ep1"][0].Name
	f.torrentClient.SavePath = filepath.Join(f.sourceDir, episodeFile)

	response := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusFailedMatchToTorrentEps.Code(), response.Code, response.Body.String())

	dropped := log.Events(t).Require(t, "client episode file is not reusable")
	assert.Equal(t, filepath.Join(f.sourceDir, episodeFile, episodeFile), dropped["source"])
	assert.Equal(t, "missing", dropped["reason"])
	assert.Contains(t, dropped["error"], "not a directory")
}

// TestMatchEndpoint_RejectsPackWhenNoSourceIsOnDisk: with each source dropped,
// the match has no reusable episode and changes nothing.
func TestMatchEndpoint_RejectsPackWhenNoSourceIsOnDisk(t *testing.T) {
	log := newTraceLogger(t)
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2, threshold: 0, log: log})
	for _, files := range f.torrentClient.FilesByHash {
		require.NoError(t, os.Remove(filepath.Join(f.sourceDir, files[0].Name)))
	}

	response := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusFailedMatchToTorrentEps.Code(), response.Code, response.Body.String())

	summary := log.Events(t).Require(t, "season pack import plan built")
	assert.Equal(t, float64(0), summary["reusable_episodes"])
	assert.Equal(t, float64(2), summary["total_episodes"])
	assert.Zero(t, f.torrentClient.ImportCalls)
	for _, dir := range []string{f.sourceDir, f.importDir} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, entries, dir)
	}
}

// TestMatchEndpoint_NamesMissingFilesWhenPathsDiffer: the most common Docker mistake is that seasonpackarr does not
// see the client files at the paths that the client reports. The response and the ERROR notification must say that
// no client file is on disk, and not give the text of a pack with no reusable episode.
func TestMatchEndpoint_NamesMissingFilesWhenPathsDiffer(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2})
	f.torrentClient.SavePath = filepath.Join(t.TempDir(), "data", "torrents", "tv")

	res := f.postJSON(t, "/api/match", f.packPayload())

	require.Equal(t, domain.StatusFailedMatchToTorrentEps.Code(), res.Code, res.Body.String())
	var body struct{ Error string }
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &body))
	assert.Contains(t, body.Error, seasonpack.ErrNoSourceOnDisk.Error())
	assert.Contains(t, body.Error, "paths that the client reports")
	notes := f.sentNotifications(t)
	require.Len(t, notes, 1)
	assert.ErrorIs(t, notes[0].payload.Error, seasonpack.ErrNoSourceOnDisk)
}

// TestMatchEndpoint_SmartModeCountsOnlySourcesOnDisk: the client lists each
// episode of the pack, but only half of the files are on disk.
func TestMatchEndpoint_SmartModeCountsOnlySourcesOnDisk(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 4, clientEpisodes: 4, threshold: 0.75})
	for _, hash := range []string{"ep3", "ep4"} {
		require.NoError(t, os.Remove(filepath.Join(f.sourceDir, f.torrentClient.FilesByHash[hash][0].Name)))
	}

	response := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusBelowThreshold.Code(), response.Code, response.Body.String())
	assert.Zero(t, f.torrentClient.ImportCalls)
	assert.NoDirExists(t, filepath.Join(f.importDir, f.releaseName))
}

func TestMatchEndpoint_LogsBelowThresholdAsExpectedRejection(t *testing.T) {
	previousLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(previousLevel) })

	log := loggertest.New()
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 1, threshold: 0.75, log: log})

	response := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusBelowThreshold.Code(), response.Code)

	logs := log.Events(t)
	rejection := logs.Require(t, "season pack rejected")
	require.Equal(t, "info", rejection["level"])
	require.Equal(t, "number of matches below threshold", rejection["error"])
}

func TestImportEndpoint_LogsClientImportStageTiming(t *testing.T) {
	previousLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(previousLevel) })

	log := loggertest.New()
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2, threshold: 0.75, log: log})
	f.torrentClient.ImportReport = torrentclient.ImportReport{Stages: []torrentclient.ImportStageReport{
		{Stage: torrentclient.ImportStageConfig, Duration: 2 * time.Millisecond},
		{Stage: torrentclient.ImportStageAdd, Duration: 12 * time.Millisecond},
		{Stage: torrentclient.ImportStageFind, Duration: 800 * time.Millisecond},
		{Stage: torrentclient.ImportStageRecheck, Duration: 35 * time.Second},
		{Stage: torrentclient.ImportStageResume, Duration: 3 * time.Millisecond},
	}}

	matchResponse := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), matchResponse.Code)
	log.Reset()

	importResponse := f.postJSON(t, "/api/import", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulHardlink.Code(), importResponse.Code)

	logs := log.Events(t)
	plan := logs.Require(t, "import plan resolved")
	require.Equal(t, "cache", plan["plan_source"])
	require.Contains(t, plan, "duration_ms")

	destination := logs.Require(t, "import destination resolved")
	require.Equal(t, "info", destination["level"])
	require.Equal(t, true, destination["successful"])
	require.Contains(t, destination, "duration_ms")

	hardlinks := logs.Require(t, "hardlink stage completed")
	require.Equal(t, float64(2), hardlinks["linked_episodes"])
	require.Contains(t, hardlinks, "duration_ms")
	for _, event := range logs {
		message, _ := event["message"].(string)
		require.False(t, strings.HasPrefix(message, "hardlinked "), "legacy hardlink summary must be absent")
	}

	recheck := logs.RequireField(t, "torrent client import stage finished", "stage", "recheck")
	require.Equal(t, float64(35_000), recheck["duration_ms"])

	completed := logs.Require(t, "season pack import completed")
	require.Contains(t, completed, "total_duration_ms")
}

func TestImportEndpoint_LogsTotalTimingOnImportFailure(t *testing.T) {
	previousLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(previousLevel) })

	log := loggertest.New()
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0, log: log})
	f.torrentClient.ImportReport = torrentclient.ImportReport{Stages: []torrentclient.ImportStageReport{
		{Stage: torrentclient.ImportStageConfig, Duration: time.Millisecond},
		{Stage: torrentclient.ImportStageAdd, Duration: 12 * time.Millisecond},
	}}
	f.torrentClient.ImportErr = &torrentclient.ImportError{
		Stage: torrentclient.ImportStageAdd,
		Err:   errors.New("client rejected torrent"),
	}

	matchResponse := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), matchResponse.Code)
	log.Reset()

	importResponse := f.postJSON(t, "/api/import", f.packPayload())
	require.Equal(t, domain.StatusAddTorrentError.Code(), importResponse.Code)

	logs := log.Events(t)
	completed := logs.Require(t, "season pack import completed")
	require.Equal(t, false, completed["successful"])
	require.Equal(t, float64(domain.StatusAddTorrentError), completed["status_code"])
	require.Contains(t, completed, "total_duration_ms")
}

func TestImportEndpoint_LogsFailedDestinationResolutionTiming(t *testing.T) {
	previousLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(previousLevel) })

	log := loggertest.New()
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0, log: log})

	matchResponse := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), matchResponse.Code)
	f.torrentClient.ImportRootErr = &torrentclient.ImportError{
		Stage: torrentclient.ImportStageConfig,
		Err:   errors.New("destination unavailable"),
	}
	log.Reset()

	importResponse := f.postJSON(t, "/api/import", f.packPayload())
	require.Equal(t, domain.StatusImportConfigError.Code(), importResponse.Code)

	logs := log.Events(t)
	destination := logs.Require(t, "import destination resolved")
	require.Equal(t, "info", destination["level"])
	require.Equal(t, false, destination["successful"])
	require.Contains(t, destination, "duration_ms")
	require.Equal(t, "destination unavailable", destination["error"])
}

func TestImportEndpoint_LogsFailedPlanRebuildTiming(t *testing.T) {
	previousLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(previousLevel) })

	log := loggertest.New()
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0, log: log})
	f.torrentClient.FilesByHash["ep1"][0].Size = 2

	importResponse := f.postJSON(t, "/api/import", f.packPayload())
	require.Equal(t, domain.StatusFailedMatchToTorrentEps.Code(), importResponse.Code)

	logs := log.Events(t)
	plan := logs.Require(t, "import plan resolved")
	require.Equal(t, "rebuilt", plan["plan_source"])
	require.Equal(t, false, plan["successful"])
	require.Contains(t, plan, "duration_ms")

	completed := logs.Require(t, "season pack import completed")
	require.Equal(t, false, completed["successful"])
	require.Contains(t, completed, "total_duration_ms")
}

func TestEndpoints_AcceptedPackSendsOneImportNotification(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2, threshold: 0.75})

	matchResponse := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), matchResponse.Code)
	importResponse := f.postJSON(t, "/api/import", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulHardlink.Code(), importResponse.Code)

	sent := f.sentNotifications(t)
	require.Len(t, sent, 1)
	assert.Equal(t, domain.StatusSuccessfulHardlink, sent[0].statusCode)
	assert.Equal(t, "Import", sent[0].payload.Action)
	assert.Equal(t, f.releaseName, sent[0].payload.ReleaseName)
	assert.NoError(t, sent[0].payload.Error)
}

func TestMatchEndpoint_NotifiesRejectionsAndErrors(t *testing.T) {
	tests := []struct {
		name   string
		opts   fixtureOptions
		mutate func(*processorHTTPFixture)
		want   domain.StatusCode
	}{
		{
			// The match reports a group mismatch as no matching releases.
			name: "release group mismatch",
			opts: fixtureOptions{packEpisodes: 2, clientEpisodes: 2},
			mutate: func(f *processorHTTPFixture) {
				for i := range f.torrentClient.Torrents {
					f.torrentClient.Torrents[i].Name = strings.Replace(f.torrentClient.Torrents[i].Name, "-RlsGrp", "-OtherGrp", 1)
				}
			},
			want: domain.StatusNoMatches,
		},
		{
			name: "below threshold",
			opts: fixtureOptions{packEpisodes: 2, clientEpisodes: 1, threshold: 0.75},
			want: domain.StatusBelowThreshold,
		},
		{
			name: "client inventory error",
			opts: fixtureOptions{packEpisodes: 2, clientEpisodes: 2},
			mutate: func(f *processorHTTPFixture) {
				f.torrentClient.TorrentsErr = errors.New("client offline")
			},
			want: domain.StatusGetTorrentsError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newProcessorHTTPFixture(t, tt.opts)
			if tt.mutate != nil {
				tt.mutate(&f)
			}

			response := f.postJSON(t, "/api/match", f.packPayload())
			require.Equal(t, tt.want.Code(), response.Code, response.Body.String())

			sent := f.sentNotifications(t)
			require.Len(t, sent, 1)
			assert.Equal(t, tt.want, sent[0].statusCode)
			assert.Equal(t, "Match", sent[0].payload.Action)
			assert.Error(t, sent[0].payload.Error)
		})
	}
}

// TestEndpoints_NotifyRequestThatIsNotValidJSON: docs/API.md gives 470 the level ERROR. A release name with a double
// quote in the autobrr template breaks the JSON of each announce, so the match and the import must notify. The
// candidate check sends no notifications.
func TestEndpoints_NotifyRequestThatIsNotValidJSON(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2})
	body := []byte(`{"name":"Show "Quoted" S01 1080p WEB-DL H 264-RlsGrp","torrent":"","clientname":"default"}`)

	for _, path := range []string{"/api/candidate", "/api/match", "/api/import"} {
		res := f.postRaw(t, path, body, processorTestToken)
		require.Equal(t, domain.StatusDecodingError.Code(), res.Code, res.Body.String())
	}

	var actions []string
	for _, sent := range f.sentNotifications(t) {
		actions = append(actions, sent.payload.Action)
		assert.Equal(t, domain.StatusDecodingError, sent.statusCode)
		assert.ErrorContains(t, sent.payload.Error, "invalid character")
	}
	assert.ElementsMatch(t, []string{"Match", "Import"}, actions)
}

// TestMatchEndpoint_DecodesEachTorrentForm: docs/API.md allows a base64 string
// or the byte list that autobrr writes for {{ .TorrentDataRawBytes | js }}. A
// hand-built request writes the base64 string with JSON escapes: jq writes the
// line breaks of GNU base64 as \n, PHP json_encode writes / as \/, and any
// character can be a \u escape.
func TestMatchEndpoint_DecodesEachTorrentForm(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2})
	encoded := base64.StdEncoding.EncodeToString(f.torrent)
	var wrapped []string
	for line := range slices.Chunk([]byte(encoded), 76) {
		wrapped = append(wrapped, string(line))
	}
	byteList := fmt.Sprint(f.torrent)
	jsonString := func(s string) json.RawMessage {
		raw, err := json.Marshal(s)
		require.NoError(t, err)
		return raw
	}
	tests := map[string]json.RawMessage{
		"base64":                            jsonString(encoded),
		"base64 with escaped line breaks":   jsonString(strings.Join(wrapped, "\n") + "\n"),
		"base64 with escaped characters":    json.RawMessage(fmt.Sprintf(`"\u%04x%s"`, encoded[0], strings.ReplaceAll(encoded[1:], "/", `\/`))),
		"autobrr byte list":                 jsonString(template.JSEscapeString(byteList)),
		"byte list with spaces at the ends": jsonString(" " + byteList + " "),
		"byte list with no brackets":        jsonString(strings.Trim(byteList, "[]") + " "),
	}
	for name, torrent := range tests {
		t.Run(name, func(t *testing.T) {
			payload := f.packPayload()
			payload["torrent"] = torrent
			res := f.postJSON(t, "/api/match", payload)
			assert.Equal(t, domain.StatusSuccessfulMatch.Code(), res.Code, res.Body.String())
		})
	}
}

// TestMatchEndpoint_RejectsUndocumentedTorrentForm: a torrent value that is
// not a base64 string or a byte list gets 466, never a parse error of a wrong
// decode or a panic. The error names the accepted forms and holds no torrent bytes.
func TestMatchEndpoint_RejectsUndocumentedTorrentForm(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2})
	numbers := strings.Fields(strings.Trim(fmt.Sprint(f.torrent), "[]"))
	tests := map[string]string{
		"JSON array of numbers":          "[" + strings.Join(numbers, ", ") + "]",
		"JSON number":                    "100",
		"JSON object":                    `{"bytes":"ZA=="}`,
		"byte list with a number of 256": `"[100 256 101]"`,
		"byte list with a word":          `"[100 56 x 101]"`,
		"byte list with a sign":          `"[100 -56 101]"`,
		"byte list with a comma":         `"[100, 56, 101]"`,
		"byte list without a number":     `"[ ]"`,
	}
	for name, torrent := range tests {
		t.Run(name, func(t *testing.T) {
			payload := f.packPayload()
			payload["torrent"] = json.RawMessage(torrent)
			res := f.postJSON(t, "/api/match", payload)
			require.Equal(t, domain.StatusDecodeTorrentBytesError.Code(), res.Code, res.Body.String())
			var body struct{ Error string }
			require.NoError(t, json.Unmarshal(res.Body.Bytes(), &body))
			assert.Equal(t, "could not decode torrent bytes: expected a base64 string or the byte list that autobrr writes", body.Error)
		})
	}
}

// TestMatchEndpoint_EmptyTorrentIsMissing: docs/API.md gives an empty string
// and null the status of a missing torrent, not the decode status.
func TestMatchEndpoint_EmptyTorrentIsMissing(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2})
	for _, torrent := range []string{`""`, `null`} {
		t.Run(torrent, func(t *testing.T) {
			payload := f.packPayload()
			payload["torrent"] = json.RawMessage(torrent)
			res := f.postJSON(t, "/api/match", payload)
			assert.Equal(t, domain.StatusTorrentBytesError.Code(), res.Code, res.Body.String())
		})
	}
}

// TestEndpoints_RejectUnknownKey: a misspelled key such as client_name must
// not send the request to the client "default". Each endpoint rejects it with
// 470, names the key and the accepted keys, and reads no client. The match and
// the import send the ERROR notification with the release name.
func TestEndpoints_RejectUnknownKey(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2})
	payload := f.packPayload()
	delete(payload, "clientname")
	payload["client_name"] = "4k"

	for _, path := range []string{"/api/candidate", "/api/match", "/api/import"} {
		res := f.postJSON(t, path, payload)
		require.Equal(t, domain.StatusDecodingError.Code(), res.Code, res.Body.String())
		var body struct{ Error string }
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &body))
		assert.Equal(t, `unknown request key "client_name"; the accepted keys are name, torrent, and clientname`, body.Error, path)
	}
	assert.Zero(t, f.torrentClient.TorrentCalls)
	assert.Zero(t, f.torrentClient.ImportCalls)

	var actions []string
	for _, sent := range f.sentNotifications(t) {
		actions = append(actions, sent.payload.Action)
		assert.Equal(t, domain.StatusDecodingError, sent.statusCode)
		assert.Equal(t, f.releaseName, sent.payload.ReleaseName)
		assert.ErrorContains(t, sent.payload.Error, `"client_name"`)
	}
	assert.ElementsMatch(t, []string{"Match", "Import"}, actions)
}

// endlessReader is a body tail that never ends.
type endlessReader struct{}

func (endlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

// TestEndpoints_ReadOnlyFirstJSONValue: the unknown key check must not buffer
// the whole body. A body with an endless tail after the object still gets its
// answer, so a caller cannot make the service grow its memory without a limit.
func TestEndpoints_ReadOnlyFirstJSONValue(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2})
	payload := encodeJSON(t, map[string]any{"name": f.releaseName, "clientname": "default"})
	req := httptest.NewRequestWithContext(t.Context(), stdhttp.MethodPost, "/api/candidate", io.MultiReader(bytes.NewReader(payload), endlessReader{}))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Token", processorTestToken)
	res := httptest.NewRecorder()

	f.handler.ServeHTTP(res, req)
	assert.Equal(t, domain.StatusSuccessfulMatch.Code(), res.Code, res.Body.String())
}

// TestEndpoints_AcceptKeysInAnyLetterCase: Go matches the keys without regard
// to letter case, so clientName worked before the unknown key check and must
// still work.
func TestEndpoints_AcceptKeysInAnyLetterCase(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2})
	payload := map[string]any{"Name": f.releaseName, "TORRENT": base64.StdEncoding.EncodeToString(f.torrent), "clientName": "default"}

	res := f.postJSON(t, "/api/match", payload)
	assert.Equal(t, domain.StatusSuccessfulMatch.Code(), res.Code, res.Body.String())
}

// TestEndpoints_AcceptAutobrrFilterAndGuidePayloads: the unknown key check
// must accept the data of the filter that seasonpackarr setup filter writes,
// and each payload example of the guides. The test renders the autobrr
// templates as autobrr does, then sends each payload to its endpoint.
func TestEndpoints_AcceptAutobrrFilterAndGuidePayloads(t *testing.T) {
	type example struct{ source, path, data string }
	var examples []example
	filter, err := autobrr.NewFilter("default", "http://seasonpackarr:42069", "")
	require.NoError(t, err)
	for _, e := range filter.External {
		examples = append(examples, example{"filter " + e.Name, strings.TrimPrefix(e.WebhookHost, "http://seasonpackarr:42069"), e.WebhookData})
	}
	for _, a := range filter.Actions {
		examples = append(examples, example{"filter " + a.Name, strings.TrimPrefix(a.WebhookHost, "http://seasonpackarr:42069"), a.WebhookData})
	}
	jsonBlock := regexp.MustCompile("(?s)```json\n(.*?)```")
	for _, guide := range []string{"API.md", "AUTOBRR.md", "UPGRADE-v1.md"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "docs", guide))
		require.NoError(t, err)
		for i, block := range jsonBlock.FindAllStringSubmatch(string(raw), -1) {
			var keys map[string]json.RawMessage
			if json.Unmarshal([]byte(block[1]), &keys) != nil || keys["clientname"] == nil || keys["name"] == nil {
				continue // not a webhook payload, for example a search request or an autobrr filter
			}
			paths := []string{"/api/candidate"}
			if keys["torrent"] != nil {
				paths = []string{"/api/match", "/api/import"}
			}
			for _, path := range paths {
				examples = append(examples, example{fmt.Sprintf("%s block %d", guide, i+1), path, block[1]})
			}
		}
	}
	require.Len(t, examples, 15, "the filter has 3 payloads; the guides have 7 payload examples, and the 5 with a torrent go to match and import")

	for _, ex := range examples {
		t.Run(ex.source+" "+ex.path, func(t *testing.T) {
			f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2})
			tmpl, err := template.New("data").Parse(ex.data)
			require.NoError(t, err)
			var body bytes.Buffer
			require.NoError(t, tmpl.Execute(&body, struct {
				TorrentName         string
				TorrentDataRawBytes []byte
			}{f.releaseName, f.torrent}))

			res := f.postRaw(t, ex.path, body.Bytes(), processorTestToken)
			require.NotEqual(t, domain.StatusDecodingError.Code(), res.Code, res.Body.String())
			if strings.Contains(ex.data, "{{") {
				assert.Equal(t, domain.StatusSuccessfulMatch.Code(), res.Code, res.Body.String())
			}
		})
	}
}

func TestEndpoints_ImportReusesAcceptedPlan(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2, threshold: 0.75})

	candidate := f.postJSON(t, "/api/candidate", map[string]any{
		"name":       f.releaseName,
		"clientname": "default",
	})
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), candidate.Code)
	require.Equal(t, 1, f.torrentClient.TorrentCalls)
	require.Zero(t, f.torrentClient.FileCalls)
	require.Zero(t, f.torrentClient.ImportCalls)

	matchResponse := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), matchResponse.Code)
	require.Equal(t, 1, f.torrentClient.TorrentCalls, "match must reuse the candidate inventory")
	require.Equal(t, 2, f.torrentClient.FileCalls)
	require.Zero(t, f.torrentClient.ImportCalls)
	require.NoDirExists(t, filepath.Join(f.importDir, f.releaseName))

	importResponse := f.postJSON(t, "/api/import", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulHardlink.Code(), importResponse.Code)
	require.Equal(t, 1, f.torrentClient.TorrentCalls, "import must not reread the inventory on a plan hit")
	require.Equal(t, 2, f.torrentClient.FileCalls, "import must not reread file details on a plan hit")
	require.Equal(t, 1, f.torrentClient.ImportCalls)
	for episode := 1; episode <= 2; episode++ {
		episodeFile := fmt.Sprintf("Lifecycle.S01E%02d.1080p.WEB-DL.H.264-RlsGrp.mkv", episode)
		require.FileExists(t, filepath.Join(f.importDir, f.releaseName, episodeFile))
	}
}

func TestImportEndpoint_RefreshesPlanWhenSourceMoves(t *testing.T) {
	previousLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(previousLevel) })

	log := loggertest.New()
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2, threshold: 1, log: log})

	matchResponse := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), matchResponse.Code)

	episodeFile := "Lifecycle.S01E02.1080p.WEB-DL.H.264-RlsGrp.mkv"
	movedDir := filepath.Join(filepath.Dir(f.sourceDir), "source-completed")
	require.NoError(t, os.MkdirAll(movedDir, 0o755))
	require.NoError(t, os.Rename(
		filepath.Join(f.sourceDir, episodeFile),
		filepath.Join(movedDir, episodeFile),
	))
	f.torrentClient.SavePathByHash = map[string]string{"ep2": movedDir}

	importResponse := f.postJSON(t, "/api/import", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulHardlink.Code(), importResponse.Code, importResponse.Body.String())
	require.Equal(t, 2, f.torrentClient.TorrentCalls, "import must refresh the stale inventory once")
	require.Equal(t, 4, f.torrentClient.FileCalls, "import must rebuild the stale plan once")
	for episode := 1; episode <= 2; episode++ {
		fileName := fmt.Sprintf("Lifecycle.S01E%02d.1080p.WEB-DL.H.264-RlsGrp.mkv", episode)
		require.FileExists(t, filepath.Join(f.importDir, f.releaseName, fileName))
	}
	require.True(t, f.torrentClient.ImportCalled)

	logs := log.Events(t)
	missing := logs.RequireField(t, "hardlink source is missing", "source", filepath.Join(f.sourceDir, episodeFile))
	require.Equal(t, "warn", missing["level"])
	refresh := logs.Require(t, "import plan refreshed after missing hardlink source")
	require.Equal(t, true, refresh["successful"])
	hardlinks := logs.Require(t, "hardlink stage completed")
	require.Equal(t, float64(2), hardlinks["linked_episodes"])
}

// TestImportEndpoint_RefreshDropsSourceThatMovedAgain: the source moves again
// between the client read and the plan build of the refresh. The refreshed
// plan must not hold it, so the import makes no second hardlink attempt.
func TestImportEndpoint_RefreshDropsSourceThatMovedAgain(t *testing.T) {
	previousLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(previousLevel) })

	log := loggertest.New()
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2, threshold: 1, log: log})

	matchResponse := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), matchResponse.Code)

	episodeFile := "Lifecycle.S01E02.1080p.WEB-DL.H.264-RlsGrp.mkv"
	movedDir := filepath.Join(filepath.Dir(f.sourceDir), "source-completed")
	movedAgainDir := filepath.Join(filepath.Dir(f.sourceDir), "source-moved-again")
	require.NoError(t, os.MkdirAll(movedDir, 0o755))
	require.NoError(t, os.MkdirAll(movedAgainDir, 0o755))
	require.NoError(t, os.Rename(
		filepath.Join(f.sourceDir, episodeFile),
		filepath.Join(movedDir, episodeFile),
	))
	f.torrentClient.SavePathByHash = map[string]string{"ep2": movedDir}
	f.torrentClient.AfterGetFiles = func() {
		require.NoError(t, os.Rename(
			filepath.Join(movedDir, episodeFile),
			filepath.Join(movedAgainDir, episodeFile),
		))
		f.torrentClient.AfterGetFiles = nil
	}

	importResponse := f.postJSON(t, "/api/import", f.packPayload())
	require.Equal(t, domain.StatusBelowThreshold.Code(), importResponse.Code, importResponse.Body.String())
	require.Equal(t, 2, f.torrentClient.TorrentCalls, "import must refresh the inventory only once")
	require.Equal(t, 4, f.torrentClient.FileCalls, "import must rebuild the plan only once")
	require.Zero(t, f.torrentClient.ImportCalls)

	logs := log.Events(t)
	dropped := logs.RequireField(t, "client episode file is not reusable", "source", filepath.Join(movedDir, episodeFile))
	require.Equal(t, "missing", dropped["reason"])
	refreshCount := 0
	missingCount := 0
	for _, event := range logs {
		switch event["message"] {
		case "import plan refreshed after missing hardlink source":
			refreshCount++
		case "hardlink source is missing":
			missingCount++
		}
	}
	require.Equal(t, 1, refreshCount)
	require.Equal(t, 1, missingCount, "only the hardlink attempt of the first plan finds a missing source")
}

// TestImportEndpoint_RebuiltPlanDropsSourceThatIsNotOnDisk: an import with no
// plan of a match builds the plan with the same on-disk rule. A partly
// downloaded episode must not become a hardlink in the pack.
func TestImportEndpoint_RebuiltPlanDropsSourceThatIsNotOnDisk(t *testing.T) {
	log := newTraceLogger(t)
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2, threshold: 0.5, log: log})
	partFile := f.torrentClient.FilesByHash["ep2"][0].Name
	source := filepath.Join(f.sourceDir, partFile)
	require.NoError(t, os.WriteFile(source, []byte("12345"), 0o644))

	response := f.postJSON(t, "/api/import", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulHardlink.Code(), response.Code, response.Body.String())

	logs := log.Events(t)
	assert.Equal(t, "rebuilt", logs.Require(t, "import plan resolved")["plan_source"])
	dropped := logs.RequireField(t, "client episode file is not reusable", "source", source)
	assert.Equal(t, "size_mismatch", dropped["reason"])
	hardlinks := logs.Require(t, "hardlink stage completed")
	assert.Equal(t, float64(1), hardlinks["planned_links"])
	assert.Equal(t, float64(1), hardlinks["linked_episodes"])
	assert.FileExists(t, filepath.Join(f.importDir, f.releaseName, f.torrentClient.FilesByHash["ep1"][0].Name))
	assert.NoFileExists(t, filepath.Join(f.importDir, f.releaseName, partFile))
	assert.Equal(t, 1, f.torrentClient.ImportCalls)
}

func TestImportEndpoint_RejectsRefreshedPlanBelowThreshold(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2, threshold: 1})

	matchResponse := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), matchResponse.Code)

	episodeFile := "Lifecycle.S01E02.1080p.WEB-DL.H.264-RlsGrp.mkv"
	require.NoError(t, os.Rename(
		filepath.Join(f.sourceDir, episodeFile),
		filepath.Join(filepath.Dir(f.sourceDir), episodeFile),
	))
	f.torrentClient.Torrents = f.torrentClient.Torrents[:1]

	importResponse := f.postJSON(t, "/api/import", f.packPayload())
	require.Equal(t, domain.StatusBelowThreshold.Code(), importResponse.Code, importResponse.Body.String())
	require.Equal(t, 2, f.torrentClient.TorrentCalls)
	require.Equal(t, 3, f.torrentClient.FileCalls)
	require.Zero(t, f.torrentClient.ImportCalls)
	assert.NoDirExists(t, filepath.Join(f.importDir, f.releaseName))
	assert.FileExists(t, filepath.Join(f.sourceDir, "Lifecycle.S01E01.1080p.WEB-DL.H.264-RlsGrp.mkv"))
}

func TestEndpoints_AcceptMP4EpisodesAndIgnoreExtraVideos(t *testing.T) {
	f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 1})
	episodeRelease := "Lifecycle.S01E01.1080p.WEB-DL.H.264-RlsGrp"
	episodeFile := episodeRelease + ".mp4"
	writeEpisode(t, filepath.Join(f.sourceDir, episodeFile))
	f.torrentClient.FilesByHash["ep1"] = []torrentclient.File{{Name: episodeFile, Size: 1}}

	infoBytes, err := bencode.Marshal(metainfo.Info{
		Name:        f.releaseName,
		PieceLength: 256 * 1024,
		Files: []metainfo.FileInfo{
			{Path: []string{episodeFile}, Length: 1},
			{Path: []string{"Extras", "Interview.1080p.WEB-DL.mp4"}, Length: 1},
			{Path: []string{"Sample", episodeRelease + "-SAMPLE.mp4"}, Length: 1},
		},
	})
	require.NoError(t, err)
	var torrent bytes.Buffer
	require.NoError(t, (&metainfo.MetaInfo{InfoBytes: infoBytes}).Write(&torrent))
	f.torrent = torrent.Bytes()

	res := f.postJSON(t, "/api/match", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulMatch.Code(), res.Code)
	require.Equal(t, 1, f.torrentClient.FileCalls)
	require.Zero(t, f.torrentClient.ImportCalls)

	res = f.postJSON(t, "/api/import", f.packPayload())
	require.Equal(t, domain.StatusSuccessfulHardlink.Code(), res.Code)
	require.Equal(t, 1, f.torrentClient.ImportCalls)
	require.FileExists(t, filepath.Join(f.importDir, f.releaseName, episodeFile))
	require.NoFileExists(t, filepath.Join(f.importDir, f.releaseName, "Extras", "Interview.1080p.WEB-DL.mp4"))
}

func TestEndpoints_FailuresDoNotMutateClientOrFilesystem(t *testing.T) {
	t.Run("authentication", func(t *testing.T) {
		for _, path := range []string{"/api/candidate", "/api/match", "/api/import"} {
			t.Run(path, func(t *testing.T) {
				f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
				body, err := json.Marshal(f.packPayload())
				require.NoError(t, err)
				for _, token := range []string{"", "wrong-token"} {
					res := f.postRaw(t, path, body, token)
					require.Equal(t, stdhttp.StatusUnauthorized, res.Code)
				}
				require.Zero(t, f.torrentClient.TorrentCalls)
				require.Zero(t, f.torrentClient.FileCalls)
				require.Zero(t, f.torrentClient.ImportCalls)
				entries, err := os.ReadDir(f.importDir)
				require.NoError(t, err)
				require.Empty(t, entries)
			})
		}
	})

	t.Run("invalid JSON", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		res := f.postRaw(t, "/api/match", []byte(`{"name":`), processorTestToken)
		require.Equal(t, domain.StatusDecodingError.Code(), res.Code)
		require.Zero(t, f.torrentClient.TorrentCalls)
		require.Zero(t, f.torrentClient.ImportCalls)
	})

	t.Run("unknown client", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		payload := f.packPayload()
		payload["clientname"] = "missing"
		res := f.postJSON(t, "/api/match", payload)
		require.Equal(t, domain.StatusClientNotFound.Code(), res.Code)
		require.Zero(t, f.torrentClient.TorrentCalls)
		require.Zero(t, f.torrentClient.ImportCalls)
	})

	t.Run("match missing torrent bytes", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		res := f.postJSON(t, "/api/match", map[string]any{"name": f.releaseName, "clientname": "default"})
		require.Equal(t, domain.StatusTorrentBytesError.Code(), res.Code)
		require.Zero(t, f.torrentClient.TorrentCalls)
		require.Zero(t, f.torrentClient.ImportCalls)
	})

	t.Run("import missing torrent bytes", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		res := f.postJSON(t, "/api/import", map[string]any{"name": f.releaseName, "clientname": "default"})
		require.Equal(t, domain.StatusTorrentBytesError.Code(), res.Code)
		require.Zero(t, f.torrentClient.TorrentCalls)
		require.Zero(t, f.torrentClient.ImportCalls)
	})

	t.Run("invalid base64", func(t *testing.T) {
		for _, path := range []string{"/api/match", "/api/import"} {
			t.Run(path, func(t *testing.T) {
				f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
				payload := f.packPayload()
				payload["torrent"] = "%%%"
				res := f.postJSON(t, path, payload)
				require.Equal(t, domain.StatusDecodeTorrentBytesError.Code(), res.Code)
				require.Zero(t, f.torrentClient.TorrentCalls)
				require.Zero(t, f.torrentClient.FileCalls)
				require.Zero(t, f.torrentClient.ImportCalls)
			})
		}
	})

	t.Run("malformed torrent metadata", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		payload := f.packPayload()
		payload["torrent"] = base64.StdEncoding.EncodeToString([]byte("not-a-torrent"))
		res := f.postJSON(t, "/api/match", payload)
		require.Equal(t, domain.StatusParseTorrentInfoError.Code(), res.Code)
		require.Equal(t, 1, f.torrentClient.TorrentCalls)
		require.Zero(t, f.torrentClient.FileCalls)
		require.Zero(t, f.torrentClient.ImportCalls)
	})

	t.Run("torrent without episode files", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		infoBytes, err := bencode.Marshal(metainfo.Info{
			Name:        f.releaseName,
			PieceLength: 256 * 1024,
			Files:       []metainfo.FileInfo{{Path: []string{"readme.nfo"}, Length: 1}},
		})
		require.NoError(t, err)
		var torrent bytes.Buffer
		require.NoError(t, (&metainfo.MetaInfo{InfoBytes: infoBytes}).Write(&torrent))
		payload := f.packPayload()
		payload["torrent"] = base64.StdEncoding.EncodeToString(torrent.Bytes())

		res := f.postJSON(t, "/api/match", payload)
		require.Equal(t, domain.StatusGetEpisodesError.Code(), res.Code)
		require.Zero(t, f.torrentClient.FileCalls)
		require.Zero(t, f.torrentClient.ImportCalls)
	})

	t.Run("below threshold", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 4, clientEpisodes: 2, threshold: 0.75})
		res := f.postJSON(t, "/api/match", f.packPayload())
		require.Equal(t, domain.StatusBelowThreshold.Code(), res.Code)
		require.Zero(t, f.torrentClient.ImportCalls)
		require.NoDirExists(t, filepath.Join(f.importDir, f.releaseName))
	})
}

// TestEndpoints_CheckRequestInOrder: a request with more than one fault gets the
// status of the first check, and no check reads the client. The order is the
// client connect, the torrent payload (empty, or not decodable), the release
// name, and then the stages.
func TestEndpoints_CheckRequestInOrder(t *testing.T) {
	allPaths := []string{"/api/candidate", "/api/match", "/api/import"}
	torrentPaths := []string{"/api/match", "/api/import"}
	tests := []struct {
		name        string
		unreachable bool // the client cannot connect
		mutate      func(payload map[string]any)
		paths       []string
		want        domain.StatusCode
	}{
		{
			name:        "client that cannot connect with empty release name",
			unreachable: true,
			mutate:      func(payload map[string]any) { delete(payload, "name") },
			paths:       allPaths,
			want:        domain.StatusGetClientError,
		},
		{
			name:        "client that cannot connect with empty torrent",
			unreachable: true,
			mutate:      func(payload map[string]any) { delete(payload, "torrent") },
			paths:       torrentPaths,
			want:        domain.StatusGetClientError,
		},
		{
			name: "invalid base64 with empty release name",
			mutate: func(payload map[string]any) {
				payload["torrent"] = "%%%"
				delete(payload, "name")
			},
			paths: torrentPaths,
			want:  domain.StatusDecodeTorrentBytesError,
		},
		{
			name: "empty torrent with empty release name",
			mutate: func(payload map[string]any) {
				delete(payload, "torrent")
				delete(payload, "name")
			},
			paths: torrentPaths,
			want:  domain.StatusTorrentBytesError,
		},
		{
			name:   "empty release name",
			mutate: func(payload map[string]any) { delete(payload, "name") },
			paths:  allPaths,
			want:   domain.StatusAnnounceNameError,
		},
		{
			name: "empty release name with malformed torrent metadata",
			mutate: func(payload map[string]any) {
				delete(payload, "name")
				payload["torrent"] = base64.StdEncoding.EncodeToString([]byte("not-a-torrent"))
			},
			paths: torrentPaths,
			want:  domain.StatusAnnounceNameError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, path := range tt.paths {
				t.Run(path, func(t *testing.T) {
					f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
					if tt.unreachable {
						f.useClient(t, domain.Client{Type: "qbittorrent", Host: newRefusedURL(t), Username: "admin", Password: "password"})
					}
					payload := f.packPayload()
					tt.mutate(payload)

					res := f.postJSON(t, path, payload)

					assert.Equal(t, tt.want.Code(), res.Code, res.Body.String())
					assert.Zero(t, f.torrentClient.TorrentCalls)
					assert.Zero(t, f.torrentClient.ImportCalls)
				})
			}
		})
	}
}

// TestEndpoints_RejectReleaseThatIsNotASeasonPack: the match and the import run
// the candidate check, so a name that is not a season pack gets 211 on each route.
func TestEndpoints_RejectReleaseThatIsNotASeasonPack(t *testing.T) {
	for _, path := range []string{"/api/candidate", "/api/match", "/api/import"} {
		t.Run(path, func(t *testing.T) {
			f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1})
			payload := f.packPayload()
			payload["name"] = "Lifecycle.S01E01.1080p.WEB-DL.H.264-RlsGrp"

			res := f.postJSON(t, path, payload)

			assert.Equal(t, domain.StatusNotASeasonPack.Code(), res.Code, res.Body.String())
			assert.Zero(t, f.torrentClient.FileCalls)
			assert.Zero(t, f.torrentClient.ImportCalls)
			assert.NoDirExists(t, filepath.Join(f.importDir, f.releaseName))
		})
	}
}

// TestEndpoints_RejectTorrentPathsOutsidePackFolder: the pack name and the file
// paths come from the torrent and become hardlink targets below the import root.
func TestEndpoints_RejectTorrentPathsOutsidePackFolder(t *testing.T) {
	const episodeFile = "Lifecycle.S01E01.1080p.WEB-DL.H.264-RlsGrp.mkv"
	tests := []struct {
		name     string
		packName string
		filePath []string
		escaped  string // below the parent of the import root
	}{
		{
			name:     "pack name with parent element",
			packName: "../outside-name",
			filePath: []string{episodeFile},
			escaped:  filepath.Join("outside-name", episodeFile),
		},
		{
			name:     "file path with parent elements",
			packName: "Lifecycle.S01.1080p.WEB-DL.H.264-RlsGrp",
			filePath: []string{"..", "..", "outside-path", episodeFile},
			escaped:  filepath.Join("outside-path", episodeFile),
		},
	}
	for _, tt := range tests {
		for _, path := range []string{"/api/match", "/api/import"} {
			t.Run(tt.name+" "+path, func(t *testing.T) {
				f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
				infoBytes, err := bencode.Marshal(metainfo.Info{
					Name:        tt.packName,
					PieceLength: 256 * 1024,
					Files:       []metainfo.FileInfo{{Path: tt.filePath, Length: 1}},
				})
				require.NoError(t, err)
				var torrent bytes.Buffer
				require.NoError(t, (&metainfo.MetaInfo{InfoBytes: infoBytes}).Write(&torrent))
				payload := f.packPayload()
				payload["torrent"] = base64.StdEncoding.EncodeToString(torrent.Bytes())

				res := f.postJSON(t, path, payload)

				assert.Equal(t, domain.StatusParseTorrentInfoError.Code(), res.Code)
				assert.Zero(t, f.torrentClient.ImportCalls)
				assert.NoFileExists(t, filepath.Join(filepath.Dir(f.importDir), tt.escaped))
				entries, err := os.ReadDir(f.importDir)
				require.NoError(t, err)
				assert.Empty(t, entries)
			})
		}
	}
}

func TestEndpoints_RemovedWebhookRoutesReturnNotFound(t *testing.T) {
	for _, path := range []string{"/api/pack", "/api/parse"} {
		t.Run(path, func(t *testing.T) {
			f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
			res := f.postJSON(t, path, f.packPayload())
			require.Equal(t, stdhttp.StatusNotFound, res.Code)
			require.Empty(t, res.Header().Get("Location"))
			require.Zero(t, f.torrentClient.TorrentCalls)
			require.Zero(t, f.torrentClient.FileCalls)
			require.Zero(t, f.torrentClient.ImportCalls)
			entries, err := os.ReadDir(f.importDir)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestImportEndpoint_RebuildsUnavailableOrInvalidPlans(t *testing.T) {
	t.Run("missing after restart", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		require.Equal(t, domain.StatusSuccessfulMatch.Code(), f.postJSON(t, "/api/match", f.packPayload()).Code)

		f.restart(t)
		res := f.postJSON(t, "/api/import", f.packPayload())

		require.Equal(t, domain.StatusSuccessfulHardlink.Code(), res.Code)
		require.Equal(t, 2, f.torrentClient.TorrentCalls, "restart must rebuild the client inventory")
		require.Equal(t, 2, f.torrentClient.FileCalls, "restart must rebuild the exact plan")
		require.Equal(t, 1, f.torrentClient.ImportCalls)
	})

	// The processor tests cover a plan that is older than 2 minutes
	// (TestImport_BuildsPlanAgainAfterTwoMinutes).

	t.Run("release name changed", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		require.Equal(t, domain.StatusSuccessfulMatch.Code(), f.postJSON(t, "/api/match", f.packPayload()).Code)

		payload := f.packPayload()
		payload["name"] = "Different.S01.1080p.WEB-DL.H.264-RlsGrp"
		res := f.postJSON(t, "/api/import", payload)

		require.Equal(t, domain.StatusNoMatches.Code(), res.Code)
		require.Zero(t, f.torrentClient.ImportCalls, "a plan accepted for another release must not import")
	})

	t.Run("torrent identity changed", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		require.Equal(t, domain.StatusSuccessfulMatch.Code(), f.postJSON(t, "/api/match", f.packPayload()).Code)
		changedTorrent, err := torrents.TorrentFromRls(f.releaseName, 2)
		require.NoError(t, err)

		payload := f.packPayload()
		payload["torrent"] = base64.StdEncoding.EncodeToString(changedTorrent)
		res := f.postJSON(t, "/api/import", payload)

		require.Equal(t, domain.StatusSuccessfulHardlink.Code(), res.Code)
		require.Equal(t, 2, f.torrentClient.FileCalls, "a different info hash must rebuild the exact plan")
		require.Equal(t, 1, f.torrentClient.ImportCalls)
	})

	t.Run("fuzzy matching changed", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		require.Equal(t, domain.StatusSuccessfulMatch.Code(), f.postJSON(t, "/api/match", f.packPayload()).Code)

		changed := f.config.Snapshot()
		changed.FuzzyMatching.SkipYearCompare = true
		f.config.Store(changed)
		res := f.postJSON(t, "/api/import", f.packPayload())

		require.Equal(t, domain.StatusSuccessfulHardlink.Code(), res.Code)
		require.Equal(t, 2, f.torrentClient.TorrentCalls, "matching changes must refresh the inventory index")
		require.Equal(t, 2, f.torrentClient.FileCalls, "matching changes must rebuild the exact plan")
		require.Equal(t, 1, f.torrentClient.ImportCalls)
	})

	t.Run("client import policy changed", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		require.Equal(t, domain.StatusSuccessfulMatch.Code(), f.postJSON(t, "/api/match", f.packPayload()).Code)

		changed := f.config.Snapshot()
		changedClient := changed.Clients["default"].Clone()
		changedClient.Import.Category = "changed"
		changed.Clients = map[string]*domain.Client{"default": &changedClient}
		f.config.Store(changed)

		res := f.postJSON(t, "/api/import", f.packPayload())
		require.Equal(t, domain.StatusSuccessfulHardlink.Code(), res.Code)
		require.Equal(t, 1, f.torrentClient.TorrentCalls, "import policy changes reuse the cached inventory")
		require.Equal(t, 2, f.torrentClient.FileCalls, "client changes must rebuild the exact plan")
		require.Equal(t, 1, f.torrentClient.ImportCalls)
	})

	t.Run("client inventory scope changed", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		require.Equal(t, domain.StatusSuccessfulMatch.Code(), f.postJSON(t, "/api/match", f.packPayload()).Code)

		changed := f.config.Snapshot()
		changedClient := changed.Clients["default"].Clone()
		changedClient.Inventory.IncludeCategories = []string{"tv-hd"}
		changed.Clients = map[string]*domain.Client{"default": &changedClient}
		f.config.Store(changed)

		res := f.postJSON(t, "/api/import", f.packPayload())
		require.Equal(t, domain.StatusSuccessfulHardlink.Code(), res.Code)
		require.Equal(t, 2, f.torrentClient.TorrentCalls, "inventory scope changes must refresh the inventory")
		require.Equal(t, 2, f.torrentClient.FileCalls, "client changes must rebuild the exact plan")
		require.Equal(t, 1, f.torrentClient.ImportCalls)
	})
}

func TestImportEndpoint_MutationFailuresRemainSafeAndRetryable(t *testing.T) {
	t.Run("import failure refreshes state for retry", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		require.Equal(t, domain.StatusSuccessfulMatch.Code(), f.postJSON(t, "/api/match", f.packPayload()).Code)
		f.torrentClient.ImportErr = errors.New("import failed")

		first := f.postJSON(t, "/api/import", f.packPayload())
		require.Equal(t, domain.StatusAddTorrentError.Code(), first.Code)
		require.Equal(t, 1, f.torrentClient.ImportCalls)
		require.FileExists(t, filepath.Join(f.importDir, f.releaseName, "Lifecycle.S01E01.1080p.WEB-DL.H.264-RlsGrp.mkv"))

		f.torrentClient.ImportErr = nil
		second := f.postJSON(t, "/api/import", f.packPayload())
		require.Equal(t, domain.StatusSuccessfulHardlink.Code(), second.Code)
		require.Equal(t, 2, f.torrentClient.TorrentCalls, "retry must check whether the failed import added a pack")
		require.Equal(t, 2, f.torrentClient.FileCalls, "retry must rebuild after a client mutation attempt")
		require.Equal(t, 2, f.torrentClient.ImportCalls)
	})

	t.Run("one conflicting target does not block safe links", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 2, clientEpisodes: 2, threshold: 0})
		require.Equal(t, domain.StatusSuccessfulMatch.Code(), f.postJSON(t, "/api/match", f.packPayload()).Code)

		targetDir := filepath.Join(f.importDir, f.releaseName)
		require.NoError(t, os.MkdirAll(targetDir, 0o755))
		conflictingTarget := filepath.Join(targetDir, "Lifecycle.S01E01.1080p.WEB-DL.H.264-RlsGrp.mkv")
		require.NoError(t, os.WriteFile(conflictingTarget, []byte("conflict"), 0o644))

		res := f.postJSON(t, "/api/import", f.packPayload())
		require.Equal(t, domain.StatusSuccessfulHardlink.Code(), res.Code)
		require.Equal(t, 1, f.torrentClient.ImportCalls)
		contents, err := os.ReadFile(conflictingTarget)
		require.NoError(t, err)
		require.Equal(t, []byte("conflict"), contents, "an unrelated target must never be overwritten")
		require.FileExists(t, filepath.Join(targetDir, "Lifecycle.S01E02.1080p.WEB-DL.H.264-RlsGrp.mkv"))
	})

	t.Run("smart mode removes new links when achieved coverage is below threshold", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 3, clientEpisodes: 3, threshold: 0.75})
		require.Equal(t, domain.StatusSuccessfulMatch.Code(), f.postJSON(t, "/api/match", f.packPayload()).Code)

		targetDir := filepath.Join(f.importDir, f.releaseName)
		require.NoError(t, os.MkdirAll(targetDir, 0o755))
		existingSource := filepath.Join(f.sourceDir, "Lifecycle.S01E01.1080p.WEB-DL.H.264-RlsGrp.mkv")
		existingTarget := filepath.Join(targetDir, "Lifecycle.S01E01.1080p.WEB-DL.H.264-RlsGrp.mkv")
		require.NoError(t, os.Link(existingSource, existingTarget))
		conflictingTarget := filepath.Join(targetDir, "Lifecycle.S01E02.1080p.WEB-DL.H.264-RlsGrp.mkv")
		require.NoError(t, os.WriteFile(conflictingTarget, []byte("conflict"), 0o644))

		res := f.postJSON(t, "/api/import", f.packPayload())
		require.Equal(t, domain.StatusBelowThreshold.Code(), res.Code)
		require.Zero(t, f.torrentClient.ImportCalls)
		existingSourceInfo, err := os.Stat(existingSource)
		require.NoError(t, err)
		existingTargetInfo, err := os.Stat(existingTarget)
		require.NoError(t, err)
		require.True(t, os.SameFile(existingSourceInfo, existingTargetInfo), "a pre-existing valid link must remain")
		contents, err := os.ReadFile(conflictingTarget)
		require.NoError(t, err)
		require.Equal(t, []byte("conflict"), contents, "an unrelated target must never be overwritten")
		newTarget := filepath.Join(targetDir, "Lifecycle.S01E03.1080p.WEB-DL.H.264-RlsGrp.mkv")
		assert.NoFileExists(t, newTarget, "the rejected attempt must remove its link")
		require.NoError(t, os.Remove(conflictingTarget))

		res = f.postJSON(t, "/api/import", f.packPayload())
		require.Equal(t, domain.StatusSuccessfulHardlink.Code(), res.Code)
		require.Equal(t, 1, f.torrentClient.ImportCalls)
		assert.FileExists(t, newTarget, "a retry must recreate the link")
	})

	t.Run("all conflicting targets prevent import", func(t *testing.T) {
		f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, clientEpisodes: 1, threshold: 0})
		require.Equal(t, domain.StatusSuccessfulMatch.Code(), f.postJSON(t, "/api/match", f.packPayload()).Code)

		targetDir := filepath.Join(f.importDir, f.releaseName)
		require.NoError(t, os.MkdirAll(targetDir, 0o755))
		conflictingTarget := filepath.Join(targetDir, "Lifecycle.S01E01.1080p.WEB-DL.H.264-RlsGrp.mkv")
		require.NoError(t, os.WriteFile(conflictingTarget, []byte("conflict"), 0o644))

		res := f.postJSON(t, "/api/import", f.packPayload())
		require.Equal(t, domain.StatusFailedHardlink.Code(), res.Code)
		require.Zero(t, f.torrentClient.ImportCalls)
		contents, err := os.ReadFile(conflictingTarget)
		require.NoError(t, err)
		require.Equal(t, []byte("conflict"), contents)
	})
}

func TestCandidateEndpoint_ReturnsSuccessfulMatchWithoutFileReads(t *testing.T) {
	gin.SetMode(gin.TestMode)

	clientCfg := &domain.Client{Type: "qbittorrent", Import: domain.ImportPolicy{Category: "tv-hd"}}
	torrentClient := &torrentclienttest.Client{
		Torrents: []torrentclient.Torrent{
			{Name: "Candidate.S01E01.1080p.WEB-DL.H.264-RlsGrp", Hash: "ep1"},
		},
	}
	cfg := &fakeConfig{config: domain.Config{Clients: map[string]*domain.Client{"default": clientCfg}}}
	router := gin.New()
	log := logger.New(&domain.Config{LogLevel: "ERROR", Version: "test"})
	inv := newTestInventory(torrentClient)
	newWebhookHandler(log, cfg, inv, seasonpack.New(log, inv), &notifier{tasks: newTaskGroup()}).Routes(router.Group("/api"))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/candidate", bytes.NewBufferString(`{"name":"Candidate.S01.1080p.WEB-DL.H.264-RlsGrp","clientname":"default"}`))
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	router.ServeHTTP(res, req)

	require.Equal(t, domain.StatusSuccessfulMatch.Code(), res.Code)
	require.Zero(t, torrentClient.FileCalls)
}

func TestEndpoints_LogNoClientSecretOnConnectionFailure(t *testing.T) {
	for _, failure := range newClientFailures(t) {
		t.Run(failure.name, func(t *testing.T) {
			for _, endpoint := range []struct{ path, message string }{
				{path: "/api/candidate", message: "error checking season pack candidate"},
				{path: "/api/match", message: "error matching season pack"},
				{path: "/api/import", message: "error importing season pack"},
			} {
				t.Run(endpoint.path, func(t *testing.T) {
					log := newTraceLogger(t)
					f := newProcessorHTTPFixture(t, fixtureOptions{packEpisodes: 1, log: log})
					f.useClient(t, failure.client)

					res := f.postJSON(t, endpoint.path, f.packPayload())

					require.GreaterOrEqual(t, res.Code, stdhttp.StatusBadRequest, res.Body.String())
					// The handler must log the client error, or the checks below prove nothing.
					event := log.Events(t).Require(t, endpoint.message)
					require.Contains(t, event["error"], "torrent")
					log.AssertNoSecrets(t, failure.secrets)
				})
			}
		})
	}
}

func TestImportEndpoint_LogsEachFailedNotificationDestination(t *testing.T) {
	const gotifyToken = "Asentinelgotify"
	rejected := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		w.WriteHeader(stdhttp.StatusUnauthorized)
		// Quote the Gotify token, which Gotify gets in the query or in a header.
		_, _ = fmt.Fprintf(w, `{"error": "Unauthorized", "errorDescription": "token %s%s", "errorCode": 401}`, r.URL.RawQuery, r.Header.Get("X-Gotify-Key"))
	}))
	t.Cleanup(rejected.Close)
	log := newTraceLogger(t)
	cfg := &fakeConfig{config: domain.Config{Notifications: domain.Notifications{
		NotificationLevel: []string{domain.NotificationLevelMatch},
		Discord:           rejected.URL + "/api/webhooks/123/sentineldiscordtoken",
		Shoutrrr:          []string{"gotify://" + strings.TrimPrefix(rejected.URL, "http://") + "/" + gotifyToken + "?disabletls=yes"},
	}}}
	f := newProcessorHTTPFixture(t, fixtureOptions{
		packEpisodes: 1, clientEpisodes: 1, log: log,
		noti: notification.NewSender(log, cfg),
	})

	res := f.postJSON(t, "/api/import", f.packPayload())

	require.Equal(t, domain.StatusSuccessfulHardlink.Code(), res.Code, res.Body.String())
	require.NoError(t, f.tasks.Wait(t.Context()))
	var failed []string
	for _, event := range log.Events(t) {
		if event["message"] == "error sending notification for 250" {
			failed = append(failed, fmt.Sprint(event["error"]))
		}
	}
	require.Len(t, failed, 2, log.String())
	slices.Sort(failed)
	assert.True(t, strings.HasPrefix(failed[0], "discord: "), failed[0])
	assert.True(t, strings.HasPrefix(failed[1], "shoutrrr[0] (gotify): "), failed[1])
	log.AssertNoSecrets(t, map[string]string{"Discord webhook token": "sentineldiscordtoken", "Gotify token": gotifyToken})
}

func TestImportEndpoint_LogsNoDiscordWebhookToken(t *testing.T) {
	const token = "sentineldiscordwebhooktoken0123456789"
	rejected := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		w.WriteHeader(stdhttp.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message": "Invalid Webhook Token", "code": 50027}`))
	}))
	t.Cleanup(rejected.Close)
	tests := map[string]string{
		"refused connection": newRefusedURL(t) + "/api/webhooks/123/" + token,
		"rejected token":     rejected.URL + "/api/webhooks/123/" + token,
		"invalid URL":        "http://discord.invalid/api/webhooks/123/" + token + "\n",
	}
	for name, webhook := range tests {
		t.Run(name, func(t *testing.T) {
			log := newTraceLogger(t)
			cfg := &fakeConfig{config: domain.Config{Notifications: domain.Notifications{
				Discord:           webhook,
				NotificationLevel: []string{domain.NotificationLevelMatch},
			}}}
			f := newProcessorHTTPFixture(t, fixtureOptions{
				packEpisodes: 1, clientEpisodes: 1, log: log,
				noti: notification.NewSender(log, cfg),
			})

			res := f.postJSON(t, "/api/import", f.packPayload())

			require.Equal(t, domain.StatusSuccessfulHardlink.Code(), res.Code, res.Body.String())
			// The send runs in the task group. Its failure must be logged, or the checks below prove nothing.
			require.NoError(t, f.tasks.Wait(t.Context()))
			log.Events(t).Require(t, "error sending notification for 250")
			log.AssertNoSecrets(t, map[string]string{
				"Discord webhook token":       token,
				"Discord webhook token start": token[:len(token)/2],
				"Discord webhook token end":   token[len(token)/2:],
			})
		})
	}
}
