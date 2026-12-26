package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Every route the spec says takes a JSON body refuses a field it doesn't have,
// by name. The spec has every route (TestOpenAPIDocumentsEveryV1Route), so a
// new one is walked here too.
func TestEveryBodyRefusesAnUnknownField(t *testing.T) {
	s := newTestServer(t)
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	token, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	// What the path names has to be there for a handler to get to the body.
	serveWorkerWithStreams(t, s, "w1", api.Worker{}, rpc.Mux{}, nil)
	environment, err := s.store.addEnvironment(api.Environment{Slug: "app"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "box", Worker: "w1", State: api.BoxRunning}); err != nil {
		t.Fatal(err)
	}
	param := regexp.MustCompile(`\{[^}]+\}`)
	walked := 0
	for path, methods := range apiOps {
		for method, op := range methods {
			if op.body == nil || !strings.HasPrefix(path, "/v1/") { // /mcp takes JSON-RPC
				continue
			}
			walked++
			url := strings.ReplaceAll(path, "/environments/{id}", "/environments/"+environment.ID)
			url = strings.ReplaceAll(url, "{id}", "box")
			url = ts.URL + param.ReplaceAllString(url, "1")
			resp := doHTTPJSON(t, strings.ToUpper(method), url, token.Secret, map[string]any{"no_such_field": 1})
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "no_such_field") {
				t.Errorf("%s %s: status %d, want 400 naming the field: %s", method, path, resp.StatusCode, body)
			}
		}
	}
	if walked < 60 {
		t.Errorf("walked only %d routes with a body", walked)
	}
}
