package lint

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

type actionsStep struct {
	If, Run, Uses string
	With          map[string]string
}

type compositeAction struct {
	Inputs map[string]struct{ Default string }
	Runs   struct {
		Using string
		Steps []actionsStep
	}
}

type actionsReader struct {
	root       *os.Root
	composites map[string]*compositeAction
}

var inputReference = regexp.MustCompile(`\$\{\{\s*inputs\.([a-zA-Z0-9_-]+)\s*\}\}`)

func (r *actionsReader) visitStep(step actionsStep, afterFailure bool, chain []string, visit func(string, bool)) error {
	if step.Run != "" {
		visit(step.Run, afterFailure)
	}
	if r.root == nil || !strings.HasPrefix(step.Uses, "./") {
		return nil
	}
	dir := path.Clean(step.Uses)
	if !fs.ValidPath(dir) || slices.Contains(chain, dir) {
		return nil
	}
	action, err := r.readComposite(dir)
	if err != nil || action == nil {
		return err
	}
	expand := func(value string) string {
		return inputReference.ReplaceAllStringFunc(value, func(expression string) string {
			name := inputReference.FindStringSubmatch(expression)[1]
			if value, supplied := step.With[name]; supplied {
				return value
			}
			return action.Inputs[name].Default
		})
	}
	chain = append(chain, dir)
	for _, inner := range action.Runs.Steps {
		expanded := actionsStep{If: expand(inner.If), Run: expand(inner.Run), Uses: inner.Uses}
		if len(inner.With) != 0 {
			expanded.With = make(map[string]string, len(inner.With))
			for name, value := range inner.With {
				expanded.With[name] = expand(value)
			}
		}
		if err := r.visitStep(expanded, afterFailure && (expanded.If == "" || runsAfterFailure(expanded.If)), chain, visit); err != nil {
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
		var action compositeAction
		if err := yaml.Unmarshal(data, &action); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if action.Runs.Using == "composite" {
			r.composites[dir] = &action
			return &action, nil
		}
		break
	}
	r.composites[dir] = nil
	return nil, nil
}
