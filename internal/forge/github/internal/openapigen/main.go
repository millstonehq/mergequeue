// Command openapigen writes the subset of GitHub's published OpenAPI description that the
// forge's tests validate requests against: the operations the forge calls, and every
// component they reference. It downloads the description at a pinned commit and refuses a
// file whose sha256 differs from the pinned one.
//
// Usage: go run ./internal/openapigen -out testdata/github-openapi.json
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	// commit of github/rest-api-description, 2026-12-11.
	commit = "0c949b6ae5e662b4f8bbb697f0a73bb543e400fc"
	file   = "descriptions/api.github.com/api.github.com.json"
	sum    = "9d7042f31b6b3a52eb271a15c7ccba0e9422efb2cbd1cc3c0696023c11a90de5"
)

// operations is every request the forge sends. A request in the tests that matches none of
// these fails validation, so a call added to the forge must be added here.
var operations = []struct{ method, path string }{
	{"get", "/repos/{owner}/{repo}/git/ref/{ref}"},
	{"get", "/repos/{owner}/{repo}/git/matching-refs/{ref}"},
	{"post", "/repos/{owner}/{repo}/git/refs"},
	{"patch", "/repos/{owner}/{repo}/git/refs/{ref}"},
	{"delete", "/repos/{owner}/{repo}/git/refs/{ref}"},
	{"get", "/repos/{owner}/{repo}/git/commits/{commit_sha}"},
	{"get", "/repos/{owner}/{repo}/compare/{basehead}"},
	{"post", "/repos/{owner}/{repo}/git/commits"},
	{"post", "/repos/{owner}/{repo}/git/trees"},
	{"get", "/repos/{owner}/{repo}/git/trees/{tree_sha}"},
	{"post", "/repos/{owner}/{repo}/git/blobs"},
	{"get", "/repos/{owner}/{repo}/contents/{path}"},
	{"post", "/repos/{owner}/{repo}/merges"},
	{"get", "/repos/{owner}/{repo}/pulls"},
	{"get", "/repos/{owner}/{repo}/pulls/{pull_number}"},
	{"get", "/repos/{owner}/{repo}/pulls/{pull_number}/commits"},
	{"get", "/users/{username}"},
	{"patch", "/repos/{owner}/{repo}/pulls/{pull_number}"},
	{"put", "/repos/{owner}/{repo}/pulls/{pull_number}/merge"},
	{"get", "/repos/{owner}/{repo}/issues/{issue_number}/events"},
	{"get", "/repos/{owner}/{repo}/commits/{ref}/check-runs"},
	{"get", "/repos/{owner}/{repo}/commits/{ref}/status"},
	{"post", "/repos/{owner}/{repo}/statuses/{sha}"},
	{"get", "/repos/{owner}/{repo}/issues/{issue_number}/comments"},
	{"post", "/repos/{owner}/{repo}/issues/{issue_number}/comments"},
	{"delete", "/repos/{owner}/{repo}/issues/{issue_number}/labels/{name}"},
	{"get", "/repos/{owner}/{repo}/issues"},
	{"post", "/repos/{owner}/{repo}/issues"},
	{"patch", "/repos/{owner}/{repo}/issues/{issue_number}"},
}

func main() {
	out := flag.String("out", "testdata/github-openapi.json", "file to write")
	flag.Parse()
	if err := run(*out); err != nil {
		fmt.Fprintln(os.Stderr, "openapigen:", err)
		os.Exit(1)
	}
}

func run(out string) error {
	raw, err := download("https://raw.githubusercontent.com/github/rest-api-description/" + commit + "/" + file)
	if err != nil {
		return err
	}
	if got := sha256.Sum256(raw); hex.EncodeToString(got[:]) != sum {
		return fmt.Errorf("%s at %s has sha256 %x, want %s", file, commit, got, sum)
	}
	subset, err := extract(raw)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(subset); err != nil {
		return err
	}
	return os.WriteFile(out, buf.Bytes(), 0o644)
}

func download(url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// extract keeps the listed operations, their path-level parameters, and the transitive
// closure of components they reference, copied unchanged apart from dropping examples.
func extract(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	// Examples do not take part in validation, and GitHub's sample responses hold
	// token-shaped values that secret scanners refuse.
	stripExamples(doc, false)
	paths, _ := doc["paths"].(map[string]any)
	components, _ := doc["components"].(map[string]any)

	kept := map[string]any{}
	for _, op := range operations {
		item, ok := paths[op.path].(map[string]any)
		if !ok || item[op.method] == nil {
			return nil, fmt.Errorf("%s %s is not in the description", strings.ToUpper(op.method), op.path)
		}
		out, _ := kept[op.path].(map[string]any)
		if out == nil {
			out = map[string]any{}
			if params, ok := item["parameters"]; ok {
				out["parameters"] = params
			}
			kept[op.path] = out
		}
		out[op.method] = item[op.method]
	}

	used := map[string]any{}
	var walk func(v any) error
	walk = func(v any) error {
		switch v := v.(type) {
		case map[string]any:
			if ref, ok := v["$ref"].(string); ok {
				if err := resolve(ref, components, used, walk); err != nil {
					return err
				}
			}
			for _, child := range v {
				if err := walk(child); err != nil {
					return err
				}
			}
		case []any:
			for _, child := range v {
				if err := walk(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(kept); err != nil {
		return nil, err
	}

	subset := map[string]any{"openapi": doc["openapi"], "info": doc["info"], "paths": kept, "components": used}
	if servers, ok := doc["servers"]; ok {
		subset["servers"] = servers
	}
	return subset, nil
}

// stripExamples deletes example and examples keywords. Inside a schema's properties the
// keys are property names, so a property called example is kept.
func stripExamples(v any, properties bool) {
	switch v := v.(type) {
	case map[string]any:
		if !properties {
			delete(v, "example")
			delete(v, "examples")
		}
		for key, child := range v {
			stripExamples(child, !properties && key == "properties")
		}
	case []any:
		for _, child := range v {
			stripExamples(child, false)
		}
	}
}

// resolve copies the component a local $ref names into used, once, and walks it.
func resolve(ref string, components, used map[string]any, walk func(any) error) error {
	rest, ok := strings.CutPrefix(ref, "#/components/")
	if !ok {
		return fmt.Errorf("unsupported $ref %q", ref)
	}
	kind, name, ok := strings.Cut(rest, "/")
	if !ok {
		return fmt.Errorf("unsupported $ref %q", ref)
	}
	name = strings.NewReplacer("~1", "/", "~0", "~").Replace(name)
	section, _ := used[kind].(map[string]any)
	if section == nil {
		section = map[string]any{}
		used[kind] = section
	}
	if _, done := section[name]; done {
		return nil
	}
	source, _ := components[kind].(map[string]any)
	value, ok := source[name]
	if !ok {
		return fmt.Errorf("$ref %q names no component", ref)
	}
	section[name] = value
	return walk(value)
}
