// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package http

import (
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Winsock reports a port in use as WSAEADDRINUSE (10048). syscall.EADDRINUSE is a Go-only value that bind never returns
// on Windows.
func TestAddrInUse_MatchesWSAEADDRINUSE(t *testing.T) {
	const wsaeaddrinuse syscall.Errno = 10048

	assert.True(t, addrInUse(listenError("tcp", wsaeaddrinuse)))
	assert.False(t, addrInUse(listenError("tcp", syscall.WSAEACCES)))
}
