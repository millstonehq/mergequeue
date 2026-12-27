// Package lint checks the CI configuration mq needs.
package lint

import (
	"fmt"
	"maps"
	"path"
	"slices"
)

type Level string

const (
	Off     Level = "off"
	Observe Level = "observe"
	Enforce Level = "enforce"
)

const (
	batchTrigger = "batch-trigger"
	noStateCI    = "no-state-ci"
	replayFits   = "replay-fits"
)

var defaults = map[string]Level{
	batchTrigger: Enforce, noStateCI: Enforce, replayFits: Enforce,
}

// Levels contains optional overrides for the default rule levels.
type Levels map[string]Level

func (levels Levels) Validate() error {
	for _, rule := range slices.Sorted(maps.Keys(levels)) {
		// Retired rule overrides remain valid in existing configurations.
		switch rule {
		case "report-start", "report-always", "junit", "rerun-reads-ids":
		default:
			if _, ok := defaults[rule]; !ok {
				return fmt.Errorf("unknown [lint] rule %q", rule)
			}
		}
		switch levels[rule] {
		case Off, Observe, Enforce:
		default:
			return fmt.Errorf("[lint] %s must be off, observe or enforce", rule)
		}
	}
	return nil
}

type Finding struct {
	Rule     string
	Level    Level
	Location string
	Message  string
}

type workflow struct {
	name, file    string
	batchPush     bool
	statePush     bool
	temporaryPush bool
	replayIssues  []string
}

// CheckGitHubActions checks required workflow names and the replay file from mergequeue.toml.
func CheckGitHubActions(root string, required []string, replay string, levels Levels) ([]Finding, error) {
	workflows, err := readActions(root)
	if err != nil {
		return nil, err
	}
	return check(workflows, required, replay, levels), nil
}

func check(workflows []workflow, required []string, replay string, levels Levels) []Finding {
	var findings findings
	add := func(rule, location, message string) {
		findings.add(levels, rule, location, message)
	}

	replayFound := false
	for _, w := range workflows {
		if w.statePush {
			add(noStateCI, w.file, "push can trigger on mq/state")
		}
		if w.temporaryPush {
			add(noStateCI, w.file, "push can trigger on mq/tmp-*")
		}
		if path.Base(w.file) == path.Base(replay) {
			replayFound = true
			for _, issue := range w.replayIssues {
				add(replayFits, w.file, issue)
			}
		}
	}
	if !replayFound {
		add(replayFits, "mergequeue.toml", fmt.Sprintf("replay workflow %q was not found", replay))
	}
	for _, name := range required {
		found := false
		for _, w := range workflows {
			if w.name != name {
				continue
			}
			found = true
			if !w.batchPush {
				add(batchTrigger, w.file, "required workflow must run on every mq/batch-* push without path filters")
			}
		}
		if !found {
			add(batchTrigger, "mergequeue.toml", fmt.Sprintf("required workflow %q was not found", name))
		}
	}

	return findings
}

type findings []Finding

func (f *findings) add(levels Levels, rule, location, message string) {
	level := levels[rule]
	if level == "" {
		level = defaults[rule]
	}
	if level != Off {
		*f = append(*f, Finding{rule, level, location, message})
	}
}

type requiredGitLabJob struct {
	name     string
	names    []string
	complete bool
}

type gitLabFacts struct {
	allowFailure map[string]bool
	required     []requiredGitLabJob
	replayName   bool
}

func checkGitLabFacts(facts gitLabFacts, levels Levels) []Finding {
	const file = ".gitlab-ci.yml"
	var f findings
	for _, required := range facts.required {
		if !required.complete {
			f.add(levels, batchTrigger, "mergequeue.toml", fmt.Sprintf("required job %q or one of its shards was not found", required.name))
		}
		for _, id := range required.names {
			location := file + ":" + id
			if facts.allowFailure[id] {
				f.add(levels, batchTrigger, location, "required job must not allow failure")
			}
		}
	}
	if !facts.replayName {
		f.add(levels, replayFits, file, "workflow:name must use $MQ_REPLAY_NAME")
	}
	return f
}
