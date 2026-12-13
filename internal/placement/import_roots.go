// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package placement

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"
)

// rootLocks serializes attempts that can write to the same tree. Each
// reservation lasts through rollback or handoff to the torrent client.
type rootLocks struct {
	mu     sync.Mutex
	active map[string]chan struct{}
}

func (l *rootLocks) lock(ctx context.Context, root string) (func(), error) {
	for {
		l.mu.Lock()
		wait := l.overlapping(root)
		if wait == nil {
			if l.active == nil {
				l.active = make(map[string]chan struct{})
			}
			released := make(chan struct{})
			l.active[root] = released
			l.mu.Unlock()
			return func() {
				l.mu.Lock()
				delete(l.active, root)
				close(released)
				l.mu.Unlock()
			}, nil
		}
		l.mu.Unlock()

		select {
		case <-wait:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// overlapping returns a release signal for one conflicting attempt. The
// caller holds mu and checks again after waking.
func (l *rootLocks) overlapping(root string) <-chan struct{} {
	for other, released := range l.active {
		if containsPath(root, other) || containsPath(other, root) {
			return released
		}
	}
	return nil
}

func containsPath(parent, path string) bool {
	relative, err := filepath.Rel(parent, path)
	return err == nil && filepath.IsLocal(relative)
}

// resolveImportRoot resolves symlinks in the existing portion of the root.
// Missing directories must be reserved before an attempt creates them.
func resolveImportRoot(root string) (string, error) {
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("import root %q is not an absolute path", root)
	}
	root = filepath.Clean(root)
	resolved, err := filepath.EvalSymlinks(root)
	parent := filepath.Dir(root)
	if !errors.Is(err, fs.ErrNotExist) || parent == root {
		return resolved, err
	}
	resolvedParent, err := resolveImportRoot(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, filepath.Base(root)), nil
}
