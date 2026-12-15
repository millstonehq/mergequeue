package lint

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/rhysd/actionlint"
	"go.yaml.in/yaml/v4"
)

type compositeAction struct {
	defaults map[string]string
	steps    []*actionlint.Step
}

type actionsReader struct {
	root       *os.Root
	composites map[string]*compositeAction
}

// The lexer finds the closing braces even when a quoted string contains }}.
func interpolate(s string, replace func(actionlint.ExprNode, string) string) string {
	var out strings.Builder
	for {
		before, rest, found := strings.Cut(s, "${{")
		if !found {
			return out.String() + s
		}
		out.WriteString(before)
		lexer := actionlint.NewExprLexer(rest)
		n, err := actionlint.NewExprParser().Parse(lexer)
		if err != nil {
			return out.String() + replace(nil, "${{"+rest)
		}
		out.WriteString(replace(n, "${{"+rest[:lexer.Offset()]))
		s = rest[lexer.Offset():]
	}
}

func (r *actionsReader) visitStep(step *actionlint.Step, inputs map[string]string, chain []string, afterFailure bool, visit func(string, bool)) error {
	expand := func(s *actionlint.String) string {
		if inputs == nil {
			return text(s)
		}
		return interpolate(text(s), func(node actionlint.ExprNode, raw string) string {
			if ref, ok := node.(*actionlint.ObjectDerefNode); ok && propertyOf(ref, "inputs") {
				return inputs[ref.Property]
			}
			return raw
		})
	}
	if cond := expand(step.If); len(chain) == 0 || cond != "" {
		afterFailure = afterFailure && runsAfterFailure(cond)
	}
	if run, ok := step.Exec.(*actionlint.ExecRun); ok {
		visit(expand(run.Run), afterFailure)
		return nil
	}
	call, ok := step.Exec.(*actionlint.ExecAction)
	if !ok || r.root == nil || !strings.HasPrefix(call.Uses.Value, "./") {
		return nil
	}
	dir := path.Clean(call.Uses.Value)
	if !fs.ValidPath(dir) || slices.Contains(chain, dir) {
		return nil
	}
	action, err := r.readComposite(dir)
	if err != nil || action == nil {
		return err
	}

	args := maps.Clone(action.defaults)
	for name, input := range call.Inputs {
		args[name] = expand(input.Value)
	}
	chain = append(chain, dir)
	for _, inner := range action.steps {
		if err := r.visitStep(inner, args, chain, afterFailure, visit); err != nil {
			return err
		}
	}
	return nil
}

func (r *actionsReader) readComposite(dir string) (*compositeAction, error) {
	if action, cached := r.composites[dir]; cached {
		return action, nil
	}
	for _, name := range []string{"action.yml", "action.yaml"} {
		file := path.Join(dir, name)
		data, err := r.root.ReadFile(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		action, err := parseComposite(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		r.composites[dir] = action
		return action, nil
	}
	r.composites[dir] = nil
	return nil, nil
}

func parseComposite(data []byte) (*compositeAction, error) {
	// ActionMetadataInput discards default values. ActionMetadataRuns keeps
	// steps as []any, so parse them in a job to get the same AST as a workflow.
	var meta struct {
		Inputs map[string]struct{ Default string }
		Runs   actionlint.ActionMetadataRuns
	}
	if err := yaml.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	if meta.Runs.Using != "composite" {
		return nil, nil
	}
	job := map[string]any{"steps": meta.Runs.Steps}
	source, err := yaml.Marshal(map[string]any{"jobs": map[string]any{"action": job}})
	if err != nil {
		return nil, err
	}
	w, err := parseActions(source)
	if err != nil {
		return nil, err
	}
	defaults := make(map[string]string, len(meta.Inputs))
	for name, input := range meta.Inputs {
		defaults[strings.ToLower(name)] = input.Default
	}
	return &compositeAction{defaults, w.Jobs["action"].Steps}, nil
}
