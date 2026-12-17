// Package gitlab is the GitLab code host. Ref and object work is local git in a bare clone
// the adapter owns, because GitLab has no merge-into-scratch API and its commits API is not
// a compare-and-swap; every ref write is a push guarded by a lease. Merge requests and
// reporting go through REST v4.
package gitlab

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/millstonehq/mergequeue/internal/forge"
	"github.com/millstonehq/mergequeue/internal/gitlabclient"
	sdk "gitlab.com/gitlab-org/api/client-go"
)

type Config struct {
	BaseURL    string // the instance root, such as https://gitlab.example.com
	Project    string // group/subgroup/name
	BaseBranch string // the branch the queue fast-forwards
	Label      string // the queue label
	// RequiredJobs must all succeed in the merge request's head pipeline. A name also
	// covers its parallel shards ("name 1/3"). At least one is required.
	RequiredJobs []string
	// MinApprovals is how many approvers other than the author a merge request needs besides
	// GitLab's own approval rules. Nil means 1; 0 leaves approval to GitLab's rules alone.
	MinApprovals *int
	// CheckBlockingMRs holds back a merge request while one that blocks it is unmerged.
	// Merge request dependencies need GitLab Premium: elsewhere the endpoint answers 404
	// and nothing is admitted.
	CheckBlockingMRs bool

	Token     string // REST: the api scope
	PushToken string // git: the write_repository scope

	// Dir holds the bare clone. It is kept between runs; empty means a temporary directory.
	Dir         string
	GitURL      string // default BaseURL/Project.git
	AuthorName  string // queue identity for state commits and batch committers
	AuthorEmail string
	GitTimeout  time.Duration // per git command; default 5 minutes
	HTTPClient  *http.Client  // only its Transport is used
}

type Forge struct {
	cfg Config
	api *sdk.Client

	mu  sync.Mutex // one git command sequence at a time in the clone
	git *git

	headsMu sync.Mutex
	heads   map[int]string // each labeled merge request's head, as last listed
	// pipelines is each labeled merge request's head pipeline, by the commit it ran on.
	pipelines map[string]sdk.Pipeline
}

var _ forge.Forge = (*Forge)(nil)

func New(cfg Config) (*Forge, error) {
	if cfg.Project == "" || !strings.Contains(cfg.Project, "/") || strings.HasPrefix(cfg.Project, "/") || strings.HasSuffix(cfg.Project, "/") {
		return nil, errors.New("project must be a group/name path")
	}
	if cfg.BaseBranch == "" || cfg.Label == "" || strings.Contains(cfg.Label, ",") {
		return nil, errors.New("base branch and a queue label without commas are required")
	}
	if len(cfg.RequiredJobs) == 0 || slices.Contains(cfg.RequiredJobs, "") {
		return nil, errors.New("at least one required job is needed, and none may be empty")
	}
	// Requiring the queue's own status would make every member unready.
	if slices.Contains(cfg.RequiredJobs, statusName) {
		return nil, fmt.Errorf("%q is the queue's own status and cannot be a required job", statusName)
	}
	if cfg.Token == "" || cfg.PushToken == "" {
		return nil, errors.New("forge token and push token are required")
	}
	api, err := gitlabclient.New(cfg.BaseURL, cfg.Token, cfg.HTTPClient)
	if err != nil {
		return nil, err
	}
	if cfg.GitURL == "" {
		cfg.GitURL = strings.TrimRight(cfg.BaseURL, "/") + "/" + cfg.Project + ".git"
	}
	if g, err := url.Parse(cfg.GitURL); err != nil || (g.Scheme == "http" && !loopback(g.Hostname())) {
		return nil, errors.New("the git URL must not send the token in clear text")
	}
	minApprovals := 1
	if cfg.MinApprovals != nil {
		if *cfg.MinApprovals < 0 {
			return nil, errors.New("the minimum number of approvals must not be negative")
		}
		minApprovals = *cfg.MinApprovals
	}
	cfg.MinApprovals = &minApprovals
	if cfg.AuthorName == "" {
		cfg.AuthorName = "Merge Queue"
	}
	if cfg.AuthorEmail == "" {
		cfg.AuthorEmail = "mq@example.com"
	}
	if cfg.GitTimeout == 0 {
		cfg.GitTimeout = 5 * time.Minute
	}
	f := &Forge{cfg: cfg, api: api, heads: map[int]string{}}
	if cfg.Dir == "" {
		if cfg.Dir, err = os.MkdirTemp("", "mq-gitlab-"); err != nil {
			return nil, err
		}
	} else if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	if f.git, err = newGit(cfg.Dir, cfg.GitURL, cfg.PushToken, cfg.AuthorName, cfg.AuthorEmail, cfg.GitTimeout); err != nil {
		return nil, err
	}
	return f, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}
