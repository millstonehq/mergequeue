package github

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
)

// openAPI validates requests against testdata/github-openapi.json, the operations this
// package calls as GitHub publishes them (see internal/openapigen).
type openAPI struct {
	doc    *openapi3.T
	routes []route
}

type route struct {
	method   string
	path     string
	pattern  *regexp.Regexp
	names    []string
	literals int
	item     *openapi3.PathItem
	op       *openapi3.Operation
}

var (
	specOnce sync.Once
	spec     *openapi3.T
	specErr  error
)

func loadOpenAPI(t *testing.T) *openAPI {
	t.Helper()
	specOnce.Do(func() {
		spec, specErr = openapi3.NewLoader().LoadFromFile("testdata/github-openapi.json")
	})
	if specErr != nil {
		t.Fatal(specErr)
	}
	o := &openAPI{doc: spec}
	for path, item := range spec.Paths.Map() {
		for method, op := range item.Operations() {
			r, err := compile(path, method, item, op)
			if err != nil {
				t.Fatal(err)
			}
			o.routes = append(o.routes, r)
		}
	}
	return o
}

var templateParam = regexp.MustCompile(`\{([^}]+)\}`)

// compile turns a path template into a pattern. A parameter GitHub marks x-multi-segment
// (a git ref, a file path) may contain slashes; every other one is one segment.
func compile(path, method string, item *openapi3.PathItem, op *openapi3.Operation) (route, error) {
	multi := map[string]bool{}
	for _, params := range []openapi3.Parameters{item.Parameters, op.Parameters} {
		for _, p := range params {
			if p.Value != nil && p.Value.In == "path" && p.Value.Extensions["x-multi-segment"] == true {
				multi[p.Value.Name] = true
			}
		}
	}
	r := route{method: method, path: path, item: item, op: op}
	var pattern strings.Builder
	pattern.WriteString("^")
	last := 0
	for _, m := range templateParam.FindAllStringSubmatchIndex(path, -1) {
		literal := path[last:m[0]]
		r.literals += len(literal)
		pattern.WriteString(regexp.QuoteMeta(literal))
		name := path[m[2]:m[3]]
		r.names = append(r.names, name)
		if multi[name] {
			pattern.WriteString("(.+)")
		} else {
			pattern.WriteString("([^/]+)")
		}
		last = m[1]
	}
	r.literals += len(path[last:])
	pattern.WriteString(regexp.QuoteMeta(path[last:]) + "$")
	var err error
	r.pattern, err = regexp.Compile(pattern.String())
	return r, err
}

// validate checks req against the operation it matches and returns that operation's path
// template and path parameters. A request that matches no operation is an error: it calls
// an endpoint the generated description does not hold.
func (o *openAPI) validate(req *http.Request) (string, map[string]string, error) {
	var best *route
	var params map[string]string
	ambiguous := false
	for i := range o.routes {
		r := &o.routes[i]
		if r.method != req.Method {
			continue
		}
		m := r.pattern.FindStringSubmatch(req.URL.EscapedPath())
		if m == nil {
			continue
		}
		if best != nil && r.literals == best.literals {
			ambiguous = true
		}
		if best == nil || r.literals > best.literals {
			best, ambiguous = r, false
			params = map[string]string{}
			for j, name := range r.names {
				value, err := url.PathUnescape(m[j+1])
				if err != nil {
					return "", nil, err
				}
				params[name] = value
			}
		}
	}
	if best == nil {
		return "", nil, fmt.Errorf("%s %s matches no operation in the GitHub description", req.Method, req.URL.Path)
	}
	if ambiguous {
		return "", nil, fmt.Errorf("%s %s matches more than one operation", req.Method, req.URL.Path)
	}
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return "", nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	err := openapi3filter.ValidateRequest(req.Context(), &openapi3filter.RequestValidationInput{
		Request:    req,
		PathParams: params,
		Route:      &routers.Route{Spec: o.doc, Path: best.path, PathItem: best.item, Method: best.method, Operation: best.op},
		Options:    &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc, MultiError: true},
	})
	req.Body = io.NopCloser(bytes.NewReader(body))
	return best.path, params, err
}

// The request that stalled production: GitHub answers 422 to "labels": null.
func TestValidatorRejectsNullLabels(t *testing.T) {
	o := loadOpenAPI(t)
	post := func(body string) error {
		req := httptest.NewRequest(http.MethodPost, "/repos/example/project/issues", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		_, _, err := o.validate(req)
		return err
	}
	if err := post(`{"title":"x","labels":null}`); err == nil {
		t.Fatal("the validator accepted labels: null")
	}
	if err := post(`{"title":"x"}`); err != nil {
		t.Fatalf("the validator refused a valid issue: %v", err)
	}
}

func TestValidatorRejectsUnknownOperation(t *testing.T) {
	o := loadOpenAPI(t)
	req := httptest.NewRequest(http.MethodPut, "/repos/example/project/pulls/1/merge", strings.NewReader(`{}`))
	if _, _, err := o.validate(req); err == nil {
		t.Fatal("the validator accepted an operation the forge does not call")
	}
}

func TestValidatorMatchesMultiSegmentRefs(t *testing.T) {
	o := loadOpenAPI(t)
	req := httptest.NewRequest(http.MethodPatch, "/repos/example/project/git/refs/heads/mq/state", strings.NewReader(`{"sha":"abc","force":false}`))
	req.Header.Set("Content-Type", "application/json")
	path, params, err := o.validate(req)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/repos/{owner}/{repo}/git/refs/{ref}" || params["ref"] != "heads/mq/state" {
		t.Fatalf("matched %s with %v", path, params)
	}
	bad := httptest.NewRequest(http.MethodPatch, "/repos/example/project/git/refs/heads/mq/state", strings.NewReader(`{"force":false}`))
	bad.Header.Set("Content-Type", "application/json")
	if _, _, err := o.validate(bad); err == nil {
		t.Fatal("the validator accepted a ref update without sha")
	}
}
