package forge

import (
	"errors"
	"slices"
	"strings"

	"github.com/millstonehq/mergequeue/internal/ignore"
)

// ErrIncomplete reports a tree listing that GitHub cut short. A partial listing cannot show
// that two trees agree, so callers treat it as a difference.
var ErrIncomplete = errors.New("the tree listing is incomplete")

// Entry is one leaf of a recursive tree listing: a file, a symlink or a submodule.
type Entry struct {
	Path string
	Mode string // 100644, 100755, 120000 or 160000
	Type string // blob or commit
	SHA  string
}

// Difference is a path whose leaf differs between two trees. Structural is true when the
// difference is more than new content at a file path: a changed mode or type, a submodule on
// either side, or a file on one side where the other has a directory.
type Difference struct {
	Path       string
	Structural bool
}

// Diff returns every path whose leaf differs between a and b, sorted by path.
func Diff(a, b []Entry) []Difference {
	left, right := index(a), index(b)
	var out []Difference
	for path, x := range left {
		y, ok := right[path]
		switch {
		case !ok:
			out = append(out, Difference{Path: path, Structural: x.Type != "blob" || hasUnder(right, path)})
		case x != y:
			out = append(out, Difference{Path: path, Structural: x.Mode != y.Mode || x.Type != y.Type || x.Type != "blob"})
		}
	}
	for path, y := range right {
		if _, ok := left[path]; !ok {
			out = append(out, Difference{Path: path, Structural: y.Type != "blob" || hasUnder(left, path)})
		}
	}
	slices.SortFunc(out, func(p, q Difference) int { return strings.Compare(p.Path, q.Path) })
	return out
}

func index(entries []Entry) map[string]Entry {
	m := make(map[string]Entry, len(entries))
	for _, e := range entries {
		m[e.Path] = e
	}
	return m
}

// hasUnder reports whether the tree has a leaf below dir, so that dir is a directory there.
func hasUnder(tree map[string]Entry, dir string) bool {
	for path := range tree {
		if strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}

// OnlyIgnored reports whether every difference is new content, or an added or removed file,
// at a path the set matches. It is false for an empty set.
func OnlyIgnored(diffs []Difference, set ignore.Set) bool {
	if set.Empty() {
		return false
	}
	for _, d := range diffs {
		if d.Structural || !set.Matches(d.Path) {
			return false
		}
	}
	return true
}

// FirstNotIgnored returns the first difference OnlyIgnored refuses, for messages.
func FirstNotIgnored(diffs []Difference, set ignore.Set) (Difference, bool) {
	for _, d := range diffs {
		if d.Structural || !set.Matches(d.Path) {
			return d, true
		}
	}
	return Difference{}, false
}
