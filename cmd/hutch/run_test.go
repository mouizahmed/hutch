package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Agent text printed in human mode can't carry escape sequences to the
// operator's terminal (audit 2026-12-09 S10).
func TestTermSafe(t *testing.T) {
	in := "ok\x1b]52;c;ZXZpbA==\x07 \x1b[31mred\x1b[0m\r\nnext\tcol\x08"
	if got := termSafe(in); got != "ok red\nnext\tcol" {
		t.Fatalf("termSafe = %q", got)
	}
}

// hutch mcp --http admits only clients with its token, and no browsers
// (audit 2026-12-09 S8).
func TestMCPAuth(t *testing.T) {
	h := mcpAuth("tok", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	for _, c := range []struct {
		auth, origin string
		want         int
	}{
		{"Bearer tok", "", http.StatusOK},
		{"", "", http.StatusUnauthorized},
		{"Bearer nope", "", http.StatusUnauthorized},
		{"Bearer tok", "https://evil.example", http.StatusForbidden},
	} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
		if c.auth != "" {
			r.Header.Set("Authorization", c.auth)
		}
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("auth=%q origin=%q: %d, want %d", c.auth, c.origin, w.Code, c.want)
		}
	}
}
