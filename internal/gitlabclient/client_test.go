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
