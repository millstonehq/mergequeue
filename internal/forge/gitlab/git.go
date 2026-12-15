package gitlab

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// git runs local git in the adapter's bare clone. The token reaches git only through its
// environment, as an HTTP header configured with GIT_CONFIG_*: it is never in argv, in a
// remote URL or in a file.
type git struct {
	dir     string
	url     string // the repository, without credentials
	env     []string
	secrets []string // redacted from anything git prints
	timeout time.Duration
	trace   func(args []string) // tests only
}

func newGit(dir, repoURL, token, authorName, authorEmail string, timeout time.Duration) (*git, error) {
	u, err := url.Parse(repoURL)
	if err != nil || u.User != nil {
		return nil, errors.New("the git URL must be a URL without credentials")
	}
	config := [][2]string{
		{"core.hooksPath", "/dev/null"},
		{"commit.gpgSign", "false"},
		{"credential.helper", ""},
		// A redirect would carry the authorization header to wherever it points.
		{"http.followRedirects", "false"},
		{"http.lowSpeedLimit", "1000"},
		{"http.lowSpeedTime", "60"},
		{"gc.autoDetach", "false"},
		{"maintenance.autoDetach", "false"},
	}
	var secrets []string
	switch u.Scheme {
	case "https", "http":
		basic := base64.StdEncoding.EncodeToString([]byte("oauth2:" + token))
		config = append(config, [2]string{"http." + u.Scheme + "://" + u.Host + "/.extraHeader", "Authorization: Basic " + basic})
		secrets = []string{token, basic}
	case "file":
		secrets = []string{token}
	default:
		return nil, fmt.Errorf("unsupported git URL scheme %q", u.Scheme)
	}
	var env []string
	for _, v := range os.Environ() {
		// Inherited GIT_* variables can redirect the repository or trace headers to a log.
		if !strings.HasPrefix(v, "GIT_") && !strings.HasPrefix(v, "MQ_") {
			env = append(env, v)
		}
	}
	env = append(env,
		"LC_ALL=C",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME="+authorName, "GIT_AUTHOR_EMAIL="+authorEmail,
		"GIT_COMMITTER_NAME="+authorName, "GIT_COMMITTER_EMAIL="+authorEmail,
		"GIT_CONFIG_COUNT="+strconv.Itoa(len(config)),
	)
	for i, kv := range config {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	g := &git{dir: dir, url: repoURL, env: env, secrets: secrets, timeout: timeout}
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); errors.Is(err, os.ErrNotExist) {
		if _, err := g.run(context.Background(), nil, "init", "--bare", "--quiet", "."); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return g, nil
}

// gitError is a git command that did not exit 0. code is -1 when it did not exit at all.
type gitError struct {
	command string
	code    int
	stderr  string
}

func (e *gitError) Error() string {
	return fmt.Sprintf("git %s failed (exit %d): %s", e.command, e.code, e.stderr)
}

func exitCode(err error) int {
	var e *gitError
	if errors.As(err, &e) {
		return e.code
	}
	return -1
}

// run returns git's stdout, also when git fails.
func (g *git) run(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	if g.trace != nil {
		g.trace(args)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env, cmd.Stdin = g.dir, g.env, stdin
	// git starts transport helpers; kill the whole group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		code := -1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		message := g.redact(strings.TrimSpace(stderr.String()))
		if ctx.Err() != nil {
			message = ctx.Err().Error()
		}
		return stdout.String(), &gitError{command: args[0], code: code, stderr: message}
	}
	return stdout.String(), nil
}

func (g *git) redact(s string) string {
	for _, secret := range g.secrets {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	if len(s) > 2000 {
		s = s[:2000]
	}
	return s
}

// remoteRefs returns the commits of the server's refs matching the patterns, by full ref
// name. A ref missing from a successful listing does not exist.
func (g *git) remoteRefs(ctx context.Context, patterns ...string) (map[string]string, error) {
	out, err := g.run(ctx, nil, append([]string{"ls-remote", "--quiet", g.url}, patterns...)...)
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for line := range strings.Lines(out) {
		sha, ref, ok := strings.Cut(strings.TrimRight(line, "\n"), "\t")
		if ok {
			refs[ref] = sha
		}
	}
	return refs, nil
}

// remoteHead returns a branch's commit on the server, or "" when it does not exist.
func (g *git) remoteHead(ctx context.Context, branch string) (string, error) {
	ref := "refs/heads/" + branch
	refs, err := g.remoteRefs(ctx, ref)
	if err != nil {
		return "", err
	}
	return refs[ref], nil
}

// missing returns the ids that are not commits in the clone.
func (g *git) missing(ctx context.Context, shas []string) ([]string, error) {
	var in strings.Builder
	for _, sha := range shas {
		if !isSHA(sha) {
			return nil, fmt.Errorf("%q is not a full commit id", sha)
		}
		in.WriteString(sha + "\n")
	}
	out, err := g.run(ctx, strings.NewReader(in.String()), "cat-file", "--batch-check=%(objecttype)")
	if err != nil {
		return nil, err
	}
	var absent []string
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != len(shas) {
		return nil, errors.New("git cat-file answered for a different number of objects")
	}
	for i, line := range lines {
		if line != "commit" {
			absent = append(absent, shas[i])
		}
	}
	return absent, nil
}

// ensure fetches the commits the clone does not have, by id, in one fetch. Each is kept
// under refs/mq/have, so later fetches negotiate from it instead of downloading history
// again.
func (g *git) ensure(ctx context.Context, shas ...string) error {
	absent, err := g.missing(ctx, shas)
	if err != nil || len(absent) == 0 {
		return err
	}
	args := []string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", g.url}
	for _, sha := range absent {
		args = append(args, "+"+sha+":refs/mq/have/"+sha)
	}
	_, err = g.run(ctx, nil, args...)
	return err
}

// refUpdate moves ref from old to new on the server. An empty old means the ref must not
// exist; an empty new deletes it.
type refUpdate struct{ ref, old, new string }

// push sends the updates in one push. Each is guarded by a lease on its old value. A lease
// permits a non-fast-forward, so a caller that must not rewrite history checks ancestry
// first.
func (g *git) push(ctx context.Context, skipCI bool, updates ...refUpdate) error {
	args := []string{"push", "--porcelain", "--quiet"}
	if skipCI {
		args = append(args, "-o", "ci.skip")
	}
	for _, u := range updates {
		args = append(args, "--force-with-lease="+u.ref+":"+u.old)
	}
	args = append(args, g.url)
	for _, u := range updates {
		args = append(args, u.new+":"+u.ref)
	}
	out, err := g.run(ctx, nil, args...)
	if err != nil {
		var e *gitError
		if errors.As(err, &e) {
			// --porcelain puts each ref's refusal on stdout.
			for line := range strings.Lines(out) {
				if strings.HasPrefix(line, "!") {
					e.stderr = g.redact(strings.TrimSpace(line)) + "; " + e.stderr
				}
			}
		}
	}
	return err
}

func isSHA(s string) bool {
	return (len(s) == 40 || len(s) == 64) && isHex(s)
}

func isHex(s string) bool {
	return strings.Trim(s, "0123456789abcdef") == ""
}
