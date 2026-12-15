package lint

import (
	"regexp"
	"slices"
	"strings"

	"github.com/rhysd/actionlint"
)

// Bare conditions also accept simple double-quoted words. Leave quoted text
// inside Actions string literals and the stricter ${{ }} syntax untouched.
var bareString = regexp.MustCompile(`'[^']*'|"[a-zA-Z0-9_-]+"`)

func condition(expr string) actionlint.ExprNode {
	expr = strings.TrimSpace(expr)
	if rest, wrapped := strings.CutPrefix(expr, "${{"); wrapped {
		expr = rest
	} else {
		if strings.Contains(expr, `"`) {
			expr = bareString.ReplaceAllStringFunc(expr, func(s string) string {
				if s[0] == '"' {
					return "'" + s[1:len(s)-1] + "'"
				}
				return s
			})
		}
		expr += "}}"
	}
	lexer := actionlint.NewExprLexer(expr)
	node, err := actionlint.NewExprParser().Parse(lexer)
	if err != nil || lexer.Offset() != len(expr) {
		return nil
	}
	return node
}

// Only a status call can override the implicit success() check.
func runsAfterFailure(expr string) bool {
	found := false
	actionlint.VisitExprNode(condition(expr), func(n, _ actionlint.ExprNode, entering bool) {
		if call, ok := n.(*actionlint.FuncCallNode); entering && ok && len(call.Args) == 0 {
			switch strings.ToLower(call.Callee) {
			case "always", "failure", "cancelled":
				found = true
			}
		}
	})
	return found
}

func batchCondition(expr string, skipped map[string]bool) truth {
	if strings.TrimSpace(expr) == "" {
		return isTrue
	}
	root := condition(expr)
	if root == nil {
		return unknown
	}
	// A malformed call invalidates even a short-circuited branch.
	valid := true
	actionlint.VisitExprNode(root, func(n, _ actionlint.ExprNode, entering bool) {
		if call, ok := n.(*actionlint.FuncCallNode); entering && ok {
			signatures := actionlint.BuiltinFuncSignatures[strings.ToLower(call.Callee)]
			if len(signatures) != 0 && !slices.ContainsFunc(signatures, func(sig *actionlint.FuncSignature) bool {
				return len(call.Args) == len(sig.Params) || sig.VariableLengthParams && len(call.Args) >= len(sig.Params)-1
			}) {
				valid = false
			}
		}
	})
	if !valid {
		return unknown
	}
	return batchValue(root, skipped).truth
}

func propertyOf(n *actionlint.ObjectDerefNode, name string) bool {
	v, ok := n.Receiver.(*actionlint.VariableNode)
	return ok && v.Name == name
}

func batchValue(node actionlint.ExprNode, skipped map[string]bool) value {
	eval := func(n actionlint.ExprNode) value { return batchValue(n, skipped) }
	switch n := node.(type) {
	case *actionlint.BoolNode:
		return boolean(n.Value)
	case *actionlint.StringNode:
		return literal(strings.ToLower(n.Value))
	case *actionlint.ObjectDerefNode:
		if propertyOf(n, "github") {
			switch n.Property {
			case "event_name":
				return literal("push")
			case "ref":
				return value{truth: isTrue, kind: prefix, text: "refs/heads/" + batchPrefix}
			case "ref_name":
				return value{truth: isTrue, kind: prefix, text: batchPrefix}
			}
		}
		if dep, ok := n.Receiver.(*actionlint.ObjectDerefNode); ok && propertyOf(dep, "needs") && n.Property == "result" && skipped[dep.Property] {
			return literal("skipped")
		}
	case *actionlint.NotOpNode:
		return eval(n.Operand).not()
	case *actionlint.CompareOpNode:
		if n.Kind.IsEqualityOp() {
			v := equal(eval(n.Left), eval(n.Right))
			if n.Kind == actionlint.CompareOpNodeKindNotEq {
				return v.not()
			}
			return v
		}
	case *actionlint.LogicalOpNode:
		// && and || return an operand. Sometimes only its truth is known.
		left, right := eval(n.Left), eval(n.Right)
		decisive := isTrue
		if n.Kind == actionlint.LogicalOpNodeKindAnd {
			decisive = isFalse
		}
		if left.truth == decisive {
			return left
		}
		if left.truth != unknown {
			return right
		}
		if right.truth == decisive {
			return value{truth: decisive}
		}
	case *actionlint.FuncCallNode:
		name := strings.ToLower(n.Callee)
		switch name {
		case "always":
			return boolean(true)
		case "startswith", "endswith", "contains":
			return stringTest(name, eval(n.Args[0]), eval(n.Args[1]))
		}
	}
	return value{}
}
