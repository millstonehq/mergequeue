// Package config loads the queue's repository configuration.
package config

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/bmatcuk/doublestar/v4"
	"github.com/millstonehq/mergequeue/internal/core"
)

type Config struct {
	Forge          string
	Repository     string
	BaseBranch     string `toml:"base_branch"`
	Label          string
	MaxBatch       int      `toml:"max_batch"`
	BaseDriftPaths []string `toml:"base_drift_paths"`
	Admission      struct {
		RequiredChecks []string `toml:"required_checks"`
	}
	CI struct {
		Batch      []string
		Replay     string
		Tick       string
		JobTimeout string `toml:"job_timeout"`
		StartLimit string `toml:"start_limit"`
	}
	Store struct {
		URL       string
		Region    string
		Endpoint  string
		PathStyle *bool `toml:"path_style"`
	}
	Core core.Config `toml:"-"`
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
	if c.Forge != "github" && c.Forge != "gitlab" {
		return c, fmt.Errorf("forge must be github or gitlab")
	}
	if !strings.Contains(c.Repository, "/") || c.BaseBranch == "" || c.Label == "" || c.MaxBatch < 1 || c.CI.Replay == "" {
		return c, fmt.Errorf("repository, base_branch, label, positive max_batch and ci.replay are required")
	}
	for _, glob := range c.BaseDriftPaths {
		if !doublestar.ValidatePattern(glob) {
			return c, fmt.Errorf("invalid base_drift_paths glob %q", glob)
		}
	}
	c.Core.MaxBatch = c.MaxBatch
	c.Core.JobTimeout, err = time.ParseDuration(c.CI.JobTimeout)
	if err != nil || c.Core.JobTimeout <= 0 {
		return c, fmt.Errorf("ci.job_timeout must be a positive duration")
	}
	c.Core.StartLimit, err = time.ParseDuration(c.CI.StartLimit)
	if err != nil || c.Core.StartLimit <= 0 {
		return c, fmt.Errorf("ci.start_limit must be a positive duration")
	}
	u, err := url.Parse(c.Store.URL)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		!(u.Scheme == "s3" && u.Host != "" || u.Scheme == "file" && u.Host == "" && u.Path != "") {
		return c, fmt.Errorf("store.url must be an s3://bucket/prefix or file:///directory URL")
	}
	if c.Store.PathStyle != nil && u.Scheme != "s3" {
		return c, fmt.Errorf("store.path_style requires an S3 URL")
	}
	if c.Store.Endpoint != "" {
		endpoint, err := url.Parse(c.Store.Endpoint)
		if u.Scheme != "s3" || err != nil || endpoint.Host == "" || endpoint.User != nil ||
			endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
			return c, fmt.Errorf("store.endpoint must be an HTTP or HTTPS S3 endpoint")
		}
	}
	return c, nil
}
