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

// Page sizes. They set only how much one request asks for: every connection is followed by
// its cursor until it is complete. GitHub prices a query by the most nodes it could return
// and refuses one that would use too many resources, at a threshold it does not publish, so
// a refused page of pull requests is read again at half the size, down to one, and later
// reads by the same Forge start at the last size that was answered. On a client
// repository a queued head carried at most 7 check suites, each with at most 1 run of a
// required name, and a pull request up to 79 label events.
const (
	pullsPerPage    = 50
	suitesPerHead   = 20
	runsPerName     = 2
	labelEventsSeen = 25
)

// errRefused marks a request GitHub refused or timed out on; a smaller page may succeed.
var errRefused = errors.New("GitHub GraphQL refused the request")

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

const labelEventNodes = `nodes { ... on LabeledEvent { createdAt label { name } } }`

const runFields = `pageInfo { hasNextPage endCursor }
                  nodes { databaseId name status conclusion }`

// checkQueries returns the variables naming each required check and the matching
// parameter declarations and suite selection, one alias r<i> per name. Names travel as
// variables, never in the query text.
func (f *Forge) checkQueries(vars map[string]any, suitesArgs string) (params, suites string) {
	var p, runs strings.Builder
	for i, name := range f.cfg.RequiredChecks {
		vars[fmt.Sprintf("n%d", i)] = name
		fmt.Fprintf(&p, ", $n%d: String!", i)
		fmt.Fprintf(&runs, `
                r%d: checkRuns(first: %d, filterBy: {checkName: $n%d}) {
                  %s
                }`, i, runsPerName, i, runFields)
	}
	if runs.Len() == 0 {
		return p.String(), ""
	}
	return p.String(), `
            checkSuites(` + suitesArgs + `) {
              pageInfo { hasNextPage endCursor }
              nodes { id` + runs.String() + `
              }
            }`
}

func (f *Forge) changesQuery() changesQuery {
	vars := map[string]any{"owner": f.owner, "repo": f.repo, "base": f.cfg.BaseBranch, "label": f.cfg.Label, "first": pullsPerPage}
	params, suites := f.checkQueries(vars, fmt.Sprintf("first: %d", suitesPerHead))
	return changesQuery{Variables: vars, Query: `query Changes($owner: String!, $repo: String!, $base: String!, $label: String!, $first: Int!, $after: String` + params + `) {
  repository(owner: $owner, name: $repo) {
    pullRequests(first: $first, after: $after, states: [OPEN], baseRefName: $base,
                 labels: [$label], orderBy: {field: CREATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number headRefOid
        timelineItems(last: ` + fmt.Sprint(labelEventsSeen) + `, itemTypes: [LABELED_EVENT]) {
          pageInfo { hasPreviousPage startCursor }
          ` + labelEventNodes + `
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

type labelEvents struct {
	PageInfo struct {
		HasPreviousPage bool
		StartCursor     string
	}
	Nodes []struct {
		CreatedAt time.Time
		Label     struct{ Name string }
	}
}

type queuedPull struct {
	Number        int
	HeadRefOid    string
	TimelineItems labelEvents
	Commits       struct{ Nodes []struct{ Commit headCommit } }
}

type headCommit struct {
	Oid    string
	Status struct {
		Contexts []struct{ Context, State, Description, TargetURL string }
	}
	CheckSuites *suitePage
}

type suitePage struct {
	PageInfo struct {
		HasNextPage bool
		EndCursor   string
	}
	Nodes []checkSuite
}

// checkSuite holds a suite's id and its runs of required name i under the alias r<i>.
type checkSuite struct {
	ID   string
	Runs map[string]*runPage
}

func (s *checkSuite) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	s.Runs = map[string]*runPage{}
	for name, value := range fields {
		if name == "id" {
			if err := json.Unmarshal(value, &s.ID); err != nil {
				return err
			}
			continue
		}
		var runs *runPage
		if err := json.Unmarshal(value, &runs); err != nil {
			return err
		}
		s.Runs[name] = runs
	}
	return nil
}

type runPage struct {
	PageInfo struct {
		HasNextPage bool
		EndCursor   string
	}
	Nodes []checkRun
}

type checkRun struct {
	DatabaseID               int64
	Name, Status, Conclusion string
}

// graphql sends one query and decodes its data into out. GraphQL errors and gateway
// timeouts are errRefused.
func (f *Forge) graphql(ctx context.Context, q changesQuery, out any) error {
	body, err := json.Marshal(q)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, graphqlURL(f.cfg.BaseURL), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.api.Client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout {
		return fmt.Errorf("%w: %s", errRefused, resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub GraphQL: %s", resp.Status)
	}
	var result struct {
		Data   json.RawMessage
		Errors []struct{ Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}
	if len(result.Errors) > 0 {
		return fmt.Errorf("%w: %s", errRefused, result.Errors[0].Message)
	}
	return json.Unmarshal(result.Data, out)
}

func (f *Forge) Changes(ctx context.Context) ([]forge.Change, error) {
	q := f.changesQuery()
	var changes []forge.Change
	size := pullsPerPage
	if n := f.pullsPerQuery.Load(); n > 0 {
		size = int(n)
	}
	for {
		q.Variables["first"] = size
		var data struct {
			Repository struct{ PullRequests *pullPage }
		}
		err := f.graphql(ctx, q, &data)
		if errors.Is(err, errRefused) && size > 1 {
			log.Printf("mq: reading %d pull requests per query: %v; trying %d", size, err, size/2)
			size /= 2
			continue
		}
		if err != nil {
			return nil, err
		}
		page := data.Repository.PullRequests
		if page == nil {
			return nil, fmt.Errorf("GitHub GraphQL: missing pull requests")
		}
		f.pullsPerQuery.Store(int64(size))
		for i := range page.Nodes {
			pr := &page.Nodes[i]
			change := forge.Change{Change: machine.Change{ID: pr.Number, Head: pr.HeadRefOid}}
			err := f.complete(ctx, pr)
			if err == nil {
				err = pr.readiness(&change, f.cfg)
			}
			if err != nil {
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

// complete reads, for one pull request, every page the batch query left unread: older label
// events until one for the queue label appears, the rest of its head's check suites, and the
// rest of each suite's runs of each required name.
func (f *Forge) complete(ctx context.Context, pr *queuedPull) error {
	events := &pr.TimelineItems
	for events.PageInfo.HasPreviousPage && !hasEvent(events, f.cfg.Label) {
		before := events.PageInfo.StartCursor
		var data struct {
			Repository struct {
				PullRequest struct{ TimelineItems labelEvents }
			}
		}
		q := changesQuery{Variables: map[string]any{"owner": f.owner, "repo": f.repo, "number": pr.Number, "before": before},
			Query: `query LabelEvents($owner: String!, $repo: String!, $number: Int!, $before: String!) {
  repository(owner: $owner, name: $repo) {
    pullRequest(number: $number) {
      timelineItems(last: ` + fmt.Sprint(labelEventsSeen) + `, before: $before, itemTypes: [LABELED_EVENT]) {
        pageInfo { hasPreviousPage startCursor }
        ` + labelEventNodes + `
      }
    }
  }
}`}
		if err := f.graphql(ctx, q, &data); err != nil {
			return err
		}
		older := data.Repository.PullRequest.TimelineItems
		if older.PageInfo.HasPreviousPage && (older.PageInfo.StartCursor == "" || older.PageInfo.StartCursor == before) {
			return fmt.Errorf("missing or repeated label event cursor")
		}
		events.Nodes = append(older.Nodes, events.Nodes...)
		events.PageInfo = older.PageInfo
	}

	if len(pr.Commits.Nodes) != 1 || pr.Commits.Nodes[0].Commit.CheckSuites == nil {
		return nil // readiness reports what is missing
	}
	head := &pr.Commits.Nodes[0].Commit
	for head.CheckSuites.PageInfo.HasNextPage {
		after := head.CheckSuites.PageInfo.EndCursor
		vars := map[string]any{"owner": f.owner, "repo": f.repo, "number": pr.Number, "after": after}
		params, suites := f.checkQueries(vars, fmt.Sprintf("first: %d, after: $after", suitesPerHead))
		q := changesQuery{Variables: vars, Query: `query CheckSuites($owner: String!, $repo: String!, $number: Int!, $after: String!` + params + `) {
  repository(owner: $owner, name: $repo) {
    pullRequest(number: $number) {
      commits(last: 1) {
        nodes { commit { oid` + suites + `
        } }
      }
    }
  }
}`}
		var data struct {
			Repository struct {
				PullRequest struct {
					Commits struct{ Nodes []struct{ Commit headCommit } }
				}
			}
		}
		if err := f.graphql(ctx, q, &data); err != nil {
			return err
		}
		nodes := data.Repository.PullRequest.Commits.Nodes
		if len(nodes) != 1 || nodes[0].Commit.Oid != head.Oid || nodes[0].Commit.CheckSuites == nil {
			return fmt.Errorf("the head moved while its check suites were read")
		}
		more := nodes[0].Commit.CheckSuites
		if more.PageInfo.HasNextPage && (more.PageInfo.EndCursor == "" || more.PageInfo.EndCursor == after) {
			return fmt.Errorf("missing or repeated check suite cursor")
		}
		head.CheckSuites.Nodes = append(head.CheckSuites.Nodes, more.Nodes...)
		head.CheckSuites.PageInfo = more.PageInfo
	}

	for _, suite := range head.CheckSuites.Nodes {
		for i, name := range f.cfg.RequiredChecks {
			runs := suite.Runs[fmt.Sprintf("r%d", i)]
			for runs != nil && runs.PageInfo.HasNextPage {
				after := runs.PageInfo.EndCursor
				q := changesQuery{Variables: map[string]any{"id": suite.ID, "name": name, "after": after},
					Query: `query CheckRuns($id: ID!, $name: String!, $after: String!) {
  node(id: $id) {
    ... on CheckSuite {
      checkRuns(first: ` + fmt.Sprint(runsPerName) + `, after: $after, filterBy: {checkName: $name}) {
        ` + runFields + `
      }
    }
  }
}`}
				var data struct{ Node *struct{ CheckRuns *runPage } }
				if err := f.graphql(ctx, q, &data); err != nil {
					return err
				}
				if data.Node == nil || data.Node.CheckRuns == nil {
					return fmt.Errorf("missing check suite %s", suite.ID)
				}
				more := data.Node.CheckRuns
				if more.PageInfo.HasNextPage && (more.PageInfo.EndCursor == "" || more.PageInfo.EndCursor == after) {
					return fmt.Errorf("missing or repeated check run cursor")
				}
				runs.Nodes = append(runs.Nodes, more.Nodes...)
				runs.PageInfo = more.PageInfo
			}
		}
	}
	return nil
}

func hasEvent(events *labelEvents, label string) bool {
	for _, event := range events.Nodes {
		if event.Label.Name == label {
			return true
		}
	}
	return false
}

func (pr queuedPull) readiness(change *forge.Change, cfg ForgeConfig) error {
	// complete read back from the newest event until one for the label appeared, so the
	// newest one for the label among the events read is its label time.
	for _, event := range pr.TimelineItems.Nodes {
		if event.Label.Name == cfg.Label && event.CreatedAt.After(change.LabeledAt) {
			change.LabeledAt = event.CreatedAt
		}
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
			runs := suite.Runs[fmt.Sprintf("r%d", i)]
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
