// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package seasonpack

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/torrentclient/torrentclienttest"
	"github.com/nuxencs/seasonpackarr/internal/torrents"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMatch_RejectsBelowThresholdWithoutSourceFolder(t *testing.T) {
	pack := newPack(t, "FolderNone", 2, 1)
	pack.writeFolderFile(t, 2)
	f := newFixture(pack.client)

	outcome := f.processor.Match(t.Context(), f.client(t, "default", newSmartConfig(1)), pack.name, TorrentBytes(pack.torrent))

	assert.Equal(t, domain.StatusBelowThreshold, outcome.Status)
	assert.Equal(t, &Coverage{Reusable: 1, Total: 2}, outcome.Coverage, "a folder that the client does not name adds nothing")
}

// A file removed or replaced after the scan is dropped at the match with its log line. The coverage rule then decides.
// A symlink is dropped also when its target has the size of the file in the torrent, because a hardlink of a symlink
// links the symlink itself on Linux.
func TestMatch_DropsSourceFolderFileChangedAfterScan(t *testing.T) {
	remove := func(t *testing.T, path string) {
		require.NoError(t, os.Remove(path))
	}
	replaceWithSymlink := func(t *testing.T, path string) {
		target := filepath.Join(t.TempDir(), filepath.Base(path))
		writeEpisode(t, target)
		remove(t, path)
		require.NoError(t, os.Symlink(target, path))
	}
	tests := map[string]struct {
		cfg      domain.Config
		change   func(t *testing.T, path string)
		status   domain.StatusCode
		accepted bool
		reason   string
	}{
		"removed, accepted with no threshold": {
			cfg: newConfig(), change: remove, status: domain.StatusSuccessfulMatch, accepted: true, reason: "missing",
		},
		"removed, rejected below threshold": {
			cfg: newSmartConfig(1), change: remove, status: domain.StatusBelowThreshold, reason: "missing",
		},
		"replaced by a symlink, accepted with no threshold": {
			cfg: newConfig(), change: replaceWithSymlink, status: domain.StatusSuccessfulMatch, accepted: true,
			reason: "not_regular_file",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			pack := newPack(t, "FolderChanged", 2, 0)
			pack.writeFolderFile(t, 1)
			changed := pack.writeFolderFile(t, 2)
			cfg := withSourceFolders(tt.cfg, pack.folder())
			f := newFixture(pack.client)
			f.scanSourceFolders(t, cfg)
			tt.change(t, changed)

			outcome := f.processor.Match(t.Context(), f.client(t, "default", cfg), pack.name, TorrentFetch(func(context.Context) ([]byte, error) {
				return pack.torrent, nil
			}))

			assert.Equal(t, tt.status, outcome.Status)
			assert.Equal(t, tt.accepted, outcome.Err == nil)
			assert.Equal(t, &Coverage{Reusable: 1, Total: 2}, outcome.Coverage)
			dropped := f.log.Events(t).RequireField(t, "client episode file is not reusable", "source", changed)
			assert.Equal(t, tt.reason, dropped["reason"])
			assert.Equal(t, "source_folder", dropped["source_kind"])
		})
	}
}

// Each file of the candidates was removed after the scan. That is no failed file-detail read, so the discovery match
// stops with 445 and not with 468, and it does not fetch the torrent.
func TestMatch_FetchStopsWithNoSourceWhenSourceFolderFilesAreGone(t *testing.T) {
	pack := newPack(t, "FolderGone", 1, 0)
	path := pack.writeFolderFile(t, 1)
	cfg := withSourceFolders(newConfig(), pack.folder())
	f := newFixture(pack.client)
	f.scanSourceFolders(t, cfg)
	require.NoError(t, os.Remove(path))
	fetched := false

	outcome := f.processor.Match(t.Context(), f.client(t, "default", cfg), pack.name, TorrentFetch(func(context.Context) ([]byte, error) {
		fetched = true
		return pack.torrent, nil
	}))

	assert.ErrorIs(t, outcome.Err, ErrNoSourceOnDisk)
	assert.Equal(t, domain.StatusFailedMatchToTorrentEps, outcome.Status)
	assert.False(t, fetched)
}

// A file of a source folder is a source on disk for the discovery match.
func TestMatch_FetchesTorrentForSourceFolderFile(t *testing.T) {
	pack := newPack(t, "FolderFetch", 1, 0)
	pack.writeFolderFile(t, 1)
	cfg := withSourceFolders(newConfig(), pack.folder())
	f := newFixture(pack.client)
	f.scanSourceFolders(t, cfg)

	outcome := f.processor.Match(t.Context(), f.client(t, "default", cfg), pack.name, TorrentFetch(func(context.Context) ([]byte, error) {
		return pack.torrent, nil
	}))

	require.NoError(t, outcome.Err)
	assert.Equal(t, &Coverage{Reusable: 1, Total: 1}, outcome.Coverage)
	assert.Zero(t, pack.client.FileBatchCalls, "a client with no torrent candidate needs no file-detail read")
}

// matchFolderFile scans a source folder that holds one file with fileName, and matches the pack with two episodes.
func matchFolderFile(t *testing.T, packName, fileName string, cfg domain.Config) Outcome {
	t.Helper()
	return matchFolderFiles(t, packName, 2, cfg, fileName)
}

// matchFolderFiles scans a source folder that holds a file for each of fileNames, and matches the pack with episodes.
func matchFolderFiles(t *testing.T, packName string, episodes int, cfg domain.Config, fileNames ...string) Outcome {
	t.Helper()
	torrentBytes, err := torrents.TorrentFromRls(packName, episodes)
	require.NoError(t, err)
	folder := t.TempDir()
	for _, fileName := range fileNames {
		path := filepath.Join(folder, "Show", "Season 01", fileName)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeEpisode(t, path)
	}
	cfg = withSourceFolders(cfg, folder)
	f := newFixture(&torrentclienttest.Client{ImportRoot: t.TempDir()})
	f.scanSourceFolders(t, cfg)

	return f.processor.Match(t.Context(), f.client(t, "default", cfg), packName, TorrentBytes(torrentBytes))
}

// Sonarr writes the quality WEBDL for a scene WEB release, and HDR10 from the media info where the scene pack says HDR.
// docs/CONFIGURATION.md#sources-and-hdr-formats-in-file-names tells the user to set simplifyWebCompare and
// simplifyHdrCompare for this reason.
func TestMatch_SourceFolderTRaSHNameOfSceneWEBRelease(t *testing.T) {
	tests := []struct {
		name     string
		pack     string
		file     string
		simplify bool
		want     domain.StatusCode
	}{
		{
			name:     "1080p",
			pack:     "The.Bear.S03.1080p.WEB.h264-SuccessfulCrab",
			file:     "The Bear (2022) - S03E01 - Tomorrow [WEBDL-1080p][EAC3 5.1][h264]-SuccessfulCrab.mkv",
			simplify: true,
			want:     domain.StatusSuccessfulMatch,
		},
		{
			name:     "2160p HDR",
			pack:     "The.Bear.S03.2160p.WEB.H265.HDR-SuccessfulCrab",
			file:     "The Bear (2022) - S03E01 - Tomorrow [WEBDL-2160p][HDR10][EAC3 5.1][h265]-SuccessfulCrab.mkv",
			simplify: true,
			want:     domain.StatusSuccessfulMatch,
		},
		{
			name: "no simplify settings",
			pack: "The.Bear.S03.1080p.WEB.h264-SuccessfulCrab",
			file: "The Bear (2022) - S03E01 - Tomorrow [WEBDL-1080p][EAC3 5.1][h264]-SuccessfulCrab.mkv",
			want: domain.StatusNoMatches,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newConfig()
			cfg.FuzzyMatching.SkipYearCompare = true
			cfg.FuzzyMatching.SimplifyWebCompare = tt.simplify
			cfg.FuzzyMatching.SimplifyHdrCompare = tt.simplify

			outcome := matchFolderFile(t, tt.pack, tt.file, cfg)

			assert.Equal(t, tt.want, outcome.Status, "error: %v", outcome.Err)
		})
	}
}

// Sonarr writes the series title with "&" (Will & Grace, Law & Order), and scene names spell it "and".
func TestMatch_SourceFolderAmpersandTitle(t *testing.T) {
	cfg := newConfig()
	cfg.FuzzyMatching.SkipYearCompare = true
	cfg.FuzzyMatching.SimplifyWebCompare = true

	outcome := matchFolderFile(t,
		"Will.and.Grace.S11.1080p.AMZN.WEB-DL.DDP5.1.H.264-NTb",
		"Will & Grace (1998) - S11E01 - Title [AMZN WEBDL-1080p][EAC3 5.1][h264]-NTb.mkv",
		cfg,
	)

	assert.Equal(t, domain.StatusSuccessfulMatch, outcome.Status, "error: %v", outcome.Err)
	assert.Equal(t, &Coverage{Reusable: 1, Total: 2}, outcome.Coverage)
}

// Sonarr writes a country tag as "(US)" or "(UK)" after the series title. The file does not join the scene pack of
// another country, and it joins a scene pack with no tag, which often has a year in its place.
func TestMatch_SourceFolderCountryTag(t *testing.T) {
	tests := []struct {
		name string
		pack string
		file string
		want domain.StatusCode
	}{
		{
			name: "US file, US pack",
			pack: "The.Office.US.S01.1080p.BluRay.x264-ROVERS",
			file: "The Office (US) (2005) - S01E01 - Pilot [Bluray-1080p][DTS 5.1][x264]-ROVERS.mkv",
			want: domain.StatusSuccessfulMatch,
		},
		{
			name: "UK file, UK pack",
			pack: "The.Office.UK.S01.1080p.BluRay.x264-ROVERS",
			file: "The Office (UK) (2001) - S01E01 - Downsize [Bluray-1080p][DTS 2.0][x264]-ROVERS.mkv",
			want: domain.StatusSuccessfulMatch,
		},
		{
			name: "US file, UK pack",
			pack: "The.Office.UK.S01.1080p.BluRay.x264-ROVERS",
			file: "The Office (US) (2005) - S01E01 - Pilot [Bluray-1080p][DTS 5.1][x264]-ROVERS.mkv",
			want: domain.StatusNoMatches,
		},
		{
			name: "US file, pack with a year and no tag",
			pack: "House.of.Cards.2013.S01.1080p.BluRay.x264-ROVERS",
			file: "House of Cards (US) (2013) - S01E01 - Chapter 1 [Bluray-1080p][DTS 5.1][x264]-ROVERS.mkv",
			want: domain.StatusSuccessfulMatch,
		},
		{
			name: "file with no tag, US pack",
			pack: "Ghosts.US.S01.1080p.WEB.h264-SYNCOPY",
			file: "Ghosts (2021) - S01E01 - Pilot [WEB-1080p][EAC3 5.1][h264]-SYNCOPY.mkv",
			want: domain.StatusSuccessfulMatch,
		},
		{
			name: "no tag on both sides",
			pack: "Shameless.S01.1080p.BluRay.x264-ROVERS",
			file: "Shameless (2011) - S01E01 - Pilot [Bluray-1080p][DTS 5.1][x264]-ROVERS.mkv",
			want: domain.StatusSuccessfulMatch,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newConfig()
			cfg.FuzzyMatching.SkipYearCompare = true

			outcome := matchFolderFile(t, tt.pack, tt.file, cfg)

			assert.Equal(t, tt.want, outcome.Status, "error: %v", outcome.Err)
		})
	}
}

// A library with the US show, the UK show, and a name with no country tag. The files all have the size of the files in
// the torrent, so only the country check keeps the file of the other show out.
func TestMatch_SourceFolderCountryTagsInOneLibrary(t *testing.T) {
	files := []string{
		"The.Office.US.S01E01.1080p.BluRay.x264-ROVERS.mkv",
		"The.Office.UK.S01E02.1080p.BluRay.x264-ROVERS.mkv",
		"The.Office.S01E03.1080p.BluRay.x264-ROVERS.mkv",
	}
	tests := []struct {
		name string
		pack string
		want *Coverage
	}{
		{name: "US pack", pack: "The.Office.US.S01.1080p.BluRay.x264-ROVERS", want: &Coverage{Reusable: 2, Total: 3}},
		{name: "UK pack", pack: "The.Office.UK.S01.1080p.BluRay.x264-ROVERS", want: &Coverage{Reusable: 2, Total: 3}},
		{name: "pack with no tag", pack: "The.Office.S01.1080p.BluRay.x264-ROVERS", want: &Coverage{Reusable: 3, Total: 3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outcome := matchFolderFiles(t, tt.pack, 3, newConfig(), files...)

			require.NoError(t, outcome.Err)
			assert.Equal(t, tt.want, outcome.Coverage)
		})
	}
}
