package main

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	gh "github.com/google/go-github/v93/github"
)

func response(code int, remaining string) *gh.ErrorResponse {
	h := http.Header{}
	if remaining != "" {
		h.Set("X-Ratelimit-Remaining", remaining)
	}
	return &gh.ErrorResponse{Response: &http.Response{StatusCode: code, Header: h}}
}

// The first sandbox run waited 20 minutes on "403 Resource not accessible by integration".
func TestPermanentRefusalsStopTheWait(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"missing permission", response(http.StatusForbidden, "4999"), true},
		{"wrapped missing permission", fmt.Errorf("list: %w", response(http.StatusForbidden, "")), true},
		{"not found", response(http.StatusNotFound, ""), true},
		{"bad credentials", response(http.StatusUnauthorized, ""), true},
		{"primary rate limit", response(http.StatusForbidden, "0"), false},
		{"secondary rate limit", &gh.AbuseRateLimitError{Response: &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}}}, false},
		{"server error", response(http.StatusBadGateway, ""), false},
		{"network", errors.New("connection reset"), false},
	}
	for _, c := range cases {
		if got := permanent(c.err); got != c.want {
			t.Errorf("%s: permanent = %v, want %v", c.name, got, c.want)
		}
	}
}
