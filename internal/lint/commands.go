package lint

import (
	"flag"
	"io"
	"path"
	"regexp"
	"strings"

	"github.com/rhysd/actionlint"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/pattern"
	"mvdan.cc/sh/v3/syntax"
)

var testIDsReference = regexp.MustCompile(`\$MQ_TEST_IDS_FILE\b|\$\{MQ_TEST_IDS_FILE\}`)

func (r *actionsReader) readSteps(j *job, steps []*actionlint.Step) error {
	commands := jobCommands{job: j}
	for index, step := range steps {
		visit := func(script string, afterFailure bool) {
			commands.read(script, index == 0, afterFailure, false)
		}
		if err := r.visitStep(step, nil, nil, true, visit); err != nil {
			return err
		}
	}
	commands.finish()
	return nil
}

type jobCommands struct {
	job                  *job
	hasRerun, ignoresIDs bool
}

func (c *jobCommands) read(script string, first, afterFailure, gitLab bool) {
	j := c.job
	findCommands := mqCommands
	if gitLab {
		findCommands = shellMQCommands
	}
	for _, args := range findCommands(script) {
		command, known := shellLiteral(args[0])
		if !known {
			continue
		}
		switch command {
		case "slot":
			j.replaySlot = true
		case "report":
			literal := shellLiteral
			if gitLab {
				literal = func(word *syntax.Word) (string, bool) { return gitLabReportLiteral(word, j.id) }
			}
			report, known, invalid := parseReportOptions(args[1:], literal)
			if gitLab && (invalid || known && (report.job != j.id || report.start && (report.whole != "" || report.junit != "") ||
				!report.start && (report.whole == "" || report.rerun != "" && report.junit == ""))) {
				continue
			}
			if gitLab && !afterFailure && (!first || known && !report.start) {
				continue
			}
			if report.rerun != "" && (!gitLab || !report.start) {
				c.hasRerun = true
				c.ignoresIDs = c.ignoresIDs || !testIDsReference.MatchString(report.rerun)
			}
			j.reportArgsUnknown = j.reportArgsUnknown || !known
			if first {
				j.startReport = j.startReport || report.start && report.rerun != ""
				j.firstReportArgsUnknown = j.firstReportArgsUnknown || !known
			}
			if !report.start {
				j.finalReport = j.finalReport || afterFailure
				j.junit = j.junit || report.junit != ""
			}
		}
	}
}

func (c *jobCommands) finish() {
	c.job.rerunUsesIDs = (c.hasRerun || c.job.reportArgsUnknown) && !c.ignoresIDs
}

// Actions interpolates before the shell sees quoting, even inside single quotes.
const runtimeExpression = "${__mq_runtime_expression}"

func mqCommands(script string) [][]*syntax.Word {
	return shellMQCommands(interpolate(script, func(actionlint.ExprNode, string) string { return runtimeExpression }))
}

func shellMQCommands(script string) [][]*syntax.Word {
	// Keep complete commands from partial trees. Recovered words are unknown.
	file, _ := syntax.NewParser(syntax.RecoverErrors(1)).Parse(strings.NewReader(script), "")
	var commands [][]*syntax.Word
	syntax.Walk(file, func(n syntax.Node) bool {
		call, ok := n.(*syntax.CallExpr)
		if !ok {
			return true
		}
		args := call.Args
		// The shell parser separates assignments before a command. Assignments
		// following env are arguments of the wrapper.
		for len(args) >= 2 {
			name, known := shellLiteral(args[0])
			if known && (name == "env" || name == "command") || envAssignment(args[0]) {
				args = args[1:]
				continue
			}
			if known && path.Base(name) == "mq" || !known && mqSuffix(args[0]) {
				commands = append(commands, args[1:])
			}
			break
		}
		return false
	})
	return commands
}

func envAssignment(word *syntax.Word) bool {
	first, ok := word.Parts[0].(*syntax.Lit)
	if !ok {
		return false
	}
	key, _, assigned := strings.Cut(first.Value, "=")
	return assigned && syntax.ValidName(key)
}

// A runtime directory can still leave a known executable, e.g. "$RUNNER_TEMP/mq".
func mqSuffix(w *syntax.Word) bool {
	parts := w.Parts
	if q, ok := parts[len(parts)-1].(*syntax.DblQuoted); ok {
		parts = q.Parts
	}
	if len(parts) == 0 {
		return false
	}
	lit, ok := parts[len(parts)-1].(*syntax.Lit)
	return ok && strings.HasSuffix(lit.Value, "/mq")
}

// Let mvdan resolve quotes and escapes only for literal words. Never expand
// variables, look up users, or run command substitutions.
func shellLiteral(w *syntax.Word) (string, bool) {
	if w.End().IsRecovered() || syntax.SplitBraces(w) {
		return "", false
	}
	for i, part := range w.Parts {
		if lit, ok := part.(*syntax.Lit); ok && (i == 0 && strings.HasPrefix(lit.Value, "~") || pattern.HasMeta(lit.Value, 0)) {
			return "", false
		}
	}
	for node := range syntax.Preorder(w) {
		switch node.(type) {
		case *syntax.Word, *syntax.Lit, *syntax.SglQuoted, *syntax.DblQuoted:
		default:
			return "", false
		}
	}
	s, err := expand.Literal(nil, w)
	return s, err == nil && !strings.Contains(s, runtimeExpression)
}

type reportFlags struct {
	start                    bool
	junit, rerun, job, whole string
}

func reportOptions(words []*syntax.Word) (reportFlags, bool) {
	report, known, _ := parseReportOptions(words, shellLiteral)
	return report, known
}

func parseReportOptions(words []*syntax.Word, literal func(*syntax.Word) (string, bool)) (reportFlags, bool, bool) {
	args := make([]string, len(words))
	for i, w := range words {
		arg, ok := literal(w)
		if !ok {
			return reportFlags{}, false, false
		}
		args[i] = arg
	}
	var report reportFlags
	flags := flag.NewFlagSet("report", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.BoolVar(&report.start, "start", false, "")
	flags.StringVar(&report.junit, "junit", "", "")
	flags.StringVar(&report.rerun, "rerun", "", "")
	flags.StringVar(&report.job, "job", "", "")
	flags.StringVar(&report.whole, "whole", "", "")
	flags.String("test-id", "", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return reportFlags{}, false, true
	}
	return report, true, false
}
