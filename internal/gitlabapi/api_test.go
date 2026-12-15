package gitlabapi

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The caller cannot distinguish missing executions from jobs that never ran.
func TestAllDiscardsPartialLists(t *testing.T) {
	for _, tc := range []struct {
		name, header, value, body string
	}{
		{"missing advertised page", "X-Next-Page", "2", "[]"},
		{"broken JSON", "X-Next-Page", "2", "[2,"},
		{"skipped page", "X-Next-Page", "4", "[2]"},
		{"repeated page", "X-Next-Page", "1", "[2]"},
		{"wrong page", "X-Page", "1", "[2]"},
		{"missing next header", "Link", `</jobs?page=3>; rel="next"`, "[2]"},
		{"truncated count", "X-Total", "3", "[2]"},
		{"truncated pages", "X-Total-Pages", "3", "[2]"},
		{"lost headers", "", "", "[" + strings.Repeat("2,", perPage-1) + "2]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "1" {
					w.Header().Set("X-Next-Page", "2")
					fmt.Fprint(w, "[1]")
					return
				}
				if tc.header != "" {
					w.Header().Set(tc.header, tc.value)
				}
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			client := New(srv.URL, "131", "test-only", srv.Client())
			if got, err := All[int](t.Context(), client, "/jobs", nil); err == nil || got != nil {
				t.Fatalf("All = %v, %v, want no list and an error", got, err)
			}
		})
	}
}

func TestErrorRedactsBeforeTruncation(t *testing.T) {
	prefix := strings.Repeat("ø", 295)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, prefix+r.Header.Get("PRIVATE-TOKEN"), http.StatusForbidden)
	}))
	defer srv.Close()
	client := New(srv.URL, "131", "test-only", srv.Client())
	err := client.Get(t.Context(), "/jobs", nil, nil)
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Body != prefix+"[reda" {
		t.Fatal("expected a redacted error body truncated to 300 runes")
	}
}
