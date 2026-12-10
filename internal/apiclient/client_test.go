package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/headless"
)

func TestHealthAndAuthErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/health":
			if got := r.Header.Get("Authorization"); got != "" {
				t.Errorf("health should not send Authorization header, got %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(HealthResponse{
				Status:    "ok",
				Version:   "0.9.0",
				APIListen: "127.0.0.1:7420",
			})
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

	// Health succeeds without auth.
	c := New(srv.URL+"/", "valid", WithHTTPClient(srv.Client()))
	h, err := c.Health(ctx)
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if h.Status != "ok" || h.Version != "0.9.0" || h.APIListen != "127.0.0.1:7420" {
		t.Fatalf("unexpected health response: %+v", h)
	}

	// Authenticated call with valid token succeeds.
	boxes, err := c.ListBoxes(ctx)
	if err != nil {
		t.Fatalf("ListBoxes valid: %v", err)
	}
	if len(boxes) != 0 {
		t.Fatalf("expected 0 boxes, got %d", len(boxes))
	}

	// 401
	_, err = New(srv.URL, "").ListBoxes(ctx)
	assertAPIError(t, err, http.StatusUnauthorized, "missing token")

	// 403
	_, err = New(srv.URL, "forbidden").ListBoxes(ctx)
	assertAPIError(t, err, http.StatusForbidden, "insufficient scope")

	// 404
	_, err = c.GetBox(ctx, "missing")
	assertAPIError(t, err, http.StatusNotFound, "box not found")

	// 500 JSON error
	_, err = New(srv.URL, "other").ListBoxes(ctx)
	assertAPIError(t, err, http.StatusInternalServerError, "internal boom")

	// 500 non-JSON fallback
	_, err = c.GetBox(ctx, "plain-err")
	assertAPIError(t, err, http.StatusInternalServerError, "plain text failure")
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

func TestBoxExecFilesDiffAndTokens(t *testing.T) {
	const wantAuth = "Bearer ht_secret_token"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != wantAuth {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/boxes":
			_ = json.NewEncoder(w).Encode([]Box{
				{ID: "box-1", State: "running", Image: "ubuntu", VCPUs: 2, MemMiB: 2048},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/boxes":
			var req CreateBoxRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode create box: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(Box{
				ID:      req.ID,
				State:   "running",
				Image:   req.Image,
				Branch:  req.Branch,
				Worker:  req.Worker,
				VCPUs:   req.VCPUs,
				MemMiB:  req.MemMiB,
				Machine: "local",
			})

		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/v1/boxes/box%2Fspecial":
			_ = json.NewEncoder(w).Encode(Box{ID: "box/special", State: "running"})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/boxes/box-1/wake":
			_ = json.NewEncoder(w).Encode(Box{ID: "box-1", State: "running"})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/boxes/box-1/sleep":
			_ = json.NewEncoder(w).Encode(Box{ID: "box-1", State: "sleeping"})

		case r.Method == http.MethodDelete && r.URL.Path == "/v1/boxes/box-1":
			if r.URL.Query().Get("force") != "true" {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"conflict","message":"box-1 has 1 unpushed commit"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"deleted":true,"id":"box-1"}`))

		case r.Method == http.MethodPost && r.URL.Path == "/v1/boxes/box-1/exec":
			var req ExecRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode exec: %v", err)
			}
			_ = json.NewEncoder(w).Encode(ExecResult{
				ExitCode: 0,
				Stdout:   "ran:" + req.Command + strings.Join(req.Argv, ","),
				Stderr:   "",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/boxes/box-1/files":
			p := r.URL.Query().Get("path")
			_ = json.NewEncoder(w).Encode(FileContent{
				Path:    p,
				IsDir:   false,
				Content: "hello from " + p,
			})

		case r.Method == http.MethodPut && r.URL.Path == "/v1/boxes/box-1/files":
			var req struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode write file: %v", err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"path":  req.Path,
				"bytes": len(req.Content),
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/boxes/box-1/diff":
			_ = json.NewEncoder(w).Encode(GitDiffResult{
				Branch: "main",
				Status: " M file.go",
				Diff:   "diff --git a/file.go b/file.go",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/tokens":
			_ = json.NewEncoder(w).Encode([]Token{
				{ID: "tok-1", Name: "ci", Scopes: []string{"boxes:read"}, Created: "2026-01-01T00:00:00Z"},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/v1/tokens":
			var req CreateTokenRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode create token: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(CreateTokenResponse{
				Token: Token{
					ID:     "tok-2",
					Name:   req.Name,
					Scopes: req.Scopes,
					Boxes:  req.Boxes,
				},
				Secret: "ht_created_secret",
			})

		case r.Method == http.MethodDelete && r.URL.Path == "/v1/tokens/tok-2":
			_, _ = w.Write([]byte(`{"deleted":true,"id":"tok-2"}`))

		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "ht_secret_token", WithHTTPClient(srv.Client()))
	ctx := context.Background()

	// ListBoxes
	boxes, err := c.ListBoxes(ctx)
	if err != nil || len(boxes) != 1 || boxes[0].ID != "box-1" {
		t.Fatalf("ListBoxes: %+v, err=%v", boxes, err)
	}

	// CreateBox
	created, err := c.CreateBox(ctx, CreateBoxRequest{
		ID:        "box-2",
		Project:   "hutch",
		Image:     "ubuntu",
		Branch:    "feat",
		Worker:    "w1",
		VCPUs:     4,
		MemMiB:    4096,
		DiskBytes: 10 << 30,
	})
	if err != nil || created.ID != "box-2" || created.VCPUs != 4 {
		t.Fatalf("CreateBox: %+v, err=%v", created, err)
	}

	// GetBox with path escaping
	special, err := c.GetBox(ctx, "box/special")
	if err != nil || special.ID != "box/special" {
		t.Fatalf("GetBox special: %+v, err=%v", special, err)
	}

	// WakeBox / SleepBox / RemoveBox
	if woke, err := c.WakeBox(ctx, "box-1"); err != nil || woke.State != "running" {
		t.Fatalf("WakeBox: %+v, err=%v", woke, err)
	}
	if slept, err := c.SleepBox(ctx, "box-1"); err != nil || slept.State != "sleeping" {
		t.Fatalf("SleepBox: %+v, err=%v", slept, err)
	}
	if err := c.RemoveBox(ctx, "box-1", false); err == nil {
		t.Fatal("RemoveBox without force: want the conflict")
	}
	if err := c.RemoveBox(ctx, "box-1", true); err != nil {
		t.Fatalf("RemoveBox: %v", err)
	}

	// Exec
	execRes, err := c.Exec(ctx, "box-1", ExecRequest{Command: "echo hi", Dir: "/work"})
	if err != nil || execRes.ExitCode != 0 || execRes.Stdout != "ran:echo hi" {
		t.Fatalf("Exec: %+v, err=%v", execRes, err)
	}

	// ReadFile with special characters in path
	weirdPath := "src/dir with spaces/a+b&c=1.go"
	fc, err := c.ReadFile(ctx, "box-1", weirdPath)
	if err != nil || fc.Path != weirdPath || fc.Content != "hello from "+weirdPath {
		t.Fatalf("ReadFile: %+v, err=%v", fc, err)
	}

	// WriteFile
	if err := c.WriteFile(ctx, "box-1", weirdPath, "package main\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// GitDiff
	diff, err := c.GitDiff(ctx, "box-1")
	if err != nil || diff.Branch != "main" || !strings.Contains(diff.Diff, "file.go") {
		t.Fatalf("GitDiff: %+v, err=%v", diff, err)
	}

	// Tokens CRUD
	tokens, err := c.ListTokens(ctx)
	if err != nil || len(tokens) != 1 || tokens[0].ID != "tok-1" {
		t.Fatalf("ListTokens: %+v, err=%v", tokens, err)
	}
	tokResp, err := c.CreateToken(ctx, CreateTokenRequest{
		Name:   "deploy",
		Scopes: []string{"boxes:write"},
		Boxes:  []string{"box-1"},
		TTL:    "24h",
	})
	if err != nil || tokResp.Token.ID != "tok-2" || tokResp.Secret != "ht_created_secret" {
		t.Fatalf("CreateToken: %+v, err=%v", tokResp, err)
	}
	if err := c.DeleteToken(ctx, "tok-2"); err != nil {
		t.Fatalf("DeleteToken: %v", err)
	}
}

func TestRunAndRunStream(t *testing.T) {
	largeText := strings.Repeat("X", 150*1024) // >128KB single SSE data line

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/boxes/box-1/run" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req RunRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode run request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(RunResult{
				SessionID: "sess-1",
				Text:      "done: " + req.Prompt,
				ToolsUsed: []string{"bash"},
				ExitCode:  0,
				Usage:     &headless.Usage{InputTokens: 10, OutputTokens: 20, CostUSD: 0.01},
			})
			return
		}

		if got := r.Header.Get("Accept"); got != "text/event-stream" {
			t.Errorf("expected Accept: text/event-stream, got %q", got)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		writeEvent := func(ev headless.Event) {
			b, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, b)
			if flusher != nil {
				flusher.Flush()
			}
		}

		_, _ = fmt.Fprint(w, ": ping\n\n")
		writeEvent(headless.Event{Type: headless.EventSession, SessionID: "sess-stream"})
		_, _ = fmt.Fprint(w, ": keepalive comment\n")
		writeEvent(headless.Event{Type: headless.EventText, Text: largeText})
		code := 0
		writeEvent(headless.Event{Type: headless.EventExit, ExitCode: &code})
	}))
	defer srv.Close()

	c := New(srv.URL, "tok", WithHTTPClient(srv.Client()))
	ctx := context.Background()

	// Non-streaming Run (even if caller sets Stream=true, Run forces false)
	res, err := c.Run(ctx, "box-1", RunRequest{Prompt: "fix bug", Stream: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.SessionID != "sess-1" || res.Text != "done: fix bug" || res.Usage == nil || res.Usage.OutputTokens != 20 {
		t.Fatalf("unexpected RunResult: %+v", res)
	}

	// Streaming RunStream including keepalive comments and >128KB payload
	var got []headless.Event
	err = c.RunStream(ctx, "box-1", RunRequest{Prompt: "stream it"}, func(ev headless.Event) error {
		got = append(got, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("RunStream: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 events, got %d", len(got))
	}
	if got[0].Type != headless.EventSession || got[0].SessionID != "sess-stream" {
		t.Fatalf("unexpected event 0: %+v", got[0])
	}
	if got[1].Type != headless.EventText || len(got[1].Text) != len(largeText) {
		t.Fatalf("unexpected event 1: type=%s len=%d want=%d", got[1].Type, len(got[1].Text), len(largeText))
	}
	if got[2].Type != headless.EventExit || got[2].ExitCode == nil || *got[2].ExitCode != 0 {
		t.Fatalf("unexpected event 2: %+v", got[2])
	}
}

func TestEventsStreamAndCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/events" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if got := r.Header.Get("Accept"); got != "text/event-stream" {
			t.Errorf("expected Accept: text/event-stream, got %q", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		_, _ = fmt.Fprint(w, ": hello\n\n")
		_, _ = fmt.Fprint(w, "event: box.state\ndata: {\"type\":\"box.state\",\"id\":\"e1\",\"n\":1,\"box\":\"box-1\"}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"thread.msg\",\"id\":\"e2\",\"n\":2,\"thread\":\"t1\"}\n\n")
		if flusher != nil {
			flusher.Flush()
		}

		// Keep stream open until client cancels.
		<-r.Context().Done()
	}))
	defer srv.Close()

	c := New(srv.URL, "tok", WithHTTPClient(srv.Client()))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var events []SSEEvent
	err := c.Events(ctx, func(ev SSEEvent) error {
		events = append(events, ev)
		if len(events) == 2 {
			cancel()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Events returned error on cancel: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}
	if events[0].Event != "box.state" {
		t.Fatalf("event 0 name = %q, want box.state", events[0].Event)
	}
	var payload map[string]any
	if err := json.Unmarshal(events[0].Data, &payload); err != nil || payload["box"] != "box-1" {
		t.Fatalf("unexpected event 0 data: %s (err=%v)", events[0].Data, err)
	}
	if events[1].Event != "" {
		t.Fatalf("event 1 name = %q, want empty", events[1].Event)
	}
}
