package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/mcpserver"
)

func findSubcommand(t *testing.T, root *cobra.Command, path ...string) *cobra.Command {
	t.Helper()
	cmd, rest, err := root.Find(path)
	if err != nil {
		t.Fatalf("find %v: %v", path, err)
	}
	if len(rest) != 0 {
		t.Fatalf("find %v: unexpected trailing args %v", path, rest)
	}
	return cmd
}

func TestCLICommandRegistration(t *testing.T) {
	root := newRoot()

	runCmd := findSubcommand(t, root, "run")
	if runCmd.GroupID != "boxes" {
		t.Errorf("run GroupID = %q, want %q", runCmd.GroupID, "boxes")
	}
	for _, flag := range []string{"agent", "model", "autonomy", "resume", "dir", "json"} {
		if runCmd.Flags().Lookup(flag) == nil {
			t.Errorf("hutch run missing flag --%s", flag)
		}
	}

	apiCmd := findSubcommand(t, root, "api")
	if apiCmd.GroupID != "setup" {
		t.Errorf("api GroupID = %q, want %q", apiCmd.GroupID, "setup")
	}
	_ = findSubcommand(t, root, "api", "status")
	tokCreate := findSubcommand(t, root, "api", "token", "create")
	for _, flag := range []string{"scopes", "boxes", "ttl", "json"} {
		if tokCreate.Flags().Lookup(flag) == nil {
			t.Errorf("hutch api token create missing flag --%s", flag)
		}
	}
	if err := tokCreate.ParseFlags([]string{"--scopes", "boxes:write,logins"}); err != nil {
		t.Fatal(err)
	}
	if scopes, err := tokCreate.Flags().GetStringSlice("scopes"); err != nil || strings.Join(scopes, ",") != "boxes:write,logins" {
		t.Fatalf("token scopes = %v, err = %v", scopes, err)
	}
	if !strings.Contains(tokCreate.Flags().Lookup("scopes").Usage, "logins") {
		t.Fatal("token scope help omits logins")
	}
	if profiles, err := tokCreate.Flags().GetStringSlice("profiles"); err != nil || len(profiles) != 0 {
		t.Fatalf("token profiles = %v, err = %v", profiles, err)
	}
	for want, profiles := range map[string][]string{"all": nil, "none": {}, "default, work": {"default", "work"}} {
		if got := tokenProfiles(profiles, "all", ", "); got != want {
			t.Errorf("profiles %#v shown as %q, want %q", profiles, got, want)
		}
	}
	tokLs := findSubcommand(t, root, "api", "token", "ls")
	if tokLs.Flags().Lookup("json") == nil {
		t.Errorf("hutch api token ls missing flag --json")
	}
	_ = findSubcommand(t, root, "api", "token", "list")
	_ = findSubcommand(t, root, "api", "token", "rm")
	_ = findSubcommand(t, root, "api", "token", "delete")

	mcpCmd := findSubcommand(t, root, "mcp")
	if mcpCmd.GroupID != "setup" {
		t.Errorf("mcp GroupID = %q, want %q", mcpCmd.GroupID, "setup")
	}
	for _, flag := range []string{"url", "token", "http"} {
		if mcpCmd.Flags().Lookup(flag) == nil {
			t.Errorf("hutch mcp missing flag --%s", flag)
		}
	}
}

func TestMCPStdioForwardsToAPI(t *testing.T) {
	var gotAuth atomic.Value
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if r.URL.Path != "/mcp" || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.NotFound(w, r)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]string{"method": req.Method}})
	}))
	defer ts.Close()

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	}, "\n") + "\n"
	var stdout bytes.Buffer
	if err := mcpserver.NewProxy(mcpForward(ts.URL, "ht_test_token")).ServeStdio(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	// Requests run concurrently, so replies come in either order.
	want := `{"id":1,"jsonrpc":"2.0","result":{"method":"initialize"}}` + "\n" + `{"id":2,"jsonrpc":"2.0","result":{"method":"tools/list"}}`
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	slices.Sort(lines)
	if got := strings.Join(lines, "\n"); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if gotAuth.Load() != "Bearer ht_test_token" {
		t.Errorf("Authorization header = %q", gotAuth)
	}

	// A failure reaching hutchd is the request's error, not a dropped reply.
	var out bytes.Buffer
	bad := mcpserver.NewProxy(mcpForward("http://127.0.0.1:1", "x"))
	_ = bad.ServeStdio(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`+"\n"), &out)
	if !strings.Contains(out.String(), `"id":7`) || !strings.Contains(out.String(), `"error"`) {
		t.Fatalf("unreachable API reply = %s", out.String())
	}
}

func TestHeadlessFormatterHumanMode(t *testing.T) {
	var stdout, stderr bytes.Buffer
	f := newHeadlessFormatter(&stdout, &stderr, false)

	exitCode := 2
	events := []headless.Event{
		{Type: headless.EventSession, SessionID: "ses_abc"},
		{Type: headless.EventToolUse, ToolName: "Bash"},
		{Type: headless.EventText, Text: "Hello from agent"},
		{Type: headless.EventStderr, Text: "warn line"},
		{Type: headless.EventError, Text: "something failed"},
		{
			Type:      headless.EventResult,
			SessionID: "ses_abc",
			Text:      "Hello from agent", // should not be duplicated since EventText already printed
			Usage:     &headless.Usage{InputTokens: 100, OutputTokens: 50, CostUSD: 0.0123},
		},
		{Type: headless.EventExit, ExitCode: &exitCode},
	}

	for _, ev := range events {
		if err := f.WriteEvent(ev); err != nil {
			t.Fatalf("WriteEvent(%s): %v", ev.Type, err)
		}
	}

	if got := stdout.String(); got != "Hello from agent\n" {
		t.Errorf("stdout = %q, want %q", got, "Hello from agent\n")
	}
	errOut := stderr.String()
	for _, want := range []string{
		"[session ses_abc]\n",
		"[tool] Bash\n",
		"warn line\n",
		"error: something failed\n",
		"[done] session=ses_abc tokens=100/50 cost=$0.0123\n",
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr missing %q; got:\n%s", want, errOut)
		}
	}
	if !f.hasExit || f.exitCode != 2 {
		t.Errorf("exit = (%v, %d), want (true, 2)", f.hasExit, f.exitCode)
	}
}

func TestHeadlessFormatterResultFallback(t *testing.T) {
	var stdout, stderr bytes.Buffer
	f := newHeadlessFormatter(&stdout, &stderr, false)

	if err := f.WriteEvent(headless.Event{
		Type:      headless.EventResult,
		SessionID: "ses_xyz",
		Text:      "Final answer only",
	}); err != nil {
		t.Fatalf("WriteEvent: %v", err)
	}
	if got := stdout.String(); got != "Final answer only\n" {
		t.Errorf("stdout = %q, want %q", got, "Final answer only\n")
	}
	if got := stderr.String(); !strings.Contains(got, "[done] session=ses_xyz") {
		t.Errorf("stderr = %q, want session footer", got)
	}
}

func TestHeadlessFormatterJSONMode(t *testing.T) {
	var stdout, stderr bytes.Buffer
	f := newHeadlessFormatter(&stdout, &stderr, true)

	code := 1
	events := []headless.Event{
		{Type: headless.EventSession, SessionID: "ses_1"},
		{Type: headless.EventText, Text: "line one"},
		{Type: headless.EventExit, ExitCode: &code},
	}
	for _, ev := range events {
		if err := f.WriteEvent(ev); err != nil {
			t.Fatalf("WriteEvent: %v", err)
		}
	}

	if stderr.Len() != 0 {
		t.Errorf("expected empty stderr in --json mode, got %q", stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d JSON lines, want 3:\n%s", len(lines), stdout.String())
	}
	var parsed headless.Event
	if err := json.Unmarshal([]byte(lines[1]), &parsed); err != nil {
		t.Fatalf("unmarshal line 1: %v", err)
	}
	if parsed.Type != headless.EventText || parsed.Text != "line one" {
		t.Errorf("parsed line 1 = %+v", parsed)
	}
	if !f.hasExit || f.exitCode != 1 {
		t.Errorf("exit = (%v, %d), want (true, 1)", f.hasExit, f.exitCode)
	}
}
