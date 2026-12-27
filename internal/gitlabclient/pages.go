package gitlabclient

import (
	"fmt"
	"strconv"

	"github.com/hashicorp/go-retryablehttp"
	gitlab "gitlab.com/gitlab-org/api/client-go"
)

const perPage = 100

func FirstPage() gitlab.ListOptions {
	return gitlab.ListOptions{Page: 1, PerPage: perPage}
}

// Pages rejects incomplete lists when GitLab reports an item count.
func Pages[T any](path string, fetch func(gitlab.PaginationOptionFunc) ([]T, *gitlab.Response, error)) ([]T, error) {
	return pages(path, fetch, false)
}

// RedactedPages is Pages for notes and discussions. GitLab counts them before it removes the
// ones the reader may not see, such as a "mentioned in" note from a project the queue's account
// cannot read, so X-Total can exceed the items returned. More items than X-Total is still an
// error.
func RedactedPages[T any](path string, fetch func(gitlab.PaginationOptionFunc) ([]T, *gitlab.Response, error)) ([]T, error) {
	return pages(path, fetch, true)
}

func pages[T any](path string, fetch func(gitlab.PaginationOptionFunc) ([]T, *gitlab.Response, error), redacted bool) ([]T, error) {
	var total string
	items, err := gitlab.ScanAndCollect(func(page gitlab.PaginationOptionFunc) ([]T, *gitlab.Response, error) {
		items, resp, err := fetch(page)
		if err == nil {
			if value := resp.Header.Get("X-Total"); value != "" {
				total = value
			}
		}
		return items, resp, err
	})
	if err != nil {
		return nil, err
	}
	if total != "" {
		n, err := strconv.Atoi(total)
		if err != nil || n < len(items) || (!redacted && n != len(items)) {
			return nil, fmt.Errorf("GitLab %s returned %d items with X-Total %q", path, len(items), total)
		}
	}
	return items, nil
}

// PageSize sets the page size for SDK endpoints without list options.
func PageSize(req *retryablehttp.Request) error {
	q := req.URL.Query()
	q.Set("page", "1")
	q.Set("per_page", strconv.Itoa(perPage))
	req.URL.RawQuery = q.Encode()
	return nil
}
