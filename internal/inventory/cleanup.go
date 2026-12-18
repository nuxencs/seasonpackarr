// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package inventory

import (
	"errors"
	"io"
	"maps"
	"slices"

	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/errtrace"
	"github.com/nuxencs/seasonpackarr/internal/torrentclient"
)

// CleanUp drops the connection and the inventory of each client that cfg no
// longer has or configures differently, closes shared sessions that no client
// of cfg uses anymore, prunes unused scopes on retained shared sessions, drops
// the parsed names of each endpoint and inventory scope that no client of cfg
// uses, and drops the scan result of each source folder that no client of cfg
// names. Without it, each removed client or changed host keeps a full
// inventory in memory until a restart. Then it tells the scan schedule to scan
// the new folders of cfg. It returns the sorted names of the dropped
// connections and the close errors of their adapters.
func (s *Store) CleanUp(cfg domain.Config) ([]string, error) {
	current := func(name string, client domain.Client) bool {
		configured, ok := cfg.Clients[name]
		return ok && configured != nil && configured.Equal(client)
	}
	usedConnKeys := make(map[torrentclient.ConnectionKey]struct{}, len(cfg.Clients))
	usedSlots := make(map[inventorySlotKey]bool, len(cfg.Clients))
	usedKeys := make(map[parsedNamesKey]bool, len(cfg.Clients))
	activeScopesByConn := make(map[torrentclient.ConnectionKey]map[string]struct{}, len(cfg.Clients))
	named := make(map[string]struct{})
	for _, client := range cfg.Clients {
		if client != nil {
			connKey := torrentclient.ConnectionKeyOf(*client)
			scopeKey := client.Inventory.Key()
			usedConnKeys[connKey] = struct{}{}
			usedSlots[inventorySlotKey{connKey: connKey, scope: scopeKey}] = true
			usedKeys[parsedNamesKeyFor(*client)] = true
			if activeScopesByConn[connKey] == nil {
				activeScopesByConn[connKey] = make(map[string]struct{})
			}
			activeScopesByConn[connKey][scopeKey] = struct{}{}
			for _, folder := range client.SourceFolders {
				named[folder] = struct{}{}
			}
		}
	}

	type pruneWork struct {
		pruner torrentclient.ScopePruner
		scopes map[string]struct{}
	}
	var (
		dropped []string
		closers []io.Closer
		prunes  []pruneWork
	)
	s.mu.Lock()
	// The checks and deletes share one lock, so no request can store data for cfg
	// between a check and its delete, and no read can miss the count of this clean-up.
	maps.DeleteFunc(s.inventories, func(key inventorySlotKey, sl *slot) bool {
		return !usedSlots[key] || sl.fuzzy != cfg.FuzzyMatching
	})
	for name, conn := range s.connections {
		if current(name, conn.config) {
			continue
		}
		delete(s.connections, name)
		dropped = append(dropped, name)
		if conn.shared == nil {
			if closer, ok := conn.adapter.(io.Closer); ok {
				closers = append(closers, closer)
			}
		}
	}
	for connKey, sess := range s.shared {
		if _, ok := usedConnKeys[connKey]; !ok {
			delete(s.shared, connKey)
			if closer, ok := sess.adapter.(io.Closer); ok {
				closers = append(closers, closer)
			}
			continue
		}
		if pruner, ok := sess.adapter.(torrentclient.ScopePruner); ok {
			prunes = append(prunes, pruneWork{pruner: pruner, scopes: activeScopesByConn[connKey]})
		}
	}
	s.cleanUps++
	s.activeConnKeys = usedConnKeys
	maps.DeleteFunc(s.parsed, func(key parsedNamesKey, _ parsedNames) bool {
		return !usedKeys[key]
	})
	s.namedFolders = named
	maps.DeleteFunc(s.folderScans, func(folder string, _ folderScan) bool {
		_, ok := named[folder]
		return !ok
	})
	s.mu.Unlock()

	for _, p := range prunes {
		p.pruner.PruneScopes(p.scopes)
	}
	slices.Sort(dropped)
	// One pending signal stands for any number of clean-ups, because the schedule reads the newest snapshot.
	select {
	case s.reloaded <- struct{}{}:
	default:
	}

	// A request can still hold a dropped adapter. See the Close contract of
	// torrentclient.TorrentClient.
	var closeErrs []error
	for _, closer := range closers {
		if err := closer.Close(); err != nil {
			closeErrs = append(closeErrs, errtrace.WithStack(err))
		}
	}
	return dropped, errors.Join(closeErrs...)
}
