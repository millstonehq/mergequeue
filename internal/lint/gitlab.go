package lint

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/millstonehq/mergequeue/internal/gitlabapi"
	gitlab "gitlab.com/gitlab-org/api/client-go"
	"go.yaml.in/yaml/v4"
	"mvdan.cc/sh/v3/syntax"
)

type gitLabJob struct {
	Name         string   `json:"name"`
	BeforeScript []string `json:"before_script"`
	Script       []string `json:"script"`
	AfterScript  []string `json:"after_script"`
	AllowFailure bool     `json:"allow_failure"`
}

// CheckGitLab checks the static configuration GitLab resolves at baseBranch.
func CheckGitLab(ctx context.Context, baseURL, project, baseBranch, token string, required []string, levels Levels) ([]Finding, error) {
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("MQ_FORGE_TOKEN is required for GitLab lint")
	}
	httpClient := &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	client, err := gitlab.NewClient(strings.TrimSpace(token), gitlab.WithBaseURL(baseURL), gitlab.WithHTTPClient(httpClient))
	if err != nil {
		return nil, fmt.Errorf("GitLab CI lint client: %w", err)
	}

	// The API returns static jobs when requested. ProjectLintResult lacks that field.
	options := &gitlab.ProjectLintOptions{ContentRef: &baseBranch, IncludeJobs: gitlab.Ptr(true)}
	req, err := client.NewRequest(http.MethodGet, "projects/"+gitlab.PathEscape(project)+"/ci/lint", options,
		[]gitlab.RequestOptionFunc{gitlab.WithContext(ctx)})
	if err != nil {
		return nil, fmt.Errorf("GitLab CI lint request: %w", err)
	}
	var result struct {
		gitlab.ProjectLintResult
		Jobs []gitLabJob `json:"jobs"`
	}
	if _, err := client.Do(req, &result); err != nil {
		return nil, fmt.Errorf("GitLab CI lint: %w", err)
	}
	if !result.Valid {
		return nil, fmt.Errorf("GitLab CI lint rejected the configuration: %s", strings.Join(result.Errors, "; "))
	}
	if result.MergedYaml == "" || result.Jobs == nil {
		return nil, errors.New("GitLab CI lint response needs merged_yaml and static jobs")
	}
	var merged map[string]yaml.Node
	if err := yaml.Unmarshal([]byte(result.MergedYaml), &merged); err != nil {
		return nil, fmt.Errorf("GitLab CI lint merged_yaml: %w", err)
	}
	var workflow struct {
		Name string `yaml:"name"`
	}
	if node, exists := merged["workflow"]; exists {
		if err := node.Decode(&workflow); err != nil {
			return nil, fmt.Errorf("GitLab CI lint workflow: %w", err)
		}
	}

	facts := gitLabFacts{
		jobs:       make(map[string]job, len(result.Jobs)),
		replayName: workflow.Name == "$MQ_REPLAY_NAME" || workflow.Name == "${MQ_REPLAY_NAME}",
	}
	for _, resolved := range result.Jobs {
		j := gitLabJobFacts(resolved)
		// GitLab's static job summary reports a boolean. Exit-code allowances
		// are stored separately in GitLab and remain visible in the merged YAML.
		if node, exists := merged[gitlabapi.JobBase(j.id)]; exists {
			var config struct {
				AllowFailure yaml.Node `yaml:"allow_failure"`
			}
			if err := node.Decode(&config); err != nil {
				return nil, fmt.Errorf("GitLab CI lint job %q: %w", j.id, err)
			}
			j.allowFailure = j.allowFailure || config.AllowFailure.Kind == yaml.MappingNode
		}
		if _, exists := facts.jobs[j.id]; exists || j.id == "" {
			return nil, fmt.Errorf("GitLab CI lint returned an empty or duplicate job name %q", j.id)
		}
		facts.jobs[j.id] = j
		facts.replaySlot = facts.replaySlot || j.replaySlot
	}
	for _, name := range required {
		names, complete, err := gitlabapi.RequiredJobs(name, facts.jobs)
		if err != nil {
			return nil, err
		}
		facts.required = append(facts.required, requiredGitLabJob{name, names, complete})
	}
	return checkGitLabFacts(facts, levels), nil
}

func gitLabJobFacts(resolved gitLabJob) job {
	j := job{id: resolved.Name, allowFailure: resolved.AllowFailure}
	commands := jobCommands{job: &j}
	index := 0
	for _, group := range []struct {
		scripts      []string
		afterFailure bool
	}{
		{resolved.BeforeScript, false},
		{resolved.Script, false},
		{resolved.AfterScript, true},
	} {
		for _, script := range group.scripts {
			commands.read(script, index == 0, group.afterFailure, true)
			index++
		}
	}
	commands.finish()
	return j
}

// GitLab report commands use the runner's job name, including any shard suffix.
func gitLabReportLiteral(word *syntax.Word, jobName string) (string, bool) {
	if value, ok := shellLiteral(word); ok {
		return value, true
	}
	var printed strings.Builder
	if err := syntax.NewPrinter().Print(&printed, word); err != nil {
		return "", false
	}
	switch printed.String() {
	case `"$CI_JOB_NAME"`, `"${CI_JOB_NAME}"`:
		return jobName, true
	case `--job="$CI_JOB_NAME"`, `--job="${CI_JOB_NAME}"`:
		return "--job=" + jobName, true
	}
	return "", false
}
