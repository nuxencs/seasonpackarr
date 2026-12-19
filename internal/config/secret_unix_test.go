// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

//go:build unix

package config

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoad_RejectsFIFOSecretFileWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "sentinel-fifo")
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))
	linkPath := filepath.Join(dir, "sentinel-fifo-link")
	require.NoError(t, os.Symlink(fifoPath, linkPath))

	for name, path := range map[string]string{
		"named pipe":            fifoPath,
		"symlink to named pipe": linkPath,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadWithFile(t, qbitClientConfig, "SEASONPACKARR__API_TOKEN_FILE="+path)

			require.ErrorContains(t, err, "environment variable SEASONPACKARR__API_TOKEN_FILE does not point to a regular file")
			assert.NotContains(t, err.Error(), "sentinel")
		})
	}
}
