package lint

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"
)

const actionsDir = ".github/workflows"
const batchPrefix = "mq/batch-"

type actionsWorkflow struct {
	Name string
	On   yaml.Node
	Jobs map[string]struct {
		If      string
		Needs   jobNeeds
		Timeout string `yaml:"timeout-minutes"`
		Steps   []actionsStep
	}
}

type jobNeeds []string

func (n *jobNeeds) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		*n = jobNeeds{node.Value}
		return nil
	}
	return node.Decode((*[]string)(n))
}

// Evaluate dependencies first, but expose only a job's direct needs to its if.
// A missing dependency or a cycle gives no evidence that a job was skipped.
func (w actionsWorkflow) excludedJobs() map[string]bool {
	excluded := make(map[string]bool)
	var visit func(string) bool
	visit = func(id string) bool {
		if skip, seen := excluded[id]; seen {
			return skip
		}
		excluded[id] = false
		job := w.Jobs[id]
		skipped := make(map[string]bool)
		for _, need := range job.Needs {
			skipped[strings.ToLower(need)] = visit(need)
		}
		excluded[id] = batchCondition(job.If, skipped) == isFalse
		return excluded[id]
	}
	for id := range w.Jobs {
		visit(id)
	}
	return excluded
}

type pushFilter struct {
	Branches       []string
	BranchesIgnore []string `yaml:"branches-ignore"`
	Tags           []string
	TagsIgnore     []string `yaml:"tags-ignore"`
	Paths          []string
	PathsIgnore    []string `yaml:"paths-ignore"`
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

func (r *actionsReader) parseWorkflow(file string, data []byte) (workflow, error) {
	var raw actionsWorkflow
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return workflow{}, err
	}
	w := workflow{name: raw.Name, file: file}
	if w.name == "" {
		w.name = file // GitHub displays the workflow path when name is omitted.
	}
	push, err := actionsPush(raw.On)
	if err != nil {
		return workflow{}, err
	}
	if push != nil && push.includesBranches() {
		matches, err := compileBranches(*push)
		if err != nil {
			return workflow{}, err
		}
		w.statePush, _ = matches.coverage("mq/state", false)
		w.temporaryPush, _ = matches.coverage("mq/tmp-", true)
		_, allBatches := matches.coverage(batchPrefix, true)
		w.batchPush = allBatches && push.Paths == nil && push.PathsIgnore == nil
	}
	excluded := raw.excludedJobs()
	for _, id := range slices.Sorted(maps.Keys(raw.Jobs)) {
		rawJob := raw.Jobs[id]
		j := job{id: id, excludesBatch: excluded[id]}
		j.timeout.minutes, _ = strconv.Atoi(rawJob.Timeout)
		j.timeout.dynamic = strings.Contains(rawJob.Timeout, "${{")
		hasRerun, allRerunsUseIDs := false, true
		for index, step := range rawJob.Steps {
			visit := func(script string, afterFailure bool) {
				for _, command := range shellCommands(script) {
					args, ok := mqArgs(command)
					if !ok {
						continue
					}
					switch args[0].value {
					case "slot":
						j.replaySlot = true
					case "report":
						var rerun, junit option
						var start bool
						options, unknown := reportOptions(args[1:])
						for _, opt := range options {
							unknown = unknown || opt.dynamic
							switch opt.name {
							case "start":
								start, _ = strconv.ParseBool(opt.value)
							case "rerun":
								rerun = opt
							case "junit":
								junit = opt
							}
						}
						if rerun.value != "" && !unknown {
							hasRerun = true
							allRerunsUseIDs = allRerunsUseIDs && testIDsReference.MatchString(rerun.value)
						}
						j.reportArgsUnknown = j.reportArgsUnknown || unknown
						if index == 0 {
							j.startReport = j.startReport || (start && rerun.value != "")
							j.firstReportArgsUnknown = j.firstReportArgsUnknown || unknown
						}
						if !start || unknown {
							j.finalReport = j.finalReport || afterFailure
							j.junit = j.junit || junit.value != ""
						}
					}
				}
			}
			if err := r.visitStep(step, runsAfterFailure(step.If), nil, visit); err != nil {
				return workflow{}, fmt.Errorf("job %s: %w", id, err)
			}
		}
		j.rerunUsesIDs = (hasRerun || j.reportArgsUnknown) && allRerunsUseIDs
		w.jobs = append(w.jobs, j)
	}
	return w, nil
}

func (p pushFilter) includesBranches() bool {
	return p.Branches != nil || p.BranchesIgnore != nil || (p.Tags == nil && p.TagsIgnore == nil)
}

func actionsPush(on yaml.Node) (*pushFilter, error) {
	switch on.Kind {
	case yaml.AliasNode:
		return actionsPush(*on.Alias)
	case yaml.ScalarNode:
		if on.Value == "push" {
			return &pushFilter{}, nil
		}
	case yaml.SequenceNode:
		for _, event := range on.Content {
			if event.Value == "push" {
				return &pushFilter{}, nil
			}
		}
	case yaml.MappingNode:
		for i := 0; i < len(on.Content); i += 2 {
			if on.Content[i].Value != "push" {
				continue
			}
			var push pushFilter
			if err := on.Content[i+1].Decode(&push); err != nil {
				return nil, err
			}
			return &push, nil
		}
	}
	return nil, nil
}
