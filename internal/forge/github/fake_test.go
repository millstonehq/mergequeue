package github

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	forgeToken = "forge-token"
	pushToken  = "push-token"
)

// fakeGitHub is an in-memory repository behind GitHub's REST and GraphQL APIs. Every request it receives
// is first validated against GitHub's published description; an invalid one fails the test
// and is answered 400, as GitHub would answer 422.
type fakeGitHub struct {
	t   *testing.T
	api *openAPI
	srv *httptest.Server

	mu          sync.Mutex
	refs        map[string]string // "heads/main" -> commit
	commits     map[string]fakeCommit
	blobs       map[string][]byte
	trees       map[string]map[string]string // tree -> path -> blob
	listings    map[string][]map[string]any  // tree -> recursive listing, for trees the tests describe in full
	truncated   map[string]bool              // trees whose listing GitHub cuts short
	comparisons map[string][]any             // base...head -> source commits
	pulls       map[int]*fakePull
	issues      map[int]*fakeIssue
	checkRuns   map[string][]map[string]any // head -> check runs
	statuses    map[string][]map[string]any // head -> commit statuses, newest first
	failReads   map[string]bool             // heads whose check suites are unavailable
	queryError  string
	refuseAbove int // GraphQL refuses a page of more pull requests than this; 0: never
	suiteCount  map[string]int
	conflicts   map[string]bool // heads that conflict when merged
	applied     map[string]bool // heads whose change the base already has: merging them keeps its tree
	refuseFF    map[string]bool // refs whose non-force updates are refused as not a fast-forward
	pageSize    int             // 0: honor per_page
	requests    []fakeRequest
	created     []map[string]any // commit statuses posted
	// fail, when set, sees every valid request before the fake serves it: a status above 0
	// is sent as an error, -1 drops the connection, and 0 lets the fake serve the request.
	fail  func(r *http.Request) int
	pause []time.Duration // the forge's pauses between attempts, which return at once
}

const fakeDate = "2024-01-02T03:04:05Z"

type fakeCommit struct {
	Author, Committer map[string]any
	Message           string
	Tree              string
	Parents           []string
}

type fakePull struct {
	Commits  []any
	Number   int
	Title    string
	Body     string
	Head     string
	Base     string
	State    string
	Merged   bool
	Labels   []string
	Events   []map[string]any
	Comments []string
}

type fakeIssue struct {
	Number int
	Title  string
	Body   string
	State  string
}

type fakeRequest struct {
	Method, Path, Template, Token string
	Body                          map[string]any
}

func newFake(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{
		t: t, api: loadOpenAPI(t),
		suiteCount: map[string]int{},
		refs:       map[string]string{}, commits: map[string]fakeCommit{}, blobs: map[string][]byte{},
		trees: map[string]map[string]string{}, listings: map[string][]map[string]any{}, truncated: map[string]bool{}, pulls: map[int]*fakePull{}, issues: map[int]*fakeIssue{},
		checkRuns: map[string][]map[string]any{}, statuses: map[string][]map[string]any{},
		failReads: map[string]bool{}, conflicts: map[string]bool{}, applied: map[string]bool{}, refuseFF: map[string]bool{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) forge(t *testing.T, required ...string) *Forge {
	t.Helper()
	fg, err := newForge(ForgeConfig{
		Repository: "example/project", BaseBranch: "main", Label: "queue", RequiredChecks: required,
		BaseURL: f.srv.URL, Token: forgeToken, PushToken: pushToken, HTTPClient: f.srv.Client(),
	}, f.wait)
	if err != nil {
		t.Fatal(err)
	}
	return fg
}

// id addresses objects by content, as git does: the same message, tree and parents make
// the same commit.
func (f *fakeGitHub) id(parts ...string) string {
	sum := sha1.Sum([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// commit adds a commit and returns its id.
func (f *fakeGitHub) commit(message, tree string, parents ...string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	sha := f.id(message, tree, strings.Join(parents, ","))
	f.commits[sha] = fakeCommit{Message: message, Tree: tree, Parents: parents}
	return sha
}

func (f *fakeGitHub) ref(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refs[name]
}

func (f *fakeGitHub) setRef(name, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs[name] = sha
}

func (f *fakeGitHub) get(sha string) fakeCommit {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.commits[sha]
}

// writes returns the requests other than GET.
func (f *fakeGitHub) writes() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeRequest
	for _, r := range f.requests {
		if r.Method != http.MethodGet {
			out = append(out, r)
		}
	}
	return out
}

// isAncestor reports whether anc is desc or one of its ancestors.
func (f *fakeGitHub) isAncestor(anc, desc string) bool {
	queue := []string{desc}
	seen := map[string]bool{}
	for len(queue) > 0 {
		sha := queue[0]
		queue = queue[1:]
		if sha == anc {
			return true
		}
		if seen[sha] {
			continue
		}
		seen[sha] = true
		queue = append(queue, f.commits[sha].Parents...)
	}
	return false
}

func (f *fakeGitHub) wait(ctx context.Context, d time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pause = append(f.pause, d)
	return ctx.Err()
}

// failed answers r as f.fail says and reports whether it did.
func (f *fakeGitHub) failed(w http.ResponseWriter, r *http.Request) bool {
	if f.fail == nil {
		return false
	}
	switch status := f.fail(r); {
	case status > 0:
		message(w, status, "injected")
	case status < 0:
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			f.t.Fatal(err)
		}
		conn.Close()
	default:
		return false
	}
	return true
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		json.NewEncoder(w).Encode(v)
	}
}

func message(w http.ResponseWriter, status int, text string) {
	reply(w, status, map[string]any{"message": text, "documentation_url": "https://docs.github.com/rest"})
}

func (f *fakeGitHub) page(w http.ResponseWriter, r *http.Request, items []any) []any {
	size := f.pageSize
	if size == 0 {
		size, _ = strconv.Atoi(r.URL.Query().Get("per_page"))
	}
	if size <= 0 {
		size = 30
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(page, 1)
	start := min((page-1)*size, len(items))
	end := min(start+size, len(items))
	if end < len(items) {
		next := *r.URL
		q := next.Query()
		q.Set("page", strconv.Itoa(page+1))
		next.RawQuery = q.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<%s%s>; rel="next"`, f.srv.URL, next.RequestURI()))
	}
	return items[start:end]
}

func commitJSON(sha string, c fakeCommit) map[string]any {
	parents := []any{}
	for _, p := range c.Parents {
		parents = append(parents, map[string]any{"sha": p})
	}
	if c.Committer == nil {
		c.Committer = map[string]any{"name": "Base Committer", "email": "base@example.com", "date": fakeDate}
	}
	return map[string]any{"sha": sha, "message": c.Message, "tree": map[string]any{"sha": c.Tree}, "parents": parents,
		"author": c.Author, "committer": c.Committer}
}

func refJSON(name, sha string) map[string]any {
	return map[string]any{"ref": "refs/" + name, "object": map[string]any{"sha": sha, "type": "commit"}}
}

func pullJSON(p *fakePull) map[string]any {
	labels := []any{}
	for _, l := range p.Labels {
		labels = append(labels, map[string]any{"name": l})
	}
	return map[string]any{"number": p.Number, "title": p.Title, "body": p.Body, "state": p.State, "merged": p.Merged,
		"user": map[string]any{"id": 42, "login": "writer"}, "head": map[string]any{"sha": p.Head}, "base": map[string]any{"ref": p.Base}, "labels": labels}
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" && r.URL.Path == "/graphql" {
		f.serveGraphQL(w, r)
		return
	}
	template, params, err := f.api.validate(r)
	if err != nil {
		f.t.Errorf("invalid request: %v", err)
		message(w, http.StatusBadRequest, err.Error())
		return
	}
	if f.failed(w, r) {
		return
	}
	var body map[string]any
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("%s %s: %v", r.Method, r.URL.Path, err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, fakeRequest{
		Method: r.Method, Path: r.URL.Path, Template: template, Body: body,
		Token: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "),
	})
	str := func(key string) string { s, _ := body[key].(string); return s }
	number := func(key string) int { n, _ := strconv.Atoi(params[key]); return n }

	switch r.Method + " " + strings.TrimPrefix(template, "/repos/{owner}/{repo}") {
	case "GET /git/ref/{ref}":
		sha, ok := f.refs[params["ref"]]
		if !ok {
			message(w, http.StatusNotFound, "Not Found")
			return
		}
		reply(w, http.StatusOK, refJSON(params["ref"], sha))
	case "GET /git/matching-refs/{ref}":
		var names []string
		for name := range f.refs {
			if strings.HasPrefix(name, params["ref"]) {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		out := []any{}
		for _, name := range names {
			out = append(out, refJSON(name, f.refs[name]))
		}
		reply(w, http.StatusOK, out)
	case "POST /git/refs":
		name := strings.TrimPrefix(str("ref"), "refs/")
		if _, ok := f.refs[name]; ok {
			message(w, http.StatusUnprocessableEntity, "Reference already exists")
			return
		}
		f.refs[name] = str("sha")
		reply(w, http.StatusCreated, refJSON(name, str("sha")))
	case "PATCH /git/refs/{ref}":
		name, sha := params["ref"], str("sha")
		current, ok := f.refs[name]
		if !ok {
			message(w, http.StatusUnprocessableEntity, "Reference does not exist")
			return
		}
		if force, _ := body["force"].(bool); !force && (f.refuseFF[name] || !f.isAncestor(current, sha)) {
			message(w, http.StatusUnprocessableEntity, "Update is not a fast forward")
			return
		}
		f.refs[name] = sha
		reply(w, http.StatusOK, refJSON(name, sha))
	case "DELETE /git/refs/{ref}":
		if _, ok := f.refs[params["ref"]]; !ok {
			message(w, http.StatusUnprocessableEntity, "Reference does not exist")
			return
		}
		delete(f.refs, params["ref"])
		w.WriteHeader(http.StatusNoContent)
	case "GET /git/commits/{commit_sha}":
		c, ok := f.commits[params["commit_sha"]]
		if !ok {
			message(w, http.StatusNotFound, "Not Found")
			return
		}
		reply(w, http.StatusOK, commitJSON(params["commit_sha"], c))
	case "GET /compare/{basehead}":
		base, head, _ := strings.Cut(params["basehead"], "...")
		_, okBase := f.commits[base]
		_, okHead := f.commits[head]
		if !okBase || !okHead {
			message(w, http.StatusNotFound, "Not Found")
			return
		}
		status := "diverged"
		switch {
		case base == head:
			status = "identical"
		case f.isAncestor(base, head):
			status = "ahead"
		case f.isAncestor(head, base):
			status = "behind"
		}
		reply(w, http.StatusOK, map[string]any{"status": status, "commits": append([]any{}, f.page(w, r, f.comparisons[params["basehead"]])...), "files": []any{}})
	case "POST /git/commits":
		c := fakeCommit{Message: str("message"), Tree: str("tree")}
		parents, _ := body["parents"].([]any)
		for _, p := range parents {
			c.Parents = append(c.Parents, p.(string))
		}
		c.Author, _ = body["author"].(map[string]any)
		if c.Author == nil {
			c.Author = map[string]any{"name": "Queue Bot", "email": "queue@example.com", "date": fakeDate}
		}
		c.Committer, _ = body["committer"].(map[string]any)
		if c.Committer == nil {
			c.Committer = c.Author
		}
		identities, _ := json.Marshal([]any{c.Author, c.Committer})
		sha := f.id(c.Message, c.Tree, strings.Join(c.Parents, ","), string(identities))
		f.commits[sha] = c
		reply(w, http.StatusCreated, commitJSON(sha, c))
	case "POST /git/blobs":
		data, err := base64.StdEncoding.DecodeString(str("content"))
		if err != nil || str("encoding") != "base64" {
			message(w, http.StatusUnprocessableEntity, "bad blob")
			return
		}
		sha := f.id(string(data))
		f.blobs[sha] = data
		reply(w, http.StatusCreated, map[string]any{"sha": sha, "url": f.srv.URL + "/blobs/" + sha})
	case "POST /git/trees":
		entries := map[string]string{}
		items, _ := body["tree"].([]any)
		for _, item := range items {
			e := item.(map[string]any)
			entries[e["path"].(string)] = e["sha"].(string)
		}
		sha := f.id(fmt.Sprint(entries))
		f.trees[sha] = entries
		reply(w, http.StatusCreated, map[string]any{"sha": sha, "tree": []any{}, "truncated": false})
	case "GET /git/trees/{tree_sha}":
		sha := params["tree_sha"]
		listing, ok := f.listings[sha]
		if !ok {
			blobs, known := f.trees[sha]
			if !known {
				message(w, http.StatusNotFound, "Not Found")
				return
			}
			for path, b := range blobs {
				listing = append(listing, map[string]any{"path": path, "mode": "100644", "type": "blob", "sha": b})
			}
		}
		reply(w, http.StatusOK, map[string]any{"sha": sha, "url": f.srv.URL + "/trees/" + sha, "tree": listing, "truncated": f.truncated[sha]})
	case "GET /contents/{path}":
		c, ok := f.commits[r.URL.Query().Get("ref")]
		blob, found := f.trees[c.Tree][params["path"]]
		if !ok || !found {
			message(w, http.StatusNotFound, "Not Found")
			return
		}
		reply(w, http.StatusOK, map[string]any{"type": "file", "encoding": "base64", "name": params["path"], "path": params["path"],
			"sha": blob, "size": len(f.blobs[blob]), "content": base64.StdEncoding.EncodeToString(f.blobs[blob])})
	case "POST /merges":
		base, head := strings.TrimPrefix(str("base"), "refs/heads/"), str("head")
		tip, ok := f.refs["heads/"+base]
		switch {
		case !ok:
			message(w, http.StatusNotFound, "Base does not exist")
		case f.conflicts[head]:
			message(w, http.StatusConflict, "Merge conflict")
		case f.isAncestor(head, tip):
			w.WriteHeader(http.StatusNoContent)
		default:
			c := fakeCommit{Message: "Merge " + head + " into " + base, Tree: "tree(" + f.commits[tip].Tree + "+" + head + ")", Parents: []string{tip, head}}
			if f.applied[head] {
				c.Tree = f.commits[tip].Tree
			}
			sha := f.id(c.Message, c.Tree, strings.Join(c.Parents, ","))
			f.commits[sha] = c
			f.refs["heads/"+base] = sha
			reply(w, http.StatusCreated, map[string]any{"sha": sha, "commit": map[string]any{"message": c.Message, "tree": map[string]any{"sha": c.Tree}},
				"parents": []any{map[string]any{"sha": tip}, map[string]any{"sha": head}}})
		}
	case "GET /pulls":
		q := r.URL.Query()
		var numbers []int
		for n, p := range f.pulls {
			if p.State == q.Get("state") && p.Base == q.Get("base") {
				numbers = append(numbers, n)
			}
		}
		slices.Sort(numbers)
		var items []any
		for _, n := range numbers {
			items = append(items, pullJSON(f.pulls[n]))
		}
		reply(w, http.StatusOK, append([]any{}, f.page(w, r, items)...))
	case "GET /users/{username}":
		reply(w, http.StatusOK, map[string]any{"id": 42, "login": "writer", "name": "Change Writer", "email": "writer@example.com"})
	case "GET /pulls/{pull_number}/commits":
		p := f.pulls[number("pull_number")]
		reply(w, http.StatusOK, append([]any{}, f.page(w, r, p.Commits)...))
	case "GET /pulls/{pull_number}":
		p, ok := f.pulls[number("pull_number")]
		if !ok {
			message(w, http.StatusNotFound, "Not Found")
			return
		}
		reply(w, http.StatusOK, pullJSON(p))
	case "PUT /pulls/{pull_number}/merge":
		p := f.pulls[number("pull_number")]
		switch {
		case p.Head != str("sha"):
			message(w, http.StatusConflict, "Head changed")
		case f.conflicts[p.Head]:
			message(w, http.StatusServiceUnavailable, "Temporarily unavailable")
		default:
			p.State, p.Merged = "closed", true
			reply(w, http.StatusOK, map[string]any{"merged": true, "sha": p.Head})
		}
	case "PATCH /pulls/{pull_number}":
		p := f.pulls[number("pull_number")]
		if s := str("state"); s != "" {
			p.State = s
		}
		reply(w, http.StatusOK, pullJSON(p))
	case "GET /issues/{issue_number}/events":
		p := f.pulls[number("issue_number")]
		var items []any
		for _, e := range p.Events {
			items = append(items, e)
		}
		reply(w, http.StatusOK, append([]any{}, f.page(w, r, items)...))
	case "GET /commits/{ref}/check-runs":
		if f.failReads[params["ref"]] {
			message(w, http.StatusInternalServerError, "Server Error")
			return
		}
		var items []any
		for _, run := range f.checkRuns[params["ref"]] {
			items = append(items, run)
		}
		reply(w, http.StatusOK, map[string]any{"total_count": len(items), "check_runs": append([]any{}, f.page(w, r, items)...)})
	case "GET /commits/{ref}/status":
		var items []any
		for _, s := range f.statuses[params["ref"]] {
			items = append(items, s)
		}
		reply(w, http.StatusOK, map[string]any{"state": "pending", "sha": params["ref"], "total_count": len(items), "statuses": append([]any{}, f.page(w, r, items)...)})
	case "POST /statuses/{sha}":
		body["sha"] = params["sha"]
		f.created = append(f.created, body)
		f.statuses[params["sha"]] = append([]map[string]any{body}, f.statuses[params["sha"]]...)
		reply(w, http.StatusCreated, body)
	case "GET /issues/{issue_number}/comments":
		var items []any
		for i, c := range f.pulls[number("issue_number")].Comments {
			items = append(items, map[string]any{"id": i + 1, "body": c})
		}
		reply(w, http.StatusOK, append([]any{}, f.page(w, r, items)...))
	case "POST /issues/{issue_number}/comments":
		p := f.pulls[number("issue_number")]
		p.Comments = append(p.Comments, str("body"))
		reply(w, http.StatusCreated, map[string]any{"id": len(p.Comments), "body": str("body")})
	case "DELETE /issues/{issue_number}/labels/{name}":
		p, ok := f.pulls[number("issue_number")]
		i := -1
		if ok {
			i = slices.Index(p.Labels, params["name"])
		}
		if i < 0 {
			message(w, http.StatusNotFound, "Label does not exist")
			return
		}
		p.Labels = slices.Delete(p.Labels, i, i+1)
		reply(w, http.StatusOK, []any{})
	case "GET /issues":
		var numbers []int
		for n := range f.pulls {
			numbers = append(numbers, n)
		}
		for n := range f.issues {
			numbers = append(numbers, n)
		}
		slices.Sort(numbers)
		var items []any
		for _, n := range numbers {
			if p, ok := f.pulls[n]; ok && p.State == "open" {
				items = append(items, map[string]any{"number": n, "title": p.Title, "body": p.Body, "state": "open",
					"pull_request": map[string]any{"url": f.srv.URL + "/pulls/" + strconv.Itoa(n)}})
			}
			if is, ok := f.issues[n]; ok && is.State == "open" {
				items = append(items, map[string]any{"number": n, "title": is.Title, "body": is.Body, "state": is.State})
			}
		}
		reply(w, http.StatusOK, append([]any{}, f.page(w, r, items)...))
	case "POST /issues":
		n := 1000 + len(f.issues)
		f.issues[n] = &fakeIssue{Number: n, Title: str("title"), Body: str("body"), State: "open"}
		reply(w, http.StatusCreated, map[string]any{"number": n, "title": str("title")})
	case "PATCH /issues/{issue_number}":
		is := f.issues[number("issue_number")]
		if s, ok := body["body"].(string); ok {
			is.Body = s
		}
		if s, ok := body["state"].(string); ok {
			is.State = s
		}
		reply(w, http.StatusOK, map[string]any{"number": is.Number, "title": is.Title})
	default:
		f.t.Errorf("the fake does not serve %s %s", r.Method, template)
		message(w, http.StatusNotImplemented, "not implemented")
	}
}

func labeled(name string, at time.Time) map[string]any {
	return map[string]any{"event": "labeled", "label": map[string]any{"name": name}, "created_at": at.UTC().Format(time.RFC3339)}
}
