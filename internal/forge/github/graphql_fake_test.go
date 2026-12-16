package github

import (
	"encoding/json"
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

	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, fakeRequest{Method: r.Method, Path: r.URL.Path, Token: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), Body: map[string]any{"query": q.Query, "variables": q.Variables}})
	if f.queryError != "" {
		reply(w, 200, map[string]any{"errors": []any{map[string]string{"message": f.queryError}}})
		return
	}
	pulls := op.SelectionSet[0].(*ast.Field).SelectionSet[0].(*ast.Field)
	args := pulls.ArgumentMap(vars)
	if f.refuseAbove > 0 && intArg(args["first"]) > f.refuseAbove {
		reply(w, 200, map[string]any{"errors": []any{map[string]string{"type": "RESOURCE_LIMITS_EXCEEDED", "message": "Resource limits for this query exceeded."}}})
		return
	}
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

func (f *fakeGitHub) graphqlPull(p *fakePull, fields *ast.Field, vars map[string]any) map[string]any {
	events := []any{}
	for _, e := range p.Events {
		if e["event"] == "labeled" {
			events = append(events, map[string]any{"createdAt": e["created_at"], "label": e["label"]})
		}
	}
	last := int(child(fields, "timelineItems").ArgumentMap(vars)["last"].(int64))
	start := max(0, len(events)-last)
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
	commitFields := child(child(fields, "commits"), "nodes")
	suites := child(child(commitFields, "commit"), "checkSuites")
	if suites != nil && !f.failReads[p.Head] {
		count := max(1, f.suiteCount[p.Head])
		limit := int(suites.ArgumentMap(vars)["first"].(int64))
		nodes := []any{}
		for i := range min(count, limit) {
			suite := map[string]any{}
			for _, sel := range child(suites, "nodes").SelectionSet {
				field := sel.(*ast.Field)
				args := field.ArgumentMap(vars)
				name := args["filterBy"].(map[string]any)["checkName"]
				runs := []any{}
				for j, run := range f.checkRuns[p.Head] {
					if j%count != i || run["name"] != name {
						continue
					}
					conclusion, _ := run["conclusion"].(string)
					runs = append(runs, map[string]any{"databaseId": run["id"], "name": name, "status": strings.ToUpper(run["status"].(string)), "conclusion": strings.ToUpper(conclusion)})
				}
				first := intArg(args["first"])
				suite[field.Alias] = map[string]any{"nodes": runs[:min(len(runs), first)], "pageInfo": map[string]bool{"hasNextPage": len(runs) > first}}
			}
			nodes = append(nodes, suite)
		}
		commit["checkSuites"] = map[string]any{"nodes": nodes, "pageInfo": map[string]bool{"hasNextPage": count > limit}}
	}
	return map[string]any{
		"number": p.Number, "headRefOid": p.Head,
		"timelineItems": map[string]any{"nodes": events[start:], "pageInfo": map[string]bool{"hasPreviousPage": start > 0}},
		"commits":       map[string]any{"nodes": []any{map[string]any{"commit": commit}}},
	}
}
