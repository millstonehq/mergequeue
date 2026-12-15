// Package testutil validates fake GitLab requests with the published API contract.
package testutil

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sync"

	"github.com/getkin/kin-openapi/openapi2"
	"github.com/getkin/kin-openapi/openapi2conv"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
)

//go:embed testdata/gitlab-openapi.json
var published []byte

//go:embed testdata/gitlab-docs.json
var documented []byte

var load = sync.OnceValues(func() (routers.Router, error) {
	var swagger openapi2.T
	if err := json.Unmarshal(published, &swagger); err != nil {
		return nil, err
	}
	doc, err := openapi2conv.ToV3(&swagger)
	if err != nil {
		return nil, err
	}
	fallback, err := openapi3.NewLoader().LoadFromData(documented)
	if err != nil {
		return nil, err
	}
	for path, item := range fallback.Paths.Map() {
		doc.Paths.Set(path, item)
	}
	for _, item := range doc.Paths.Map() {
		for _, op := range item.Operations() {
			if op.RequestBody != nil {
				for _, media := range op.RequestBody.Value.Content {
					disallowUnknownFields(media.Schema)
				}
			}
			if item.Get == op && paginated(op) {
				for _, name := range []string{"page", "per_page"} {
					if op.Parameters.GetByInAndName(openapi3.ParameterInQuery, name) == nil {
						schema := openapi3.NewIntegerSchema().WithMin(1)
						op.Parameters = append(op.Parameters, &openapi3.ParameterRef{Value: openapi3.NewQueryParameter(name).WithSchema(schema)})
					}
				}
			}
		}
	}
	return legacy.NewRouter(doc, openapi3.DisableExamplesValidation())
})

func paginated(op *openapi3.Operation) bool {
	switch op.OperationID {
	case "getApiV4ProjectsIdMergeRequestsMergeRequestIidReviewers":
		return true
	}
	// The fallback list operations are the only fixture operations with a GET.
	return op.OperationID == ""
}

func disallowUnknownFields(ref *openapi3.SchemaRef) {
	if ref == nil || ref.Value == nil {
		return
	}
	schema := ref.Value
	if len(schema.Properties) > 0 {
		// Keep the provider's explicit map definitions. Require documented field
		// names on objects that describe fixed request fields.
		if schema.AdditionalProperties.Schema == nil {
			deny := false
			schema.AdditionalProperties.Has = &deny
		}
		for _, prop := range schema.Properties {
			disallowUnknownFields(prop)
		}
	}
	disallowUnknownFields(schema.Items)
}

// Validate rejects unmatched routes, unknown parameters, and invalid parameter values.
func Validate(req *http.Request) error {
	router, err := load()
	if err != nil {
		return err
	}
	// Route on escaped path segments, including project paths and branch names.
	routeRequest := req.Clone(req.Context())
	routeRequest.URL.Path = req.URL.EscapedPath()
	routeRequest.URL.RawPath = ""
	route, params, err := router.FindRoute(routeRequest)
	if err != nil {
		return err
	}
	for name, value := range params {
		params[name], err = url.PathUnescape(value)
		if err != nil {
			return err
		}
	}
	for name := range req.URL.Query() {
		if route.Operation.Parameters.GetByInAndName(openapi3.ParameterInQuery, name) == nil {
			return fmt.Errorf("unknown query parameter %q", name)
		}
	}
	return openapi3filter.ValidateRequest(req.Context(), &openapi3filter.RequestValidationInput{
		Request: req, PathParams: params, Route: route,
		Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
	})
}
