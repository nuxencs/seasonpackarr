// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package torrents

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// FuzzDecodeTorrentBytes: no JSON torrent value makes the decoder panic, and
// each value that it cannot decode gets the error that names the accepted forms.
func FuzzDecodeTorrentBytes(f *testing.F) {
	for _, seed := range []string{`"[100 56 58]"`, `"ZDg6YQ=="`, `[100,56]`, `"1 2"`, `"0 "`, `0 "`, `"[ ]"`, `"[1 256]"`, `null`, `""`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, value []byte) {
		if _, err := DecodeTorrentBytes(value); err != nil {
			assert.ErrorIs(t, err, errTorrentForm)
		}
	})
}
