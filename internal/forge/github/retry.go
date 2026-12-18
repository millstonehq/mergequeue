package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// readAttempts bounds how often a read is sent when GitHub answers with a 5xx or the
// connection fails. The pauses between attempts are 1 s and then 2 s, so a tick spends at
// most 3 s of its 50 s waiting on them.
const readAttempts = 3

// retrying resends a request GitHub refused for a rate limit, up to three times, after the
// wait GitHub asks for: Retry-After, else the primary limit's reset, else one minute
// doubling per attempt. It also resends a read, a GET or a GraphQL query, that got a 5xx or
// no response, up to readAttempts in total. A write is sent once: it may have taken effect,
// and the next tick decides it again from what it reads.
type retrying struct {
	next  http.RoundTripper
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

func (t *retrying) RoundTrip(req *http.Request) (*http.Response, error) {
	read := req.Method == http.MethodGet || graphqlQuery(req)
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
		if attempt == 3 || req.Context().Err() != nil || (req.Method == http.MethodPut && strings.HasSuffix(req.URL.Path, "/merge")) {
			return resp, err
		}
		var delay time.Duration
		switch {
		case read && attempt < readAttempts-1 && transient(req, resp, err):
			delay = time.Second << attempt
		case err != nil:
			return resp, err
		default:
			wait, limited := t.rateLimited(resp)
			if !limited {
				return resp, nil
			}
			if wait < 0 {
				wait = time.Minute << attempt
			}
			delay = wait
		}
		if resp != nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		if err := t.sleep(req.Context(), delay); err != nil {
			return nil, err
		}
	}
}

// transient reports whether a read that got resp or err may succeed when sent again.
func transient(req *http.Request, resp *http.Response, err error) bool {
	if err != nil {
		return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
	}
	if resp.StatusCode < 500 {
		return false
	}
	// GraphQL answers 502 and 504 when a query runs too long. Changes reads that page
	// again at half the size; the same query would most likely run too long again.
	return req.Method == http.MethodGet || (resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusGatewayTimeout)
}

// graphqlQuery reports whether req is a GraphQL request whose document holds only query
// operations, parsed from its body. A mutation, an unreadable body or a document that does
// not parse is not a read.
func graphqlQuery(req *http.Request) bool {
	if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/graphql") || req.GetBody == nil {
		return false
	}
	body, err := req.GetBody()
	if err != nil {
		return false
	}
	defer body.Close()
	var payload struct {
		Query string `json:"query"`
	}
	if err := json.NewDecoder(body).Decode(&payload); err != nil {
		return false
	}
	doc, gqlErr := parser.ParseQuery(&ast.Source{Input: payload.Query})
	if gqlErr != nil || len(doc.Operations) == 0 {
		return false
	}
	for _, op := range doc.Operations {
		if op.Operation != ast.Query {
			return false
		}
	}
	return true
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
