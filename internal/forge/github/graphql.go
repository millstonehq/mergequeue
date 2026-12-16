package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

// Connection sizes. GitHub prices a query by the most nodes it could return and refuses one
// that would use too many resources, at a threshold it does not publish. On a client
// repository a queued head carried at most 7 check suites, each with at most 1 run of a
// required name, and a pull request up to 79 label events. A suite or run connection longer
// than its page makes that pull request not ready. A refused page is read again at half the
// size, down to one pull request.
const (
	pullsPerPage    = 50
	suitesPerHead   = 20
	runsPerName     = 2
	labelEventsSeen = 25
)

// errRefused marks a page GitHub refused or timed out on; a smaller page may succeed.
var errRefused = errors.New("GitHub GraphQL refused the page")

func graphqlURL(base string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, "/api/v3") {
		base = strings.TrimSuffix(base, "/v3")
	}
	return base + "/graphql"
}

type changesQuery struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

func (f *Forge) changesQuery() changesQuery {
	vars := map[string]any{"owner": f.owner, "repo": f.repo, "base": f.cfg.BaseBranch, "label": f.cfg.Label, "first": pullsPerPage}
	var params, runs strings.Builder
	for i, name := range f.cfg.RequiredChecks {
		vars[fmt.Sprintf("n%d", i)] = name
		fmt.Fprintf(&params, ", $n%d: String!", i)
		fmt.Fprintf(&runs, `
                r%d: checkRuns(first: %d, filterBy: {checkName: $n%d}) {
                  pageInfo { hasNextPage }
                  nodes { databaseId name status conclusion }
                }`, i, runsPerName, i)
	}
	suites := ""
	if runs.Len() > 0 {
		suites = `
            checkSuites(first: ` + fmt.Sprint(suitesPerHead) + `) {
              pageInfo { hasNextPage }
              nodes {` + runs.String() + `
              }
            }`
	}
	return changesQuery{Variables: vars, Query: `query Changes($owner: String!, $repo: String!, $base: String!, $label: String!, $first: Int!, $after: String` + params.String() + `) {
  repository(owner: $owner, name: $repo) {
    pullRequests(first: $first, after: $after, states: [OPEN], baseRefName: $base,
                 labels: [$label], orderBy: {field: CREATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number headRefOid
        timelineItems(last: ` + fmt.Sprint(labelEventsSeen) + `, itemTypes: [LABELED_EVENT]) {
          pageInfo { hasPreviousPage }
          nodes { ... on LabeledEvent { createdAt label { name } } }
        }
        commits(last: 1) {
          nodes { commit {
            oid
            status { contexts { context state description targetUrl } }` + suites + `
          } }
        }
      }
    }
  }
}`}
}

type pullPage struct {
	Nodes    []queuedPull
	PageInfo struct {
		HasNextPage bool
		EndCursor   string
	}
}

type queuedPull struct {
	Number        int
	HeadRefOid    string
	TimelineItems struct {
		PageInfo struct{ HasPreviousPage bool }
		Nodes    []struct {
			CreatedAt time.Time
			Label     struct{ Name string }
		}
	}
	Commits struct{ Nodes []struct{ Commit headCommit } }
}

type headCommit struct {
	Oid    string
	Status struct {
		Contexts []struct{ Context, State, Description, TargetURL string }
	}
	CheckSuites *struct {
		PageInfo struct{ HasNextPage bool }
		Nodes    []map[string]*runPage // one alias per required name
	}
}

type runPage struct {
	PageInfo struct{ HasNextPage bool }
	Nodes    []checkRun
}

type checkRun struct {
	DatabaseID               int64
	Name, Status, Conclusion string
}

func (f *Forge) fetchChanges(ctx context.Context, q changesQuery) (*pullPage, error) {
	body, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, graphqlURL(f.cfg.BaseURL), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.api.Client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout {
		return nil, fmt.Errorf("%w: %s", errRefused, resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub GraphQL: %s", resp.Status)
	}
	var result struct {
		Data struct {
			Repository struct{ PullRequests *pullPage }
		}
		Errors []struct{ Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	if len(result.Errors) > 0 {
		return nil, fmt.Errorf("%w: %s", errRefused, result.Errors[0].Message)
	}
	if result.Data.Repository.PullRequests == nil {
		return nil, fmt.Errorf("GitHub GraphQL: missing pull requests")
	}
	return result.Data.Repository.PullRequests, nil
}

func (f *Forge) Changes(ctx context.Context) ([]forge.Change, error) {
	q := f.changesQuery()
	var changes []forge.Change
	for size := pullsPerPage; ; {
		q.Variables["first"] = size
		page, err := f.fetchChanges(ctx, q)
		if errors.Is(err, errRefused) && size > 1 {
			log.Printf("mq: reading %d pull requests per query: %v; trying %d", size, err, size/2)
			size /= 2
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, pr := range page.Nodes {
			change := forge.Change{Change: machine.Change{ID: pr.Number, Head: pr.HeadRefOid}}
			if err := pr.readiness(&change, f.cfg); err != nil {
				log.Printf("mq: PR #%d is not ready: %v", change.ID, err)
			}
			changes = append(changes, change)
		}
		if !page.PageInfo.HasNextPage {
			return changes, nil
		}
		cursor := page.PageInfo.EndCursor
		if cursor == "" || cursor == q.Variables["after"] {
			return nil, fmt.Errorf("GitHub GraphQL: missing or repeated pull request cursor")
		}
		q.Variables["after"] = cursor
	}
}

func (pr queuedPull) readiness(change *forge.Change, cfg ForgeConfig) error {
	// The newest events are read, so the newest one for the label among them is its label time.
	for _, event := range pr.TimelineItems.Nodes {
		if event.Label.Name == cfg.Label && event.CreatedAt.After(change.LabeledAt) {
			change.LabeledAt = event.CreatedAt
		}
	}
	if change.LabeledAt.IsZero() && pr.TimelineItems.PageInfo.HasPreviousPage {
		return fmt.Errorf("no labeled event for %q among the newest %d", cfg.Label, labelEventsSeen)
	}
	if change.LabeledAt.IsZero() {
		return fmt.Errorf("no labeled event for %q", cfg.Label)
	}
	if len(pr.Commits.Nodes) != 1 || pr.HeadRefOid == "" || pr.Commits.Nodes[0].Commit.Oid != pr.HeadRefOid {
		return fmt.Errorf("missing or mismatched head commit")
	}
	head := pr.Commits.Nodes[0].Commit
	newest, err := head.newestRuns(cfg.RequiredChecks)
	if err != nil {
		return err
	}
	statuses := map[string]string{}
	for _, s := range head.Status.Contexts {
		state := strings.ToLower(s.State)
		statuses[s.Context] = state
		if s.Context == statusContext {
			change.QueueStatus = forge.Status{State: forge.StatusState(state), Description: s.Description, URL: s.TargetURL}
		}
	}
	// A name reported by both sources must pass in both. Prefer the run's
	// conclusion when both failed, and report failures in configuration order.
	change.Ready = true
	for _, name := range cfg.RequiredChecks {
		run, hasRun := newest[name]
		state, hasStatus := statuses[name]
		failure := ""
		if !hasRun && !hasStatus {
			change.Ready = false
		}
		if hasRun && (run.Status != "COMPLETED" || (run.Conclusion != "SUCCESS" && run.Conclusion != "SKIPPED")) {
			change.Ready = false
			if run.Status == "COMPLETED" {
				failure = strings.ToLower(run.Conclusion)
			}
		}
		if hasStatus && state != "success" {
			change.Ready = false
			if failure == "" && (state == "failure" || state == "error") {
				failure = state
			}
		}
		if failure != "" && change.FailedCheck == "" {
			change.FailedCheck = truncate(name, 138-len(failure)) + ": " + failure
		}
	}
	return nil
}

// A truncated connection could hide a newer failure, even if a passing
// run or commit status is visible.
func (head headCommit) newestRuns(required []string) (map[string]checkRun, error) {
	newest := map[string]checkRun{}
	if len(required) == 0 {
		return newest, nil
	}
	if head.CheckSuites == nil {
		return nil, fmt.Errorf("missing check suites")
	}
	if head.CheckSuites.PageInfo.HasNextPage {
		return nil, fmt.Errorf("truncated check suites")
	}
	for _, suite := range head.CheckSuites.Nodes {
		for i, name := range required {
			runs := suite[fmt.Sprintf("r%d", i)]
			if runs == nil {
				return nil, fmt.Errorf("missing check runs for %q", name)
			}
			if runs.PageInfo.HasNextPage {
				return nil, fmt.Errorf("truncated check runs for %q", name)
			}
			for _, run := range runs.Nodes {
				if run.DatabaseID == 0 {
					return nil, fmt.Errorf("missing check run ID for %q", name)
				}
				if run.Name == name && run.DatabaseID > newest[name].DatabaseID {
					newest[name] = run
				}
			}
		}
	}
	return newest, nil
}
