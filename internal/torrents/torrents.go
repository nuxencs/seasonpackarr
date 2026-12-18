// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package torrents

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"iter"
	"path/filepath"
	"slices"
	"strings"

	"github.com/autobrr/go-torrent/bencode"
	"github.com/autobrr/go-torrent/metainfo"
)

type Episode struct {
	Path string
	Size int64
}

// File is one file of a torrent.
type File struct {
	// Path uses "/" and is relative to the pack folder. For a single-file
	// torrent it is the torrent name.
	Path string
	Size int64
	// Padding marks a BEP 47 padding file, which a client never writes to disk.
	Padding bool
}

// Info is the validated metadata of one torrent. Only ParseInfo makes a value
// with content, so each name and file path that an Info gives passed the path
// check. The zero value is a torrent with no name and no files.
type Info struct {
	name     string
	dir      bool
	files    []File
	length   int64
	episodes []Episode
}

// bencodeSlice captures a raw bencode value as a zero-copy subslice of the
// input passed to bencode.Unmarshal.
type bencodeSlice []byte

func (s *bencodeSlice) UnmarshalBencode(raw []byte) error {
	*s = raw
	return nil
}

// bencodeNonEmptyBytes validates that a bencode field (specifically "pieces")
// is a bencode byte string and records whether it is non-empty, without
// allocating or copying the piece-hash payload.
type bencodeNonEmptyBytes bool

func (p *bencodeNonEmptyBytes) UnmarshalBencode(raw []byte) error {
	colon := bytes.IndexByte(raw, ':')
	if colon <= 0 {
		return errors.New("bencode: invalid byte string")
	}
	for _, c := range raw[:colon] {
		if c < '0' || c > '9' {
			return errors.New("bencode: invalid byte string length")
		}
	}
	*p = len(raw) > colon+1
	return nil
}

type rawMetaInfo struct {
	InfoBytes bencodeSlice `bencode:"info,omitempty"`
}

type rawTorrentInfo struct {
	PieceLength int64                `bencode:"piece length"`
	Pieces      bencodeNonEmptyBytes `bencode:"pieces,omitempty"`
	Name        string               `bencode:"name"`
	NameUtf8    string               `bencode:"name.utf-8,omitempty"`
	Length      int64                `bencode:"length,omitempty"`
	Files       []metainfo.FileInfo  `bencode:"files,omitempty"`
	MetaVersion int64                `bencode:"meta version,omitempty"`
	FileTree    metainfo.FileTree    `bencode:"file tree,omitempty"`
}

func (r *rawTorrentInfo) hasV2() bool {
	return r.MetaVersion == 2
}

func (r *rawTorrentInfo) hasV1() bool {
	return r.MetaVersion == 0 || r.MetaVersion == 1 ||
		r.Files != nil || r.Length != 0 || bool(r.Pieces)
}

func (r *rawTorrentInfo) metainfo() metainfo.Info {
	return metainfo.Info{
		PieceLength: r.PieceLength,
		Name:        r.Name,
		NameUtf8:    r.NameUtf8,
		Length:      r.Length,
		Files:       r.Files,
		MetaVersion: r.MetaVersion,
		FileTree:    r.FileTree,
	}
}

// decodeRawTorrent decodes the raw info dictionary subslice and its metadata
// in one pass without copying torrent bytes or the piece-hash table. Trailing
// ASCII whitespace and NUL bytes are tolerated, matching metainfo.Load.
func decodeRawTorrent(torrent []byte) ([]byte, rawTorrentInfo, error) {
	var mi rawMetaInfo
	if err := bencode.Unmarshal(torrent, &mi); err != nil {
		var trailing bencode.ErrUnusedTrailingBytes
		if !errors.As(err, &trailing) {
			return nil, rawTorrentInfo{}, err
		}
		for _, b := range torrent[len(torrent)-trailing.NumUnusedBytes:] {
			switch b {
			case ' ', '\t', '\r', '\n', 0:
			default:
				return nil, rawTorrentInfo{}, fmt.Errorf("error after decoding metainfo: %w", err)
			}
		}
	}

	var raw rawTorrentInfo
	if err := bencode.Unmarshal(mi.InfoBytes, &raw); err != nil {
		return nil, rawTorrentInfo{}, err
	}
	return mi.InfoBytes, raw, nil
}

func buildInfo(raw *rawTorrentInfo) (Info, error) {
	mi := raw.metainfo()
	name := mi.BestName()
	if name == "." || !filepath.IsLocal(name) || filepath.Base(name) != name {
		return Info{}, fmt.Errorf("torrent name %q is not a single folder or file name", name)
	}

	rawFiles := mi.UpvertedFiles()
	info := Info{name: name, dir: mi.IsDir(), files: make([]File, 0, len(rawFiles))}
	for _, file := range rawFiles {
		// The one file of a single-file torrent has the name as its path, which passed the check above.
		path := file.DisplayPath(&mi)
		if !filepath.IsLocal(filepath.FromSlash(path)) {
			return Info{}, fmt.Errorf("torrent file path %q leaves the pack folder", path)
		}
		info.files = append(info.files, File{
			Path:    path,
			Size:    file.Length,
			Padding: strings.Contains(file.Attr, "p"),
		})
		info.length += file.Length
	}
	if info.dir {
		info.episodes = listEpisodes(info.files)
	}

	return info, nil
}

func buildHashes(infoBytes []byte, raw *rawTorrentInfo) Hashes {
	hashes := Hashes{
		Legacy: metainfo.HashBytes(infoBytes).HexString(),
		HasV1:  raw.hasV1(),
	}
	if raw.hasV2() {
		hashes.V2 = metainfo.HashV2Bytes(infoBytes).HexString()
	}
	return hashes
}

// Parse parses both the validated torrent metadata and its info hashes in a
// single pass without copying the piece-hash table.
func Parse(torrent []byte) (Info, Hashes, error) {
	infoBytes, raw, err := decodeRawTorrent(torrent)
	if err != nil {
		return Info{}, Hashes{}, err
	}
	info, err := buildInfo(&raw)
	if err != nil {
		return Info{}, Hashes{}, err
	}
	return info, buildHashes(infoBytes, &raw), nil
}

// ParseInfo parses the torrent metadata. It rejects a torrent whose name or
// file paths can leave the pack folder, because both become hardlink targets
// below the import root.
func ParseInfo(torrent []byte) (Info, error) {
	_, raw, err := decodeRawTorrent(torrent)
	if err != nil {
		return Info{}, err
	}
	return buildInfo(&raw)
}

// Name returns the torrent name: the name of the pack folder of a directory
// torrent, or the file name of a single-file torrent.
func (info Info) Name() string {
	return info.name
}

// IsDir reports whether the torrent is a directory torrent, which holds its
// files in a pack folder.
func (info Info) IsDir() bool {
	return info.dir
}

// Files yields each file of the torrent in torrent order.
func (info Info) Files() iter.Seq[File] {
	return slices.Values(info.files)
}

// TotalLength returns the sum of all file sizes, padding files included.
func (info Info) TotalLength() int64 {
	return info.length
}

// Episodes returns the video files of a directory torrent, sorted by path. A
// single-file torrent and a torrent with no video file give an error.
func (info Info) Episodes() ([]Episode, error) {
	if !info.dir {
		return []Episode{}, fmt.Errorf("not a directory")
	}
	if len(info.episodes) == 0 {
		return []Episode{}, fmt.Errorf("no supported video files found")
	}

	// A copy, so that a caller cannot change the validated paths.
	return slices.Clone(info.episodes), nil
}

func listEpisodes(files []File) []Episode {
	var episodes []Episode

	for _, file := range files {
		switch strings.ToLower(filepath.Ext(file.Path)) {
		case ".mkv", ".mp4":
		default:
			continue
		}

		episodes = append(episodes, Episode{
			Path: file.Path,
			Size: file.Size,
		})
	}

	slices.SortStableFunc(episodes, func(a, b Episode) int {
		return cmp.Compare(a.Path, b.Path)
	})

	return episodes
}

type Hashes struct {
	Legacy string
	V2     string
	HasV1  bool
}

// InfoHashes returns the client identifiers derived from the raw info bytes.
// Legacy is the SHA-1 identifier used by v1 torrents and Transmission's
// hashString. V2 is the BEP 52 SHA-256 identity when the torrent has v2 data.
func InfoHashes(torrent []byte) (Hashes, error) {
	infoBytes, raw, err := decodeRawTorrent(torrent)
	if err != nil {
		return Hashes{}, err
	}
	return buildHashes(infoBytes, &raw), nil
}
