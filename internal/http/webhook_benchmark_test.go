// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package http

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"text/template"
)

var benchmarkWebhookReqSink webhookRequest

func BenchmarkDecodeWebhookBody(b *testing.B) {
	torrent := make([]byte, 500*1024)
	for i := range torrent {
		torrent[i] = byte(i * 31)
	}
	payload, err := json.Marshal(map[string]string{
		"name":       "Show.S01.1080p.WEB-DL.DDP5.1.H.264-GRP",
		"clientname": "default",
		"torrent":    template.JSEscapeString(fmt.Sprint(torrent)),
	})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req, unknown, err := decodeWebhookBody(bytes.NewReader(payload))
		if err != nil || len(unknown) != 0 {
			b.Fatalf("decode failed: err=%v unknown=%v", err, unknown)
		}
		benchmarkWebhookReqSink = req
	}
}
