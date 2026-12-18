package actions

import (
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/millstonehq/mergequeue/internal/ci"
	"github.com/millstonehq/mergequeue/internal/machine"
)

// failingRun adds a failed CI run for head with three failed jobs, which the fake serves on
// two pages.
func failingRun(f *fake) {
	f.addRun(10, "CI", batchBranch, head, "completed", "failure", 1)
	f.addJob(10, "unit", "failure", 1)
	f.addJob(10, "build", "failure", 1)
	f.addJob(10, "lint", "failure", 1)
}

func isJobs(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/jobs")
}

func (f *fake) count(match func(request) bool) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if match(r) {
			n++
		}
	}
	return n
}

func jobsRequest(r request) bool {
	return r.Method == http.MethodGet && strings.HasSuffix(r.Path, "/jobs")
}

func quick(a *Actions) *Actions {
	a.api.backoff = time.Millisecond
	return a
}

// attempts fails the first len(statuses) requests for each page of jobs with those statuses.
func attempts(statuses ...int) func(*http.Request) int {
	seen := map[string]int{}
	return func(r *http.Request) int {
		if !isJobs(r) {
			return 0
		}
		n := seen[r.URL.RawQuery]
		seen[r.URL.RawQuery]++
		if n < len(statuses) {
			return statuses[n]
		}
		return 0
	}
}

var wantFailed = ci.Runs{State: machine.RunFailed, URL: "https://github.com/example/project/actions/runs/10", Failed: []ci.Job{
	{Workflow: "CI", RunID: "10", Attempt: 1, Name: "build"},
	{Workflow: "CI", RunID: "10", Attempt: 1, Name: "lint"},
	{Workflow: "CI", RunID: "10", Attempt: 1, Name: "unit"},
}}

func TestReadRetriedAfter5xx(t *testing.T) {
	f := newFake(t)
	failingRun(f)
	f.fail = attempts(http.StatusBadGateway)
	got, err := quick(f.adapter("CI")).Runs(t.Context(), head)
	if err != nil || !reflect.DeepEqual(got, wantFailed) {
		t.Fatalf("Runs = %+v, %v\nwant %+v", got, err, wantFailed)
	}
	if n := f.count(jobsRequest); n != 4 {
		t.Fatalf("%d job list requests; want 2 for each of 2 pages", n)
	}
}

func TestReadRetriedAfterTransportError(t *testing.T) {
	f := newFake(t)
	failingRun(f)
	f.fail = attempts(-1, -1)
	a := quick(f.adapter("CI"))
	// Without keep-alives net/http never resends a request itself, so every resend is send's.
	a.api.http = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	got, err := a.Runs(t.Context(), head)
	if err != nil || !reflect.DeepEqual(got, wantFailed) {
		t.Fatalf("Runs = %+v, %v\nwant %+v", got, err, wantFailed)
	}
	if n := f.count(jobsRequest); n != 2*readAttempts {
		t.Fatalf("%d job list requests; want %d for each of 2 pages", n, readAttempts)
	}
}

func TestReadGivesUpAfterThreeAttempts(t *testing.T) {
	f := newFake(t)
	failingRun(f)
	f.fail = func(r *http.Request) int {
		if isJobs(r) {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	_, err := quick(f.adapter("CI")).Runs(t.Context(), head)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("Runs error = %v; want GitHub HTTP 503", err)
	}
	if n := f.count(jobsRequest); n != readAttempts {
		t.Fatalf("%d job list requests; want %d", n, readAttempts)
	}
}

func TestReadNotRetriedAfter4xx(t *testing.T) {
	f := newFake(t)
	failingRun(f)
	f.fail = func(r *http.Request) int {
		if isJobs(r) {
			return http.StatusNotFound
		}
		return 0
	}
	_, err := quick(f.adapter("CI")).Runs(t.Context(), head)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("Runs error = %v; want GitHub HTTP 404", err)
	}
	if n := f.count(jobsRequest); n != 1 {
		t.Fatalf("%d job list requests; want 1", n)
	}
}

func TestWriteNotRetriedAfter5xx(t *testing.T) {
	f := newFake(t)
	f.fail = func(r *http.Request) int {
		if r.Method == http.MethodPost {
			return http.StatusBadGateway
		}
		return 0
	}
	err := quick(f.adapter("CI")).Redispatch(t.Context())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadGateway {
		t.Fatalf("Redispatch error = %v; want GitHub HTTP 502", err)
	}
	if n := len(f.dispatches()); n != 1 {
		t.Fatalf("%d dispatch requests; want 1", n)
	}
}

func TestJobsListedThirtyPerPage(t *testing.T) {
	f := newFake(t)
	failingRun(f)
	if _, err := f.adapter("CI").Runs(t.Context(), head); err != nil {
		t.Fatal(err)
	}
	for _, r := range f.requests {
		if !jobsRequest(r) {
			continue
		}
		if q, _ := url.ParseQuery(r.Query); q.Get("per_page") != "30" {
			t.Fatalf("jobs listed with %q; want per_page=30", r.Query)
		}
	}
}
