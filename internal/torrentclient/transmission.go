// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package torrentclient

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/errtrace"
	"github.com/nuxencs/seasonpackarr/internal/placement"

	"github.com/hashicorp/go-cleanhttp"
	"github.com/hekmon/transmissionrpc/v3"
)

const transmissionTimeout = 60 * time.Second

// transmissionAPI is the subset of *transmissionrpc.Client the adapter uses. It
// exists so the import machinery can be unit-tested against a fake.
type transmissionAPI interface {
	TorrentGet(ctx context.Context, fields []string, ids []int64) ([]transmissionrpc.Torrent, error)
	TorrentGetHashes(ctx context.Context, fields []string, hashes []string) ([]transmissionrpc.Torrent, error)
	TorrentAdd(ctx context.Context, payload transmissionrpc.TorrentAddPayload) (transmissionrpc.Torrent, error)
	SessionArgumentsGetAll(ctx context.Context) (transmissionrpc.SessionArguments, error)
}

type transmissionClient struct {
	c      transmissionAPI
	policy domain.ImportPolicy
}

func newTransmissionClient(ctx context.Context, client *domain.Client) (*transmissionClient, error) {
	endpoint, credentials, err := buildTransmissionURL(client)
	if err != nil {
		return nil, fmt.Errorf("failed to build transmission URL: %w", err)
	}

	// transmissionrpc uses this pooled transport when it has no custom client.
	c, err := transmissionrpc.New(endpoint, &transmissionrpc.Config{CustomClient: &http.Client{
		Transport: transmissionAuth{base: cleanhttp.DefaultPooledTransport(), endpoint: endpoint, credentials: credentials},
	}})
	if err != nil {
		return nil, fmt.Errorf("failed to create transmission client: %w", err)
	}

	// Ping to fail fast on bad host/auth (mirrors the qBittorrent adapter's Login()).
	ctx, cancel := context.WithTimeout(ctx, transmissionTimeout)
	defer cancel()
	if _, err := c.SessionArgumentsGetAll(ctx); err != nil {
		return nil, errtrace.WithStack(fmt.Errorf("failed to connect to transmission: %w", err))
	}

	return &transmissionClient{
		c:      c,
		policy: client.Import,
	}, nil
}

// Bind returns a lightweight Transmission adapter sharing the underlying RPC
// client and session with t while applying policy.
func (t *transmissionClient) Bind(policy domain.ImportPolicy, _ domain.InventoryScope) TorrentClient {
	policy.Tags = slices.Clone(policy.Tags)
	return &transmissionClient{
		c:      t.c,
		policy: policy,
	}
}

// buildTransmissionURL builds the Transmission RPC endpoint URL and returns the
// basic auth credentials apart from it, nil for none. The URL holds no
// credentials: net/http puts the URL into its errors and masks only the
// password, and the request handlers log these errors. The username setting
// wins over credentials in the host.
func buildTransmissionURL(client *domain.Client) (*url.URL, *url.Userinfo, error) {
	parsed, err := transmissionAddress(*client)
	if err != nil {
		return nil, nil, err
	}

	credentials := parsed.User
	if client.Username != "" {
		credentials = url.UserPassword(client.Username, client.Password)
	}
	parsed.User = nil
	return parsed, credentials, nil
}

// transmissionAddress is the address build of Transmission. The adapter always
// uses the RPC path, so a path in host is not part of the address.
func transmissionAddress(client domain.Client) (*url.URL, error) {
	parsed, err := httpAddress(client)
	if err != nil {
		return nil, err
	}
	parsed.Path = "/transmission/rpc"
	parsed.RawPath = ""
	return parsed, nil
}

// transmissionAuth sends the basic auth credentials on each request to the
// scheme and host of the RPC endpoint. A redirect to another host gets none,
// as net/http does for credentials in a URL.
type transmissionAuth struct {
	base        http.RoundTripper
	endpoint    *url.URL
	credentials *url.Userinfo // nil sends no credentials
}

func (a transmissionAuth) RoundTrip(req *http.Request) (*http.Response, error) {
	if a.credentials == nil || req.URL.Scheme != a.endpoint.Scheme || req.URL.Host != a.endpoint.Host {
		return a.base.RoundTrip(req)
	}
	password, _ := a.credentials.Password()
	// A RoundTripper must not change the request of its caller.
	req = req.Clone(req.Context())
	req.SetBasicAuth(a.credentials.Username(), password)
	return a.base.RoundTrip(req)
}

func (t *transmissionClient) GetTorrents(ctx context.Context) ([]Torrent, error) {
	ctx, cancel := context.WithTimeout(ctx, transmissionTimeout)
	defer cancel()

	ts, err := t.c.TorrentGet(ctx, []string{"hashString", "name"}, nil)
	if err != nil {
		return nil, errtrace.WithStack(fmt.Errorf("failed to get torrents: %w", err))
	}

	torrents := make([]Torrent, 0, len(ts))
	for _, tr := range ts {
		torrents = append(torrents, Torrent{
			Hash: derefString(tr.HashString),
			Name: derefString(tr.Name),
		})
	}

	return torrents, nil
}

func (t *transmissionClient) GetFiles(ctx context.Context, hashes []string) []FileResult {
	if len(hashes) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, transmissionTimeout)
	defer cancel()

	ts, err := t.c.TorrentGetHashes(ctx, []string{"hashString", "downloadDir", "files"}, hashes)
	if err != nil {
		return fileResultsWithError(hashes, errtrace.WithStack(fmt.Errorf("failed to get files: %w", err)))
	}

	resultByHash := make(map[string]FileResult, len(ts))
	for _, torrent := range ts {
		files := make([]File, 0, len(torrent.Files))
		for _, file := range torrent.Files {
			files = append(files, File{Name: file.Name, Size: file.Length})
		}
		resultByHash[strings.ToLower(derefString(torrent.HashString))] = FileResult{SavePath: derefString(torrent.DownloadDir), Files: files}
	}

	results := make([]FileResult, len(hashes))
	for index, hash := range hashes {
		result, ok := resultByHash[strings.ToLower(hash)]
		if !ok {
			result.Err = fmt.Errorf("transmission: torrent not found: %s", hash)
		}
		result.Hash = hash
		results[index] = result
	}
	return results
}

// ImportDestination resolves the final import destination for this transmission client:
// an explicit savePath wins, otherwise the session's default download dir.
func (t *transmissionClient) ImportDestination(ctx context.Context) (placement.Destination, error) {
	if t.policy.SavePath != "" {
		return placement.PackFolderDestination(normalizePath(t.policy.SavePath)), nil
	}

	ctx, cancel := context.WithTimeout(ctx, transmissionTimeout)
	defer cancel()

	args, err := t.c.SessionArgumentsGetAll(ctx)
	if err != nil {
		return placement.Destination{}, importErr(ImportStageConfig, errtrace.WithStack(fmt.Errorf("could not read transmission session: %w", err)))
	}

	downloadDir := strings.TrimSpace(derefString(args.DownloadDir))
	if downloadDir == "" {
		return placement.Destination{}, importErr(ImportStageConfig, errors.New("transmission download dir is empty; set import.savePath"))
	}

	return placement.PackFolderDestination(normalizePath(downloadDir)), nil
}

// Import adds the parsed season pack to transmission started, into the resolved
// import root that already holds the hardlinked episodes, and returns without
// waiting for a verify.
//
// Transmission has no skip-hash-check RPC option (verified against 4.0.6 and
// 4.1.3), but its add path owns the check: a new torrent whose files all exist
// with the expected size and an older mtime becomes a seed after a first-piece
// check, and any other torrent is verified and then started because it was
// added started. Hardlinks keep the source mtime, so complete packs skip the
// full verify. The returned report identifies how long each client operation
// took.
func (t *transmissionClient) Import(ctx context.Context, req ImportRequest) (ImportReport, error) {
	var report ImportReport
	started := time.Now()
	if strings.TrimSpace(req.LegacyHash) == "" {
		report.record(ImportStageConfig, started)
		return report, importErr(ImportStageConfig, errors.New("resolved transmission info hash is empty"))
	}

	ctx, cancel := context.WithTimeout(ctx, transmissionTimeout)
	defer cancel()

	payload := transmissionrpc.TorrentAddPayload{
		MetaInfo:    new(base64.StdEncoding.EncodeToString(req.TorrentBytes)),
		DownloadDir: new(req.SavePath),
		Paused:      new(false),
	}
	if labels := trimStrings(t.policy.Tags); len(labels) > 0 {
		payload.Labels = labels
	}
	report.record(ImportStageConfig, started)

	started = time.Now()
	if _, err := t.c.TorrentAdd(ctx, payload); err != nil {
		report.record(ImportStageAdd, started)
		return report, importErr(ImportStageAdd, fmt.Errorf("failed to add torrent to transmission: %w", err))
	}
	report.record(ImportStageAdd, started)

	return report, nil
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func trimStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s := strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}
