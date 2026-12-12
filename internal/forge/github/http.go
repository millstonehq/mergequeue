// Package github implements the GitHub forge and provides the REST transport
// shared with the Actions adapter.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Repository string
	BaseURL    string
	Token      string
	PushToken  string
	HTTPClient *http.Client
	Now        func() time.Time
	Sleep      func(context.Context, time.Duration) error
}

type Client struct {
	root      *url.URL
	repo      string
	token     string
	pushToken string
	http      *http.Client
	now       func() time.Time
	sleep     func(context.Context, time.Duration) error
}

func NewClient(cfg Config) (*Client, error) {
	owner, repo, ok := strings.Cut(cfg.Repository, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return nil, fmt.Errorf("repository must be owner/name")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.github.com"
	}
	root, err := url.Parse(strings.TrimRight(cfg.BaseURL, "/"))
	if err != nil || root.Host == "" || (root.Scheme != "https" && root.Scheme != "http") || root.User != nil || root.RawQuery != "" || root.Fragment != "" {
		return nil, fmt.Errorf("invalid GitHub API base URL")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleep
	}
	if cfg.PushToken == "" {
		cfg.PushToken = cfg.Token
	}
	return &Client{
		root: root, repo: "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo),
		token: cfg.Token, pushToken: cfg.PushToken, http: cfg.HTTPClient, now: cfg.Now, sleep: cfg.Sleep,
	}, nil
}

func sleep(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("GitHub HTTP %d: %s", e.Status, e.Message)
}

// Request makes a repository-relative request and returns its response status.
func (c *Client) Request(ctx context.Context, method, path string, input, output any) (int, error) {
	status, _, err := c.request(ctx, c.token, method, c.root.String()+c.repo+path, input, output)
	return status, err
}

// pushRequest uses the credential whose repository writes can start workflows.
func (c *Client) pushRequest(ctx context.Context, method, path string, input, output any) (int, error) {
	status, _, err := c.request(ctx, c.pushToken, method, c.root.String()+c.repo+path, input, output)
	return status, err
}

// Pages follows GitHub's Link headers. decode returns false when enough data has been read.
func (c *Client) Pages(ctx context.Context, path string, decode func(json.RawMessage) (bool, error)) error {
	next := c.root.String() + c.repo + path
	seen := make(map[string]bool)
	for next != "" {
		if seen[next] {
			return fmt.Errorf("GitHub pagination loop")
		}
		seen[next] = true
		var page json.RawMessage
		_, links, err := c.request(ctx, c.token, http.MethodGet, next, nil, &page)
		if err != nil {
			return err
		}
		more, err := decode(page)
		if err != nil || !more {
			return err
		}
		current, _ := url.Parse(next)
		next = ""
		for _, entry := range strings.Split(links, ",") {
			link, params, ok := strings.Cut(entry, ";")
			if ok && strings.Contains(params, `rel="next"`) {
				target, err := current.Parse(strings.Trim(strings.TrimSpace(link), "<>"))
				if err != nil || target.Host != c.root.Host || target.Scheme != c.root.Scheme || target.User != nil {
					return fmt.Errorf("invalid GitHub pagination URL")
				}
				next = target.String()
				break
			}
		}
	}
	return nil
}

func (c *Client) request(ctx context.Context, token, method, target string, input, output any) (int, string, error) {
	var payload []byte
	if input != nil {
		var err error
		payload, err = json.Marshal(input)
		if err != nil {
			return 0, "", err
		}
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if input != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return 0, "", err
		}
		status := resp.StatusCode
		if status >= 200 && status < 300 {
			if output != nil && status != http.StatusNoContent {
				err = json.NewDecoder(resp.Body).Decode(output)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return status, strings.Join(resp.Header.Values("Link"), ","), err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()
		retryAfter := resp.Header.Get("Retry-After")
		limited := status == 429 || (status == 403 && (retryAfter != "" ||
			resp.Header.Get("X-RateLimit-Remaining") == "0" ||
			strings.Contains(strings.ToLower(string(body)), "secondary rate limit")))
		if !limited || attempt == 3 {
			return status, "", &APIError{Status: status, Message: strings.TrimSpace(string(body))}
		}
		delay := time.Minute << attempt
		now := c.now()
		if seconds, err := strconv.Atoi(retryAfter); err == nil && seconds >= 0 {
			delay = time.Duration(seconds) * time.Second
		} else if until, err := http.ParseTime(retryAfter); err == nil {
			delay = until.Sub(now)
		} else if resp.Header.Get("X-RateLimit-Remaining") == "0" {
			if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
				delay = time.Unix(reset, 0).Sub(now)
			}
		}
		if err := c.sleep(ctx, max(0, delay)); err != nil {
			return status, "", err
		}
	}
}
