// Copyright (c) 2023 - 2026, KyleSanderson, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package torrents

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// errTorrentForm names the accepted forms. It holds no part of the value, so
// no torrent bytes reach a response, a notification, or a log line.
var errTorrentForm = errors.New("expected a base64 string or the byte list that autobrr writes")

// DecodeTorrentBytes decodes the JSON torrent value of a webhook request: a
// base64 string, or the byte list that autobrr writes for
// {{ .TorrentDataRawBytes | js }} ("[100 56 ...]"). The string can hold JSON
// escapes, for example the line breaks of wrapped base64. An empty string or
// null gives no bytes and no error.
func DecodeTorrentBytes(value json.RawMessage) ([]byte, error) {
	var s string
	if err := json.Unmarshal(value, &s); err != nil {
		return nil, errTorrentForm
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return []byte{}, nil
	}
	// The decoder skips line breaks, so wrapped base64 decodes too.
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return decodeByteList(s)
}

// decodeByteList reads a list of whole numbers from 0 to 255, separated by
// white space, in optional square brackets.
func decodeByteList(s string) ([]byte, error) {
	if inner, ok := strings.CutPrefix(s, "["); ok {
		if s, ok = strings.CutSuffix(inner, "]"); !ok {
			return nil, errTorrentForm
		}
	}
	b := make([]byte, 0, len(s)/3)
	for field := range strings.FieldsSeq(s) {
		// ParseUint rejects a sign, and base 10 rejects prefixes and underscores.
		n, err := strconv.ParseUint(field, 10, 8)
		if err != nil {
			return nil, errTorrentForm
		}
		b = append(b, byte(n))
	}
	if len(b) == 0 {
		return nil, errTorrentForm
	}
	return b, nil
}
