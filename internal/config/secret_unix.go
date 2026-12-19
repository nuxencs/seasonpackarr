// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

//go:build unix

package config

import (
	"fmt"
	"os"
	"syscall"
)

// openSecretFile opens path without blocking on a FIFO so readSecretFile can inspect f.Stat and reject special files before reading.
func openSecretFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("could not be read: %w", unwrapPathError(err))
	}
	return f, nil
}
