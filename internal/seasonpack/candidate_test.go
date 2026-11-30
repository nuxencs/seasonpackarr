// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package seasonpack

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/torrentclient"
	"github.com/nuxencs/seasonpackarr/internal/torrentclient/torrentclienttest"
	"github.com/nuxencs/seasonpackarr/internal/torrents"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCandidate_UsesTorrentSummariesOnly(t *testing.T) {
	torrentClient := &torrentclienttest.Client{
		Torrents: []torrentclient.Torrent{
			{Name: "Candidate.S01E01.1080p.WEB-DL.H.264-RlsGrp", Hash: "ep1"},
		},
		SavePath: "/data/tv",
		FilesByHash: map[string][]torrentclient.File{
			"ep1": {{Name: "Candidate.S01E01.1080p.WEB-DL.H.264-RlsGrp.mkv", Size: 1}},
		},
	}
	f := newFixture(torrentClient)

	outcome := f.processor.Candidate(t.Context(), f.defaultClient(t), "Candidate.S01.1080p.WEB-DL.H.264-RlsGrp")

	require.NoError(t, outcome.Err)
	require.Equal(t, domain.StatusSuccessfulMatch, outcome.Status)
	require.Equal(t, Accepted, outcome.Class())
	require.Nil(t, outcome.Coverage, "the candidate check reads no torrent")
	require.Equal(t, 1, torrentClient.TorrentCalls)
	require.Zero(t, torrentClient.FileCalls, "candidate evaluation must not request torrent file details")
}

func TestCandidate_PropagatesCancellation(t *testing.T) {
	torrentClient := &torrentclienttest.Client{
		GetTorrentsFunc: func(ctx context.Context) ([]torrentclient.Torrent, error) {
			return nil, ctx.Err()
		},
	}
	f := newFixture(torrentClient)
	client := f.defaultClient(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	outcome := f.processor.Candidate(ctx, client, "Candidate.S01.1080p.WEB-DL.H.264-RlsGrp")

	require.ErrorIs(t, outcome.Err, context.Canceled)
	require.Equal(t, domain.StatusGetTorrentsError, outcome.Status)
	require.Equal(t, Failed, outcome.Class())
}

func TestCandidate_ReturnsStatusOfEachRejection(t *testing.T) {
	const episode = "Candidate.S01E01.1080p.WEB-DL.H.264-RlsGrp"
	tests := []struct {
		name     string
		release  string
		torrents []string
		want     domain.StatusCode
		class    Class
	}{
		{
			name:     "no matches for another title",
			release:  "Other.S01.1080p.WEB-DL.H.264-RlsGrp",
			torrents: []string{episode},
			want:     domain.StatusNoMatches,
			class:    Rejected,
		},
		{
			name:     "no matches for another release group",
			release:  "Candidate.S01.1080p.WEB-DL.H.264-OtherGrp",
			torrents: []string{episode},
			want:     domain.StatusNoMatches,
			class:    Rejected,
		},
		{
			name:     "already in client",
			release:  "Candidate.S01.1080p.WEB-DL.H.264-RlsGrp",
			torrents: []string{episode, "Candidate.S01.1080p.WEB-DL.H.264-RlsGrp"},
			want:     domain.StatusAlreadyInClient,
			class:    Rejected,
		},
		{
			name:    "season pack with no torrent of its season",
			release: "Candidate.S01.1080p.WEB-DL.H.264-RlsGrp",
			want:    domain.StatusNoMatches,
			class:   Rejected,
		},
		{
			name:     "not a season pack with a torrent of its season",
			release:  "Candidate.S01E02.1080p.WEB-DL.H.264-RlsGrp.mkv",
			torrents: []string{episode},
			want:     domain.StatusNotASeasonPack,
			class:    Rejected,
		},
		{
			name:     "not a season pack with no torrent of its season",
			release:  "Candidate.S02E01.1080p.WEB-DL.H.264-RlsGrp",
			torrents: []string{episode},
			want:     domain.StatusNotASeasonPack,
			class:    Rejected,
		},
		{
			name:     "empty release name",
			torrents: []string{episode},
			want:     domain.StatusAnnounceNameError,
			class:    Failed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			torrentClient := &torrentclienttest.Client{}
			for _, name := range tt.torrents {
				torrentClient.Torrents = append(torrentClient.Torrents, torrentclient.Torrent{Name: name, Hash: name})
			}
			f := newFixture(torrentClient)

			outcome := f.processor.Candidate(t.Context(), f.defaultClient(t), tt.release)

			assert.Equal(t, tt.want, outcome.Status)
			assert.EqualError(t, outcome.Err, tt.want.String())
			assert.Equal(t, tt.class, outcome.Class())
			assert.Zero(t, torrentClient.FileCalls)
		})
	}
}

// An S01E00 episode torrent has the episode number of the season pack, but it does not prove that the client has the
// pack, so it is a candidate and gives no 210.
func TestCandidate_EpisodeZeroTorrentIsCandidate(t *testing.T) {
	const episode = "Candidate.S01E00.1080p.WEB-DL.H.264-RlsGrp"
	f := newFixture(&torrentclienttest.Client{Torrents: []torrentclient.Torrent{{Name: episode, Hash: "ep0"}}})

	outcome := f.processor.Candidate(t.Context(), f.defaultClient(t), "Candidate.S01.1080p.WEB-DL.H.264-RlsGrp")

	require.NoError(t, outcome.Err)
	assert.Equal(t, domain.StatusSuccessfulMatch, outcome.Status)
	f.log.Events(t).RequireField(t, "client release passed candidate gate", "client_release", episode)
}

func TestCandidate_ReadsClientBeforeSeasonPackCheck(t *testing.T) {
	// `setup filter` sends a single-episode sample and needs 468 to find a client that seasonpackarr cannot read.
	torrentClient := &torrentclienttest.Client{TorrentsErr: errors.New("client offline")}
	f := newFixture(torrentClient)

	outcome := f.processor.Candidate(t.Context(), f.defaultClient(t), "Candidate.S01E01.1080p.WEB-DL.H.264-RlsGrp")

	assert.Equal(t, domain.StatusGetTorrentsError, outcome.Status)
	assert.ErrorContains(t, outcome.Err, "client offline")
	assert.Equal(t, Failed, outcome.Class())
}

func TestCandidate_LogsEachIncompatibleProperty(t *testing.T) {
	tests := []struct {
		name   string
		pack   string
		client string
		field  string
		want   any
		got    any
	}{
		{name: "resolution", pack: "Show.S01.1080p.WEB-DL.H.264-GRP", client: "Show.S01E01.2160p.WEB-DL.H.264-GRP", field: "resolution", want: "1080p", got: "2160p"},
		{name: "source", pack: "Show.S01.1080p.WEB-DL.H.264-GRP", client: "Show.S01E01.1080p.BluRay.H.264-GRP", field: "source", want: "WEB-DL", got: "BluRay"},
		{name: "release group", pack: "Show.S01.1080p.WEB-DL.H.264-GRP", client: "Show.S01E01.1080p.WEB-DL.H.264-OTHER", field: "release_group", want: "GRP", got: "OTHER"},
		{name: "cut", pack: "Show.S01.Uncut.1080p.WEB-DL.H.264-GRP", client: "Show.S01E01.1080p.WEB-DL.H.264-GRP", field: "cut", want: []any{"Uncut"}, got: nil},
		{name: "edition", pack: "Show.S01.1080p.WEB-DL.H.264-GRP", client: "Show.S01E01.Special.Edition.1080p.WEB-DL.H.264-GRP", field: "edition", want: nil, got: []any{"Special.Edition"}},
		{name: "repack status", pack: "Show.S01.1080p.WEB-DL.H.264-GRP", client: "Show.S01E01.REPACK.1080p.WEB-DL.H.264-GRP", field: "repack_status", want: nil, got: []any{"REPACK"}},
		{name: "HDR", pack: "Show.S01.1080p.WEB-DL.HDR.H.265-GRP", client: "Show.S01E01.1080p.WEB-DL.H.265-GRP", field: "hdr", want: []any{"HDR"}, got: nil},
		{name: "streaming service", pack: "Show.S01.1080p.AMZN.WEB-DL.H.264-GRP", client: "Show.S01E01.1080p.NF.WEB-DL.H.264-GRP", field: "streaming_service", want: "AMZN", got: "NF"},
		{name: "subtitle", pack: "Show.S01.1080p.WEB-DL.H.264-GRP", client: "Show.S01.Part.1.1080p.WEB-DL.H.264-GRP", field: "subtitle", want: "", got: "Part 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(&torrentclienttest.Client{Torrents: []torrentclient.Torrent{{Name: tt.client, Hash: "ep1"}}})

			outcome := f.processor.Candidate(t.Context(), f.defaultClient(t), tt.pack)

			require.Equal(t, domain.StatusNoMatches, outcome.Status)
			mismatch := f.log.Events(t).Require(t, "client release is not compatible")
			assert.Equal(t, "compatibility_mismatch", mismatch["reason"])
			assert.Equal(t, tt.field, mismatch["field"])
			assert.Equal(t, tt.want, mismatch["want"])
			assert.Equal(t, tt.got, mismatch["got"])
			assert.Equal(t, tt.client, mismatch["client_release"])
		})
	}
}

// A split season (Netflix "Part 1", "Vol. 1") is a smaller season pack than the full season or the next part. The
// client does not have the announced pack, so the candidate check gives no 210, and the part is no candidate.
func TestCandidate_PartialSeasonPackIsNotTheAnnouncedPack(t *testing.T) {
	tests := []struct {
		name     string
		client   string
		announce string
		want     domain.StatusCode
	}{
		{
			name:     "part 1 in client, part 2 announced",
			client:   "Cobra.Kai.S06.Part.1.1080p.NF.WEB-DL.DDP5.1.H.264-FLUX",
			announce: "Cobra.Kai.S06.Part.2.1080p.NF.WEB-DL.DDP5.1.H.264-FLUX",
			want:     domain.StatusNoMatches,
		},
		{
			name:     "part 1 in client, full season announced",
			client:   "Wednesday.S02.Part.1.1080p.NF.WEB-DL.DDP5.1.Atmos.H.264-FLUX",
			announce: "Wednesday.S02.1080p.NF.WEB-DL.DDP5.1.Atmos.H.264-FLUX",
			want:     domain.StatusNoMatches,
		},
		{
			name:     "vol 1 in client, full season announced",
			client:   "Stranger.Things.S05.Vol.1.1080p.NF.WEB-DL.DDP5.1.Atmos.H.264-FLUX",
			announce: "Stranger.Things.S05.1080p.NF.WEB-DL.DDP5.1.Atmos.H.264-FLUX",
			want:     domain.StatusNoMatches,
		},
		{
			name:     "full season in client, part 1 announced",
			client:   "Wednesday.S02.1080p.NF.WEB-DL.DDP5.1.Atmos.H.264-FLUX",
			announce: "Wednesday.S02.Part.1.1080p.NF.WEB-DL.DDP5.1.Atmos.H.264-FLUX",
			want:     domain.StatusNoMatches,
		},
		{
			name:     "part 1 in client, part 1 announced",
			client:   "Cobra.Kai.S06.Part.1.1080p.NF.WEB-DL.DDP5.1.H.264-FLUX",
			announce: "Cobra.Kai.S06.Part.1.1080p.NF.WEB-DL.DDP5.1.H.264-FLUX",
			want:     domain.StatusAlreadyInClient,
		},
		{
			name:     "episode in client, part 1 announced",
			client:   "Cobra.Kai.S06E01.1080p.NF.WEB-DL.DDP5.1.H.264-FLUX",
			announce: "Cobra.Kai.S06.Part.1.1080p.NF.WEB-DL.DDP5.1.H.264-FLUX",
			want:     domain.StatusSuccessfulMatch,
		},
		{
			name:     "episode with a title in client, full season announced",
			client:   "Stranger.Things.S05E01.Chapter.One.1080p.NF.WEB-DL.DDP5.1.Atmos.H.264-FLUX",
			announce: "Stranger.Things.S05.1080p.NF.WEB-DL.DDP5.1.Atmos.H.264-FLUX",
			want:     domain.StatusSuccessfulMatch,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(&torrentclienttest.Client{Torrents: []torrentclient.Torrent{{Name: tt.client, Hash: "client"}}})

			outcome := f.processor.Candidate(t.Context(), f.defaultClient(t), tt.announce)

			assert.Equal(t, tt.want, outcome.Status, "client %q, announce %q", tt.client, tt.announce)
		})
	}
}

// Two different country tags name two shows: The Office (UK) is not The Office (US). The season pack of one show in the
// client gives no 210 for the season pack of the other show, and its episodes are no candidates. A name with no tag can
// be either show, so it joins a name with a tag, as before country tags were compared.
func TestCandidate_CountryTagSeparatesShows(t *testing.T) {
	tests := []struct {
		name     string
		client   string
		announce string
		want     domain.StatusCode
	}{
		{
			name:     "UK pack in client, US pack announced",
			client:   "The.Office.UK.S01.1080p.BluRay.x264-ROVERS",
			announce: "The.Office.US.S01.1080p.BluRay.x264-ROVERS",
			want:     domain.StatusNoMatches,
		},
		{
			name:     "pack with no tag in client, US pack announced",
			client:   "Ghosts.S04.1080p.WEB.h264-SYNCOPY",
			announce: "Ghosts.US.S04.1080p.WEB.h264-SYNCOPY",
			want:     domain.StatusAlreadyInClient,
		},
		{
			name:     "episode with no tag in client, US pack announced",
			client:   "Ghosts.S04E01.1080p.WEB.h264-SYNCOPY",
			announce: "Ghosts.US.S04.1080p.WEB.h264-SYNCOPY",
			want:     domain.StatusSuccessfulMatch,
		},
		{
			name:     "US episode in client, pack with no tag announced",
			client:   "Ghosts.US.S04E01.1080p.WEB.h264-SYNCOPY",
			announce: "Ghosts.S04.1080p.WEB.h264-SYNCOPY",
			want:     domain.StatusSuccessfulMatch,
		},
		{
			name:     "UK episode in client, US pack announced",
			client:   "The.Traitors.UK.S03E01.1080p.WEB.h264-EDITH",
			announce: "The.Traitors.US.S03.1080p.WEB.h264-EDITH",
			want:     domain.StatusNoMatches,
		},
		{
			name:     "US pack in client, US pack announced",
			client:   "The.Office.US.S01.1080p.BluRay.x264-ROVERS",
			announce: "The.Office.US.S01.1080p.BluRay.x264-ROVERS",
			want:     domain.StatusAlreadyInClient,
		},
		{
			name:     "US episode in client, US pack announced",
			client:   "The.Traitors.US.S03E01.1080p.WEB.h264-EDITH",
			announce: "The.Traitors.US.S03.1080p.WEB.h264-EDITH",
			want:     domain.StatusSuccessfulMatch,
		},
		{
			name:     "episode with no tag in client, pack with no tag announced",
			client:   "Ghosts.S04E01.1080p.WEB.h264-SYNCOPY",
			announce: "Ghosts.S04.1080p.WEB.h264-SYNCOPY",
			want:     domain.StatusSuccessfulMatch,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(&torrentclienttest.Client{Torrents: []torrentclient.Torrent{{Name: tt.client, Hash: "client"}}})

			outcome := f.processor.Candidate(t.Context(), f.defaultClient(t), tt.announce)

			assert.Equal(t, tt.want, outcome.Status, "client %q, announce %q", tt.client, tt.announce)
		})
	}
}

// A client with the US show, the UK show, and a name with no country tag. A pack with a tag gets the name of its own
// show and the name with no tag. A pack with no tag gets each name, because it can be either show.
func TestCandidate_CountryTagsInOneClient(t *testing.T) {
	const (
		us     = "The.Office.US.S01E01.1080p.BluRay.x264-ROVERS"
		uk     = "The.Office.UK.S01E02.1080p.BluRay.x264-ROVERS"
		noTag  = "The.Office.S01E03.1080p.BluRay.x264-ROVERS"
		suffix = ".S01.1080p.BluRay.x264-ROVERS"
	)
	tests := []struct {
		name     string
		announce string
		want     []string
	}{
		{name: "US pack", announce: "The.Office.US" + suffix, want: []string{us, noTag}},
		{name: "UK pack", announce: "The.Office.UK" + suffix, want: []string{uk, noTag}},
		{name: "pack with no tag", announce: "The.Office" + suffix, want: []string{us, uk, noTag}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			torrentClient := &torrentclienttest.Client{}
			for _, name := range []string{us, uk, noTag} {
				torrentClient.Torrents = append(torrentClient.Torrents, torrentclient.Torrent{Name: name, Hash: name})
			}
			f := newFixture(torrentClient)

			outcome := f.processor.Candidate(t.Context(), f.defaultClient(t), tt.announce)

			require.Equal(t, domain.StatusSuccessfulMatch, outcome.Status)
			var candidates []string
			for _, event := range f.log.Events(t) {
				if event["message"] == "client release passed candidate gate" {
					candidates = append(candidates, event["client_release"].(string))
				}
			}
			assert.ElementsMatch(t, tt.want, candidates)
		})
	}
}

func TestInventory_SharedByCandidateAndMatch(t *testing.T) {
	torrentBytes, err := torrents.TorrentFromRls("Inventory.S01.1080p.WEB-DL.H.264-RlsGrp", 1)
	require.NoError(t, err)

	sourceDir := t.TempDir()
	writeEpisode(t, filepath.Join(sourceDir, "Inventory.S01E01.1080p.WEB-DL.H.264-RlsGrp.mkv"))
	torrentClient := &torrentclienttest.Client{
		Torrents: []torrentclient.Torrent{
			{Name: "Inventory.S01E01.1080p.WEB-DL.H.264-RlsGrp", Hash: "ep1"},
		},
		SavePath: sourceDir,
		FilesByHash: map[string][]torrentclient.File{
			"ep1": {{Name: "Inventory.S01E01.1080p.WEB-DL.H.264-RlsGrp.mkv", Size: 1}},
		},
	}
	f := newFixture(torrentClient)

	// Each request has its own handle, as in the webhook handlers.
	outcome := f.processor.Candidate(t.Context(), f.defaultClient(t), "Inventory.S01.1080p.WEB-DL.H.264-RlsGrp")
	require.NoError(t, outcome.Err)
	require.Equal(t, domain.StatusSuccessfulMatch, outcome.Status)

	outcome = f.processor.Match(t.Context(), f.defaultClient(t), "Inventory.S01.1080p.WEB-DL.H.264-RlsGrp", TorrentBytes(torrentBytes))
	require.NoError(t, outcome.Err)
	require.Equal(t, domain.StatusSuccessfulMatch, outcome.Status)
	require.Equal(t, 1, torrentClient.TorrentCalls, "candidate and match must share one inventory snapshot")
}
