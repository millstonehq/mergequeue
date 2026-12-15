package github

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// retrying resends a request GitHub refused for a rate limit, up to three times, after the
// wait GitHub asks for: Retry-After, else the primary limit's reset, else one minute
// doubling per attempt.
type retrying struct {
	next  http.RoundTripper
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

func (t *retrying) RoundTrip(req *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		send := req
		if attempt > 0 && req.Body != nil && req.Body != http.NoBody {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			send = req.Clone(req.Context())
			send.Body = body
		}
		resp, err := t.next.RoundTrip(send)
		// The publishing tick retries the merge after consulting the forge again.
		if err != nil || attempt == 3 || (req.Method == http.MethodPut && strings.HasSuffix(req.URL.Path, "/merge")) {
			return resp, err
		}
		delay, limited := t.rateLimited(resp)
		if !limited {
			return resp, nil
		}
		if delay < 0 {
			delay = time.Minute << attempt
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if err := t.sleep(req.Context(), delay); err != nil {
			return nil, err
		}
	}
}

// rateLimited reports whether resp is a rate-limit refusal and how long to wait, or -1 when
// GitHub does not say. It leaves resp's body readable.
func (t *retrying) rateLimited(resp *http.Response) (time.Duration, bool) {
	if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusForbidden {
		return 0, false
	}
	retryAfter := resp.Header.Get("Retry-After")
	exhausted := resp.Header.Get("X-RateLimit-Remaining") == "0"
	if resp.StatusCode == http.StatusForbidden && retryAfter == "" && !exhausted {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		if !strings.Contains(strings.ToLower(string(body)), "secondary rate limit") {
			return 0, false
		}
	}
	if seconds, err := strconv.Atoi(retryAfter); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second, true
	}
	if until, err := http.ParseTime(retryAfter); err == nil {
		return max(0, until.Sub(t.now())), true
	}
	if exhausted {
		if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return max(0, time.Unix(reset, 0).Sub(t.now())), true
		}
	}
	return -1, true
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
