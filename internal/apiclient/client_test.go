package apiclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAnswersAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/health":
			_, _ = w.Write([]byte(`{"status":"ok","version":"0.9.0"}`))
		case r.URL.Path == "/v1/boxes":
			auth := r.Header.Get("Authorization")
			switch auth {
			case "":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"missing token"}`))
			case "Bearer forbidden":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"insufficient scope"}`))
			case "Bearer valid":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[]`))
			default:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"internal boom"}`))
			}
		case r.URL.Path == "/v1/boxes/missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"box not found"}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`plain text failure`))
		}
	}))
	defer srv.Close()

	ctx := context.Background()

	get := func(token, path string, out any) error {
		return New(srv.URL+"/", token, WithHTTPClient(srv.Client())).Do(ctx, http.MethodGet, path, nil, out)
	}
	var health struct{ Status, Version string }
	if err := get("valid", "/v1/health", &health); err != nil || health.Status != "ok" || health.Version != "0.9.0" {
		t.Fatalf("health = %+v, %v", health, err)
	}
	if err := get("valid", "/v1/boxes", nil); err != nil {
		t.Fatal(err)
	}
	assertAPIError(t, get("", "/v1/boxes", nil), http.StatusUnauthorized, "missing token")
	assertAPIError(t, get("forbidden", "/v1/boxes", nil), http.StatusForbidden, "insufficient scope")
	assertAPIError(t, get("valid", "/v1/boxes/missing", nil), http.StatusNotFound, "box not found")
	assertAPIError(t, get("other", "/v1/boxes", nil), http.StatusInternalServerError, "internal boom")
	assertAPIError(t, get("valid", "/v1/boxes/plain-err", nil), http.StatusInternalServerError, "plain text failure")
}

func assertAPIError(t *testing.T, err error, wantStatus int, wantMsg string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected APIError(%d, %q), got nil", wantStatus, wantMsg)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != wantStatus || apiErr.Message != wantMsg {
		t.Fatalf("got APIError(%d, %q), want (%d, %q)", apiErr.StatusCode, apiErr.Message, wantStatus, wantMsg)
	}
}
