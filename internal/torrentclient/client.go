// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package torrentclient

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/errtrace"
	"github.com/nuxencs/seasonpackarr/internal/placement"
)

// Torrent is the neutral view of a torrent shared across client implementations.
// It has no save path: the candidate check needs only the hash and the name, and
// GetFiles returns the save path together with the files.
type Torrent struct {
	Hash string
	Name string
}

// File is the neutral view of a single file within a torrent.
//
// Name MUST be the file path relative to FileResult.SavePath, including the
// torrent's root folder (e.g. "Show.S01/Show.S01E01.mkv" for a multi-file
// torrent). This is load-bearing: the processor hardlinks
// filepath.Join(FileResult.SavePath, File.Name), so returning a bare basename
// here would silently break hardlinking.
type File struct {
	Name string
	Size int64
}

// FileResult is one ordered response to a hash supplied to GetFiles. Err is
// scoped to that hash, so callers can keep successful results from a partial
// read.
//
// SavePath MUST be the absolute on-disk directory of the torrent content, read
// in the same GetFiles call as Files. A client can move a torrent between two
// reads, so a save path from an earlier read can give a stale source path.
type FileResult struct {
	Hash     string
	SavePath string
	Files    []File
	Err      error
}

// ImportRequest carries a parsed season pack to be (re-)imported into the
// client on /api/import. The processor has already hardlinked the matched local
// episodes into SavePath before Import is called.
//
// SavePath MUST equal the root of the destination that ImportDestination gave
// for the same client, so the client adds the torrent pointing at the directory
// that already contains the hardlinks. LegacyHash is the SHA-1 client identifier. V2Hash is the BEP 52
// SHA-256 identity. HasV1 distinguishes hybrid torrents from pure v2 torrents.
// DataComplete reports that every torrent file already exists at its import
// target with the expected size, so a client may skip its full hash check.
type ImportRequest struct {
	TorrentBytes []byte
	SavePath     string
	LegacyHash   string
	V2Hash       string
	HasV1        bool
	DataComplete bool
}

// ImportStage identifies which step of Import failed so the caller can map it
// to a domain.StatusCode without importing any client-specific type.
type ImportStage int

const (
	ImportStageConfig  ImportStage = iota // resolving destination / building options
	ImportStageAdd                        // adding the torrent to the client
	ImportStageFind                       // locating the added torrent
	ImportStageRecheck                    // rechecking / verifying local data
	ImportStageResume                     // resuming the torrent
)

func (s ImportStage) String() string {
	switch s {
	case ImportStageConfig:
		return "config"
	case ImportStageAdd:
		return "add"
	case ImportStageFind:
		return "find"
	case ImportStageRecheck:
		return "recheck"
	case ImportStageResume:
		return "resume"
	default:
		return "unknown"
	}
}

// ImportStageReport records one successful or failed client-import stage.
type ImportStageReport struct {
	Stage    ImportStage
	Duration time.Duration
}

// ImportReport describes the client work attempted before Import returned.
// Stages stay in execution order.
type ImportReport struct {
	Stages []ImportStageReport
}

func (r *ImportReport) record(stage ImportStage, started time.Time) {
	r.Stages = append(r.Stages, ImportStageReport{Stage: stage, Duration: time.Since(started)})
}

// ImportError tags an import failure with the stage it happened in.
type ImportError struct {
	Stage ImportStage
	Err   error
}

func (e *ImportError) Error() string { return e.Err.Error() }
func (e *ImportError) Unwrap() error { return e.Err }

func importErr(stage ImportStage, err error) *ImportError {
	if stage != ImportStageConfig {
		err = errtrace.WithStack(err)
	}
	return &ImportError{Stage: stage, Err: err}
}

// ImportStatusCode maps an error returned by ImportDestination or Import to the
// domain.StatusCode the caller should report. Errors that aren't a stage-tagged
// *ImportError fall back to StatusAddTorrentError.
func ImportStatusCode(err error) domain.StatusCode {
	if ie, ok := errors.AsType[*ImportError](err); ok {
		switch ie.Stage {
		case ImportStageConfig:
			return domain.StatusImportConfigError
		case ImportStageAdd:
			return domain.StatusAddTorrentError
		case ImportStageFind:
			return domain.StatusFindTorrentError
		case ImportStageRecheck:
			return domain.StatusRecheckTorrentError
		case ImportStageResume:
			return domain.StatusResumeTorrentError
		}
	}
	return domain.StatusAddTorrentError
}

// TorrentClient is the surface the processor needs from a torrent client.
//
// Read contract: each result of GetFiles must satisfy
// filepath.Join(FileResult.SavePath, File.Name) == the real absolute on-disk
// path of the file, so it can be used directly as a hardlink source. The save
// path and the files of a result come from one GetFiles call. The hash
// returned by GetTorrents must be accepted as-is by GetFiles.
//
// Import contract: ImportDestination resolves the absolute directory and file
// layout the season pack must use. Import adds the pack so the client accounts
// for its already-present hardlinked data and then starts it by itself. Import
// must not wait for a client hash check: a large pack can take longer than the
// caller's request timeout, so the client owns the check after the add.
// Import returns neutral stage timings in execution order. Import failures are
// returned as *ImportError together with the attempted stage timings.
//
// Close contract: an adapter can also implement io.Closer. The inventory
// clean-up closes an adapter that it drops, but a request can still hold that
// adapter, so Close must leave it usable. The Deluge adapter connects again on
// its next call.
type TorrentClient interface {
	GetTorrents(ctx context.Context) ([]Torrent, error)
	// GetFiles returns exactly one result per input hash in input order. Each
	// adapter owns its safe batching or concurrency strategy.
	GetFiles(ctx context.Context, hashes []string) []FileResult
	ImportDestination(ctx context.Context) (placement.Destination, error)
	Import(ctx context.Context, req ImportRequest) (ImportReport, error)
}

// VersionedTorrentClient is an optional interface for adapters that track
// inventory changes incrementally (for example qBittorrent sync/maindata).
// When the adapter's scoped torrent list has not changed since sinceVersion,
// GetTorrentsSince returns changed=false with the current non-zero version, so
// callers can reuse their indexed inventory without rebuilding it. A caller
// with no prior version passes 0. Adapters that do not currently have an
// incremental version (for example after falling back to a full read) return
// version=0, changed=true.
type VersionedTorrentClient interface {
	GetTorrentsSince(ctx context.Context, sinceVersion uint64) (torrents []Torrent, version uint64, changed bool, err error)
}

// SharedTorrentClient is an optional interface for adapters whose underlying
// network session (and incremental sync state, if any) can be shared across
// configured clients with the same ConnectionKey. Bind returns a lightweight
// TorrentClient view that shares that session while applying its own import
// policy and inventory scope.
type SharedTorrentClient interface {
	TorrentClient
	Bind(policy domain.ImportPolicy, scope domain.InventoryScope) TorrentClient
}

// ScopePruner is an optional interface for shared adapters that retain
// per-scope state across reads (such as qBittorrent sync/maindata). Inventory
// clean-up calls PruneScopes with the active scope keys of that connection so
// removed scopes do not retain memory after a config reload.
type ScopePruner interface {
	PruneScopes(active map[string]struct{})
}

func fileResultsWithError(hashes []string, err error) []FileResult {
	results := make([]FileResult, len(hashes))
	for index, hash := range hashes {
		results[index] = FileResult{Hash: hash, Err: err}
	}
	return results
}

// pollUntil invokes cond with an exponential backoff starting at
// min(interval, 25ms) up to interval until cond reports done, cond returns an
// error, or ctx ends. Short test intervals stay fixed at interval. It is shared
// by the client adapters to wait for a torrent to appear or for a (re)check to
// settle.
func pollUntil(ctx context.Context, interval time.Duration, cond func() (bool, error)) error {
	const initialPollInterval = 25 * time.Millisecond
	wait := min(interval, initialPollInterval)
	if wait <= 0 {
		wait = interval
	}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		done, err := cond()
		if err != nil {
			return err
		}
		if done {
			return nil
		}

		if timer == nil {
			timer = time.NewTimer(wait)
		} else {
			timer.Reset(wait)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		if wait < interval {
			wait = min(wait*2, interval)
		}
	}
}

// New validates client and connects to it. No adapter exists for an invalid config.
func New(ctx context.Context, client *domain.Client) (TorrentClient, error) {
	entry, err := validate(*client)
	if err != nil {
		return nil, err
	}
	return entry.newAdapter(ctx, client)
}

// Endpoint identifies the client service that a client config connects to.
// Configs with the same endpoint share one service, so an import through one
// of them changes what the others see. Its fields are unexported, so a caller
// can only compare it and use it as a map key.
type Endpoint struct {
	typeName string
	scheme   string
	host     string
	port     int
	path     string
}

// defaultPorts are the ports that an HTTP address with no port connects to.
var defaultPorts = map[string]int{"http": 80, "https": 443}

// EndpointOf returns the endpoint of client: the canonical client type and the
// address that the adapter connects to, in each spelling of the config. It does
// no DNS lookup, so a host name and its IP address are two endpoints. A config
// whose address does not build gets the endpoint of its trimmed host and port.
func EndpointOf(client domain.Client) Endpoint {
	fallback := Endpoint{typeName: client.Type, host: strings.TrimSpace(client.Host), port: client.Port}
	entry, ok := lookupClientType(client.Type)
	if !ok {
		return fallback
	}
	fallback.typeName = entry.name
	address, err := entry.address(client)
	if err != nil {
		return fallback
	}

	port := defaultPorts[address.Scheme]
	if address.Port() != "" {
		// The address build accepts only a port from 1 to 65535.
		port, _ = strconv.Atoi(address.Port())
	}
	// go-qbittorrent joins the API path with url.JoinPath, which cleans the path,
	// so "/proxy/abc/" and "/proxy/abc" reach the same service. The Transmission
	// path is fixed, and a Deluge address has no path.
	cleanPath := strings.TrimSuffix(path.Clean("/"+address.EscapedPath()), "/")
	host := strings.ToLower(address.Hostname())
	// An IP address gets its canonical form, which keeps the letter case of a
	// zone, because an interface name can be case sensitive.
	if ip, err := netip.ParseAddr(address.Hostname()); err == nil {
		host = ip.String()
	}
	return Endpoint{
		typeName: entry.name,
		scheme:   address.Scheme,
		host:     host,
		port:     port,
		path:     cleanPath,
	}
}

// ConnectionKey identifies the authenticated torrent-client session that a
// client config connects to. Configs with the same ConnectionKey can share one
// underlying connection and sync session, even when their ImportPolicy,
// InventoryScope, or SourceFolders differ. Its fields are unexported, so a
// caller can only compare it, read its Endpoint, and use it as a map key.
type ConnectionKey struct {
	endpoint Endpoint
	urlUser  string
	rawQuery string
	username string
	password string
	apiKey   string
	hasAuth  bool
}

// Endpoint returns the client endpoint of the connection.
func (k ConnectionKey) Endpoint() Endpoint {
	return k.endpoint
}

// ConnectionKeyOf returns the authenticated session identity of client.
func ConnectionKeyOf(client domain.Client) ConnectionKey {
	ep := EndpointOf(client)
	entry, ok := lookupClientType(client.Type)
	if !ok {
		return ConnectionKey{
			endpoint: ep,
			username: client.Username,
			password: client.Password,
			apiKey:   client.APIKey,
			hasAuth:  client.Username != "" || client.Password != "" || client.APIKey != "",
		}
	}

	switch entry.name {
	case "qbittorrent":
		var urlUser, rawQuery string
		if addr, err := httpAddress(client); err == nil {
			if addr.User != nil {
				urlUser = addr.User.String()
			}
			rawQuery = addr.RawQuery
		}
		if client.APIKey != "" {
			// When apiKey is set, qBittorrent ignores username and password.
			return ConnectionKey{
				endpoint: ep,
				urlUser:  urlUser,
				rawQuery: rawQuery,
				apiKey:   client.APIKey,
				hasAuth:  true,
			}
		}
		return ConnectionKey{
			endpoint: ep,
			urlUser:  urlUser,
			rawQuery: rawQuery,
			username: client.Username,
			password: client.Password,
			hasAuth:  client.Username != "" || client.Password != "",
		}
	case "transmission":
		if _, creds, err := buildTransmissionURL(&client); err == nil {
			if creds != nil {
				pw, _ := creds.Password()
				return ConnectionKey{
					endpoint: ep,
					username: creds.Username(),
					password: pw,
					hasAuth:  true,
				}
			}
			return ConnectionKey{endpoint: ep}
		}
	case "deluge-v1", "deluge-v2":
		return ConnectionKey{
			endpoint: ep,
			username: client.Username,
			password: client.Password,
			hasAuth:  client.Username != "" || client.Password != "",
		}
	}

	return ConnectionKey{
		endpoint: ep,
		username: client.Username,
		password: client.Password,
		apiKey:   client.APIKey,
		hasAuth:  client.Username != "" || client.Password != "" || client.APIKey != "",
	}
}

// normalizePath cleans and normalizes a client-reported destination path so it
// can be used consistently as a hardlink root.
func normalizePath(path string) string {
	return filepath.Clean(filepath.FromSlash(strings.TrimSpace(path)))
}

// httpAddress is the address build of the client types that connect over HTTP.
// A host without a scheme gets http, and the port setting wins over a port in host.
func httpAddress(client domain.Client) (*url.URL, error) {
	if strings.TrimSpace(client.Host) == "" {
		return nil, errors.New("host is required")
	}

	host := client.Host
	if !strings.Contains(host, "://") {
		host = "http://" + host
	}

	parsedURL, err := url.Parse(host)
	if err != nil {
		// Each parse error quotes a part of the host, and a path or user info in it can be a secret.
		return nil, errors.New("host does not parse as a URL")
	}
	if parsedURL.Hostname() == "" {
		return nil, errors.New("host has no host name")
	}

	if client.Port != 0 {
		parsedURL.Host = net.JoinHostPort(parsedURL.Hostname(), strconv.Itoa(client.Port))
	}
	// url.Parse checks only that a port is digits, and the config load checks only the port setting.
	if port := parsedURL.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return nil, errors.New("host port must be between 1 and 65535")
		}
	}

	return parsedURL, nil
}
