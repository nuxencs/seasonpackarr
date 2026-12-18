// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package torrents

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"
	"text/template"

	"github.com/autobrr/go-torrent/bencode"
	"github.com/autobrr/go-torrent/metainfo"
)

var (
	benchmarkDecodedSink []byte
	benchmarkInfoSink    Info
	benchmarkHashesSink  Hashes
)

func makeBenchmarkPackTorrent(b *testing.B, episodes, pieces int) []byte {
	b.Helper()
	files := make([]metainfo.FileInfo, episodes)
	for i := range episodes {
		files[i] = metainfo.FileInfo{
			Length: int64(1_500_000_000 + i*1000),
			Path:   []string{fmt.Sprintf("Show.S01E%02d.1080p.WEB-DL.DDP5.1.H.264-GRP.mkv", i+1)},
		}
	}
	pieceData := make([]byte, pieces*20)
	for i := range pieceData {
		pieceData[i] = byte(i * 31)
	}
	infoBytes, err := bencode.Marshal(metainfo.Info{
		Name:        "Show.S01.1080p.WEB-DL.DDP5.1.H.264-GRP",
		PieceLength: 4 * 1024 * 1024,
		Pieces:      pieceData,
		Files:       files,
	})
	if err != nil {
		b.Fatal(err)
	}
	var buf bytes.Buffer
	if err := (&metainfo.MetaInfo{
		Announce:  "https://tracker.example.invalid/announce",
		InfoBytes: infoBytes,
	}).Write(&buf); err != nil {
		b.Fatal(err)
	}
	return buf.Bytes()
}

func BenchmarkDecodeTorrentBytes(b *testing.B) {
	for _, tc := range []struct {
		name   string
		pieces int
	}{
		{name: "50KB", pieces: 2_500},
		{name: "500KB", pieces: 25_000},
	} {
		raw := makeBenchmarkPackTorrent(b, 24, tc.pieces)
		autobrrRaw, err := json.Marshal(template.JSEscapeString(fmt.Sprint(raw)))
		if err != nil {
			b.Fatal(err)
		}
		b64Raw, err := json.Marshal(base64.StdEncoding.EncodeToString(raw))
		if err != nil {
			b.Fatal(err)
		}
		b.Run("autobrr/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				out, err := DecodeTorrentBytes(autobrrRaw)
				if err != nil {
					b.Fatal(err)
				}
				benchmarkDecodedSink = out
			}
		})
		b.Run("base64/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				out, err := DecodeTorrentBytes(b64Raw)
				if err != nil {
					b.Fatal(err)
				}
				benchmarkDecodedSink = out
			}
		})
	}
}

func BenchmarkParseTorrent(b *testing.B) {
	raw := makeBenchmarkPackTorrent(b, 24, 25_000) // ~500 KB
	b.Run("Parse", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			info, hashes, err := Parse(raw)
			if err != nil {
				b.Fatal(err)
			}
			benchmarkInfoSink = info
			benchmarkHashesSink = hashes
		}
	})
	b.Run("ParseInfo", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			info, err := ParseInfo(raw)
			if err != nil {
				b.Fatal(err)
			}
			benchmarkInfoSink = info
		}
	})
	b.Run("InfoHashes", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			hashes, err := InfoHashes(raw)
			if err != nil {
				b.Fatal(err)
			}
			benchmarkHashesSink = hashes
		}
	})
}
