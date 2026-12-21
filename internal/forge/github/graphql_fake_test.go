package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/validator"
)

// https://docs.github.com/public/fpt/schema.docs.graphql
var githubSchema = sync.OnceValue(func() *ast.Schema {
	data, err := os.ReadFile("testdata/schema.docs.graphql")
	if err != nil {
		panic(err)
	}
	return gqlparser.MustLoadSchema(&ast.Source{Name: "schema.docs.graphql", Input: string(data)})
})

func (f *fakeGitHub) serveGraphQL(w http.ResponseWriter, r *http.Request) {
	invalid := func(err error) {
		f.t.Errorf("invalid GraphQL request: %v", err)
		message(w, http.StatusBadRequest, err.Error())
	}
	var q changesQuery
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		invalid(err)
		return
	}
	schema := githubSchema()
	doc, errs := gqlparser.LoadQuery(schema, q.Query)
	if len(errs) > 0 {
		invalid(errs)
		return
	}
	op := doc.Operations[0]
	vars, err := validator.VariableValues(schema, op, q.Variables)
	if err != nil {
		invalid(err)
		return
	}
	if f.failed(w, r) {
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, fakeRequest{Method: r.Method, Path: r.URL.Path, Token: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), Body: map[string]any{"query": q.Query, "variables": q.Variables}})
	if f.queryError != "" {
		reply(w, 200, map[string]any{"errors": []any{map[string]string{"message": f.queryError}}})
		return
	}
	root := op.SelectionSet[0].(*ast.Field)
	if root.Name == "node" {
		reply(w, 200, map[string]any{"data": map[string]any{"node": f.graphqlSuiteRuns(root, vars)}})
		return
	}
	if field := root.SelectionSet[0].(*ast.Field); field.Name == "pullRequest" {
		var pull any
		if p := f.pulls[intArg(field.ArgumentMap(vars)["number"])]; p != nil {
			pull = f.graphqlPull(p, field, vars)
		}
		reply(w, 200, map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": pull}}})
		return
	}
	if field := root.SelectionSet[0].(*ast.Field); field.Name == "object" {
		for _, p := range f.pulls {
			if p.Head == field.ArgumentMap(vars)["oid"] {
				commit := f.graphqlCommit(p, &ast.Field{SelectionSet: field.SelectionSet[0].(*ast.InlineFragment).SelectionSet}, vars)
				reply(w, 200, map[string]any{"data": map[string]any{"repository": map[string]any{"object": commit}}})
				return
			}
		}
	}
	pulls := root.SelectionSet[0].(*ast.Field)
	args := pulls.ArgumentMap(vars)
	order := args["orderBy"].(map[string]any)
	if order["field"] != "CREATED_AT" || order["direction"] != "DESC" {
		f.t.Errorf("unexpected order %v", order)
	}
	ids := []int{}
	states := args["states"].([]any)
	label := args["labels"].([]any)[0].(string)
	for id, p := range f.pulls {
		if p.Base == args["baseRefName"] && slices.Contains(states, any(strings.ToUpper(p.State))) && slices.Contains(p.Labels, label) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	slices.Reverse(ids) // fake PR numbers increase with creation time
	after, _ := args["after"].(string)
	start, _ := strconv.Atoi(after)
	size := intArg(args["first"])
	if f.pageSize > 0 {
		size = min(size, f.pageSize)
	}
	end := min(start+size, len(ids))
	nodes := []any{}
	fields := child(pulls, "nodes")
	for _, id := range ids[start:end] {
		nodes = append(nodes, f.graphqlPull(f.pulls[id], fields, vars))
	}
	page := map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": end < len(ids), "endCursor": strconv.Itoa(end)}}
	reply(w, 200, map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequests": page}}})
}

// intArg reads an Int argument: int64 when literal, float64 when it came from a JSON variable.
func intArg(v any) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return int(v.(int64))
}

func child(parent *ast.Field, name string) *ast.Field {
	if parent != nil {
		for _, selection := range parent.SelectionSet {
			if field, ok := selection.(*ast.Field); ok && field.Name == name {
				return field
			}
		}
	}
	return nil
}

// graphqlPull answers the selected fields of one pull request. Cursors are indexes: a
// suite's id is "suite:<number>:<index>".
func (f *fakeGitHub) graphqlPull(p *fakePull, fields *ast.Field, vars map[string]any) map[string]any {
	pull := map[string]any{"number": p.Number, "headRefOid": p.Head}
	if timeline := child(fields, "timelineItems"); timeline != nil {
		events := []any{}
		for _, e := range p.Events {
			if e["event"] == "labeled" {
				events = append(events, map[string]any{"createdAt": e["created_at"], "label": e["label"]})
			}
		}
		args := timeline.ArgumentMap(vars)
		end := len(events)
		if before, ok := args["before"].(string); ok {
			end, _ = strconv.Atoi(before)
		}
		start := max(0, end-intArg(args["last"]))
		pull["timelineItems"] = map[string]any{"nodes": events[start:end],
			"pageInfo": map[string]any{"hasPreviousPage": start > 0, "startCursor": strconv.Itoa(start)}}
	}
	commits := child(fields, "commits")
	if commits == nil {
		return pull
	}
	fieldsCommit := child(child(commits, "nodes"), "commit")
	if child(fieldsCommit, "checkSuites") != nil {
		f.t.Error("list read check suites")
	}
	pull["commits"] = map[string]any{"nodes": []any{map[string]any{"commit": f.graphqlCommit(p, fieldsCommit, vars)}}}
	return pull
}

func (f *fakeGitHub) graphqlCommit(p *fakePull, fields *ast.Field, vars map[string]any) map[string]any {
	contexts := []any{}
	seen := map[any]bool{}
	for _, s := range f.statuses[p.Head] {
		if seen[s["context"]] {
			continue
		}
		seen[s["context"]] = true
		contexts = append(contexts, map[string]any{"context": s["context"], "state": strings.ToUpper(s["state"].(string)), "description": s["description"], "targetUrl": s["target_url"]})
	}
	commit := map[string]any{"oid": p.Head, "status": map[string]any{"contexts": contexts}}
	suites := child(fields, "checkSuites")
	if suites != nil && !f.failReads[p.Head] {
		count := max(1, f.suiteCount[p.Head])
		args := suites.ArgumentMap(vars)
		start := 0
		if after, ok := args["after"].(string); ok {
			start, _ = strconv.Atoi(after)
		}
		end := min(count, start+intArg(args["first"]))
		nodes := []any{}
		for i := start; i < end; i++ {
			suite := map[string]any{}
			for _, sel := range child(suites, "nodes").SelectionSet {
				field := sel.(*ast.Field)
				if field.Name == "id" {
					suite["id"] = fmt.Sprintf("suite:%d:%d", p.Number, i)
					continue
				}
				suite[field.Alias] = f.runPage(p.Head, i, count, field.ArgumentMap(vars))
			}
			nodes = append(nodes, suite)
		}
		commit["checkSuites"] = map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": end < count, "endCursor": strconv.Itoa(end)}}
	}
	return commit
}

// graphqlSuiteRuns answers node(id) { ... on CheckSuite { checkRuns } }.
func (f *fakeGitHub) graphqlSuiteRuns(root *ast.Field, vars map[string]any) any {
	var number, suite int
	if _, err := fmt.Sscanf(root.ArgumentMap(vars)["id"].(string), "suite:%d:%d", &number, &suite); err != nil {
		f.t.Errorf("unknown node id: %v", err)
		return nil
	}
	p := f.pulls[number]
	runs := root.SelectionSet[0].(*ast.InlineFragment).SelectionSet[0].(*ast.Field)
	return map[string]any{"checkRuns": f.runPage(p.Head, suite, max(1, f.suiteCount[p.Head]), runs.ArgumentMap(vars))}
}

// runPage pages the runs of one name in one suite. Run j of a head belongs to suite j%count.
func (f *fakeGitHub) runPage(head string, suite, count int, args map[string]any) map[string]any {
	if args["filterBy"].(map[string]any)["checkType"] != "ALL" {
		f.t.Error("missing checkType ALL")
	}
	name := args["filterBy"].(map[string]any)["checkName"]
	runs := []any{}
	for j, run := range f.checkRuns[head] {
		if j%count != suite || run["name"] != name {
			continue
		}
		conclusion, _ := run["conclusion"].(string)
		runs = append(runs, map[string]any{"completedAt": run["completedAt"], "databaseId": run["id"], "name": name, "status": strings.ToUpper(run["status"].(string)), "conclusion": strings.ToUpper(conclusion)})
	}
	start := 0
	if after, ok := args["after"].(string); ok {
		start, _ = strconv.Atoi(after)
	}
	end := min(len(runs), start+intArg(args["first"]))
	return map[string]any{"nodes": runs[start:end], "pageInfo": map[string]any{"hasNextPage": end < len(runs), "endCursor": strconv.Itoa(end)}}
}
