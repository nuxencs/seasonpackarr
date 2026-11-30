// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

//go:build !windows

package http

import "syscall"

// errAddrInUse is the error of a listen on a port in use.
const errAddrInUse = syscall.EADDRINUSE
