// Package ignore matches the file paths listed under [ignore] paths.
package ignore

import (
	"fmt"
	"slices"

	"github.com/bmatcuk/doublestar/v4"
)

// Set is a list of globs over file paths. The zero Set matches nothing.
type Set struct {
	patterns []string
}

// New validates each pattern: doublestar syntax, where * stays within one path segment and
// ** crosses segments.
func New(patterns []string) (Set, error) {
	for _, p := range patterns {
		if p == "" || !doublestar.ValidatePattern(p) {
			return Set{}, fmt.Errorf("invalid ignore pattern %q", p)
		}
	}
	return Set{patterns: slices.Clone(patterns)}, nil
}

func (s Set) Empty() bool { return len(s.patterns) == 0 }

// Matches reports whether a pattern matches the whole of path, a file's path from the
// repository root. A pattern matching a directory does not match the files under it.
func (s Set) Matches(path string) bool {
	for _, p := range s.patterns {
		if ok, _ := doublestar.Match(p, path); ok {
			return true
		}
	}
	return false
}
