// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package release

import (
	"strings"

	"github.com/nuxencs/seasonpackarr/internal/domain"

	"github.com/autobrr/rls"
)

// SeasonKey identifies one season: the normalized show title, the season
// number, and the year. Releases of one season have equal keys. The key holds
// no country tag, because a name with no tag joins a name with a tag:
// SeasonPack.Compare keeps two different tags apart. The key is comparable and
// works as a map key. Build keys only with SeasonKeyOf.
type SeasonKey struct {
	title  string
	season int
	year   int
}

// SeasonKeyOf returns the season key of r under the fuzzy matching settings.
// With SkipYearCompare, the year is not part of the key.
func SeasonKeyOf(r *rls.Release, fuzzyMatching domain.FuzzyMatching) SeasonKey {
	key := SeasonKey{title: NormalizeTitle(r.Title), season: r.Series, year: r.Year}
	if fuzzyMatching.SkipYearCompare {
		key.year = 0
	}
	return key
}

// NormalizeTitle normalizes a show title and reads a standalone "&" as "and": Sonarr writes "Will & Grace" and scene
// names write "Will.and.Grace". An "&" inside a word ("Rizzoli&Isles") stays. The search groups use it too.
func NormalizeTitle(title string) string {
	words := strings.Fields(rls.MustNormalize(title))
	for i, word := range words {
		if word == "&" {
			words[i] = "and"
		}
	}
	return strings.Join(words, " ")
}

// otherShow reports whether two country tags name two shows. rls takes the tag out of the title ("US" and "(US)" give
// "USA"). A name with no tag can be either show, so only two different tags are two shows.
func otherShow(region, otherRegion string) bool {
	return region != "" && otherRegion != "" && region != otherRegion
}
