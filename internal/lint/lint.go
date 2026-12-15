// Package lint checks the CI configuration mq needs.
package lint

import (
	"fmt"
	"maps"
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
	reportAlways = "report-always"
	reportStart  = "report-start"
	junit        = "junit"
	rerunIDs     = "rerun-reads-ids"
	replayFits   = "replay-fits"
)

var defaults = map[string]Level{
	batchTrigger: Enforce, noStateCI: Enforce, reportAlways: Enforce, replayFits: Enforce,
	reportStart: Observe, junit: Observe, rerunIDs: Observe,
}

// Levels contains optional overrides for the default rule levels.
type Levels map[string]Level

func (levels Levels) Validate() error {
	for _, rule := range slices.Sorted(maps.Keys(levels)) {
		if _, ok := defaults[rule]; !ok {
			return fmt.Errorf("unknown [lint] rule %q", rule)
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

// workflow contains only the CI facts used by the rules. Readers derive them
// from their provider's event filters, step conditions and command syntax.
type workflow struct {
	name, file    string
	batchPush     bool
	statePush     bool
	temporaryPush bool
	jobs          []job
}

type job struct {
	id                                        string
	timeout                                   jobTimeout
	excludesBatch, allowFailure               bool
	replaySlot, finalReport                   bool
	startReport, junit, rerunUsesIDs          bool
	firstReportArgsUnknown, reportArgsUnknown bool
}

type jobTimeout struct {
	minutes int
	dynamic bool
}

// CheckGitHubActions checks the workflows under root against the required
// workflow names from mergequeue.toml.
func CheckGitHubActions(root string, required []string, levels Levels) ([]Finding, error) {
	workflows, err := readActions(root)
	if err != nil {
		return nil, err
	}
	return check(workflows, required, levels), nil
}

func check(workflows []workflow, required []string, levels Levels) []Finding {
	var findings findings
	add := func(rule, location, message string) {
		findings.add(levels, rule, location, message)
	}

	var slots []struct {
		location string
		timeout  jobTimeout
	}
	for _, w := range workflows {
		if w.statePush {
			add(noStateCI, w.file, "push can trigger on mq/state")
		}
		if w.temporaryPush {
			add(noStateCI, w.file, "push can trigger on mq/tmp-*")
		}
		for _, j := range w.jobs {
			// A separate replay workflow runs on dispatch, outside the batch context.
			if j.replaySlot && !(j.excludesBatch && slices.Contains(required, w.name)) {
				slots = append(slots, struct {
					location string
					timeout  jobTimeout
				}{w.file + ":" + j.id, j.timeout})
			}
		}
	}

	longest := 0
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
			if len(w.jobs) == 0 {
				add(reportAlways, w.file, "required workflow has no jobs that can report")
			}
			for _, j := range w.jobs {
				if j.excludesBatch {
					continue
				}
				location := w.file + ":" + j.id
				findings.checkReports(levels, location, j)
				if j.timeout.dynamic {
					continue
				}
				if j.timeout.minutes <= 0 {
					add(replayFits, location, "required job needs a positive, static timeout-minutes")
				}
				longest = max(longest, j.timeout.minutes)
			}
		}
		if !found {
			add(batchTrigger, "mergequeue.toml", fmt.Sprintf("required workflow %q was not found", name))
		}
	}

	if len(slots) == 0 {
		add(replayFits, "CI workflows", "no replay job runs mq slot")
	}
	for _, slot := range slots {
		if slot.timeout.dynamic {
			continue
		}
		if slot.timeout.minutes <= 0 {
			add(replayFits, slot.location, "replay job needs a positive, static timeout-minutes")
		} else if slot.timeout.minutes < longest {
			add(replayFits, slot.location, fmt.Sprintf("replay timeout-minutes is %d and must be at least %d", slot.timeout.minutes, longest))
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

func (f *findings) checkReports(levels Levels, location string, j job) {
	if !j.finalReport {
		f.add(levels, reportAlways, location, "job needs a completion mq report step that runs after failure")
	}
	if !j.startReport && !j.firstReportArgsUnknown {
		f.add(levels, reportStart, location, "first step must run mq report --start with --rerun")
	}
	if !j.junit && !j.reportArgsUnknown {
		f.add(levels, junit, location, "completion mq report needs --junit")
	}
	if !j.rerunUsesIDs {
		f.add(levels, rerunIDs, location, "the --rerun command must reference $MQ_TEST_IDS_FILE")
	}
}

type requiredGitLabJob struct {
	name     string
	names    []string
	complete bool
}

type gitLabFacts struct {
	jobs                   map[string]job
	required               []requiredGitLabJob
	replaySlot, replayName bool
}

func checkGitLabFacts(facts gitLabFacts, levels Levels) []Finding {
	const file = ".gitlab-ci.yml"
	var f findings
	for _, required := range facts.required {
		if !required.complete {
			f.add(levels, batchTrigger, "mergequeue.toml", fmt.Sprintf("required job %q or one of its shards was not found", required.name))
		}
		for _, id := range required.names {
			j := facts.jobs[id]
			location := file + ":" + id
			if j.allowFailure {
				f.add(levels, batchTrigger, location, "required job must not allow failure")
			}
			f.checkReports(levels, location, j)
		}
	}
	if !facts.replaySlot {
		f.add(levels, replayFits, "CI workflows", "no replay job runs mq slot")
	}
	if !facts.replayName {
		f.add(levels, replayFits, file, "workflow:name must use $MQ_REPLAY_NAME")
	}
	return f
}
