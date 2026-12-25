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
ready_within = "10m"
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

func TestForgeSelection(t *testing.T) {
	for _, tc := range []struct {
		name, settings, wantErr string
	}{
		{"github", "forge = \"github\"", ""},
		{"gitlab", "forge = \"gitlab\"\nbase_url = \"https://gitlab.example.org\"", ""},
		{"unknown", "forge = \"other\"", "forge must be"},
		{"missing URL", "forge = \"gitlab\"", "base_url"},
		{"plain HTTP", "forge = \"gitlab\"\nbase_url = \"http://gitlab.example.org\"", "base_url"},
		{"wrong forge", "base_url = \"https://gitlab.example.org\"", "base_url"},
		{"credentials", "forge = \"gitlab\"\nbase_url = \"https://user@gitlab.example.org\"", "base_url"},
		{"no inline token", "forge = \"gitlab\"\ntoken = \"\"", "unknown configuration key token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mergequeue.toml")
			text := tc.settings + "\n" + strings.Replace(base, "%s", "merge", 1)
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Load = %v, want %q", err, tc.wantErr)
				}
			} else if err != nil || cfg.Forge != tc.name {
				t.Fatalf("forge = %q, %v", cfg.Forge, err)
			}
		})
	}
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
	for _, method := range []string{"squash", "merge"} {
		t.Run(method, func(t *testing.T) {
			c, err := load(t, method, "\n[ignore]\npaths = [\"pins/**\"]\n")
			if err != nil {
				t.Fatal(err)
			}
			if !c.IgnoreSet.Matches("pins/a.txt") || c.IgnoreSet.Matches("src/a.go") {
				t.Fatal("the set does not match the configured glob")
			}
		})
	}
}

func TestIgnoreInvalidGlob(t *testing.T) {
	_, err := load(t, "squash", "\n[ignore]\npaths = [\"pins/[a\"]\n")
	if err == nil || !strings.Contains(err.Error(), "pins/[a") {
		t.Fatalf("error %v, want one naming pins/[a", err)
	}
}

func TestLintConfig(t *testing.T) {
	for _, tc := range []struct {
		name, settings, wantErr string
	}{
		{"overrides", "report-start = \"enforce\"\njunit = \"off\"\nreplay-fits = \"observe\"", ""},
		{"unknown rule", "report-strat = \"enforce\"", "unknown [lint] rule \"report-strat\""},
		{"unknown level", "report-start = \"warn\"", "[lint] report-start must be off, observe or enforce"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := load(t, "merge", "\n[lint]\n"+tc.settings+"\n")
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("error %v, want %q", err, tc.wantErr)
				}
			} else if err != nil || c.Lint["report-start"] != "enforce" ||
				c.Lint["junit"] != "off" || c.Lint["replay-fits"] != "observe" {
				t.Fatalf("lint = %v, error %v", c.Lint, err)
			}
		})
	}
}

func TestMinApprovals(t *testing.T) {
	const gitlab = "forge = \"gitlab\"\nbase_url = \"https://gitlab.example.org\"\n"
	for _, tc := range []struct {
		name, forge, setting, wantErr string
		want                          *int
	}{
		{name: "absent", forge: gitlab},
		{name: "zero", forge: gitlab, setting: "min_approvals = 0", want: new(int)},
		{name: "negative", forge: gitlab, setting: "min_approvals = -1", wantErr: "admission.min_approvals must not be negative"},
		{name: "github", setting: "min_approvals = 0", wantErr: "admission.min_approvals requires forge gitlab"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := strings.Replace(base, "%s", "squash", 1)
			text = strings.Replace(text, "required_checks = [\"PR checks\"]", "required_checks = [\"PR checks\"]\n"+tc.setting, 1)
			path := filepath.Join(t.TempDir(), "mergequeue.toml")
			if err := os.WriteFile(path, []byte(tc.forge+text), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			got := cfg.Admission.MinApprovals
			switch {
			case tc.wantErr != "":
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("error %v, want %q", err, tc.wantErr)
				}
			case err != nil:
				t.Fatal(err)
			case (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want):
				t.Fatalf("min_approvals %v, want %v", got, tc.want)
			}
		})
	}
}

func TestKeepTestedIsRefused(t *testing.T) {
	name := filepath.Join(t.TempDir(), "mergequeue.toml")
	if err := os.WriteFile(name, []byte("keep_tested = true\n"+strings.Replace(base, "%s", "squash", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(name); err == nil || !strings.Contains(err.Error(), "unknown configuration key keep_tested") {
		t.Fatalf("Load error %v, want unknown configuration key keep_tested", err)
	}
}

func TestLand(t *testing.T) {
	for _, tc := range []struct {
		setting, method, want, wantErr string
	}{
		{method: "squash", want: "push"},
		{setting: "land = \"push\"\n", method: "merge", want: "push"},
		{setting: "land = \"api\"\n", method: "squash", want: "api"},
		{setting: "land = \"api\"\n", method: "rebase", want: "api"},
		{method: "rebase", wantErr: "merge_method must be merge or squash"},
		{setting: "land = \"other\"\n", method: "merge", wantErr: "land must be push or api"},
	} {
		path := filepath.Join(t.TempDir(), "mergequeue.toml")
		if err := os.WriteFile(path, []byte(tc.setting+strings.Replace(base, "%s", tc.method, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		switch {
		case tc.wantErr != "":
			if err == nil || err.Error() != tc.wantErr {
				t.Errorf("%q %s: error %v, want %q", tc.setting, tc.method, err, tc.wantErr)
			}
		case err != nil || cfg.Land != tc.want || cfg.Machine.LandViaAPI != (tc.want == "api"):
			t.Errorf("%q %s: land %q, machine API landing %v, error %v", tc.setting, tc.method, cfg.Land, cfg.Machine.LandViaAPI, err)
		}
	}
}

func TestReadyWithin(t *testing.T) {
	for _, setting := range []string{"", `ready_within = "0s"`, `ready_within = "-1s"`} {
		name := filepath.Join(t.TempDir(), "mergequeue.toml")
		text := strings.Replace(strings.Replace(base, "%s", "squash", 1), `ready_within = "10m"`, setting, 1)
		if err := os.WriteFile(name, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(name); err == nil || !strings.Contains(err.Error(), "admission.ready_within") {
			t.Fatalf("%q: %v", setting, err)
		}
	}
}

func TestTickProject(t *testing.T) {
	const gitlab = "forge = \"gitlab\"\nbase_url = \"https://gitlab.example.org\"\n"
	for _, tc := range []struct {
		name, forge, tick, wantErr string
	}{
		{"gitlab", gitlab, "tick_project = \"group/ticks\"\ntick_ref = \"queues\"", ""},
		{"project without ref", gitlab, "tick_project = \"group/ticks\"", "must be set together"},
		{"github", "", "tick_project = \"owner/ticks\"", "require forge gitlab"},
		{"ref without project", gitlab, "tick_ref = \"queues\"", "must be set together"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mergequeue.toml")
			text := tc.forge + strings.Replace(strings.Replace(base, "%s", "merge", 1), "[ci]\n", "[ci]\n"+tc.tick+"\n", 1)
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Load = %v, want %q", err, tc.wantErr)
				}
			} else if err != nil || cfg.CI.TickProject != "group/ticks" {
				t.Fatalf("Load = %+v, %v", cfg.CI, err)
			}
		})
	}
}
