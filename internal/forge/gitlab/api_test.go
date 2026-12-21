package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/gitlabclient"
	"github.com/millstonehq/mergequeue/internal/machine"
)

var (
	head         = strings.Repeat("a", 40)
	merged       = strings.Repeat("b", 40)
	headPipeline = map[string]any{"id": 9, "sha": head, "ref": "refs/merge-requests/1/head"}
)

func readyMR(edit ...func(map[string]any)) map[string]any {
	mr := map[string]any{"iid": 1, "sha": head, "state": "opened", "title": "change", "author": object{"id": 10},
		"target_branch": "main", "detailed_merge_status": "mergeable", "head_pipeline": headPipeline}
	for _, e := range edit {
		e(mr)
	}
	return mr
}

func field(name string, value any) func(map[string]any) {
	return func(mr map[string]any) { mr[name] = value }
}

type list = []any

type object = map[string]any

// approvals is the reply of CE, where approvals_left is null.
func approvals(approved bool, left any, by ...int) object {
	users := list{}
	for _, id := range by {
		users = append(users, object{"user": object{"id": id}})
	}
	return object{"approved": approved, "approvals_left": left, "approvals_required": nil, "approved_by": users}
}

// admissible is a fake holding one merge request that passes every admission check.
func admissible(t *testing.T) *fakeGitLab {
	h := newFake(t)
	h.set("GET /merge_requests", list{object{"iid": 1, "sha": head}})
	h.set("GET /merge_requests/1", readyMR())
	h.set("GET /merge_requests/1/resource_label_events", list{
		object{"action": "add", "created_at": "2026-12-01T10:00:00Z", "label": object{"name": "queue"}},
		object{"action": "add", "created_at": "2026-12-03T10:00:00Z", "label": object{"name": "other"}},
		object{"action": "remove", "created_at": "2026-12-04T10:00:00Z", "label": object{"name": "queue"}},
	})
	h.set("GET /merge_requests/1/approvals", approvals(true, nil, 11))
	h.set("GET /merge_requests/1/reviewers", list{object{"state": "reviewed"}})
	h.set("GET /merge_requests/1/discussions", list{object{"notes": list{object{"resolvable": true, "resolved": true}, object{}}}})
	h.set("GET /pipelines/9/jobs", list{
		object{"name": "lint 1/2", "status": "success"}, object{"name": "lint 2/2", "status": "success"},
		object{"name": "deploy", "status": "manual"},
	})
	h.set("GET /pipelines/9/bridges", list{object{"name": "child", "status": "success"}})
	return h
}

func TestAdmission(t *testing.T) {
	cases := map[string]struct {
		key   string
		body  any
		ready bool
	}{
		"ready":             {ready: true},
		"draft":             {key: "GET /merge_requests/1", body: readyMR(field("draft", true))},
		"conflicts":         {key: "GET /merge_requests/1", body: readyMR(field("has_conflicts", true))},
		"unchecked":         {key: "GET /merge_requests/1", body: readyMR(field("detailed_merge_status", "unchecked"))},
		"unknown status":    {key: "GET /merge_requests/1", body: readyMR(field("detailed_merge_status", "something_new"))},
		"no status":         {key: "GET /merge_requests/1", body: readyMR(field("detailed_merge_status", ""))},
		"need rebase":       {key: "GET /merge_requests/1", body: readyMR(field("detailed_merge_status", "need_rebase")), ready: true},
		"closed":            {key: "GET /merge_requests/1", body: readyMR(field("state", "closed"))},
		"merged":            {key: "GET /merge_requests/1", body: readyMR(field("state", "merged"))},
		"ci status ignored": {key: "GET /merge_requests/1", body: readyMR(field("detailed_merge_status", "ci_still_running")), ready: true},
		"retargeted":        {key: "GET /merge_requests/1", body: readyMR(field("target_branch", "release"))},
		// The pipeline is of the new head, so only the comparison with the listed head refuses.
		"head moved":        {key: "GET /merge_requests/1", body: readyMR(field("sha", merged), field("head_pipeline", object{"id": 9, "sha": merged, "ref": "main"}))},
		"not approved":      {key: "GET /merge_requests/1/approvals", body: approvals(false, nil, 11)},
		"approvals left":    {key: "GET /merge_requests/1/approvals", body: approvals(true, 1, 11)},
		"no approver":       {key: "GET /merge_requests/1/approvals", body: approvals(true, nil)},
		"author only":       {key: "GET /merge_requests/1/approvals", body: approvals(true, nil, 10)},
		"author and other":  {key: "GET /merge_requests/1/approvals", body: approvals(true, nil, 10, 11), ready: true},
		"unknown author":    {key: "GET /merge_requests/1", body: readyMR(field("author", nil))},
		"requested changes": {key: "GET /merge_requests/1/reviewers", body: list{object{"state": "requested_changes"}}},
		"unresolved":        {key: "GET /merge_requests/1/discussions", body: list{object{"notes": list{object{"resolvable": true}}}}},
		"no pipeline":       {key: "GET /merge_requests/1", body: readyMR(field("head_pipeline", nil))},
		"stale pipeline":    {key: "GET /merge_requests/1", body: readyMR(field("head_pipeline", object{"id": 9, "sha": merged, "ref": "main"}))},
		"failed shard":      {key: "GET /pipelines/9/jobs", body: list{object{"name": "lint 1/2", "status": "failed"}, object{"name": "lint 2/2", "status": "success"}}},
		"missing shard":     {key: "GET /pipelines/9/jobs", body: list{object{"name": "lint 1/2", "status": "success"}}},
		"repeated shard":    {key: "GET /pipelines/9/jobs", body: list{object{"name": "lint 1/2", "status": "success"}, object{"name": "lint 1/2", "status": "success"}}},
		"missing job":       {key: "GET /pipelines/9/bridges", body: list{}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := admissible(t)
			if c.key != "" {
				h.set(c.key, c.body)
			}
			changes, err := inspectChanges(restForge(t, h))
			if err != nil || len(changes) != 1 || changes[0].Ready != c.ready {
				t.Fatalf("%+v, %v", changes, err)
			}
			if !changes[0].LabeledAt.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) {
				t.Errorf("labeled at %v", changes[0].LabeledAt)
			}
		})
	}
}

// The author is user 10.
func TestMinApprovals(t *testing.T) {
	for _, c := range []struct {
		name  string
		min   int
		body  object
		ready bool
	}{
		{"zero, author only", 0, approvals(true, nil, 10), true},
		{"zero, no approval rule", 0, approvals(true, nil), true},
		{"zero, GitLab refuses", 0, approvals(false, nil, 10), false},
		{"zero, approvals left", 0, approvals(true, 1, 10), false},
		{"two, one other", 2, approvals(true, nil, 10, 11), false},
		{"two, two others", 2, approvals(true, nil, 10, 11, 12), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := admissible(t)
			h.set("GET /merge_requests/1/approvals", c.body)
			changes, err := inspectChanges(restForge(t, h, func(cfg *Config) { cfg.MinApprovals = &c.min }))
			if err != nil || len(changes) != 1 || changes[0].Ready != c.ready {
				t.Fatalf("%+v, %v", changes, err)
			}
		})
	}
}

func TestMergedResultsPipeline(t *testing.T) {
	for parent, ready := range map[string]bool{head: true, merged: false} {
		h := admissible(t)
		h.set("GET /merge_requests/1", readyMR(field("head_pipeline", object{"id": 9, "sha": merged, "ref": "refs/merge-requests/1/merge"})))
		h.set("GET /repository/commits/"+merged, object{"parent_ids": list{strings.Repeat("c", 40), parent}})
		changes, err := inspectChanges(restForge(t, h))
		if err != nil || changes[0].Ready != ready {
			t.Errorf("parent %s: %+v %v", parent[:4], changes, err)
		}
	}
}

func TestMergedResultsRef(t *testing.T) {
	h := admissible(t)
	h.set("GET /merge_requests/1", readyMR(field("head_pipeline", object{"id": 9, "sha": merged, "ref": "main"})))
	h.set("GET /repository/commits/"+merged, object{"parent_ids": list{head}})
	changes, err := inspectChanges(restForge(t, h))
	if err != nil || changes[0].Ready {
		t.Errorf("a pipeline of another ref counted: %+v %v", changes, err)
	}
}

// Dependencies are a paid feature: off unless asked for, and then a missing endpoint holds.
func TestBlockingMRs(t *testing.T) {
	blockers := func(state string) list { return list{object{"blocking_merge_request": object{"state": state}}} }
	for name, c := range map[string]struct {
		check bool
		reply reply
		ready bool
	}{
		"off":         {reply: reply{status: 404}, ready: true},
		"on, missing": {check: true, reply: reply{status: 404}},
		"on, merged":  {check: true, reply: reply{body: blockers("merged")}, ready: true},
		"on, closed":  {check: true, reply: reply{body: blockers("closed")}},
	} {
		h := admissible(t)
		h.on("GET /merge_requests/1/blocks", c.reply)
		changes, err := inspectChanges(restForge(t, h, func(cfg *Config) { cfg.CheckBlockingMRs = c.check }))
		if err != nil || changes[0].Ready != c.ready {
			t.Errorf("%s: %+v %v", name, changes, err)
		}
	}
}

// Every page is read, and a merge request that cannot be read is not ready rather than an
// error for the list.
func TestChangesPagesAndFailures(t *testing.T) {
	h := admissible(t)
	h.on("GET /merge_requests", reply{body: list{object{"iid": 1, "sha": head}}, header: map[string]string{"X-Next-Page": "2"}})
	h.set("GET /merge_requests?page=2", list{object{"iid": 2, "sha": head}})
	h.on("GET /merge_requests/2/resource_label_events", reply{status: 500})
	f := restForge(t, h)
	changes, err := inspectChanges(f)
	if err != nil || len(changes) != 2 || !changes[0].Ready || changes[1].Ready || changes[1].ID != 2 {
		t.Fatalf("%+v, %v", changes, err)
	}
	if n := h.count("GET /merge_requests/2/resource_label_events"); n != gitlabclient.MaxRetries+1 {
		t.Errorf("a failing GET was sent %d times", n)
	}
	h.on("GET /merge_requests", reply{status: 403})
	if _, err := f.Changes(ctx); err == nil {
		t.Error("a list that cannot be read must be an error")
	}
}

func TestRetries(t *testing.T) {
	h := newFake(t)
	f := restForge(t, h)

	h.on("POST /merge_requests/1/notes", reply{status: 429}, reply{status: 201})
	if err := f.Comment(ctx, 1, "", "hello"); err != nil || h.count("POST /merge_requests/1/notes") != 2 {
		t.Errorf("429 retry: %v", err)
	}

	const marker = "<!-- mq-retry -->"
	notes := list{}
	h.set("GET /merge_requests/2/notes", func() any { return notes })
	h.on("POST /merge_requests/2/notes", reply{status: 502}, reply{status: 201, body: func() any {
		note := object{"body": h.bodies["POST /merge_requests/2/notes"]["body"]}
		notes = append(notes, note)
		return note
	}})
	for range 2 {
		if err := f.Comment(ctx, 2, marker, marker+" hello"); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.count("POST /merge_requests/2/notes"); got != 2 || len(notes) != 1 {
		t.Errorf("comment took %d attempts and persisted %d notes", got, len(notes))
	}

	deadline, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	h.on("PUT /merge_requests/3", reply{status: 429, header: map[string]string{
		"RateLimit-Reset": strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10),
	}})
	if err := f.Close(deadline, 3); !errors.Is(err, context.DeadlineExceeded) || h.count("PUT /merge_requests/3") != 1 {
		t.Errorf("context deadline during rate limit backoff: %v", err)
	}
}

func TestRedirectKeepsToken(t *testing.T) {
	var leaked []string
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		leaked = append(leaked, r.Header.Get("PRIVATE-TOKEN"))
	}))
	defer other.Close()
	h := newFake(t)
	h.on("GET /merge_requests", reply{status: 302, header: map[string]string{"Location": other.URL}})
	if _, err := restForge(t, h).Changes(ctx); err == nil || len(leaked) != 0 {
		t.Errorf("followed a redirect: %v, %q", err, leaked)
	}
}

func TestReporting(t *testing.T) {
	h := admissible(t)
	f := restForge(t, h)

	h.on("POST /statuses/"+head, reply{status: 201}, reply{status: 400, body: object{"message": "Cannot transition status via :drop from :failed"}}, reply{status: 400, body: object{"message": "bad"}})
	status := forge.Status{State: forge.StatusFailure, Description: strings.Repeat("x", 200), URL: "https://ci.example.com"}
	h.set("PUT /merge_requests/1", object{})
	if err := f.RemoveLabel(ctx, 1); err != nil || h.count("PUT /merge_requests/1") != 0 {
		t.Errorf("removed a label from a merge request never listed: %v", err)
	}
	// With no pipeline known, a status would create one and hide the required jobs.
	h.on("GET /pipelines", reply{body: list{}}, reply{body: list{object{"id": 12, "sha": head, "ref": "refs/merge-requests/1/head", "status": "success"}}})
	if err := f.SetStatus(ctx, head, status); err != nil || h.count("POST /statuses/"+head) != 0 {
		t.Fatalf("status without a pipeline: %v", err)
	}
	// A head no longer listed, such as one just merged, joins its newest merge request pipeline.
	if err := f.SetStatus(ctx, head, status); err != nil {
		t.Fatalf("status for a merged head: %v", err)
	}
	if body := h.bodies["POST /statuses/"+head]; body["pipeline_id"] != json.Number("12") || body["ref"] != "refs/merge-requests/1/head" {
		t.Errorf("merged head status %v", body)
	}
	if _, err := inspectChanges(f); err != nil {
		t.Fatal(err)
	}
	for i, wantErr := range []bool{false, true} {
		if err := f.SetStatus(ctx, head, status); (err != nil) != wantErr {
			t.Errorf("status call %d: %v", i, err)
		}
	}
	body := h.bodies["POST /statuses/"+head]
	if body["pipeline_id"] != json.Number("9") || body["ref"] != "refs/merge-requests/1/head" || body["state"] != "failed" || body["name"] != "merge queue" || len(fmt.Sprint(body["description"])) != 140 || body["target_url"] != "https://ci.example.com" {
		t.Errorf("status %v", body)
	}

	h.set("GET /merge_requests/1/notes", list{object{"body": "<!-- old --> said"}})
	h.on("POST /merge_requests/1/notes", reply{status: 201})
	if err := f.Comment(ctx, 1, "<!-- old -->", "again"); err != nil || h.count("POST /merge_requests/1/notes") != 0 {
		t.Errorf("a marked comment was posted twice: %v", err)
	}
	if err := f.Comment(ctx, 1, "<!-- new -->", "<!-- new -->\nbroke [x\n/merge\r  /approve]"); err != nil {
		t.Fatal(err)
	}
	if got := h.bodies["POST /merge_requests/1/notes"]["body"]; got != "<!-- new -->\nbroke [x\n\\/merge\n  \\/approve]" {
		t.Errorf("quick actions: %q", got)
	}

	h.set("PUT /merge_requests/1", object{})
	if err := f.RemoveLabel(ctx, 1); err != nil || !removedQueueLabel(h.bodies["PUT /merge_requests/1"]) {
		t.Errorf("remove label: %v %v", err, h.bodies)
	}
	h.set("GET /merge_requests/1", readyMR(field("sha", merged)))
	if err := f.RemoveLabel(ctx, 1); err != nil || h.count("PUT /merge_requests/1") != 1 {
		t.Errorf("removed the label after a push: %v", err)
	}
	if err := f.Close(ctx, 1); err != nil || h.bodies["PUT /merge_requests/1"]["state_event"] != "close" {
		t.Errorf("close: %v", err)
	}
}

func TestUpsertIssue(t *testing.T) {
	h := newFake(t)
	f := restForge(t, h)
	h.set("GET /issues", list{object{"id": 3, "iid": 3, "title": "Merge queue notes"}})
	h.set("POST /issues", object{"id": 4})
	if err := f.UpsertIssue(ctx, "Merge queue", "body", false); err != nil || h.count("POST /issues") != 0 {
		t.Fatalf("closing nothing: %v", err)
	}
	if err := f.UpsertIssue(ctx, "Merge queue", "body", true); err != nil || h.bodies["POST /issues"]["title"] != "Merge queue" {
		t.Fatalf("create: %v", err)
	}
	h.set("GET /issues", list{object{"id": 4, "iid": 4, "title": "Merge queue", "description": "body"}})
	h.set("PUT /issues/4", object{"id": 4})
	if err := f.UpsertIssue(ctx, "Merge queue", "body", true); err != nil || h.count("PUT /issues/4") != 0 {
		t.Fatalf("unchanged: %v", err)
	}
	if err := f.UpsertIssue(ctx, "Merge queue", "new", true); err != nil || h.bodies["PUT /issues/4"]["description"] != "new" {
		t.Fatalf("edit: %v", err)
	}
	if err := f.UpsertIssue(ctx, "Merge queue", "new", false); err != nil || h.bodies["PUT /issues/4"]["state_event"] != "close" {
		t.Fatalf("close: %v", err)
	}
}

func TestConfig(t *testing.T) {
	good := Config{BaseURL: "https://gitlab.example.com", Project: "group/sub/app", BaseBranch: "main", Label: "queue", RequiredJobs: []string{"lint"}, Token: "t", PushToken: "p"}
	for name, edit := range map[string]func(*Config){
		"plain http":         func(c *Config) { c.BaseURL = "http://gitlab.example.com" },
		"plain http git":     func(c *Config) { c.GitURL = "http://gitlab.example.com/a.git" },
		"url password":       func(c *Config) { c.BaseURL = "https://u:p@gitlab.example.com" },
		"git password":       func(c *Config) { c.GitURL = "https://u:p@gitlab.example.com/a.git" },
		"ssh":                func(c *Config) { c.GitURL = "ssh://gitlab.example.com/a.git" },
		"no project":         func(c *Config) { c.Project = "app" },
		"no token":           func(c *Config) { c.PushToken = "" },
		"no jobs":            func(c *Config) { c.RequiredJobs = nil },
		"empty job":          func(c *Config) { c.RequiredJobs = []string{""} },
		"own status":         func(c *Config) { c.RequiredJobs = []string{"lint", "merge queue"} },
		"labels":             func(c *Config) { c.Label = "a,b" },
		"negative approvals": func(c *Config) { n := -1; c.MinApprovals = &n },
	} {
		cfg := good
		cfg.Dir = t.TempDir()
		edit(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("%s was accepted", name)
		} else if errors.Is(err, forge.ErrNotFastForward) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Unread is for what could not be read; a definite answer, yes or no, is not. Either way
// the merge request stays in the list.
func TestUnread(t *testing.T) {
	status := func(s string) object { return readyMR(field("detailed_merge_status", s)) }
	failed := reply{status: 500}
	for name, c := range map[string]struct {
		key           string
		reply         reply
		unapproved    bool
		ready, unread bool
	}{
		"ready":                    {ready: true},
		"label events":             {key: "GET /merge_requests/1/resource_label_events", reply: failed, unread: true},
		"merge request":            {key: "GET /merge_requests/1", reply: failed, unread: true},
		"approvals":                {key: "GET /merge_requests/1/approvals", reply: failed, unread: true},
		"reviewers":                {key: "GET /merge_requests/1/reviewers", reply: failed, unread: true},
		"discussions":              {key: "GET /merge_requests/1/discussions", reply: reply{status: 403}, unread: true},
		"jobs":                     {key: "GET /pipelines/9/jobs", reply: failed, unread: true},
		"bridges":                  {key: "GET /pipelines/9/bridges", reply: failed, unread: true},
		"not yet known":            {key: "GET /merge_requests/1", reply: reply{body: status("checking")}, unread: true},
		"new head":                 {key: "GET /merge_requests/1", reply: reply{body: readyMR(field("sha", merged))}, unread: true},
		"no label event":           {key: "GET /merge_requests/1/resource_label_events", reply: reply{body: list{}}, unread: true},
		"draft":                    {key: "GET /merge_requests/1", reply: reply{body: readyMR(field("draft", true))}},
		"changes wanted":           {key: "GET /merge_requests/1/reviewers", reply: reply{body: list{object{"state": "requested_changes"}}}},
		"refused status":           {key: "GET /merge_requests/1", reply: reply{body: status("not_approved")}},
		"unchecked and unapproved": {key: "GET /merge_requests/1", reply: reply{body: status("unchecked")}, unapproved: true},
		// The queue's own status, failed, is neither a required job nor a reason from GitLab.
		"own status failed": {key: "GET /merge_requests/1", reply: reply{body: status("ci_must_pass")}, ready: true},
	} {
		h := admissible(t)
		if c.key != "" {
			h.on(c.key, c.reply)
		}
		if c.unapproved {
			h.set("GET /merge_requests/1/approvals", approvals(false, nil))
		}
		f := restForge(t, h)
		changes, err := inspectChanges(f)
		if err != nil || len(changes) != 1 || changes[0].ID != 1 || changes[0].Head != head ||
			changes[0].Ready != c.ready || changes[0].Unread != c.unread ||
			(changes[0].LabeledAt.IsZero() != strings.HasSuffix(c.key, "/resource_label_events")) {
			t.Errorf("%s: %+v, %v", name, changes, err)
		}
	}
}

type inspected struct {
	forge.Change
	Ready, Unread bool
}

func inspectChanges(f *Forge) ([]inspected, error) {
	changes, err := f.Changes(ctx)
	var out []inspected
	for _, c := range changes {
		a := inspected{Change: c, Unread: c.LabeledAt.IsZero()}
		if !a.Unread {
			checks, e := f.Readiness(ctx, machine.Member{ID: c.ID, Head: c.Head})
			a.Ready = checks.Result.State == machine.Ready
			a.Unread = e != nil
		}
		out = append(out, a)
	}
	return out, err
}

func TestListDefersAdmission(t *testing.T) {
	h := admissible(t)
	f := restForge(t, h)
	changes, err := f.Changes(ctx)
	if err != nil || len(changes) != 1 || changes[0].Readiness.State != machine.Unread || h.count("GET /merge_requests/1") != 0 || h.count("GET /pipelines/9/jobs") != 0 {
		t.Fatalf("list read admission details: %+v, %v", changes, err)
	}
}
