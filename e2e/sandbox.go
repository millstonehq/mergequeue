package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"text/template"
)

// The sandbox repository's names. The templates and the scenarios read the same values.
const (
	sandboxBase   = "main"
	sandboxLabel  = "queue"
	prCheck       = "PR checks" // the PR workflow, its job and its check run
	ciWorkflow    = "CI"        // the one required workflow
	ciJob         = "tests"     // CI's job: the name mq report is given and the API reports
	tickWorkflow  = "mq-tick.yml"
	prWorkflow    = "pr.yml" // the PR workflow's file
	caBundlePath  = ".mq/s3-ca.crt"
	binaryPath    = "bin/mq"
	issueTitle    = "Merge queue"
	modeFile      = "100644"
	modeExecuting = "100755"
)

//go:embed all:sandbox
var templates embed.FS

// file is one blob of the sandbox tree.
type file struct {
	Mode    string // modeFile or modeExecuting
	Content []byte
}

// secretNames are the sandbox repository's Actions secrets the workflows read.
type secretNames struct {
	AppID       string // the GitHub App's id, for the tick's push token
	AppKey      string // the App's private key
	S3KeyID     string // AWS_ACCESS_KEY_ID for the store
	S3SecretKey string // AWS_SECRET_ACCESS_KEY for the store
}

type storeSettings struct {
	URL       string // s3://bucket/prefix, including the run's own prefix
	Region    string
	Endpoint  string
	PathStyle bool
}

// sandboxSettings is everything the templates read.
type sandboxSettings struct {
	Repository string
	Method     string // squash or merge
	RunsOn     string
	Store      storeSettings
	Secrets    secretNames
	CABundle   []byte // copied to caBundlePath when not empty
}

type templateData struct {
	sandboxSettings
	Base, Label, PRCheck, CIWorkflow, JobName string
	CAPath                                    string // empty without a CA bundle
}

var (
	secretName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	runnerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	repoName   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

func (s sandboxSettings) validate() error {
	switch {
	case !repoName.MatchString(s.Repository):
		return fmt.Errorf("repository must be owner/name, got %q", s.Repository)
	case s.Method != "squash" && s.Method != "merge":
		return fmt.Errorf("method must be squash or merge, got %q", s.Method)
	case !runnerName.MatchString(s.RunsOn):
		return fmt.Errorf("runs-on must be one runner label, got %q", s.RunsOn)
	case !strings.HasPrefix(s.Store.URL, "s3://"):
		return fmt.Errorf("store URL must be s3://bucket/prefix, got %q", s.Store.URL)
	case s.Store.Region == "":
		return fmt.Errorf("store region is required")
	}
	for _, name := range []string{s.Secrets.AppID, s.Secrets.AppKey, s.Secrets.S3KeyID, s.Secrets.S3SecretKey} {
		if !secretName.MatchString(name) {
			return fmt.Errorf("secret name %q is not a valid Actions secret name", name)
		}
	}
	return nil
}

// render returns the sandbox tree, keyed by path, with binary as bin/mq.
func render(s sandboxSettings, binary []byte) (map[string]file, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	data := templateData{sandboxSettings: s, Base: sandboxBase, Label: sandboxLabel, PRCheck: prCheck,
		CIWorkflow: ciWorkflow, JobName: ciJob}
	if len(s.CABundle) > 0 {
		data.CAPath = caBundlePath
	}
	funcs := template.FuncMap{"q": quote, "sh": shellQuote}
	tree := map[string]file{binaryPath: {Mode: modeExecuting, Content: binary}}
	if data.CAPath != "" {
		tree[caBundlePath] = file{Mode: modeFile, Content: s.CABundle}
	}
	err := fs.WalkDir(templates, "sandbox", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !strings.HasSuffix(name, ".tmpl") {
			return fmt.Errorf("%s: every sandbox file is a .tmpl template", name)
		}
		text, err := templates.ReadFile(name)
		if err != nil {
			return err
		}
		t, err := template.New(path.Base(name)).Delims("[[", "]]").Funcs(funcs).Option("missingkey=error").Parse(string(text))
		if err != nil {
			return err
		}
		var out bytes.Buffer
		if err := t.Execute(&out, data); err != nil {
			return err
		}
		target := strings.TrimSuffix(strings.TrimPrefix(name, "sandbox/"), ".tmpl")
		mode := modeFile
		if strings.HasSuffix(target, ".sh") {
			mode = modeExecuting
		}
		tree[target] = file{Mode: mode, Content: out.Bytes()}
		return nil
	})
	return tree, err
}

// quote writes s as a double-quoted string that YAML and TOML both read back as s.
func quote(s string) (string, error) {
	out, err := json.Marshal(s)
	return string(out), err
}

// shellQuote writes s as one POSIX shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func sortedPaths(tree map[string]file) []string {
	paths := make([]string, 0, len(tree))
	for p := range tree {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}
