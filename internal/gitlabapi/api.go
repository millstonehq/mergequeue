// Package gitlabapi serves the forge and CI adapters for a GitLab project.
package gitlabapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	MaxRetries = 3
	maxWait    = 2 * time.Minute // a longer Retry-After fails the call; the next tick asks again
	maxBody    = 16 << 20
	maxPages   = 100
	perPage    = 100
)

// Client is the GitLab REST v4 API of one project.
type Client struct {
	base    string // .../api/v4/projects/<escaped path>
	token   string
	client  *http.Client
	timeout time.Duration // per request
	now     func() time.Time
	Sleep   func(context.Context, time.Duration) error
}

// ValidateBaseURL checks the project API's instance root before it receives a token.
func ValidateBaseURL(baseURL string) error {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("GitLab instance URL must have a host and no credentials, query or fragment")
	}
	local := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return errors.New("GitLab instance URL must use HTTPS except on loopback")
	}
	return nil
}

// New takes the validated instance root and a numeric project ID or group/project path.
func New(baseURL, project, token string, client *http.Client) *Client {
	c := &http.Client{}
	if client != nil {
		c.Transport = client.Transport
	}
	// Go forwards PRIVATE-TOKEN across a redirect to another host, so none is followed.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{
		base:  strings.TrimRight(baseURL, "/") + "/api/v4/projects/" + url.PathEscape(project),
		token: token, client: c, timeout: 30 * time.Second, now: time.Now, Sleep: Sleep,
	}
}

type Error struct {
	method, path string
	Status       int
	Body         string
}

func (e *Error) Error() string {
	return fmt.Sprintf("GitLab %s %s: %d %s", e.method, e.path, e.Status, e.Body)
}

// Do sends one request and decodes a 2xx reply into out. A 429 is resent for any method; a
// 5xx only for methods that are safe to repeat, so a note or an issue is not made twice.
func (a *Client) Do(ctx context.Context, method, path string, query url.Values, in, out any) (http.Header, error) {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return nil, err
		}
	}
	target := a.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	for attempt := 0; ; attempt++ {
		status, header, data, err := a.send(ctx, method, target, body)
		if err != nil {
			if strings.Contains(err.Error(), a.token) {
				err = errors.New(strings.ReplaceAll(err.Error(), a.token, "[redacted]"))
			}
			return nil, fmt.Errorf("GitLab %s %s: %w", method, path, err)
		}
		if status >= 200 && status < 300 {
			if out != nil {
				if err := json.Unmarshal(data, out); err != nil {
					return nil, fmt.Errorf("GitLab %s %s: %w", method, path, err)
				}
			}
			return header, nil
		}
		failed := &Error{method: method, path: path, Status: status, Body: Truncate(strings.ReplaceAll(string(data), a.token, "[redacted]"), 300)}
		retry := status == http.StatusTooManyRequests || (status >= 500 && method != http.MethodPost)
		if !retry || attempt == MaxRetries {
			return nil, failed
		}
		wait := a.retryAfter(header.Get("Retry-After"), attempt)
		if wait > maxWait {
			return nil, failed
		}
		if err := a.Sleep(ctx, wait); err != nil {
			return nil, errors.Join(failed, err)
		}
	}
}

func (a *Client) send(ctx context.Context, method, target string, body []byte) (int, http.Header, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("PRIVATE-TOKEN", a.token)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return 0, nil, nil, err
	}
	if len(data) > maxBody {
		return 0, nil, nil, errors.New("the reply is too large")
	}
	return resp.StatusCode, resp.Header, data, nil
}

func (a *Client) retryAfter(value string, attempt int) time.Duration {
	if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
		return time.Duration(min(seconds, 24*60*60)) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(0, at.Sub(a.now()))
	}
	return time.Second << attempt
}

func (a *Client) Get(ctx context.Context, path string, query url.Values, out any) error {
	_, err := a.Do(ctx, http.MethodGet, path, query, nil, out)
	return err
}

// All reads consecutive offset pages. An incomplete list could hide a failed job
// or a retry. Check the totals when supplied, even if a later page omits them.
func All[T any](ctx context.Context, a *Client, path string, query url.Values) ([]T, error) {
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	q.Set("per_page", strconv.Itoa(perPage))
	var out []T
	var total, pages string
	for page := 1; page <= maxPages; page++ {
		q.Set("page", strconv.Itoa(page))
		var items []T
		header, err := a.Do(ctx, http.MethodGet, path, q, nil, &items)
		if err != nil {
			return nil, err
		}
		if items == nil || (page > 1 && len(items) == 0) {
			return nil, fmt.Errorf("GitLab %s is missing page %d", path, page)
		}
		if current := header.Get("X-Page"); current != "" && current != strconv.Itoa(page) {
			return nil, fmt.Errorf("GitLab %s returned the wrong page for page %d", path, page)
		}
		if n := header.Get("X-Total"); n != "" {
			if total != "" && n != total {
				return nil, fmt.Errorf("GitLab %s changed while reading page %d", path, page)
			}
			total = n
		}
		if pages == "" {
			pages = header.Get("X-Total-Pages")
		}
		out = append(out, items...)
		next := header.Get("X-Next-Page")
		if next == "" {
			unmarkedFullPage := len(items) == perPage && total == "" && pages == "" && len(header.Values("X-Next-Page")) == 0
			if unmarkedFullPage || (total != "" && total != strconv.Itoa(len(out))) ||
				(pages != "" && pages != strconv.Itoa(page) && !(pages == "0" && len(out) == 0)) ||
				strings.Contains(header.Get("Link"), `rel="next"`) {
				return nil, fmt.Errorf("GitLab %s list cut short at page %d", path, page)
			}
			return out, nil
		}
		if next != strconv.Itoa(page+1) || len(items) == 0 {
			return nil, fmt.Errorf("GitLab %s has invalid pagination after page %d", path, page)
		}
	}
	return nil, fmt.Errorf("GitLab %s has more than %d pages", path, maxPages)
}

func Sleep(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func Truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}
