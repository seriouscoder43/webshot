//go:build integration

package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
)

var (
	publicAPI  = loadContract("../schema/public/webshot.yaml")
	adminAPI   = loadContract("../schema/admin/webshot.yaml")
	captureAPI = loadContract("../schema/internal/capture.yaml")
)

type contract func() (routers.Router, error)

func loadContract(path string) contract {
	return sync.OnceValues(func() (routers.Router, error) {
		loader := openapi3.NewLoader()
		loader.IsExternalRefsAllowed = true
		doc, err := loader.LoadFromFile(path)
		if err != nil {
			return nil, err
		}
		// Match paths on both test servers and forwarded ports.
		doc.Servers = nil
		return legacy.NewRouter(doc)
	})
}

// Only validate responses. Tests send malformed requests deliberately, and
// result uploads must stay unread until the handler admits them.
func (c contract) validate(req *http.Request, resp *http.Response) error {
	router, err := c()
	if err != nil {
		return err
	}
	route, params, err := router.FindRoute(req)
	if err != nil {
		return err
	}
	input := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{
			Request:    req,
			Route:      route,
			PathParams: params,
		},
		Status:  resp.StatusCode,
		Header:  resp.Header,
		Body:    resp.Body,
		Options: &openapi3filter.Options{IncludeResponseStatus: true},
	}
	if err := openapi3filter.ValidateResponse(req.Context(), input); err != nil {
		return err
	}
	// ValidateResponse replaces the body it reads so callers can decode it.
	resp.Body = input.Body
	// kin-openapi skips the body entirely when no content is declared.
	if ref := route.Operation.Responses.Status(resp.StatusCode); ref != nil && len(ref.Value.Content) == 0 {
		if n, err := io.Copy(io.Discard, resp.Body); err != nil {
			return err
		} else if n != 0 {
			return fmt.Errorf("expected an empty response, got %d bytes", n)
		}
	}
	return nil
}

func (c contract) serve(t *testing.T, h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if err := c.validate(req, w.Result()); err != nil {
		t.Errorf("%s %s: HTTP %d violates OpenAPI: %v", req.Method, req.URL.Path, w.Code, err)
	}
	return w
}

type validatingTransport struct {
	http.RoundTripper
	contract
}

func (v validatingTransport) CloseIdleConnections() {
	if transport, ok := v.RoundTripper.(interface{ CloseIdleConnections() }); ok {
		transport.CloseIdleConnections()
	}
}

func (v validatingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := v.RoundTripper.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if err := v.validate(req, resp); err != nil {
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d violates OpenAPI: %w", resp.StatusCode, err)
	}
	return resp, nil
}

func TestOpenAPIResponseValidation(t *testing.T) {
	const envelope = `{"error":{"message":"too many requests"}}`
	for _, tc := range []struct {
		name        string
		status      int
		contentType string
		body        string
		valid       bool
	}{
		{"documented error", 429, "application/json", envelope, true},
		{"undocumented status", 418, "application/json", envelope, false},
		{"wrong content type", 429, "text/plain", envelope, false},
		{"missing message", 429, "application/json", `{"error":{}}`, false},
		{"unexpected body", 403, "application/json", envelope, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/v1/denylist/check", nil)
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", tc.contentType)
			w.WriteHeader(tc.status)
			w.WriteString(tc.body)
			if err := adminAPI.validate(req, w.Result()); (err == nil) != tc.valid {
				t.Fatalf("HTTP %d: want valid=%t, got error %v", tc.status, tc.valid, err)
			}
		})
	}
}
