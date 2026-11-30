// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package config

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/prowlarr"
)

func validateSearch(search domain.Search) error {
	seen := make(map[int]bool)
	for _, id := range search.IndexerIDs {
		if id <= 0 || seen[id] {
			return fmt.Errorf("search.indexerIDs must contain unique positive integers")
		}
		seen[id] = true
	}
	interval, err := time.ParseDuration(search.RSSInterval)
	if err != nil || interval < 0 || (interval > 0 && interval < 10*time.Minute) {
		return fmt.Errorf("search.rssInterval must be 0s (disabled) or at least 10m")
	}
	spacing, err := time.ParseDuration(search.RequestInterval)
	if err != nil || spacing < 10*time.Second {
		return fmt.Errorf("search.requestInterval must be at least 10s")
	}
	if search.ProwlarrURL == "" && search.APIKey == "" && interval == 0 {
		return nil
	}
	if search.ProwlarrURL == "" {
		return errors.New("search.prowlarrURL (SEASONPACKARR__SEARCH_PROWLARR_URL) is required when search.apiKey or search.rssInterval is set")
	}
	// The client rejects a blank key too. It is checked here, so that the error below is always about the URL.
	if strings.TrimSpace(search.APIKey) == "" {
		return errors.New("search.apiKey (SEASONPACKARR__SEARCH_API_KEY) is required when search.prowlarrURL or search.rssInterval is set")
	}
	if _, err := prowlarr.New(search.ProwlarrURL, search.APIKey, spacing, nil); err != nil {
		return fmt.Errorf("search.prowlarrURL (SEASONPACKARR__SEARCH_PROWLARR_URL): %w", err)
	}
	return nil
}
