package gitlab

import (
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/machine"
)

// A merge request whose required job finished without passing leaves the queue, as a GitHub
// pull request whose required check concluded does. A job that never ran, or ran only as
// skipped or canceled, counts as missing: it waits ready_within from the later of the label and
// its last change, then leaves. A job still to run, and every other refusal, waits.
func TestReadinessRed(t *testing.T) {
	label := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) // the queue label's add event in admissible
	within := 15 * time.Minute
	soon, later := label, label.AddDate(1, 0, 0)
	jobs := func(lint string) list {
		return list{object{"name": "lint 1/2", "status": lint}, object{"name": "lint 2/2", "status": "success"}}
	}
	for name, c := range map[string]struct {
		key        string
		body       any
		soon, late machine.CheckState
		reason     string // a substring of the Red reason
	}{
		"ready":              {soon: machine.Ready, late: machine.Ready},
		"failed job":         {key: "GET /pipelines/9/jobs", body: jobs("failed"), soon: machine.Red, late: machine.Red, reason: "lint"},
		"failed trigger job": {key: "GET /pipelines/9/bridges", body: list{object{"name": "child", "status": "failed"}}, soon: machine.Red, late: machine.Red, reason: "child"},
		"running job":        {key: "GET /pipelines/9/jobs", body: jobs("running"), soon: machine.Pending, late: machine.Pending},
		"pending job":        {key: "GET /pipelines/9/jobs", body: jobs("pending"), soon: machine.Pending, late: machine.Pending},
		"created job":        {key: "GET /pipelines/9/jobs", body: jobs("created"), soon: machine.Pending, late: machine.Pending},
		"manual job":         {key: "GET /pipelines/9/jobs", body: jobs("manual"), soon: machine.Pending, late: machine.Pending},
		"skipped job":        {key: "GET /pipelines/9/jobs", body: jobs("skipped"), soon: machine.Pending, late: machine.Red, reason: "lint"},
		"canceled job":       {key: "GET /pipelines/9/jobs", body: jobs("canceled"), soon: machine.Pending, late: machine.Red, reason: "lint"},
		"job absent":         {key: "GET /pipelines/9/jobs", body: list{object{"name": "deploy", "status": "success"}}, soon: machine.Pending, late: machine.Red, reason: "lint"},
		"no head pipeline":   {key: "GET /merge_requests/1", body: readyMR(field("head_pipeline", nil)), soon: machine.Pending, late: machine.Red, reason: "lint"},
		"draft waits":        {key: "GET /merge_requests/1", body: readyMR(field("draft", true)), soon: machine.Pending, late: machine.Pending},
		"unapproved waits":   {key: "GET /merge_requests/1/approvals", body: approvals(false, nil), soon: machine.Pending, late: machine.Pending},
	} {
		h := admissible(t)
		if c.key != "" {
			h.set(c.key, c.body)
		}
		f := restForge(t, h)
		if _, err := f.Changes(ctx); err != nil {
			t.Fatalf("%s: list: %v", name, err)
		}
		checks, err := f.Readiness(ctx, machine.Member{ID: 1, Head: head})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for _, at := range []struct {
			now  time.Time
			want machine.CheckState
		}{{soon, c.soon}, {later, c.late}} {
			got := checks.At(label, at.now, within)
			if got.State != at.want {
				t.Errorf("%s at %s: state %v (%q), want %v", name, at.now.Sub(label), got.State, got.Reason, at.want)
			}
			if got.State == machine.Red && !strings.Contains(got.Reason, c.reason) {
				t.Errorf("%s at %s: reason %q does not name %q", name, at.now.Sub(label), got.Reason, c.reason)
			}
		}
	}
}
