package lint

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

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

// Evaluate dependencies first, but expose only a job's direct needs to its if.
// A missing dependency or a cycle gives no evidence that a job was skipped.
func excludedJobs(w *actionlint.Workflow) map[string]bool {
	excluded := make(map[string]bool)
	var visit func(string) bool
	visit = func(id string) bool {
		if skip, seen := excluded[id]; seen {
			return skip
		}
		excluded[id] = false
		job := w.Jobs[id]
		if job == nil {
			return false
		}
		skipped := make(map[string]bool)
		for _, need := range job.Needs {
			name := strings.ToLower(need.Value)
			skipped[name] = visit(name)
		}
		excluded[id] = batchCondition(text(job.If), skipped) == isFalse
		return excluded[id]
	}
	for id := range w.Jobs {
		visit(id)
	}
	return excluded
}

func readActions(root string) ([]workflow, error) {
	dir := filepath.Join(root, actionsDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	repo, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer repo.Close()
	reader := actionsReader{root: repo, composites: make(map[string]*compositeAction)}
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
		w, err := reader.parseWorkflow(file, data)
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

func (r *actionsReader) parseWorkflow(file string, data []byte) (workflow, error) {
	raw, err := parseActions(data)
	if err != nil {
		return workflow{}, err
	}
	w := workflow{name: text(raw.Name), file: file}
	if w.name == "" {
		w.name = file // GitHub displays the workflow path when name is omitted.
	}
	for _, event := range raw.On {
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
	excluded := excludedJobs(raw)
	for _, rawJob := range slices.SortedFunc(maps.Values(raw.Jobs), func(a, b *actionlint.Job) int {
		return strings.Compare(a.ID.Value, b.ID.Value)
	}) {
		id := rawJob.ID.Value
		j := job{id: id, excludesBatch: excluded[strings.ToLower(id)]}
		if t := rawJob.TimeoutMinutes; t != nil {
			j.timeout.dynamic = t.Expression != nil
			if float64(int(t.Value)) == t.Value {
				j.timeout.minutes = int(t.Value)
			}
		}
		if err := r.readSteps(&j, rawJob.Steps); err != nil {
			return workflow{}, fmt.Errorf("job %s: %w", j.id, err)
		}
		w.jobs = append(w.jobs, j)
	}
	return w, nil
}
