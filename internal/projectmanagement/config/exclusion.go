package config

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// ErrInvalidExclusionPattern is returned when a pattern is syntactically invalid
// (e.g. an unclosed character class) (AC-006).
var ErrInvalidExclusionPattern = errors.New("config: invalid exclusion pattern")

// ExclusionRules is the ordered list of glob patterns that determine which files
// the next IngestionJob skips. A pattern prefixed with "!" re-includes
// (overrides) a path that an earlier pattern excluded — this is how vendor/ can be
// explicitly enabled (AC-007). Last matching rule wins.
type ExclusionRules struct {
	Patterns []string `json:"patterns"`
}

// DefaultExclusionRules are the patterns a project gets by default (AC-005).
func DefaultExclusionRules() ExclusionRules {
	return ExclusionRules{Patterns: []string{
		"node_modules/",
		"vendor/",
		".git/",
		"dist/",
		"build/",
		"*.min.js",
	}}
}

// Validate checks every pattern is syntactically valid (AC-006). The optional
// leading "!" (re-include) and trailing "/" (directory) markers are stripped
// before the glob syntax is checked.
func (r ExclusionRules) Validate() error {
	for _, raw := range r.Patterns {
		pat := strings.TrimSpace(raw)
		pat = strings.TrimPrefix(pat, "!")
		pat = strings.TrimSuffix(pat, "/")
		if pat == "" {
			return fmt.Errorf("%w: empty pattern %q", ErrInvalidExclusionPattern, raw)
		}
		if _, err := path.Match(pat, ""); err != nil {
			return fmt.Errorf("%w: %q: %v", ErrInvalidExclusionPattern, raw, err)
		}
	}
	return nil
}

// Excluded reports whether the given repository-relative file path is excluded by
// these rules. It honours "!" re-include overrides with last-match-wins semantics.
// The real skipping is performed by CTX-002 at ingestion time; this method makes
// the rule semantics testable in isolation (AC-005, AC-007).
func (r ExclusionRules) Excluded(file string) bool {
	file = strings.TrimPrefix(file, "/")
	excluded := false
	for _, raw := range r.Patterns {
		neg := strings.HasPrefix(raw, "!")
		pat := strings.TrimPrefix(raw, "!")
		if matchPattern(pat, file) {
			excluded = !neg
		}
	}
	return excluded
}

func matchPattern(pat, file string) bool {
	pat = strings.TrimSpace(pat)
	dir := strings.HasSuffix(pat, "/")
	pat = strings.TrimSuffix(pat, "/")
	if pat == "" {
		return false
	}
	// Directory prefix match: "vendor/" matches "vendor/foo/bar.go".
	if file == pat || strings.HasPrefix(file, pat+"/") {
		return true
	}
	if dir {
		return false
	}
	// Glob match against the full path and the basename.
	if ok, _ := path.Match(pat, file); ok {
		return true
	}
	if ok, _ := path.Match(pat, path.Base(file)); ok {
		return true
	}
	return false
}
