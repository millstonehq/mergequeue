package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/core"
)

func TestReplaySlot(t *testing.T) {
	const key = "cafefeedcafefeedabcd"
	const branch = "mq/slot-cafefeedcafefeed-3"
	for _, tt := range []struct {
		conclusion string
		want       core.TestResult
	}{
		{"success", core.TestPass},
		{"failure", core.TestFail},
		{"skipped", ""},
		{"cancelled", ""},
		{"missing", ""},
		{"dispatch-error", ""},
	} {
		t.Run(tt.conclusion, func(t *testing.T) {
			created, dispatched, deleted := false, false, false
			a := serve(t, nil, func(w http.ResponseWriter, r *http.Request) {
				token := "forge-token"
				if strings.HasPrefix(r.URL.Path, repo+"/git/refs") {
					token = "push-token"
				}
				if got := r.Header.Get("Authorization"); got != "Bearer "+token {
					t.Errorf("%s %s Authorization = %q, want Bearer %s", r.Method, r.URL.Path, got, token)
				}
				switch r.Method + " " + r.URL.Path {
				case "POST " + repo + "/git/refs":
					var body map[string]string
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["ref"] != "refs/heads/"+branch || body["sha"] != "commit" {
						t.Errorf("create body = %v, error = %v", body, err)
					}
					created = true
					w.WriteHeader(http.StatusCreated)
				case "POST " + repo + "/actions/workflows/ci.yml/dispatches":
					var body map[string]string
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["ref"] != branch || !created {
						t.Errorf("dispatch body = %v, created = %t, error = %v", body, created, err)
					}
					if tt.conclusion == "dispatch-error" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					dispatched = true
					w.WriteHeader(http.StatusNoContent)
				case "GET " + repo + "/actions/workflows/ci.yml/runs":
					if !dispatched {
						fmt.Fprint(w, `{"workflow_runs":[]}`)
					} else {
						fmt.Fprintf(w, `{"workflow_runs":[{"id":25,"head_branch":%q,"head_sha":"commit","status":"completed"}]}`, branch)
					}
				case "GET " + repo + "/actions/runs/25/jobs":
					name := "test"
					if tt.conclusion == "missing" {
						name = "other"
					}
					fmt.Fprintf(w, `{"jobs":[{"name":%q,"status":"completed","conclusion":%q}]}`, name, tt.conclusion)
				case "DELETE " + repo + "/git/refs/heads/" + branch:
					deleted = true
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			})
			a.cfg.Sleep = func(context.Context, time.Duration) error { return nil }
			result, err := a.ReplaySlot(t.Context(), key, 3, "commit", ".github/workflows/ci.yml", "test")
			if (err != nil) != (tt.conclusion == "dispatch-error") || result != tt.want || !deleted {
				t.Fatalf("result = %q, err = %v, deleted = %t", result, err, deleted)
			}
		})
	}
}
