package lint

import (
	"regexp"
	"strings"
)

// Match quoted literals and identifiers as whole tokens. Only status calls
// outside string literals can override the implicit success() check.
var conditionToken = regexp.MustCompile(`(?i)'(?:[^']|'')*'|\b(always|cancelled|failure)\s*\(\s*\)|[a-z_][a-z0-9_-]*`)

func runsAfterFailure(expr string) bool {
	for _, token := range conditionToken.FindAllStringSubmatch(expr, -1) {
		if token[1] != "" {
			// The remaining condition may depend on runtime context.
			return true
		}
	}
	return false
}

var (
	conditionDelimiter = regexp.MustCompile(`'(?:[^']|'')*'|"(?:[^"]|"")*"|&&|\|\||[()\[\]]`)
	eventComparison    = regexp.MustCompile(`(?i)^\s*(github\.event_name|'[a-z_0-9-]+'|"[a-z_0-9-]+")\s*(==|!=)\s*(github\.event_name|'[a-z_0-9-]+'|"[a-z_0-9-]+")\s*$`)
)

// excludesPush recognizes event comparisons that must be true for the job to run.
func excludesPush(expr string) bool {
	expr = strings.TrimSpace(expr)
	if strings.HasPrefix(expr, "${{") && strings.HasSuffix(expr, "}}") {
		expr = expr[3 : len(expr)-2]
	}
	start, depth := 0, 0
	excluded := false
	for _, span := range conditionDelimiter.FindAllStringIndex(expr, -1) {
		switch expr[span[0]:span[1]] {
		case "(", "[":
			depth++
		case ")", "]":
			depth--
		case "||":
			if depth == 0 {
				return false
			}
		case "&&":
			if depth == 0 {
				excluded = excluded || excludesPushComparison(expr[start:span[0]])
				start = span[1]
			}
		}
	}
	return excluded || excludesPushComparison(expr[start:])
}

func excludesPushComparison(expr string) bool {
	match := eventComparison.FindStringSubmatch(expr)
	if match == nil {
		return false
	}
	left, op, right := match[1], match[2], match[3]
	if strings.EqualFold(right, "github.event_name") {
		left, right = right, left
	}
	if !strings.EqualFold(left, "github.event_name") || strings.EqualFold(right, "github.event_name") {
		return false
	}
	isPush := strings.EqualFold(right[1:len(right)-1], "push")
	return (op == "==" && !isPush) || (op == "!=" && isPush)
}
