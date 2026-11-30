// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package release

import (
	"strings"

	"github.com/nuxencs/seasonpackarr/internal/domain"

	"github.com/autobrr/rls"
)

// SeasonKey identifies one season: the normalized show title, the region, the
// season number, and the year. Two releases are of one season when their keys
// are equal. The key is comparable and works as a map key. Build keys only with SeasonKeyOf.
type SeasonKey struct {
	title string
	// region is the country tag that rls takes out of the title ("US" and "(US)" give "USA"), so The.Office.US and
	// The.Office.UK are two shows.
	region string
	season int
	year   int
}

// SeasonKeyOf returns the season key of r under the fuzzy matching settings.
// With SkipYearCompare, the year is not part of the key.
func SeasonKeyOf(r *rls.Release, fuzzyMatching domain.FuzzyMatching) SeasonKey {
	key := SeasonKey{title: normalizeTitle(r.Title), region: r.Region, season: r.Series, year: r.Year}
	if fuzzyMatching.SkipYearCompare {
		key.year = 0
	}
	return key
}

// normalizeTitle normalizes a show title and reads a standalone "&" as "and": Sonarr writes "Will & Grace" and scene
// names write "Will.and.Grace". An "&" inside a word ("Rizzoli&Isles") stays.
func normalizeTitle(title string) string {
	words := strings.Fields(rls.MustNormalize(title))
	for i, word := range words {
		if word == "&" {
			words[i] = "and"
		}
	}
	return strings.Join(words, " ")
}
