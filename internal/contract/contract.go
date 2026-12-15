//go:build contract

// Package contract contains assertions shared by the live provider tests.
package contract

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/machine"
)

func Env(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		if os.Getenv(name) == "" {
			t.Skipf("set %v to run this contract", names)
		}
	}
}

func Key() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func Check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func Eventually(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.NewTimer(85 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", what)
		case <-ticker.C:
		}
	}
}

// Forge exercises a PR whose head and a conflicting sibling change the same path.
func Forge(t *testing.T, f forge.Forge, method forge.MergeMethod, m machine.Member, sibling string, cleanup func(string), merged func() bool) {
	ctx := t.Context()
	base, err := f.Main(ctx)
	Check(t, err)
	members := []machine.Member{m}
	key := Key()
	cleanup(machine.BatchBranch(key))
	cleanup("mq/tmp-" + key)
	batch, err := f.BuildBatch(ctx, key, base, members, method)
	Check(t, err)
	if batch.Head == "" || !slices.Equal(batch.Commits, []string{batch.Head}) {
		t.Fatalf("new merge: %+v", batch)
	}
	contains, err := f.Contains(ctx, m.Head, batch.Head)
	Check(t, err)
	if contains != (method == forge.Merge) {
		t.Fatalf("%s contains head: %v", method, contains)
	}
	tree, err := f.Tree(ctx, m.Head)
	Check(t, err)
	got, err := f.Tree(ctx, batch.Head)
	Check(t, err)
	if !slices.Equal(tree, got) {
		t.Fatal("batch tree differs from PR head")
	}
	candidate := func(from string) machine.Build {
		k := Key()
		cleanup("mq/tmp-" + k)
		b, err := f.BuildCandidate(ctx, k, from, members, method)
		Check(t, err)
		return b
	}
	// In merge mode the batch is a distinct descendant of the PR head.
	alreadyBase := m.Head
	if method == forge.Merge {
		alreadyBase = batch.Head
	}
	already := candidate(alreadyBase)
	if method == forge.Squash {
		if already.AlreadyMerged != m.ID {
			t.Fatalf("already merged: %+v", already)
		}
	} else {
		if already.Head == "" {
			t.Fatalf("already merged: %+v", already)
		}
		got, err := f.Tree(ctx, already.Head)
		Check(t, err)
		if !slices.Equal(tree, got) {
			t.Fatal("already merged head changed tree")
		}
	}
	if conflict := candidate(sibling); conflict.Conflict != m.ID || conflict.Head != "" {
		t.Fatalf("conflict: %+v", conflict)
	}
	Check(t, f.FastForward(ctx, base, batch.Head))
	if err := f.FastForward(ctx, base, sibling); !errors.Is(err, forge.ErrNotFastForward) {
		t.Fatalf("stale fast-forward: %v", err)
	}
	current, err := f.Main(ctx)
	Check(t, err)
	if current != batch.Head {
		t.Fatalf("base moved to %s", current)
	}
	if method == forge.Merge {
		Eventually(t, "merged change", merged)
	}
}

func Passed(t *testing.T, c ci.CI, head string) {
	Eventually(t, "successful batch run", func() bool {
		runs, err := c.Runs(t.Context(), head)
		Check(t, err)
		if runs.State == machine.RunFailed {
			t.Fatalf("failed batch: %s", runs.URL)
		}
		return runs.State == machine.RunPassed
	})
}

// Record runs serially in a dedicated test repository because mq/state is fixed.
func Record(t *testing.T, f forge.Forge, cleanup func()) {
	t.Helper()
	ctx := t.Context()
	_, prev, err := f.ReadRecord(ctx)
	Check(t, err)
	first, err := f.WriteRecord(ctx, []byte("first"), prev, "contract "+Key())
	Check(t, err)
	cleanup()
	if first == "" || first == prev {
		t.Fatal("first write did not advance the record")
	}
	last, err := f.WriteRecord(ctx, []byte("second"), first, "second")
	Check(t, err)
	if last == "" || last == first {
		t.Fatal("second write did not advance the record")
	}
	if _, err := f.WriteRecord(ctx, []byte("stale"), first, "stale"); !errors.Is(err, forge.ErrNotFastForward) {
		t.Fatalf("stale record write: %v", err)
	}
	data, commit, err := f.ReadRecord(ctx)
	Check(t, err)
	if commit != last || string(data) != "second" {
		t.Fatalf("record at %s = %q, want second at %s", commit, data, last)
	}
}
