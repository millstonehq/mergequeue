// Package gitlabclient configures the GitLab SDK for queue adapters.
package gitlabclient

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/millstonehq/mergequeue/internal/config"
	gitlab "gitlab.com/gitlab-org/api/client-go"
)

// MaxRetries is the SDK's retry budget for queue API requests.
const MaxRetries = 3

// New configures an SDK client for the queue's GitLab instance.
func New(baseURL, token string, client *http.Client) (*gitlab.Client, error) {
	if err := config.ValidateBaseURL(baseURL); err != nil {
		return nil, err
	}
	transport := http.DefaultTransport
	if client != nil && client.Transport != nil {
		transport = client.Transport
	}
	httpClient := &http.Client{
		Transport:     redactingTransport{transport, token},
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return gitlab.NewClient(token, gitlab.WithBaseURL(strings.TrimRight(baseURL, "/")),
		gitlab.WithHTTPClient(httpClient), gitlab.WithCustomRetryMax(MaxRetries))
}

// The SDK includes error bodies verbatim in unrecognized error messages.
type redactingTransport struct {
	http.RoundTripper
	token string
}

func (t redactingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if t.token == "" {
		return resp, err
	}
	if err != nil {
		if strings.Contains(err.Error(), t.token) {
			return nil, errors.New(strings.ReplaceAll(err.Error(), t.token, "[redacted]"))
		}
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(bytes.ReplaceAll(data, []byte(t.token), []byte("[redacted]"))))
	}
	return resp, nil
}
