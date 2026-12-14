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

// Bare conditions also accept simple double-quoted words. Inside ${{ }},
// strings use single quotes with a doubled quote for a literal apostrophe.
var expressionToken = regexp.MustCompile(`^(?:'(?:[^']|'')*'|"[a-z0-9_-]+"|[a-z_][a-z0-9_-]*(?:\.(?:[a-z_][a-z0-9_-]*|\*))*|==|!=|&&|\|\||[!(),])`)

type conditionParser struct {
	tokens  []string
	skipped map[string]bool
	invalid bool
}

// batchCondition distinguishes an unknown operand from a malformed expression.
// Both sides of every operator must parse, even when one decides the result.
func batchCondition(expr string, skipped map[string]bool) truth {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return isTrue
	}
	expr, wrapped := strings.CutPrefix(expr, "${{")
	if wrapped {
		var closed bool
		if expr, closed = strings.CutSuffix(expr, "}}"); !closed {
			return unknown
		}
	}
	p := conditionParser{skipped: skipped}
	for rest := strings.TrimSpace(strings.ToLower(expr)); rest != ""; {
		token := expressionToken.FindString(rest)
		if token == "" || (wrapped && token[0] == '"') {
			return unknown
		}
		p.tokens = append(p.tokens, token)
		rest = strings.TrimLeft(rest[len(token):], " \r\n\t")
	}
	result := p.or()
	if p.invalid || len(p.tokens) != 0 {
		return unknown
	}
	return result.truth
}

func (p *conditionParser) peek() string {
	if len(p.tokens) == 0 {
		return ""
	}
	return p.tokens[0]
}

func (p *conditionParser) take(token string) bool {
	if p.peek() != token {
		return false
	}
	p.tokens = p.tokens[1:]
	return true
}

// && and || return an operand. With an unknown left operand, sometimes
// only the truth of the result is known, not its value in a comparison.
func (p *conditionParser) or() value {
	left := p.and()
	for p.take("||") {
		right := p.and()
		if left.truth == isFalse {
			left = right
		} else if left.truth == unknown && right.truth == isTrue {
			left = value{truth: isTrue}
		}
	}
	return left
}

func (p *conditionParser) and() value {
	left := p.comparison()
	for p.take("&&") {
		right := p.comparison()
		if left.truth == isTrue {
			left = right
		} else if left.truth == unknown && right.truth == isFalse {
			left = value{truth: isFalse}
		}
	}
	return left
}

func (p *conditionParser) comparison() value {
	left := p.unary()
	for p.peek() == "==" || p.peek() == "!=" {
		op := p.peek()
		p.take(op)
		left = equal(left, p.unary())
		if op == "!=" {
			left = left.not()
		}
	}
	return left
}

func (p *conditionParser) unary() value {
	if p.take("!") {
		return p.unary().not()
	}
	if p.take("(") {
		v := p.or()
		if !p.take(")") {
			p.invalid = true
		}
		return v
	}
	token := p.peek()
	switch token {
	case "", ")", ",", "==", "!=", "&&", "||":
		p.invalid = true
		return value{}
	}
	p.take(token)
	switch token {
	case "true", "false":
		return boolean(token == "true")
	case "github.event_name":
		return literal("push")
	case "github.ref":
		return value{truth: isTrue, kind: prefix, text: "refs/heads/" + batchPrefix}
	case "github.ref_name":
		return value{truth: isTrue, kind: prefix, text: batchPrefix}
	}
	if token[0] == '\'' || token[0] == '"' {
		return literal(strings.ReplaceAll(token[1:len(token)-1], "''", "'"))
	}
	if p.take("(") {
		return p.call(token)
	}
	parts := strings.Split(token, ".")
	if len(parts) == 3 && parts[0] == "needs" && parts[2] == "result" && p.skipped[parts[1]] {
		return literal("skipped")
	}
	return value{}
}

func (p *conditionParser) call(name string) value {
	var args []value
	if !p.take(")") {
		args = append(args, p.or())
		for p.take(",") {
			args = append(args, p.or())
		}
		if !p.take(")") {
			p.invalid = true
		}
	}
	switch name {
	case "always", "success", "failure", "cancelled":
		if len(args) != 0 {
			p.invalid = true
		}
		if name == "always" {
			return boolean(true)
		}
	case "startswith", "contains", "endswith":
		if len(args) != 2 {
			p.invalid = true
			return value{}
		}
		return stringTest(name, args[0], args[1])
	}
	return value{}
}
