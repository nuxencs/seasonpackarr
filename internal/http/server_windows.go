// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package http

import "syscall"

// errAddrInUse is WSAEADDRINUSE. The syscall package has no name for it, and its EADDRINUSE is a Go-only value that
// bind never returns on Windows.
const errAddrInUse syscall.Errno = 10048
