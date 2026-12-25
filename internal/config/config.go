// Package config loads mergequeue.toml.
package config

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/ignore"
	"github.com/millstonehq/mergequeue/internal/lint"
	"github.com/millstonehq/mergequeue/internal/machine"
)

type Config struct {
	Forge       string
	BaseURL     string `toml:"base_url"`
	Repository  string
	BaseBranch  string `toml:"base_branch"`
	Label       string
	MaxBatch    int               `toml:"max_batch"`
	Land        string            `toml:"land"`
	MergeMethod forge.MergeMethod `toml:"merge_method"`
	Admission   struct {
		ReadyWithin    string   `toml:"ready_within"`
		RequiredChecks []string `toml:"required_checks"`
		// MinApprovals is how many approvers other than the author a GitLab merge request
		// needs besides GitLab's own approval rules. Absent means 1; 0 leaves approval to
		// GitLab's rules alone.
		MinApprovals *int `toml:"min_approvals"`
	}
	CI struct {
		Required []string
		Replay   string
		Tick     string
		// TickProject (GitLab) is the project whose CI runs the tick, and TickRef its branch;
		// both or neither. The tick then never runs the queued project's CI configuration.
		TickProject  string `toml:"tick_project"`
		TickRef      string `toml:"tick_ref"`
		StartLimit   string `toml:"start_limit"`
		BatchTimeout string `toml:"batch_timeout"`
		ReplayLimit  string `toml:"replay_limit"`
		PublishLimit string `toml:"publish_limit"`
	}
	Store struct {
		URL       string
		Region    string
		Endpoint  string
		PathStyle *bool `toml:"path_style"`
	}
	Ignore struct {
		Paths []string
	}
	Lint      lint.Levels
	Machine   machine.Config `toml:"-"`
	IgnoreSet ignore.Set     `toml:"-"`
}

func Load(filename string) (Config, error) {
	var c Config
	metadata, err := toml.DecodeFile(filename, &c)
	if err != nil {
		return c, err
	}
	if keys := metadata.Undecoded(); len(keys) != 0 {
		return c, fmt.Errorf("unknown configuration key %s", keys[0])
	}
	return c, c.validate()
}

func (c *Config) validate() error {
	if err := c.Lint.Validate(); err != nil {
		return err
	}
	switch c.Forge {
	case "", "github":
		if c.BaseURL != "" {
			return fmt.Errorf("base_url requires forge gitlab")
		}
	case "gitlab":
		if err := ValidateBaseURL(c.BaseURL); err != nil {
			return fmt.Errorf("base_url: %w", err)
		}
	default:
		return fmt.Errorf("forge must be github or gitlab")
	}
	if n := c.Admission.MinApprovals; n != nil {
		if c.Forge != "gitlab" {
			return fmt.Errorf("admission.min_approvals requires forge gitlab")
		}
		if *n < 0 {
			return fmt.Errorf("admission.min_approvals must not be negative")
		}
	}
	if !strings.Contains(c.Repository, "/") || c.BaseBranch == "" || c.Label == "" || c.MaxBatch < 1 {
		return fmt.Errorf("repository, base_branch, label and a positive max_batch are required")
	}
	switch c.Land {
	case "", "push":
		c.Land = "push"
	case "api":
		c.Machine.LandViaAPI = true
	default:
		return fmt.Errorf("land must be push or api")
	}
	if c.MergeMethod != forge.Merge && c.MergeMethod != forge.Squash &&
		!(c.Machine.LandViaAPI && c.MergeMethod == forge.Rebase) {
		if c.Machine.LandViaAPI {
			return fmt.Errorf("merge_method must be merge, squash or rebase")
		}
		return fmt.Errorf("merge_method must be merge or squash")
	}
	if len(c.Admission.RequiredChecks) == 0 || len(c.CI.Required) == 0 {
		return fmt.Errorf("admission.required_checks and ci.required must each name at least one check")
	}
	if c.CI.Replay == "" || c.CI.Tick == "" {
		return fmt.Errorf("ci.replay and ci.tick are required")
	}
	if (c.CI.TickProject != "" || c.CI.TickRef != "") && c.Forge != "gitlab" {
		return fmt.Errorf("ci.tick_project and ci.tick_ref require forge gitlab")
	}
	if (c.CI.TickRef == "") != (c.CI.TickProject == "") {
		return fmt.Errorf("ci.tick_project and ci.tick_ref must be set together")
	}
	set, err := ignore.New(c.Ignore.Paths)
	if err != nil {
		return fmt.Errorf("[ignore] paths: %w", err)
	}
	c.IgnoreSet = set
	c.Machine.MaxBatch = c.MaxBatch
	for _, limit := range []struct {
		name  string
		value string
		into  *time.Duration
	}{
		{"admission.ready_within", c.Admission.ReadyWithin, &c.Machine.ReadyWithin},
		{"ci.start_limit", c.CI.StartLimit, &c.Machine.StartLimit},
		{"ci.batch_timeout", c.CI.BatchTimeout, &c.Machine.BatchTimeout},
		{"ci.replay_limit", c.CI.ReplayLimit, &c.Machine.ReplayLimit},
		{"ci.publish_limit", c.CI.PublishLimit, &c.Machine.PublishLimit},
	} {
		d, err := time.ParseDuration(limit.value)
		if err != nil || d <= 0 {
			return fmt.Errorf("%s must be a positive duration", limit.name)
		}
		*limit.into = d
	}
	u, err := url.Parse(c.Store.URL)
	if err != nil || u.Scheme != "s3" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("store.url must be an s3://bucket/prefix URL")
	}
	if c.Store.Endpoint != "" {
		endpoint, err := url.Parse(c.Store.Endpoint)
		if err != nil || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" ||
			endpoint.Fragment != "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
			return fmt.Errorf("store.endpoint must be an HTTP or HTTPS S3 endpoint")
		}
	}
	return nil
}
