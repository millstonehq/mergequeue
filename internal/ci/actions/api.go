package actions

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// APIError is a non-2xx response from GitHub.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("GitHub HTTP %d: %s", e.Status, e.Message) }

// readAttempts bounds how often send issues one GET. GitHub answers some reads with a 5xx
// that the same request survives moments later; three attempts with 1 s and 2 s pauses add
// at most 3 s of waiting to a tick's 50 s of reads.
const readAttempts = 3

type client struct {
	root    *url.URL // API root, e.g. https://api.github.com
	repo    string   // /repos/<owner>/<name>
	token   string
	http    *http.Client
	backoff time.Duration // the pause before the second attempt; it grows linearly after
}

func newClient(baseURL, repository, token string, hc *http.Client) (*client, error) {
	owner, name, ok := strings.Cut(repository, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return nil, fmt.Errorf("repository must be owner/name")
	}
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	root, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || root.Host == "" || (root.Scheme != "https" && root.Scheme != "http") || root.User != nil || root.RawQuery != "" {
		return nil, fmt.Errorf("invalid GitHub API base URL")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &client{root: root, repo: "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), token: token, http: hc, backoff: time.Second}, nil
}

// do sends a repository-relative request. output is decoded from a 2xx body when non-nil.
func (c *client) do(ctx context.Context, method, path string, input, output any) (int, error) {
	status, _, err := c.send(ctx, method, c.root.String()+c.repo+path, input, output)
	return status, err
}

// pages GETs a repository-relative list and follows its Link rel="next" headers until visit
// returns false.
func (c *client) pages(ctx context.Context, path string, visit func(json.RawMessage) (more bool, err error)) error {
	next := c.root.String() + c.repo + path
	seen := map[string]bool{}
	for next != "" {
		if seen[next] {
			return fmt.Errorf("GitHub pagination loop at %s", next)
		}
		seen[next] = true
		var page json.RawMessage
		_, links, err := c.send(ctx, http.MethodGet, next, nil, &page)
		if err != nil {
			return err
		}
		if more, err := visit(page); err != nil || !more {
			return err
		}
		current, _ := url.Parse(next)
		next = ""
		for _, entry := range strings.Split(links, ",") {
			link, params, ok := strings.Cut(entry, ";")
			if !ok || !strings.Contains(params, `rel="next"`) {
				continue
			}
			target, err := current.Parse(strings.Trim(strings.TrimSpace(link), "<>"))
			if err != nil || target.Host != c.root.Host || target.Scheme != c.root.Scheme || target.User != nil {
				return fmt.Errorf("invalid GitHub pagination URL")
			}
			next = target.String()
			break
		}
	}
	return nil
}

func (c *client) send(ctx context.Context, method, target string, input, output any) (int, string, error) {
	var payload []byte
	if input != nil {
		var err error
		if payload, err = json.Marshal(input); err != nil {
			return 0, "", err
		}
	}
	for attempt := 1; ; attempt++ {
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, body)
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		status, links, err := c.exchange(req, output)
		// Status 0 is a transport error. Only a GET is sent again: a write may have taken
		// effect before the error, and the next tick decides it again from what it reads.
		transient := status == 0 || status >= 500
		if err == nil || !transient || method != http.MethodGet || attempt == readAttempts || ctx.Err() != nil {
			return status, links, err
		}
		if pause(ctx, c.backoff*time.Duration(attempt)) != nil {
			return status, links, err
		}
	}
}

// exchange sends req once. Its status is 0 only when no response arrived.
func (c *client) exchange(req *http.Request, output any) (int, string, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, "", &APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(msg))}
	}
	if output != nil && resp.StatusCode != http.StatusNoContent {
		if err := json.NewDecoder(resp.Body).Decode(output); err != nil && err != io.EOF {
			return resp.StatusCode, "", fmt.Errorf("decoding %s %s: %w", req.Method, req.URL.Path, err)
		}
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, strings.Join(resp.Header.Values("Link"), ","), nil
}

func pause(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
