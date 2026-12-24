// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package seasonpack

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/inventory"
	"github.com/nuxencs/seasonpackarr/internal/placement"
	"github.com/nuxencs/seasonpackarr/internal/release"
	"github.com/nuxencs/seasonpackarr/internal/torrentclient"
	"github.com/nuxencs/seasonpackarr/internal/torrents"

	"github.com/rs/zerolog"
)

// importPlan is the result of an accepted match. Only buildPlan makes one, so
// each plan passed the coverage rule when it was built.
type importPlan struct {
	torrentBytes []byte
	hashes       torrents.Hashes
	info         torrents.Info
	links        []placement.PlannedLink
	// folderSources holds the link sources that are files of a source folder, for the log lines of the import.
	folderSources map[string]struct{}
	totalEps      int
}

func (plan importPlan) coverage() Coverage {
	return Coverage{Reusable: len(plan.links), Total: plan.totalEps}
}

// Match checks the torrent against the client episode files on disk. It has no
// filesystem or client side effects. An accepted match keeps its import plan
// for the import. A rejection has the coverage when the torrent episodes were
// matched, and keeps no plan.
func (p *Processor) Match(ctx context.Context, client *inventory.Client, releaseName string, torrent Torrent) Outcome {
	c := p.newCall(client, releaseName)
	c.log.Info().Msgf("using %s client", client.Name())

	plan, unmatched, outcome := c.buildPlan(ctx, torrent)
	if outcome.Coverage != nil {
		c.logCoverage(*outcome.Coverage, unmatched)
	}
	if outcome.Err != nil {
		return outcome
	}

	p.plans.store(c.planScope(), plan)

	return outcome
}

func (c *call) logCoverage(coverage Coverage, unmatchedEpisodes []release.EpisodeUnmatched) {
	for _, unmatched := range unmatchedEpisodes {
		event := c.log.Info().
			Str("torrent_path", unmatched.TorrentPath).
			Str("reason", string(unmatched.Reason))
		if unmatched.ClosestClientPath != "" {
			event = event.Str("closest_client_path", unmatched.ClosestClientPath)
		}
		if len(unmatched.Mismatches) > 0 {
			mismatches := make([]map[string]any, len(unmatched.Mismatches))
			for index, mismatch := range unmatched.Mismatches {
				mismatches[index] = map[string]any{
					"field": string(mismatch.Field),
					"want":  mismatch.Want,
					"got":   mismatch.Got,
				}
			}
			event = event.Interface("mismatches", mismatches)
		}
		event.Msg("torrent episode is not reusable")
	}

	summary := c.log.Info().
		Int("reusable_episodes", coverage.Reusable).
		Int("total_episodes", coverage.Total).
		Int("unmatched_episodes", len(unmatchedEpisodes)).
		Float32("coverage_percent", coverage.percent()*100)
	if c.cfg.SmartMode {
		summary = summary.Float32("threshold_percent", c.cfg.SmartModeThreshold*100)
	}
	summary.Msg("season pack import plan built")
}

// buildPlan runs the candidate check, matches the torrent episodes to the
// client episode files on disk, and applies the coverage rule. Only an accepted
// season pack gets a plan. The unmatched episodes are for the log of the match.
func (c *call) buildPlan(ctx context.Context, torrent Torrent) (importPlan, []release.EpisodeUnmatched, Outcome) {
	if torrent.fetch == nil && len(torrent.bytes) == 0 {
		return importPlan{}, nil, outcomeOf(domain.StatusTorrentBytesError)
	}

	candidates, outcome := c.findCandidates(ctx)
	if outcome.Err != nil {
		return importPlan{}, nil, outcome
	}

	var (
		parsed  parsedTorrent
		sources []release.EpisodeFile
		missing int
	)
	if torrent.fetch == nil {
		if parsed, outcome = parseTorrent(torrent.bytes); outcome.Err != nil {
			return importPlan{}, nil, outcome
		}
		// readSources logged each failed read. See TorrentBytes for the reason to continue.
		sources, missing, _ = c.readSources(ctx, candidates)
	} else if sources, parsed, outcome = c.fetchTorrent(ctx, candidates, torrent.fetch); outcome.Err != nil {
		return importPlan{}, nil, outcome
	}

	folderFiles := make(map[string]struct{})
	for _, candidate := range candidates {
		if candidate.IsFile() {
			folderFiles[candidate.File] = struct{}{}
		}
	}
	matchResult := release.NewEpisodeMatcher(parsed.episodes).Match(sources)
	links := make([]placement.PlannedLink, 0, len(matchResult.Matches))
	var folderSources map[string]struct{}
	for _, match := range matchResult.Matches {
		links = append(links, placement.PlannedLink{
			Source:      match.ClientPath,
			TorrentPath: match.TorrentPath,
		})
		// A torrent file at the path of a folder file is the same file, so the kind of the path does not matter.
		if _, ok := folderFiles[match.ClientPath]; ok {
			if folderSources == nil {
				folderSources = make(map[string]struct{})
			}
			folderSources[match.ClientPath] = struct{}{}
		}
	}

	plan := importPlan{
		torrentBytes:  parsed.bytes,
		hashes:        parsed.hashes,
		info:          parsed.info,
		links:         links,
		folderSources: folderSources,
		totalEps:      len(parsed.episodes),
	}
	coverage := plan.coverage()
	switch {
	case missing > 0 && missing == len(candidates):
		// The stat call of each client file failed. Most often seasonpackarr does not see the client paths.
		return importPlan{}, matchResult.Unmatched, outcomeOfError(domain.StatusFailedMatchToTorrentEps, errNoSourceOnDiskHint).withCoverage(coverage)
	case len(links) == 0:
		return importPlan{}, matchResult.Unmatched, outcomeOf(domain.StatusFailedMatchToTorrentEps).withCoverage(coverage)
	case !coverage.meetsThreshold(c.cfg):
		return importPlan{}, matchResult.Unmatched, outcomeOf(domain.StatusBelowThreshold).withCoverage(coverage)
	}
	return plan, matchResult.Unmatched, Outcome{Status: domain.StatusSuccessfulMatch}.withCoverage(coverage)
}

// fetchTorrent reads the client episode files, then gets the torrent with
// fetch. See TorrentFetch for the two stops before the fetch.
func (c *call) fetchTorrent(ctx context.Context, candidates []inventory.Entry, fetch FetchFunc) ([]release.EpisodeFile, parsedTorrent, Outcome) {
	sources, _, err := c.readSources(ctx, candidates)
	if err != nil {
		return nil, parsedTorrent{}, Outcome{
			Status: domain.StatusGetTorrentsError,
			Err:    fmt.Errorf("%w: %w", ErrFileDetailRead, err),
		}
	}
	if len(sources) == 0 {
		return nil, parsedTorrent{}, Outcome{Status: domain.StatusFailedMatchToTorrentEps, Err: ErrNoSourceOnDisk}
	}

	data, err := fetch(ctx)
	if err != nil {
		return nil, parsedTorrent{}, outcomeOfError(domain.StatusTorrentBytesError, err)
	}
	if len(data) == 0 {
		return nil, parsedTorrent{}, outcomeOf(domain.StatusTorrentBytesError)
	}

	parsed, outcome := parseTorrent(data)
	return sources, parsed, outcome
}

// parsedTorrent is a torrent with the episodes that count for the coverage.
type parsedTorrent struct {
	bytes    []byte
	hashes   torrents.Hashes
	info     torrents.Info
	episodes []release.EpisodeFile
}

func parseTorrent(data []byte) (parsedTorrent, Outcome) {
	torrentInfo, hashes, err := torrents.Parse(data)
	if err != nil {
		return parsedTorrent{}, outcomeOfError(domain.StatusParseTorrentInfoError, err)
	}

	torrentEps, err := torrentInfo.Episodes()
	if err != nil {
		return parsedTorrent{}, outcomeOfError(domain.StatusGetEpisodesError, err)
	}
	eligibleEps := make([]release.EpisodeFile, 0, len(torrentEps))
	for _, torrentEp := range torrentEps {
		if episode, ok := release.ParseEpisodeFile(torrentEp.Path, torrentEp.Size); ok {
			eligibleEps = append(eligibleEps, episode)
		}
	}
	if len(eligibleEps) == 0 {
		return parsedTorrent{}, outcomeOf(domain.StatusFailedMatchToTorrentEps)
	}

	return parsedTorrent{bytes: data, hashes: hashes, info: torrentInfo, episodes: eligibleEps}, Outcome{Status: domain.StatusSuccessfulMatch}
}

// readSources reads the episode files of each candidate and keeps the files that are on disk. The torrent sources come
// before the file sources, because the episode matcher keeps the first source of a target, so a torrent wins over a
// file of a source folder. missing counts the candidates for which the stat call of each episode file failed. The error
// holds each failed file-detail read. A file that is not on disk is no error.
func (c *call) readSources(ctx context.Context, candidates []inventory.Entry) (sources []release.EpisodeFile, missing int, err error) {
	var torrentCandidates, fileCandidates []inventory.Entry
	for _, candidate := range candidates {
		if candidate.IsFile() {
			fileCandidates = append(fileCandidates, candidate)
		} else {
			torrentCandidates = append(torrentCandidates, candidate)
		}
	}

	sources, missing, err = c.readTorrentSources(ctx, torrentCandidates)
	for _, candidate := range fileCandidates {
		source, ok, reason := c.sourceFolderFile(candidate.File)
		switch {
		case ok:
			sources = append(sources, source)
		case reason == reasonMissing:
			missing++
		}
	}
	return sources, missing, err
}

// readTorrentSources reads the episode files of each torrent candidate from the client and keeps the files that are on
// disk. missing counts the candidates for which the stat call of each episode file failed. It makes no client call when
// there is no torrent candidate.
func (c *call) readTorrentSources(ctx context.Context, candidates []inventory.Entry) ([]release.EpisodeFile, int, error) {
	if len(candidates) == 0 {
		return nil, 0, nil
	}
	var missing int
	var failures []error
	hashes := make([]string, len(candidates))
	for index, candidate := range candidates {
		hashes[index] = candidate.Torrent.Hash
	}

	results := c.client.Adapter().GetFiles(ctx, hashes)
	episodes := make([]release.EpisodeFile, 0, len(results))
	for index, candidate := range candidates {
		if index >= len(results) {
			failures = append(failures, errors.New("torrent client omitted a file result"))
			c.log.Error().Msgf("torrent client omitted file result for %s", candidate.Torrent.Name)
			continue
		}

		result := results[index]
		if !strings.EqualFold(result.Hash, candidate.Torrent.Hash) {
			failures = append(failures, errors.New("torrent client returned an out-of-order file result"))
			c.log.Error().Msgf("torrent client returned out-of-order file result for %s", candidate.Torrent.Name)
			continue
		}
		if result.Err != nil {
			failures = append(failures, result.Err)
			c.log.Error().Err(result.Err).Msgf("error getting file info: %s", candidate.Torrent.Name)
			continue
		}

		torrentEpisodes, err := episodeFilesFromFiles(result.Files, result.SavePath)
		if err != nil {
			c.log.Error().Err(err).Msgf("error getting file info: %s", candidate.Torrent.Name)
			continue
		}
		var missingFiles int
		for _, episode := range torrentEpisodes {
			switch c.onDisk(episode) {
			case "":
				episodes = append(episodes, episode)
			case reasonMissing:
				missingFiles++
			}
		}
		if missingFiles == len(torrentEpisodes) {
			missing++
		}
	}
	return episodes, missing, errors.Join(failures...)
}

// onDisk returns no reason when source is a regular file with the declared
// size, and logs the reason when it is not. The inventory has no download state, so a
// running episode download is a normal cause. The check does not prove that the
// download is complete: a file that the client preallocated to its full size
// passes. The torrent client still verifies the linked data during the import.
func (c *call) onDisk(source release.EpisodeFile) notReusableReason {
	info, err := os.Stat(source.Path())
	if err == nil && info.Mode().IsRegular() && info.Size() == source.Size() {
		return ""
	}
	return logNotReusable(c.log.Info(), source.Path(), info, err, source.Size())
}

// sourceFolderFile reads the file of a source folder with one stat call. The file is a source only when it is a
// regular file, and its size is the size on disk. The call does not follow a symlink, because the scan follows none
// below a source folder, and a hardlink of a symlink links the symlink itself on Linux. The reason is set only for a
// file that the stat call drops.
func (c *call) sourceFolderFile(path string) (release.EpisodeFile, bool, notReusableReason) {
	info, err := os.Lstat(path)
	if err == nil && info.Mode().IsRegular() {
		// The scan accepted the name with the same rule (release.ParseEpisodeName), so the parse cannot fail here.
		source, ok := release.ParseEpisodeFile(path, info.Size())
		return source, ok, ""
	}
	return release.EpisodeFile{}, false, logNotReusable(markSourceFolder(c.log.Info()), path, info, err, 0)
}

// notReusableReason is the "reason" of the log line "client episode file is not reusable".
type notReusableReason string

const (
	reasonMissing        notReusableReason = "missing"
	reasonNotRegularFile notReusableReason = "not_regular_file"
	reasonSizeMismatch   notReusableReason = "size_mismatch"
)

// logNotReusable logs why the episode file at path is not reusable and returns the reason. info and err are the
// result of its stat call.
func logNotReusable(event *zerolog.Event, path string, info fs.FileInfo, err error, wantSize int64) notReusableReason {
	var reason notReusableReason
	event = event.Str("source", path)
	switch {
	case err != nil:
		reason = reasonMissing
		// Another stat error, such as a denied permission, needs its own text.
		if !errors.Is(err, fs.ErrNotExist) {
			event = event.Err(err)
		}
	case !info.Mode().IsRegular():
		reason = reasonNotRegularFile
	default:
		reason = reasonSizeMismatch
		event = event.Int64("want_size", wantSize).Int64("got_size", info.Size())
	}
	event.Str("reason", string(reason)).Msg("client episode file is not reusable")
	return reason
}

// episodeFilesFromFiles returns each episode file of a torrent. A torrent that holds more than one episode, such as a
// premiere bundle, supplies all of them. It fails when the torrent has no episode file with a size.
func episodeFilesFromFiles(files []torrentclient.File, savePath string) ([]release.EpisodeFile, error) {
	var episodes []release.EpisodeFile
	var sawEmpty bool
	for _, f := range files {
		episode, ok := release.ParseEpisodeFile(filepath.Join(savePath, f.Name), f.Size)
		if !ok {
			continue
		}
		if f.Size == 0 {
			sawEmpty = true
			continue
		}
		episodes = append(episodes, episode)
	}
	if len(episodes) > 0 {
		return episodes, nil
	}
	if sawEmpty {
		return nil, errors.New("file size is empty")
	}
	return nil, errors.New("file name is empty")
}
