package lint

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/rhysd/actionlint"
)

const actionsDir = ".github/workflows"
const batchPrefix = "mq/batch-"

func text(s *actionlint.String) string {
	if s == nil {
		return ""
	}
	return s.Value
}

// The tick finds a dispatched run by its exact title.
var replayTitle = regexp.MustCompile(`^mq replay \$\{\{\s*(?i:inputs\.head)\s*\}\}$`)

func readActions(root string) ([]workflow, error) {
	dir := filepath.Join(root, actionsDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var workflows []workflow
	for _, entry := range entries {
		ext := filepath.Ext(entry.Name())
		if entry.IsDir() || (ext != ".yaml" && ext != ".yml") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		file := actionsDir + "/" + entry.Name()
		w, err := parseWorkflow(file, data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		workflows = append(workflows, w)
	}
	return workflows, nil
}

// actionlint also diagnoses unrelated workflow schema issues. Only a failure
// to produce a syntax tree prevents mq from checking its own rules.
func parseActions(data []byte) (*actionlint.Workflow, error) {
	w, diagnostics := actionlint.Parse(data)
	if w == nil {
		return nil, diagnostics[0]
	}
	return w, nil
}

func parseWorkflow(file string, data []byte) (workflow, error) {
	raw, err := parseActions(data)
	if err != nil {
		return workflow{}, err
	}
	w := workflow{name: text(raw.Name), file: file}
	if w.name == "" {
		w.name = file // GitHub displays the workflow path when name is omitted.
	}
	var dispatch *actionlint.WorkflowDispatchEvent
	for _, event := range raw.On {
		if e, ok := event.(*actionlint.WorkflowDispatchEvent); ok {
			dispatch = e
			continue
		}
		push, ok := event.(*actionlint.WebhookEvent)
		// In a flow mapping like {push:, ...}, the YAML lexer keeps
		// the colon on the unquoted event name.
		if !ok || !(push.EventName() == "push" || !push.Hook.Quoted && push.EventName() == "push:") {
			continue
		}
		if push.Branches == nil && push.BranchesIgnore == nil && (push.Tags != nil || push.TagsIgnore != nil) {
			continue
		}
		matches, err := compileBranches(push)
		if err != nil {
			return workflow{}, err
		}
		w.statePush, _ = matches.coverage("mq/state", false)
		w.temporaryPush, _ = matches.coverage("mq/tmp-", true)
		_, allBatches := matches.coverage(batchPrefix, true)
		w.batchPush = allBatches && push.Paths == nil && push.PathsIgnore == nil
	}
	if dispatch == nil {
		w.replayIssues = append(w.replayIssues, "replay workflow needs a workflow_dispatch trigger")
	} else {
		for _, input := range []string{"key", "head", "commits", "jobs"} {
			if dispatch.Inputs[input] == nil {
				w.replayIssues = append(w.replayIssues, "workflow_dispatch needs input "+input)
			}
		}
	}
	if !replayTitle.MatchString(text(raw.RunName)) {
		w.replayIssues = append(w.replayIssues, "replay workflow needs run-name: mq replay ${{ inputs.head }}")
	}
	return w, nil
}
