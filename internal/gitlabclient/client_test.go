package gitlabclient

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdk "gitlab.com/gitlab-org/api/client-go"
)

// The caller cannot distinguish missing executions from jobs that never ran.
func TestAllDiscardsPartialLists(t *testing.T) {
	for _, tc := range []struct {
		name, total, body string
	}{
		{"missing advertised page", "2", "[]"},
		{"broken JSON", "", "[2,"},
		{"truncated count", "3", "[2]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "1" {
					w.Header().Set("X-Next-Page", "2")
					if tc.total != "" {
						w.Header().Set("X-Total", tc.total)
					}
					fmt.Fprint(w, "[1]")
					return
				}
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			client, err := New(srv.URL, "test-only", srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			if got, err := Pages("/jobs", func(page sdk.PaginationOptionFunc) ([]int, *sdk.Response, error) {
				req, err := client.NewRequest(http.MethodGet, "projects/131/jobs", FirstPage(), []sdk.RequestOptionFunc{sdk.WithContext(t.Context()), page})
				if err != nil {
					return nil, nil, err
				}
				var jobs []int
				resp, err := client.Do(req, &jobs)
				return jobs, resp, err
			}); err == nil || got != nil {
				t.Fatalf("Pages = %v, %v, want no list and an error", got, err)
			}
		})
	}
}

// GitLab counts notes before redacting the ones the reader may not see: a merge request listed
// 3 of X-Total 5 discussions to a service account, the other 2 being "mentioned in" notes from a
// project it cannot read.
func TestRedactedPagesAcceptsHiddenItems(t *testing.T) {
	for _, tc := range []struct {
		name, total, body string
		redacted, ok      bool
	}{
		{"hidden items", "5", "[2,3]", true, true},
		{"exact count", "3", "[2,3]", true, true},
		{"more items than counted", "2", "[2,3]", true, false},
		{"broken JSON", "5", "[2,", true, false},
		{"hidden items outside notes", "5", "[2,3]", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Total", tc.total)
				if r.URL.Query().Get("page") == "1" {
					w.Header().Set("X-Next-Page", "2")
					fmt.Fprint(w, "[1]")
					return
				}
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			client, err := New(srv.URL, "test-only", srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			list := Pages[int]
			if tc.redacted {
				list = RedactedPages[int]
			}
			got, err := list("/discussions", func(page sdk.PaginationOptionFunc) ([]int, *sdk.Response, error) {
				req, err := client.NewRequest(http.MethodGet, "projects/131/merge_requests/7/discussions", FirstPage(), []sdk.RequestOptionFunc{sdk.WithContext(t.Context()), page})
				if err != nil {
					return nil, nil, err
				}
				var items []int
				resp, err := client.Do(req, &items)
				return items, resp, err
			})
			if tc.ok && (err != nil || len(got) != 3) {
				t.Fatalf("got %v, %v; want 3 items", got, err)
			}
			if !tc.ok && (err == nil || got != nil) {
				t.Fatalf("got %v, %v; want no list and an error", got, err)
			}
		})
	}
}

func TestErrorRedactsToken(t *testing.T) {
	const token = "test-only"
	prefix := strings.Repeat("ø", 295)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, prefix+r.Header.Get("PRIVATE-TOKEN"), http.StatusForbidden)
	}))
	defer srv.Close()

	getError := func(client *sdk.Client, err error) error {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		req, err := client.NewRequest(http.MethodGet, "projects/131/jobs", nil, []sdk.RequestOptionFunc{sdk.WithContext(t.Context())})
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.Do(req, nil)
		return err
	}

	raw := getError(sdk.NewClient(token, sdk.WithBaseURL(srv.URL), sdk.WithHTTPClient(srv.Client())))
	if raw == nil || !strings.Contains(raw.Error(), token) {
		t.Fatal("expected the SDK to include the token in the error string")
	}
	err := getError(New(srv.URL, token, srv.Client()))
	var apiErr *sdk.ErrorResponse
	if !errors.As(err, &apiErr) || strings.Contains(err.Error(), token) || string(apiErr.Body) != prefix+"[redacted]\n" {
		t.Fatal("expected the complete error body with the token redacted")
	}
}
