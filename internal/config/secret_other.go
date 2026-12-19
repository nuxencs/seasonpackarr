// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

//go:build !unix

package config

import (
	"fmt"
	"os"
)

func openSecretFile(path string) (*os.File, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("could not be read: %w", unwrapPathError(err))
	}
	if err := checkSecretFileInfo(info); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("could not be read: %w", unwrapPathError(err))
	}
	return f, nil
}
