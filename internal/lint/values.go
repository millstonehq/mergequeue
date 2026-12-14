package lint

import (
	"encoding/json"
	"strings"
)

type truth uint8

const (
	unknown truth = iota
	isTrue
	isFalse
)

type valueKind uint8

const (
	indeterminate valueKind = iota
	boolKind
	stringKind
	prefix
)

// Text is case-folded. A batch ref has a known prefix and an arbitrary suffix.
// An indeterminate value may still have a known truth in a job condition.
type value struct {
	truth truth
	kind  valueKind
	text  string
}

func boolean(b bool) value {
	if b {
		return value{isTrue, boolKind, "true"}
	}
	return value{isFalse, boolKind, "false"}
}

func literal(s string) value {
	if s == "" {
		return value{isFalse, stringKind, ""}
	}
	return value{isTrue, stringKind, s}
}

func (v value) not() value {
	if v.truth == unknown {
		return value{}
	}
	return boolean(v.truth == isFalse)
}

func equal(a, b value) value {
	if a.kind == indeterminate || b.kind == indeterminate {
		return value{}
	}
	if a.kind == b.kind {
		return boolean(a.text == b.text)
	}
	if b.kind == prefix {
		a, b = b, a
	}
	if a.kind == prefix {
		if b.kind == stringKind && strings.HasPrefix(b.text, a.text) {
			return value{}
		}
		return boolean(false)
	}
	// Actions coerces the empty string to zero and accepts JSON numbers.
	// All other strings compare unequal to both booleans.
	if b.kind == boolKind {
		a, b = b, a
	}
	var n float64
	if s := strings.TrimSpace(b.text); s != "" {
		if s == "null" || json.Unmarshal([]byte(s), &n) != nil {
			return boolean(false)
		}
	}
	return boolean(a.truth == isTrue && n == 1 || a.truth == isFalse && n == 0)
}

func stringTest(name string, source, search value) value {
	if source.kind == indeterminate || search.kind == indeterminate || search.kind == prefix {
		return value{}
	}
	s, sub := source.text, search.text
	switch name {
	case "startswith":
		if source.kind == prefix && len(sub) > len(s) && strings.HasPrefix(sub, s) {
			return value{}
		}
		return boolean(strings.HasPrefix(s, sub))
	case "contains":
		if source.kind == prefix && !strings.Contains(s, sub) {
			return value{}
		}
		return boolean(strings.Contains(s, sub))
	case "endswith":
		if source.kind == prefix && sub != "" {
			return value{}
		}
		return boolean(strings.HasSuffix(s, sub))
	}
	return value{}
}
