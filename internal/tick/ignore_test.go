package tick

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/ignore"
	"github.com/millstonehq/mergequeue/internal/machine"
)

func pinsQueue(t *testing.T, h *fakeHub) Queue {
	t.Helper()
	set, err := ignore.New([]string{"pins/**"})
	if err != nil {
		t.Fatal(err)
	}
	q := queue(h, nil, nil)
	q.Ignore = set
	return q
}

// tickUntil ticks once a minute until the record reaches phase.
func tickUntil(t *testing.T, q Queue, h *fakeHub, now *time.Time, phase machine.Phase) {
	t.Helper()
	for range 20 {
		*now = now.Add(time.Minute)
		res, err := q.Tick(context.Background(), *now)
		if err != nil {
			t.Fatal(err)
		}
		if res.Phase == phase {
			return
		}
	}
	t.Fatalf("never reached %s", phase)
}

// A bot commits to a listed file while the batch is tested. The batch is not tested again:
// it is rebuilt on main without CI and published.
func TestIgnoredBotCommitMidTest(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Squash, forge.Merge} {
		t.Run(string(method), func(t *testing.T) {
			h, now := twoPRs(), t0
			q := pinsQueue(t, h)
			q.Method = method
			tickUntil(t, q, h, &now, machine.Testing)
			h.push("pin1", "pins/a.txt")
			res := run(t, q, &now, 20)
			if !res.Idle || h.main != "pin1+1+2" {
				t.Fatalf("main %s, last result %+v", h.main, res)
			}
			if h.builds != 1 || h.candidates != 1 {
				t.Fatalf("%d builds and %d rebuilds, want 1 and 1", h.builds, h.candidates)
			}
			if _, tested := h.runs["pin1+1+2"]; tested {
				t.Fatal("CI ran on the rebuild")
			}
			if !strings.Contains(h.comments[1], "pin1+1+2") || !strings.Contains(h.comments[2], "pin1+1+2") {
				t.Fatalf("merge comments %v, want the published head", h.comments)
			}
		})
	}
}

// A change renames a listed file that a bot edits on main: the rebuild carries the bot's
// content into the renamed file, outside the listed paths, so the batch is tested again.
func TestRenamedIgnoredFileDrops(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Squash, forge.Merge} {
		t.Run(string(method), func(t *testing.T) {
			h, now := twoPRs(), t0
			h.memberFiles[1] = map[string]string{"pins/a.txt": "", "src/a.txt": "0"}
			h.candidateFiles[1] = map[string]string{"pins/a.txt": "", "src/a.txt": "pin1"}
			q := pinsQueue(t, h)
			q.Method = method
			tickUntil(t, q, h, &now, machine.Testing)
			h.push("pin1", "pins/a.txt")
			tickUntil(t, q, h, &now, machine.Publishing)
			res := run(t, q, &now, 20)
			if !res.Idle || h.main != "pin1+1+2" || h.candidates != 1 || h.builds != 2 {
				t.Fatalf("main %s after %d builds and %d rebuilds, last result %+v", h.main, h.builds, h.candidates, res)
			}
			checkMain(t, h)
		})
	}
}

// Each move of main during Publishing rebuilds once; nothing else does.
func TestCandidateRebuildCount(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Squash, forge.Merge} {
		t.Run(string(method), func(t *testing.T) {
			h, now := twoPRs(), t0
			h.pushOnFF = []string{"pin1", "pin2"}
			q := pinsQueue(t, h)
			q.Method = method
			res := run(t, q, &now, 20)
			if !res.Idle || h.main != "pin2+1+2" || h.builds != 1 {
				t.Fatalf("main %s after %d builds, last result %+v", h.main, h.builds, res)
			}
			if h.candidates > 3 {
				t.Fatalf("%d rebuilds for two moves of main", h.candidates)
			}
		})
	}
}

// A person's commit outside the listed paths drops the batch as before.
func TestNotIgnoredMoveDrops(t *testing.T) {
	for _, method := range []forge.MergeMethod{forge.Squash, forge.Merge} {
		t.Run(string(method), func(t *testing.T) {
			h, now := twoPRs(), t0
			q := pinsQueue(t, h)
			q.Method = method
			tickUntil(t, q, h, &now, machine.Testing)
			h.push("person", "src/person.go")
			res := run(t, q, &now, 20)
			if !res.Idle || h.main != "person+1+2" || h.builds != 2 || h.candidates != 0 {
				t.Fatalf("main %s after %d builds and %d rebuilds, last result %+v", h.main, h.builds, h.candidates, res)
			}
			checkMain(t, h)
		})
	}
}
