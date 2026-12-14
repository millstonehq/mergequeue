package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/millstonehq/mergequeue/internal/config"
	"github.com/millstonehq/mergequeue/internal/lint"
)

func runLint(args []string, out io.Writer, cfg config.Config) error {
	if len(args) != 0 {
		return errors.New("usage: mq lint")
	}
	findings, err := lint.CheckGitHubActions(".", cfg.CI.Required, cfg.Lint)
	if err != nil {
		return err
	}
	enforced := 0
	for _, finding := range findings {
		if _, err := fmt.Fprintf(out, "%s %s %s: %s\n", finding.Level, finding.Rule, finding.Location, finding.Message); err != nil {
			return err
		}
		if finding.Level == lint.Enforce {
			enforced++
		}
	}
	if enforced != 0 {
		return fmt.Errorf("lint failed with %d enforce finding(s)", enforced)
	}
	_, err = fmt.Fprintln(out, "lint passed (no enforce findings)")
	return err
}
