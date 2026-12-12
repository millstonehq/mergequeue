package s3

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestS3ObjectRoundTrip(t *testing.T) {
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "test-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	var mu sync.Mutex
	objects := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=test-access/") {
			http.Error(w, "expected signed request", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/mq/test/record.json":
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			objects[r.URL.Path] = data
		case r.Method == http.MethodGet && r.URL.Path == "/mq" && r.URL.Query().Get("prefix") == "test/":
			fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>test/record.json</Key></Contents></ListBucketResult>`)
		case r.Method == http.MethodGet:
			data, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `<Error><Code>NoSuchKey</Code></Error>`)
				return
			}
			_, _ = w.Write(data)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	ctx := t.Context()
	s, err := Open(ctx, "mq", "test", "test-region", server.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "record.json", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	data, ok, err := s.Get(ctx, "record.json")
	if err != nil || !ok || string(data) != "{}" {
		t.Fatalf("get: %q, %t, %v", data, ok, err)
	}
	if _, ok, err := s.Get(ctx, "missing.json"); ok || err != nil {
		t.Fatalf("missing: %t, %v", ok, err)
	}
	keys, err := s.List(ctx, "")
	if err != nil || len(keys) != 1 || keys[0] != "record.json" {
		t.Fatalf("list: %v, %v", keys, err)
	}
}
