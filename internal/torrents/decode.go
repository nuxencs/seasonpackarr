// Copyright (c) 2023 - 2026, KyleSanderson, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package torrents

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"unicode"
	"unicode/utf8"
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
	raw, ok := unquoteJSONString(value)
	if !ok {
		return nil, errTorrentForm
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return []byte{}, nil
	}
	// A leading '[' or any space/tab cannot be valid base64, so skip the
	// doomed base64 allocation and go straight to the byte-list parser.
	if raw[0] != '[' && bytes.IndexAny(raw, " \t") < 0 {
		dst := make([]byte, base64.StdEncoding.DecodedLen(len(raw)))
		if n, err := base64.StdEncoding.Decode(dst, raw); err == nil {
			return dst[:n], nil
		}
	}
	return decodeByteList(raw)
}

// unquoteJSONString extracts the content of a JSON string (or null as empty).
// For plain ASCII strings without escapes — the common case for both base64
// and autobrr byte lists — it returns a zero-copy slice of value. Any string
// with escapes or non-ASCII bytes falls back to encoding/json.
func unquoteJSONString(value []byte) ([]byte, bool) {
	v := trimJSONSpace(value)
	if bytes.Equal(v, []byte("null")) {
		return nil, true
	}
	if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
		return nil, false
	}
	inner := v[1 : len(v)-1]
	for _, c := range inner {
		if c == '\\' || c == '"' || c < 0x20 || c >= utf8.RuneSelf {
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				return nil, false
			}
			return []byte(s), true
		}
	}
	return inner, true
}

func trimJSONSpace(b []byte) []byte {
	start := 0
	for start < len(b) && isJSONSpace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isJSONSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// decodeByteList reads a list of whole numbers from 0 to 255, separated by
// white space, in optional square brackets.
func decodeByteList(s []byte) ([]byte, error) {
	if s[0] == '[' {
		if s[len(s)-1] != ']' {
			return nil, errTorrentForm
		}
		s = s[1 : len(s)-1]
	}
	b := make([]byte, 0, len(s)/3+1)
	i := 0
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			i++
			continue
		}
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRune(s[i:])
			if unicode.IsSpace(r) {
				i += size
				continue
			}
			return nil, errTorrentForm
		}
		if c < '0' || c > '9' {
			return nil, errTorrentForm
		}
		n := int(c - '0')
		i++
		for i < len(s) {
			d := s[i]
			if d >= '0' && d <= '9' {
				n = n*10 + int(d-'0')
				if n > 255 {
					return nil, errTorrentForm
				}
				i++
				continue
			}
			if d == ' ' || d == '\t' || d == '\n' || d == '\r' || d == '\v' || d == '\f' {
				i++
				break
			}
			if d >= utf8.RuneSelf {
				r, size := utf8.DecodeRune(s[i:])
				if unicode.IsSpace(r) {
					i += size
					break
				}
			}
			return nil, errTorrentForm
		}
		b = append(b, byte(n))
	}
	if len(b) == 0 {
		return nil, errTorrentForm
	}
	return b, nil
}
