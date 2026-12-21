package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

const (
	pullsPerPage    = 100
	suitesPerHead   = 20
	runsPerName     = 10
	labelEventsSeen = 25
)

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
                  nodes { databaseId name status conclusion completedAt startedAt }`

// checkQueries returns the variables naming each required check and the matching
// parameter declarations and suite selection, one alias r<i> per name. Names travel as
// variables, never in the query text.
func (f *Forge) checkQueries(vars map[string]any, suitesArgs string) (params, suites string) {
	var p, runs strings.Builder
	for i, name := range f.cfg.RequiredChecks {
		vars[fmt.Sprintf("n%d", i)] = name
		fmt.Fprintf(&p, ", $n%d: String!", i)
		fmt.Fprintf(&runs, `
                r%d: checkRuns(first: %d, filterBy: {checkType: ALL, checkName: $n%d}) {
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
	return changesQuery{Variables: vars, Query: `query Changes($owner: String!, $repo: String!, $base: String!, $label: String!, $first: Int!, $after: String) {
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
            status { contexts { context state description targetUrl } }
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
	CompletedAt, StartedAt   time.Time
}

// graphql sends one query and decodes its data into out.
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
		return fmt.Errorf("GitHub GraphQL: %s", result.Errors[0].Message)
	}
	return json.Unmarshal(result.Data, out)
}

func (f *Forge) Changes(ctx context.Context) ([]forge.Change, error) {
	q := f.changesQuery()
	var changes []forge.Change
	for {
		var data struct {
			Repository struct{ PullRequests *pullPage }
		}
		err := f.graphql(ctx, q, &data)
		if err != nil {
			return nil, err
		}
		page := data.Repository.PullRequests
		if page == nil {
			return nil, fmt.Errorf("GitHub GraphQL: missing pull requests")
		}
		for i := range page.Nodes {
			pr := &page.Nodes[i]
			change := forge.Change{Change: machine.Change{ID: pr.Number, Head: pr.HeadRefOid}}
			if err := f.labelTime(ctx, pr, &change); err != nil {
				log.Printf("mq: PR #%d: %v", change.ID, err)
			}
			if nodes := pr.Commits.Nodes; len(nodes) == 1 && nodes[0].Commit.Oid == change.Head {
				for _, s := range nodes[0].Commit.Status.Contexts {
					if s.Context == statusContext {
						change.QueueStatus = forge.Status{State: forge.StatusState(strings.ToLower(s.State)), Description: s.Description, URL: s.TargetURL}
					}
				}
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

func (f *Forge) labelTime(ctx context.Context, pr *queuedPull, change *forge.Change) error {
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

	for _, event := range events.Nodes {
		if event.Label.Name == f.cfg.Label && event.CreatedAt.After(change.LabeledAt) {
			change.LabeledAt = event.CreatedAt
		}
	}
	if change.LabeledAt.IsZero() {
		return fmt.Errorf("no labeled event for %q", f.cfg.Label)
	}
	return nil
}

func (f *Forge) readHead(ctx context.Context, oid, after string) (headCommit, error) {
	vars := map[string]any{"owner": f.owner, "repo": f.repo, "head": oid}
	if after != "" {
		vars["after"] = after
	}
	params, suites := f.checkQueries(vars, fmt.Sprintf("first: %d, after: $after", suitesPerHead))
	q := changesQuery{Variables: vars, Query: `query Readiness($owner: String!, $repo: String!, $head: GitObjectID!, $after: String` + params + `) {
 repository(owner: $owner, name: $repo) {
 object(oid: $head) { ... on Commit { oid status { contexts { context state } }` + suites + ` } }
 }
 }`}
	var data struct{ Repository struct{ Object headCommit } }
	if err := f.graphql(ctx, q, &data); err != nil {
		return headCommit{}, err
	}
	head := data.Repository.Object
	if head.Oid != oid || head.CheckSuites == nil {
		return headCommit{}, fmt.Errorf("missing commit or check suites for %s", oid)
	}
	return head, nil
}

func (f *Forge) Readiness(ctx context.Context, member machine.Member) (forge.Checks, error) {
	if len(f.cfg.RequiredChecks) == 0 {
		return forge.Checks{Result: machine.Readiness{State: machine.Ready}}, nil
	}
	head, err := f.readHead(ctx, member.Head, "")
	if err != nil {
		return forge.Checks{}, err
	}
	if err := f.completeChecks(ctx, &head); err != nil {
		return forge.Checks{}, err
	}
	return head.readiness(f.cfg.RequiredChecks)
}

func (f *Forge) completeChecks(ctx context.Context, head *headCommit) error {
	for head.CheckSuites.PageInfo.HasNextPage {
		after := head.CheckSuites.PageInfo.EndCursor
		if after == "" {
			return fmt.Errorf("missing check suite cursor")
		}
		page, err := f.readHead(ctx, head.Oid, after)
		if err != nil {
			return err
		}
		more := page.CheckSuites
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
      checkRuns(first: ` + fmt.Sprint(runsPerName) + `, after: $after, filterBy: {checkType: ALL, checkName: $name}) {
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

func (head headCommit) readiness(required []string) (forge.Checks, error) {
	statuses := map[string]string{}
	for _, s := range head.Status.Contexts {
		statuses[s.Context] = s.State
	}
	checks := forge.Checks{Result: machine.Readiness{State: machine.Ready}}
	for i, name := range required {
		var newest, last checkRun
		for _, suite := range head.CheckSuites.Nodes {
			runs := suite.Runs[fmt.Sprintf("r%d", i)]
			if runs == nil {
				return forge.Checks{}, fmt.Errorf("missing check runs for %q", name)
			}
			for _, run := range runs.Nodes {
				if run.DatabaseID == 0 || run.Name != name || run.Status == "" || (run.Status == "COMPLETED" && run.Conclusion == "") {
					return forge.Checks{}, fmt.Errorf("invalid check run for %q", name)
				}
				if run.DatabaseID > last.DatabaseID {
					last = run
				}
				switch run.Conclusion {
				case "SKIPPED", "CANCELLED", "STALE":
					continue
				}
				if run.DatabaseID > newest.DatabaseID {
					newest = run
				}
			}
		}
		status := statuses[name]
		failure := ""
		switch {
		case newest.Status == "COMPLETED" && newest.Conclusion != "SUCCESS":
			failure = newest.Conclusion
		case status == "FAILURE" || status == "ERROR":
			failure = status
		case newest.DatabaseID != 0 && newest.Status != "COMPLETED", status != "" && status != "SUCCESS":
			checks.Result.State = machine.Pending
		case newest.DatabaseID == 0 && status == "":
			// CheckRun exposes startedAt but no creation timestamp.
			at := last.CompletedAt
			if at.IsZero() {
				at = last.StartedAt
			}
			checks.Missing = append(checks.Missing, forge.MissingCheck{Name: name, LastChange: at})
		}
		if failure != "" {
			checks.Result = machine.Readiness{State: machine.Red, Reason: fmt.Sprintf("required check %s concluded %s", name, failure)}
			return checks, nil
		}
	}
	return checks, nil
}
