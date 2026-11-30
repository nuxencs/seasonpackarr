// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package http

import "syscall"

// errAddrInUse is WSAEADDRINUSE. Only golang.org/x/sys names it, and syscall.EADDRINUSE is a Go-only value on Windows.
const errAddrInUse syscall.Errno = 10048
