package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const base = `repository = "o/r"
base_branch = "main"
label = "queue"
max_batch = 4
merge_method = "%s"

[admission]
required_checks = ["PR checks"]

[ci]
required = ["CI"]
replay = ".github/workflows/replay.yml"
tick = ".github/workflows/tick.yml"
start_limit = "5m"
batch_timeout = "15m"
replay_limit = "15m"
publish_limit = "5m"

[store]
url = "s3://bucket/prefix"
region = "us-east-1"
`

func load(t *testing.T, method, extra string) (Config, error) {
	t.Helper()
	name := filepath.Join(t.TempDir(), "mergequeue.toml")
	if err := os.WriteFile(name, []byte(strings.Replace(base, "%s", method, 1)+extra), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(name)
}

func TestIgnoreAbsentIsEmpty(t *testing.T) {
	c, err := load(t, "merge", "")
	if err != nil {
		t.Fatal(err)
	}
	if !c.IgnoreSet.Empty() {
		t.Fatal("no [ignore] section, yet the set is not empty")
	}
}

func TestIgnorePaths(t *testing.T) {
	c, err := load(t, "squash", "\n[ignore]\npaths = [\"pins/**\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	if !c.IgnoreSet.Matches("pins/a.txt") || c.IgnoreSet.Matches("src/a.go") {
		t.Fatal("the set does not match the configured glob")
	}
}

func TestIgnoreInvalidGlob(t *testing.T) {
	_, err := load(t, "squash", "\n[ignore]\npaths = [\"pins/[a\"]\n")
	if err == nil || !strings.Contains(err.Error(), "pins/[a") {
		t.Fatalf("error %v, want one naming pins/[a", err)
	}
}

func TestIgnoreNeedsSquash(t *testing.T) {
	_, err := load(t, "merge", "\n[ignore]\npaths = [\"pins/**\"]\n")
	if err == nil || err.Error() != "[ignore] paths needs merge_method squash" {
		t.Fatalf("error %v", err)
	}
}
