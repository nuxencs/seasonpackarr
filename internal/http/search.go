// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/config"
	"github.com/nuxencs/seasonpackarr/internal/discovery"
	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/inventory"
	"github.com/nuxencs/seasonpackarr/internal/logger"
	"github.com/nuxencs/seasonpackarr/internal/release"
	"github.com/nuxencs/seasonpackarr/internal/seasonpack"
	"github.com/nuxencs/seasonpackarr/internal/torrentclient"

	"github.com/autobrr/rls"
	"github.com/gin-gonic/gin"
)

// SearchRequest selects one configured client or all clients when empty.
type SearchRequest struct {
	ClientName string `json:"clientname"`
	DryRun     bool   `json:"dryRun"`
	Verify     bool   `json:"verify"`
	// Limit is the maximum count of search groups that the search queries.
	// Nil means domain.DefaultSearchLimit, and 0 means no cap.
	Limit *int `json:"limit"`
}

type searchOutcome struct {
	ClientName       string `json:"clientname"`
	Title            string `json:"title"`
	IndexerID        int    `json:"indexerId"`
	Status           string `json:"status"`
	Reason           string `json:"reason,omitempty"`
	ReusableEpisodes *int   `json:"reusableEpisodes"`
	TotalEpisodes    *int   `json:"totalEpisodes"`
}

type searchFailure struct {
	ClientName string `json:"clientname,omitempty"`
	Query      string `json:"query,omitempty"`
	IndexerID  int    `json:"indexerId,omitzero"`
	Reason     string `json:"reason"`
}

type searchReport struct {
	RSS                    bool            `json:"-"`
	Verify                 bool            `json:"verify"`
	TorrentDownloads       int             `json:"torrentDownloads"`
	TorrentCacheHits       int             `json:"torrentCacheHits"`
	DryRun                 bool            `json:"dryRun"`
	ScannedTorrents        int             `json:"scannedTorrents"`
	EpisodeTorrents        int             `json:"episodeTorrents"`
	CoveredEpisodeTorrents int             `json:"coveredEpisodeTorrents"`
	ScannedFiles           int             `json:"scannedFiles"`
	EpisodeFiles           int             `json:"episodeFiles"`
	CoveredEpisodeFiles    int             `json:"coveredEpisodeFiles"`
	Groups                 int             `json:"groups"`
	GroupsNotDue           int             `json:"groupsNotDue"`
	GroupsDeferred         int             `json:"groupsDeferred"`
	Limit                  int             `json:"limit"`
	Requests               int             `json:"requests"`
	Outcomes               []searchOutcome `json:"outcomes"`
	Failures               []searchFailure `json:"failures"`
}

type searchRunner struct {
	cfg       config.Provider
	inv       *inventory.Store
	log       logger.Logger
	processor *seasonpack.Processor
	noti      *notifier
	source    *discovery.Source
}

// discoveryRun holds the state of one manual search or RSS poll that is not
// the state of the source: the clients, the selected variants, and the report.
type discoveryRun struct {
	runner  *searchRunner
	source  *discovery.Run
	request SearchRequest
	report  *searchReport
	// clients holds one handle for each client that the run could read. Each
	// handle has the config snapshot of the run, so a config reload during the
	// run changes no matching rule, no import rule, and no adapter.
	clients  map[string]*inventory.Client
	selected map[string][]rls.Release
}

func (r *searchRunner) handler(c *gin.Context) {
	var req *SearchRequest
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || req == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid search request"})
		return
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "search request must contain one JSON object"})
		return
	}
	report, err := r.run(c.Request.Context(), *req)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, discovery.ErrRunActive) {
			status = http.StatusConflict
		} else if errors.Is(err, discovery.ErrDatabase) {
			status = http.StatusInternalServerError
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, report)
}

func (r *searchRunner) run(ctx context.Context, req SearchRequest) (searchReport, error) {
	return r.discover(ctx, req, false)
}

// poll is the scheduler-only entrypoint. RSS always evaluates imports for all clients.
func (r *searchRunner) poll(ctx context.Context) (searchReport, error) {
	return r.discover(ctx, SearchRequest{}, true)
}

func (r *searchRunner) discover(ctx context.Context, req SearchRequest, rss bool) (searchReport, error) {
	report := searchReport{DryRun: req.DryRun, Verify: req.Verify, RSS: rss, Outcomes: []searchOutcome{}, Failures: []searchFailure{}}
	if req.Verify && !req.DryRun {
		return report, errors.New("verify requires dryRun")
	}
	// An RSS poll has no cap, so its report keeps limit 0.
	if !rss {
		report.Limit = domain.DefaultSearchLimit
		if req.Limit != nil {
			report.Limit = *req.Limit
		}
		if report.Limit < 0 {
			return report, errors.New("limit must not be negative")
		}
	}
	snapshot := r.cfg.Snapshot()
	kind := discovery.KindSearch
	if rss {
		kind = discovery.KindRSS
	}
	source, err := r.source.Begin(ctx, snapshot.Search, kind)
	if err != nil {
		return report, err
	}
	defer source.End()
	clients := slices.Sorted(maps.Keys(snapshot.Clients))
	if req.ClientName != "" {
		if _, ok := snapshot.Clients[req.ClientName]; !ok {
			return report, errors.New("search client is not configured")
		}
		clients = []string{req.ClientName}
	}
	started := time.Now()
	defer func() {
		for _, failure := range report.Failures {
			r.log.Warn().Bool("rss", rss).Str("clientname", failure.ClientName).Str("query", failure.Query).Int("indexer_id", failure.IndexerID).Str("reason", failure.Reason).Msg("Prowlarr operation failed")
		}
		for _, outcome := range report.Outcomes {
			r.log.Info().Bool("rss", rss).Str("clientname", outcome.ClientName).Str("release", outcome.Title).Int("indexer_id", outcome.IndexerID).Str("status", outcome.Status).Str("reason", outcome.Reason).Interface("reusable_episodes", outcome.ReusableEpisodes).Interface("total_episodes", outcome.TotalEpisodes).Msg("Prowlarr result")
		}
		r.log.Info().Bool("rss", rss).Bool("dry_run", req.DryRun).Bool("verify", req.Verify).Int("torrent_downloads", report.TorrentDownloads).Int("torrent_cache_hits", report.TorrentCacheHits).Int("covered_episode_torrents", report.CoveredEpisodeTorrents).Int("groups", report.Groups).Int("groups_not_due", report.GroupsNotDue).Int("groups_deferred", report.GroupsDeferred).Int("limit", report.Limit).Int("search_requests", report.Requests).Int("outcomes", len(report.Outcomes)).Int("failures", len(report.Failures)).Int64("duration_ms", time.Since(started).Milliseconds()).Msg("Prowlarr run completed")
	}()

	// An RSS poll uses the last scan, because it runs often and a feed holds few packs.
	if !rss {
		r.inv.ScanSourceFolders(ctx, snapshot)
	}
	handles := make(map[string]*inventory.Client, len(clients))
	groups := make(map[seasonSearchKey]*seasonSearch)
	type refreshKey struct {
		connKey torrentclient.ConnectionKey
		scope   string
	}
	refreshed := make(map[refreshKey]bool, len(clients))
	for _, name := range clients {
		if ctx.Err() != nil {
			break
		}
		client, err := r.inv.Client(ctx, name, snapshot)
		if err != nil {
			report.Failures = append(report.Failures, searchFailure{ClientName: name, Reason: "could not connect to torrent client"})
			continue
		}
		// Search starts from fresh summaries. Exact planning and clients sharing
		// the same connection and scope reuse this scan.
		key := refreshKey{
			connKey: torrentclient.ConnectionKeyOf(*snapshot.Clients[name]),
			scope:   snapshot.Clients[name].Inventory.Key(),
		}
		if !refreshed[key] {
			r.inv.DiscardClient(name)
		}
		clientInventory, err := client.Inventory(ctx)
		if err != nil {
			report.Failures = append(report.Failures, searchFailure{ClientName: name, Reason: "could not read torrent client inventory"})
			continue
		}
		refreshed[key] = true
		handles[name] = client
		for entries := range clientInventory.SeasonGroups() {
			// Each group is one season.
			// Collect packs once so episode-only seasons do not need pairwise scans.
			// Only a torrent is a pack in the client, and it covers a file episode too.
			var packs []release.SeasonPack
			for entry := range entries {
				if entry.IsFile() {
					continue
				}
				if pack, ok := release.NewSeasonPack(entry.Release, snapshot.FuzzyMatching); ok {
					packs = append(packs, pack)
				}
			}
			for entry := range entries {
				scanned, episodes, covered := &report.ScannedTorrents, &report.EpisodeTorrents, &report.CoveredEpisodeTorrents
				if entry.IsFile() {
					scanned, episodes, covered = &report.ScannedFiles, &report.EpisodeFiles, &report.CoveredEpisodeFiles
				}
				*scanned++
				parsed := entry.Release
				// Date-based and ambiguous releases need metadata that this feature does
				// not have. Existing season packs never create search groups.
				if parsed.Type != rls.Episode || parsed.Series <= 0 || parsed.Episode <= 0 || strings.TrimSpace(parsed.Title) == "" {
					continue
				}
				*episodes++
				if slices.ContainsFunc(packs, func(pack release.SeasonPack) bool {
					relation, _ := pack.Compare(parsed)
					return relation == release.Compatible
				}) {
					*covered++
					continue
				}
				// Years affect compatibility, but never the outgoing query identity.
				key := seasonSearchKeyOf(parsed)
				group := groups[key]
				query := discovery.Query{Title: parsed.Title, Season: key.Season}
				if group == nil {
					group = &seasonSearch{query: query, clients: make(map[string]bool)}
					groups[key] = group
				}
				// Stable spelling independent of map and client inventory order.
				if query.Title < group.query.Title {
					group.query.Title = query.Title
				}
				group.clients[name] = true
			}
		}
	}
	report.Groups = len(groups)
	run := discoveryRun{
		runner:   r,
		source:   source,
		request:  req,
		report:   &report,
		clients:  handles,
		selected: make(map[string][]rls.Release),
	}
	// With no groups, the run sends no request to Prowlarr. Plan applies this rule for a search.
	if rss {
		if len(groups) > 0 {
			indexers := source.Indexers(ctx)
			// Do not consume listings for clients absent from this inventory scan.
			if len(handles) != len(clients) {
				source.ClientUnreadable()
			}
			run.pollRSS(ctx, indexers, groups)
		}
	} else {
		request := discovery.PlanRequest{Limit: report.Limit, Preview: req.DryRun}
		for _, group := range groups {
			request.Groups = append(request.Groups, discovery.Group{Query: group.query, Clients: slices.Collect(maps.Keys(group.clients))})
		}
		for group := range source.Plan(ctx, request) {
			for _, query := range group.Queries {
				for listing := range source.Search(ctx, query.Indexer, group.Query) {
					run.evaluateListing(ctx, listing, query.Clients)
				}
			}
		}
	}
	stats := source.Stats()
	report.Requests, report.TorrentDownloads, report.TorrentCacheHits = stats.FeedPages, stats.Downloads, stats.CacheHits
	report.GroupsNotDue, report.GroupsDeferred = stats.GroupsNotDue, stats.GroupsDeferred
	// The client failures come first, as they happen before the first call to Prowlarr.
	for _, failure := range source.Failures() {
		report.Failures = append(report.Failures, searchFailure{Query: failure.Query, IndexerID: failure.IndexerID, Reason: failure.Reason})
	}
	if ctx.Err() != nil {
		report.Failures = append(report.Failures, searchFailure{Reason: ctx.Err().Error()})
	}
	return report, nil
}

// seasonSearchKeyOf gives the search group key of r: its show title with the title rule of the season, and its season
// number. The key has no year and no country tag, like the query, so the candidate check of each listing applies them.
func seasonSearchKeyOf(r *rls.Release) seasonSearchKey {
	return seasonSearchKey{Title: release.NormalizeTitle(r.Title), Season: r.Series}
}

type (
	seasonSearchKey struct {
		Title  string
		Season int
	}
	seasonSearch struct {
		query   discovery.Query
		clients map[string]bool
	}
)

// alreadySelected reports whether the run accepted the same pack for a client
// on the endpoint of the named client.
func (run *discoveryRun) alreadySelected(snapshot domain.Config, name string, pack release.SeasonPack) bool {
	endpoint := torrentclient.EndpointOf(*snapshot.Clients[name])
	for selectedClient, acceptedReleases := range run.selected {
		if torrentclient.EndpointOf(*snapshot.Clients[selectedClient]) != endpoint {
			continue
		}
		for _, accepted := range acceptedReleases {
			if relation, _ := pack.Compare(&accepted); relation == release.SamePack {
				return true
			}
		}
	}
	return false
}

// evaluateListing checks the listing for each of the clients, in the given
// order, then imports it or reports what the import would do.
func (run *discoveryRun) evaluateListing(ctx context.Context, listing *discovery.Listing, clients []string) {
	processor := run.runner.processor
	title := listing.Title()
	for _, name := range clients {
		if ctx.Err() != nil || run.source.Err() != nil {
			return
		}
		client := run.clients[name]
		snapshot := client.Snapshot()
		parsed := rls.ParseString(title)
		outcome := searchOutcome{ClientName: name, Title: title, IndexerID: listing.IndexerID(), Status: "rejected"}
		if pack, ok := release.NewSeasonPack(&parsed, snapshot.FuzzyMatching); ok && run.alreadySelected(snapshot, name, pack) {
			outcome.Reason = "release variant already selected in this run"
			run.report.Outcomes = append(run.report.Outcomes, outcome)
			continue
		}
		if run.request.DryRun && !run.request.Verify {
			if checked := processor.Candidate(ctx, client, title); checked.Err != nil {
				outcome.reportError(checked)
			} else {
				outcome.Status = "candidate"
				outcome.Reason = "release checks passed; exact coverage not verified"
			}
			run.report.Outcomes = append(run.report.Outcomes, outcome)
			continue
		}
		// The match fetches only with a client episode file on disk. The closure
		// keeps the result for the reason of a failed download and for the import.
		var (
			torrent  []byte
			fetchErr error
		)
		matched := processor.Match(ctx, client, title, seasonpack.TorrentFetch(func(ctx context.Context) ([]byte, error) {
			torrent, fetchErr = listing.Torrent(ctx)
			return torrent, fetchErr
		}))
		// A database failure stops the run, and the source has its failure entry.
		// A failed download keeps its outcome, also when its cooldown was not stored.
		if run.source.Err() != nil && !errors.Is(fetchErr, discovery.ErrDownload) {
			return
		}
		if matched.Coverage != nil {
			outcome.ReusableEpisodes = new(matched.Coverage.Reusable)
			outcome.TotalEpisodes = new(matched.Coverage.Total)
		}
		if matched.Err != nil {
			switch {
			case errors.Is(matched.Err, seasonpack.ErrFileDetailRead):
				outcome.Status = "failed"
				outcome.Reason = "could not read episode file details from torrent client"
			case errors.Is(matched.Err, seasonpack.ErrNoSourceOnDisk):
				outcome.Reason = "no accessible episode files with the declared size"
			case fetchErr != nil && errors.Is(matched.Err, fetchErr):
				outcome.Status = "failed"
				outcome.Reason = fetchErr.Error()
			default:
				outcome.reportError(matched)
			}
			run.report.Outcomes = append(run.report.Outcomes, outcome)
			continue
		}
		if run.request.DryRun {
			outcome.Status = "would_import"
			run.selected[name] = append(run.selected[name], parsed)
		} else {
			// The import takes the plan of the match from the processor, as for
			// the two requests of an announce.
			imported := processor.Import(ctx, client, title, torrent)
			if imported.Err != nil {
				outcome.reportError(imported)
			} else {
				outcome.Status = "imported"
			}
			// After an import attempt, a client may already contain the pack even if
			// verification/resume failed. Leave recovery to the next inventory scan.
			run.selected[name] = append(run.selected[name], parsed)
			action := "Search"
			if run.report.RSS {
				action = "RSS"
			}
			log := run.runner.log.With().Str("module", "processor").Str("release", title).Str("clientname", name).Logger()
			run.runner.noti.send(log, imported.Status, domain.NotificationPayload{
				ReleaseName: title,
				Client:      name,
				Action:      action,
				Error:       imported.Err,
			})
		}
		run.report.Outcomes = append(run.report.Outcomes, outcome)
	}
}

// reportError reports a processor outcome that has an error: the status text
// as the reason, and "rejected" or "failed" from the class of the outcome.
func (o *searchOutcome) reportError(result seasonpack.Outcome) {
	o.Reason = result.Status.String()
	o.Status = "failed"
	if result.Class() == seasonpack.Rejected {
		o.Status = "rejected"
	}
}
