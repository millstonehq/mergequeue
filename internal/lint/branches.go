package lint

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"

	"github.com/rhysd/actionlint"
)

type branchPattern struct {
	prog    *syntax.Prog
	include bool
}

type branchFilter struct {
	patterns       []branchPattern
	defaultInclude bool
}

func compileBranches(push *actionlint.WebhookEvent) (branchFilter, error) {
	filter := branchFilter{defaultInclude: push.Branches == nil}
	for _, group := range []*actionlint.WebhookEventFilter{push.Branches, push.BranchesIgnore} {
		if group == nil {
			continue
		}
		for _, item := range group.Values {
			original := item.Value
			pattern, negate := strings.CutPrefix(original, "!")
			expr, err := syntax.Parse(branchRegexp(pattern), syntax.Perl)
			if err != nil {
				return filter, fmt.Errorf("invalid branch filter %q: %w", original, err)
			}
			prog, err := syntax.Compile(expr.Simplify())
			if err != nil {
				return filter, err
			}
			filter.patterns = append(filter.patterns, branchPattern{prog, !negate && !filter.defaultInclude})
		}
	}
	return filter, nil
}

func branchRegexp(glob string) string {
	var expr strings.Builder
	chars := []rune(glob)
	for i := 0; i < len(chars); i++ {
		c := chars[i]
		switch c {
		case '\\':
			if i+1 < len(chars) {
				i++
				c = chars[i]
			}
			expr.WriteString(regexp.QuoteMeta(string(c)))
		case '*':
			if i+1 < len(chars) && chars[i+1] == '*' {
				i++
				expr.WriteString(".*")
			} else {
				expr.WriteString("[^/]*")
			}
		case '[':
			if end := slices.Index(chars[i+1:], ']'); end >= 0 {
				end += i + 1
				expr.WriteString(string(chars[i : end+1]))
				i = end
			} else {
				expr.WriteString("\\[")
			}
		case '?', '+':
			expr.WriteRune(c)
		default:
			expr.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return expr.String()
}

// coverage reports whether any and all branches in the family match.
// Prefixes that reach the same glob states have the same possible matches,
// so each set of states only needs to be explored once.
func (f branchFilter) coverage(prefix string, wildcard bool) (anyMatch, allMatch bool) {
	states := make([][]uint32, len(f.patterns))
	for i, pattern := range f.patterns {
		states[i] = []uint32{uint32(pattern.prog.Start)}
		for _, c := range prefix {
			states[i] = advance(pattern.prog, states[i], c)
		}
	}

	current := [][][]uint32{states}
	seen := map[string]bool{fmt.Sprint(states): true}
	alphabet := f.suffixAlphabet()
	allMatch = true
	for len(current) != 0 {
		state := current[len(current)-1]
		current = current[:len(current)-1]
		included := f.defaultInclude
		for i, pattern := range f.patterns {
			if accepts(pattern.prog, state[i]) {
				included = pattern.include
			}
		}
		anyMatch = anyMatch || included
		allMatch = allMatch && included
		if !wildcard || (anyMatch && !allMatch) {
			break
		}
		for _, c := range alphabet {
			advanced := make([][]uint32, len(f.patterns))
			for i, pattern := range f.patterns {
				advanced[i] = advance(pattern.prog, state[i], c)
			}
			key := fmt.Sprint(advanced)
			if !seen[key] {
				seen[key] = true
				current = append(current, advanced)
			}
		}
	}
	return anyMatch, allMatch
}

// Only one character per interval of equivalent glob transitions is needed.
// A single star stays within a ref component.
func (f branchFilter) suffixAlphabet() []rune {
	boundaries := map[rune]bool{128: true}
	for c := rune(33); c < 127; c++ {
		boundaries[c] = true
	}
	for _, pattern := range f.patterns {
		for _, inst := range pattern.prog.Inst {
			for _, c := range inst.Rune {
				boundaries[c] = true
				boundaries[c+1] = true
			}
		}
	}
	var alphabet []rune
	for c := range boundaries {
		if c > 32 && c != 127 && c <= 0x10ffff && !strings.ContainsRune("/~^:?*[\\", c) {
			alphabet = append(alphabet, c)
		}
	}
	slices.Sort(alphabet)
	return alphabet
}

func advance(prog *syntax.Prog, state []uint32, c rune) []uint32 {
	var next []uint32
	for pc := range closure(prog, state) {
		inst := prog.Inst[pc]
		switch inst.Op {
		case syntax.InstRune, syntax.InstRune1, syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
			if inst.MatchRune(c) {
				next = append(next, inst.Out)
			}
		}
	}
	slices.Sort(next)
	return slices.Compact(next)
}

func accepts(prog *syntax.Prog, state []uint32) bool {
	for pc := range closure(prog, state) {
		if prog.Inst[pc].Op == syntax.InstMatch {
			return true
		}
	}
	return false
}

// closure follows all transitions that consume no input.
func closure(prog *syntax.Prog, state []uint32) map[uint32]bool {
	seen := make(map[uint32]bool)
	var visit func(uint32)
	visit = func(pc uint32) {
		if seen[pc] {
			return
		}
		seen[pc] = true
		inst := prog.Inst[pc]
		switch inst.Op {
		case syntax.InstAlt, syntax.InstAltMatch:
			visit(inst.Arg)
			visit(inst.Out)
		case syntax.InstNop, syntax.InstCapture:
			visit(inst.Out)
		}
	}
	for _, pc := range state {
		visit(pc)
	}
	return seen
}
