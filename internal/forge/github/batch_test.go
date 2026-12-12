package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/core"
)

func TestBuildAndOpenBatch(t *testing.T) {
	refs := make(map[string]string)
	commits := make(map[string]commit)
	created := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	f := testForge(t, func(w http.ResponseWriter, r *http.Request) {
		token := "test-token"
		if r.Method != http.MethodGet {
			token = "push-token"
		}
		expectBearer(t, r, token)
		p := strings.TrimPrefix(r.URL.Path, testRepo)
		write := func(value any) {
			if err := json.NewEncoder(w).Encode(value); err != nil {
				t.Error(err)
			}
		}
		decode := func(value any) {
			if err := json.NewDecoder(r.Body).Decode(value); err != nil {
				t.Error(err)
			}
		}
		switch {
		case r.Method == "GET" && p == "/git/matching-refs/heads/mq/batch-":
			var matches []ref
			for name, sha := range refs {
				if strings.HasPrefix(name, "refs/heads/mq/batch-") {
					result := ref{Ref: name}
					result.Object.SHA = sha
					matches = append(matches, result)
				}
			}
			write(matches)
		case r.Method == "POST" && p == "/git/refs":
			var in map[string]string
			decode(&in)
			if _, exists := refs[in["ref"]]; exists {
				t.Errorf("duplicate ref %s", in["ref"])
			}
			refs[in["ref"]] = in["sha"]
			w.WriteHeader(201)
		case r.Method == "PATCH" && strings.HasPrefix(p, "/git/refs/heads/mq/stage-"):
			var in struct {
				SHA   string
				Force bool
			}
			decode(&in)
			if !in.Force {
				t.Error("staging reset needs force")
			}
			refs[strings.TrimPrefix(p, "/git/")] = in.SHA
		case r.Method == "DELETE" && strings.HasPrefix(p, "/git/refs/"):
			name := strings.TrimPrefix(p, "/git/")
			if _, exists := refs[name]; !exists {
				http.NotFound(w, r)
				return
			}
			delete(refs, name)
			w.WriteHeader(204)
		case r.Method == "POST" && p == "/merges":
			var in map[string]string
			decode(&in)
			switch in["head"] {
			case "one", "three":
				want := "base"
				if in["head"] == "three" {
					want = "squash-1"
				}
				if refs["refs/heads/"+in["base"]] != want {
					t.Errorf("merging %s onto %v, want %s", in["head"], refs, want)
				}
				refs["refs/heads/"+in["base"]] = "merge-commit"
				w.WriteHeader(201)
				w.Write(fixture(t, "git-merge"))
			case "two":
				w.WriteHeader(409)
				w.Write(fixture(t, "merge-conflict"))
			default:
				t.Errorf("unexpected merge input %v", in)
			}
		case r.Method == "GET" && strings.HasPrefix(p, "/pulls/"):
			pr := map[string]string{"title": "Change " + strings.TrimPrefix(p, "/pulls/")}
			if p == "/pulls/1" {
				pr["body"] = "Reverts #9.\r\n\r\nMq-Base: not a trailer\r\n"
			}
			write(pr)
		case r.Method == "POST" && p == "/git/commits":
			var in struct {
				Message string
				Tree    string
				Parents []string
			}
			decode(&in)
			index := len(commits) + 1
			wantTitle, wantParent, wantTrailer := "Change 1 (#1)", "base", "Mq-Change: 1 one"
			if index == 2 {
				wantTitle, wantParent, wantTrailer = "Change 3 (#3)", "squash-1", "Mq-Change: 3 three"
			}
			wantBody := "\n\n"
			if index == 1 {
				wantBody = "\n\nReverts #9.\n\nMq-Base: not a trailer\n\n"
			}
			if !strings.HasPrefix(in.Message, wantTitle+wantBody+"Mq-Base: base\n") || !strings.HasSuffix(in.Message, wantTrailer) ||
				in.Tree != "merged-tree" || !reflect.DeepEqual(in.Parents, []string{wantParent}) {
				t.Errorf("squash %d input = %+v", index, in)
			}
			result := commit{SHA: fmt.Sprintf("squash-%d", index), Message: in.Message}
			result.Committer.Date = created.Add(time.Duration(index-1) * time.Second)
			result.Parents = append(result.Parents, struct {
				SHA string `json:"sha"`
			}{wantParent})
			commits[result.SHA] = result
			w.WriteHeader(201)
			write(result)
		case r.Method == "GET" && strings.HasPrefix(p, "/git/commits/"):
			write(commits[strings.TrimPrefix(p, "/git/commits/")])
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	members := []core.Member{{ID: 1, Head: "one"}, {ID: 2, Head: "two"}, {ID: 3, Head: "three"}}
	wantMembers := []core.Member{{ID: 1, Head: "one", Commit: "squash-1"}, {ID: 3, Head: "three", Commit: "squash-2"}}
	batch, conflicts, err := f.BuildBatch(t.Context(), "base", members)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(conflicts, []int{2}) || !reflect.DeepEqual(batch.Members, wantMembers) ||
		batch.Base != "base" || !batch.CreatedAt.Equal(created) || batch.Branch != "mq/batch-"+batch.Key[:16] {
		t.Fatalf("BuildBatch = %+v, %v", batch, conflicts)
	}
	if len(refs) != 1 || refs["refs/heads/"+batch.Branch] != "squash-2" {
		t.Fatalf("refs after build = %v", refs)
	}
	reopened, err := f.OpenBatch(t.Context())
	if err != nil || !reflect.DeepEqual(reopened, batch) {
		t.Fatalf("OpenBatch = %+v, %v, want %+v", reopened, err, batch)
	}
	retried, conflicts, err := f.BuildBatch(t.Context(), "base", members)
	if err != nil || !reflect.DeepEqual(retried, batch) || !reflect.DeepEqual(conflicts, []int{2}) {
		t.Fatalf("retried BuildBatch = %+v, %v, %v", retried, conflicts, err)
	}
	for range 2 {
		if err := f.DeleteBatch(t.Context(), batch); err != nil {
			t.Fatal(err)
		}
	}
	if len(refs) != 0 {
		t.Fatalf("refs after deletion = %v", refs)
	}
}
