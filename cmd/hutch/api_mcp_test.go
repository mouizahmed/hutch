package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/apiclient"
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

func TestSelectMCPBackend(t *testing.T) {
	rpcBackend := selectMCPBackend("", "")
	if _, ok := rpcBackend.(*rpcMCPBackend); !ok {
		t.Fatalf("empty url should select *rpcMCPBackend, got %T", rpcBackend)
	}

	httpBackend := selectMCPBackend("http://127.0.0.1:7420", "ht_secret")
	if _, ok := httpBackend.(*rpcMCPBackend); ok {
		t.Fatalf("non-empty url should select HTTP apiclient backend, got %T", httpBackend)
	}
}

func TestMCPStdioWithHTTPBackend(t *testing.T) {
	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/boxes":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]apiclient.Box{
				{ID: "quiet-fox", State: "running", VCPUs: 4, MemMiB: 4096},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	backend := selectMCPBackend(ts.URL, "ht_test_token")
	srv := mcpserver.New(backend, "test-version")

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"hutch_list_boxes","arguments":{}}}`,
	}, "\n") + "\n"

	var stdout bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d response lines, want 3:\n%s", len(lines), stdout.String())
	}

	// 1. initialize
	var initResp struct {
		ID     int `json:"id"`
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil {
		t.Fatalf("unmarshal initialize: %v", err)
	}
	if initResp.ID != 1 || initResp.Result.ServerInfo.Name != "hutch" || initResp.Result.ServerInfo.Version != "test-version" {
		t.Errorf("unexpected initialize response: %+v", initResp)
	}

	// 2. tools/list
	var listResp struct {
		ID     int `json:"id"`
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	foundListBoxes := false
	for _, tool := range listResp.Result.Tools {
		if tool.Name == "hutch_list_boxes" {
			foundListBoxes = true
			break
		}
	}
	if !foundListBoxes {
		t.Errorf("tools/list did not include hutch_list_boxes: %+v", listResp.Result.Tools)
	}

	// 3. tools/call hutch_list_boxes
	var callResp struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &callResp); err != nil {
		t.Fatalf("unmarshal tools/call: %v", err)
	}
	if callResp.Result.IsError {
		t.Fatalf("tools/call returned error: %s", lines[2])
	}
	if gotAuth != "Bearer ht_test_token" {
		t.Errorf("Authorization header = %q, want %q", gotAuth, "Bearer ht_test_token")
	}
	if len(callResp.Result.Content) == 0 || !strings.Contains(callResp.Result.Content[0].Text, "quiet-fox") {
		t.Errorf("tools/call output missing quiet-fox: %+v", callResp.Result.Content)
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

func TestResolveWorkspacePath(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "/workspace"},
		{".", "/workspace"},
		{"README.md", "/workspace/README.md"},
		{"src/main.go", "/workspace/src/main.go"},
		{"/etc/hosts", "/etc/hosts"},
	}
	for _, tc := range cases {
		if got := resolveWorkspacePath(tc.in); got != tc.want {
			t.Errorf("resolveWorkspacePath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
