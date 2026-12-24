package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/setupprompt"
	"github.com/mouizahmed/hutch/internal/wire"
)

func TestNormalizeEnvironmentRepoAndSecretPath(t *testing.T) {
	valid := map[string]string{
		"https://github.com/MouizAhmed/hutch.git": "github.com/MouizAhmed/hutch",
		"https://GitHub.com/me/app/":              "github.com/me/app",
		"git@github.com:me/app.git":               "github.com/me/app",
		"github.com/me/app":                       "github.com/me/app",
		"ssh://git@gitlab.com/org/sub/repo.git":   "gitlab.com/org/sub/repo",
	}
	for in, want := range valid {
		got, err := normalizeEnvironmentRepo(in)
		if err != nil {
			t.Fatalf("normalizeEnvironmentRepo(%q) error = %v", in, err)
		}
		if got != want {
			t.Fatalf("normalizeEnvironmentRepo(%q) = %q, want %q", in, got, want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"local:/tmp/foo",
		"github.com/only-owner",
		"notahost/owner/repo",
		"github.com/me/../escape",
		"github.com/me/repo;rm -rf /",
		"-github.com/me/repo",
		"https://github.com/me/my repo",
	}
	for _, in := range invalid {
		if got, err := normalizeEnvironmentRepo(in); err == nil {
			t.Fatalf("normalizeEnvironmentRepo(%q) = %q, want error", in, got)
		}
	}

	if got, err := validateSecretPath(".env"); err != nil || got != ".env" {
		t.Fatalf("validateSecretPath(.env) = %q, %v", got, err)
	}
	if got, err := validateSecretPath("config/local.env"); err != nil || got != "config/local.env" {
		t.Fatalf("validateSecretPath(config/local.env) = %q, %v", got, err)
	}
	for _, bad := range []string{"", "/etc/passwd", "../secret", "a/../../b", `a\b`} {
		if _, err := validateSecretPath(bad); err == nil {
			t.Fatalf("validateSecretPath(%q) succeeded, want error", bad)
		}
	}
}

func TestHTTPEnvironmentsCRUDTemplateBoxAndSecrets(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Mock worker that handles ImageBuild, BoxBoot, BoxExec, and BoxRm.
	mux := rpc.Mux{
		api.ImageBuild: func(_ context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ImageBuildParams
			_ = json.Unmarshal(raw, &p)
			stdout, _ := out.Writers()
			_, _ = io.WriteString(stdout, "image ready\n")
			return api.Image{Name: p.Name, Sources: []string{"base"}}, nil
		},
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{
				ID:      p.ID,
				State:   "running",
				Image:   p.Image,
				VCPUs:   p.VCPUs,
				MemMiB:  p.MemMiB,
				Created: time.Now().UTC(),
			}, nil
		},
		api.BoxExec: func(_ context.Context, raw json.RawMessage, out *rpc.Out) (any, error) {
			var p api.ExecParams
			_ = json.Unmarshal(raw, &p)
			stdout, _ := out.Writers()
			if len(p.Argv) >= 2 && p.Argv[0] == "git" && p.Argv[1] == "rev-parse" {
				_, _ = io.WriteString(stdout, "main\n")
			}
			return rpc.ExitCode(0), nil
		},
		api.BoxFiles: func(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
			return nil, nil
		},
		api.BoxRm: func(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
			return nil, nil
		},
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "homelab", Online: true, CPUs: 8, MemMiB: 16384}, mux, nil)

	adminTok, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	writerTok, err := s.createToken(api.TokenCreateParams{Name: "writer", Scopes: []string{"boxes:read", "boxes:write"}})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	doReq := func(method, path, token string, body any, headers map[string]string) (*http.Response, string) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, ts.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(b)
	}

	// 1. Register environment via HTTPS URL.
	r, body := doReq("POST", "/v1/environments", adminTok.Secret, map[string]any{
		"repos": []map[string]any{{"repo": "https://github.com/acme/demo.git"}},
		"mode":  "register",
	}, nil)
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/environments = %d %s", r.StatusCode, body)
	}
	var createResp struct {
		Environment api.Environment `json:"environment"`
	}
	_ = json.Unmarshal([]byte(body), &createResp)
	demo := createResp.Environment
	if !regexp.MustCompile(`^env_[0-9a-f]{12}$`).MatchString(demo.ID) || demo.Slug != "demo" || demo.Name != "demo" ||
		demo.RecipeSource != api.RecipeHutch || demo.ConfigVersion != 1 ||
		!slices.Equal(demo.Repos, []api.EnvironmentRepo{{Repo: "github.com/acme/demo", Path: api.RootPath}}) {
		t.Fatalf("unexpected environment: %+v", demo)
	}
	demoURL := "/v1/environments/" + demo.ID

	// Duplicate returns 409.
	rDup, _ := doReq("POST", "/v1/environments", adminTok.Secret, map[string]any{
		"repos": []map[string]any{{"repo": "git@github.com:acme/demo.git"}},
	}, nil)
	if rDup.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate POST /v1/environments = %d, want 409", rDup.StatusCode)
	}

	// 2. Secrets upsert / get / delete + scope check.
	rForbid, _ := doReq("POST", demoURL+"/secrets/file", writerTok.Secret, map[string]any{
		"path": ".env",
		"text": "SECRET=1",
	}, nil)
	if rForbid.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin secrets upsert = %d, want 403", rForbid.StatusCode)
	}

	rSec1, bodySec1 := doReq("POST", demoURL+"/secrets/file", adminTok.Secret, map[string]any{
		"path": ".env",
		"text": "API_KEY=supersecret",
	}, nil)
	if rSec1.StatusCode != http.StatusOK {
		t.Fatalf("POST secret 1 = %d %s", rSec1.StatusCode, bodySec1)
	}
	if strings.Contains(bodySec1, "supersecret") {
		t.Fatalf("secret plaintext leaked in response: %s", bodySec1)
	}

	rSec2, bodySec2 := doReq("POST", demoURL+"/secrets/file", adminTok.Secret, map[string]any{
		"path": "config/local.env",
		"mode": 0o640,
		"text": "DB_PASS=hidden",
	}, nil)
	if rSec2.StatusCode != http.StatusOK {
		t.Fatalf("POST secret 2 = %d %s", rSec2.StatusCode, bodySec2)
	}
	var secResp api.Secrets
	_ = json.Unmarshal([]byte(bodySec2), &secResp)
	if len(secResp.Files) != 2 {
		t.Fatalf("expected 2 preserved secrets, got %+v", secResp.Files)
	}

	// Verify stored plaintext has both files intact.
	storedFiles, _, err := s.environmentSecretFiles(demo.ID)
	if err != nil || len(storedFiles) != 2 || string(storedFiles[0].Data) != "API_KEY=supersecret" {
		t.Fatalf("stored secrets unexpected: %+v err=%v", storedFiles, err)
	}

	// Delete one secret file while preserving the other.
	rDelSec, bodyDelSec := doReq("DELETE", "/v1/environments/demo/secrets/file?path="+url.QueryEscape(".env"), adminTok.Secret, nil, nil)
	if rDelSec.StatusCode != http.StatusOK {
		t.Fatalf("DELETE secret = %d %s", rDelSec.StatusCode, bodyDelSec)
	}
	storedFiles, _, _ = s.environmentSecretFiles(demo.ID)
	if len(storedFiles) != 1 || storedFiles[0].Path != "config/local.env" || string(storedFiles[0].Data) != "DB_PASS=hidden" {
		t.Fatalf("after delete, stored secrets = %+v", storedFiles)
	}

	// 3. GET /v1/environments returns enriched summary & detail returns full view.
	rList, bodyList := doReq("GET", "/v1/environments", writerTok.Secret, nil, nil)
	if rList.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/environments = %d %s", rList.StatusCode, bodyList)
	}
	var summaries []httpEnvironmentSummary
	_ = json.Unmarshal([]byte(bodyList), &summaries)
	if len(summaries) != 1 || summaries[0].SecretsCount != 1 {
		t.Fatalf("unexpected summaries: %+v", summaries)
	}

	rDet, bodyDet := doReq("GET", "/v1/environments/"+url.PathEscape("github.com/acme/demo"), writerTok.Secret, nil, nil)
	if rDet.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/environments/{id} = %d %s", rDet.StatusCode, bodyDet)
	}
	if strings.Contains(bodyDet, "hidden") {
		t.Fatalf("secret leaked in detail response: %s", bodyDet)
	}

	// 4. Register + boot template box with SSE log stream.
	rSSE, bodySSE := doReq("POST", "/v1/environments", adminTok.Secret, map[string]any{
		"repos": []map[string]any{{"repo": "github.com/acme/streamed"}},
		"mode":  "template_box",
	}, map[string]string{"Accept": "text/event-stream"})
	if rSSE.StatusCode != http.StatusOK {
		t.Fatalf("SSE POST /v1/environments = %d %s", rSSE.StatusCode, bodySSE)
	}
	if !strings.Contains(bodySSE, `"type":"log"`) || !strings.Contains(bodySSE, `"type":"done"`) {
		t.Fatalf("expected SSE log and done events, got:\n%s", bodySSE)
	}
	if !strings.Contains(bodySSE, "streamed-template") {
		t.Fatalf("expected template box ID in SSE done event, got:\n%s", bodySSE)
	}

	// 5. Deleting environment with active non-template box returns 409 Conflict; without works.
	if err := s.store.putBox(api.Box{ID: "demo-work", Worker: "w1", State: "running", Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("demo-work", boxMeta{environment: demo.ID}); err != nil {
		t.Fatal(err)
	}
	rPatch, bodyPatch := doReq("PATCH", demoURL, adminTok.Secret, map[string]any{"slug": "renamed"}, nil)
	if rPatch.StatusCode != http.StatusConflict {
		t.Fatalf("changing the slug of an environment with boxes = %d %s, want 409", rPatch.StatusCode, bodyPatch)
	}
	rPatch, bodyPatch = doReq("PATCH", demoURL, adminTok.Secret, map[string]any{"name": "Demo app", "isolated": true}, nil)
	var patched api.Environment
	_ = json.Unmarshal([]byte(bodyPatch), &patched)
	if rPatch.StatusCode != http.StatusOK || patched.Name != "Demo app" || !patched.Isolated || patched.ConfigVersion != 5 || patched.Slug != "demo" {
		t.Fatalf("PATCH = %d %s", rPatch.StatusCode, bodyPatch)
	}
	rSame, bodySame := doReq("POST", "/v1/environments", adminTok.Secret, map[string]any{"slug": "demo-two", "repos": []map[string]any{{"repo": "github.com/acme/demo"}}}, nil)
	if rSame.StatusCode != http.StatusCreated {
		t.Fatalf("second environment of a repository = %d %s", rSame.StatusCode, bodySame)
	}
	rBoth, bodyBoth := doReq("GET", "/v1/environments/"+url.PathEscape("github.com/acme/demo"), writerTok.Secret, nil, nil)
	if rBoth.StatusCode != http.StatusConflict || !strings.Contains(bodyBoth, "demo, demo-two") && !strings.Contains(bodyBoth, "demo-two, demo") {
		t.Fatalf("ambiguous repository = %d %s", rBoth.StatusCode, bodyBoth)
	}

	rConflict, bodyConflict := doReq("DELETE", demoURL, adminTok.Secret, nil, nil)
	if rConflict.StatusCode != http.StatusConflict {
		t.Fatalf("DELETE environment with active box = %d %s, want 409", rConflict.StatusCode, bodyConflict)
	}
	_ = s.store.deleteBox("demo-work", "test")
	rDel, bodyDel := doReq("DELETE", demoURL, adminTok.Secret, nil, nil)
	if rDel.StatusCode != http.StatusOK {
		t.Fatalf("DELETE environment = %d %s", rDel.StatusCode, bodyDel)
	}
}

func TestHTTPEnvironmentGitHubRepos(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.createToken(api.TokenCreateParams{Name: "read", Scopes: []string{"boxes:read"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.addTestEnvironment("github.com/acme/already", "already"); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	// Without gh login: connected=false.
	resp := doHTTPJSON(t, "GET", ts.URL+"/v1/github/repos", tok.Secret, nil)
	var out httpGitReposResp
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || out.Connected || len(out.Repos) != 0 {
		t.Fatalf("without gh login = %d %+v", resp.StatusCode, out)
	}

	// Mock GitHub API + store gh login secret.
	var gotAuth string
	ghMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[
			{"full_name":"acme/already","name":"already","private":true,"description":"Existing repo","default_branch":"main","language":"Go","pushed_at":"2026-12-07T00:00:00Z","owner":{"login":"acme"}},
			{"full_name":"acme/fresh-app","name":"fresh-app","private":false,"description":"New repo","default_branch":"main","language":"TypeScript","pushed_at":"2026-12-06T00:00:00Z","owner":{"login":"acme"}}
		]`)
	}))
	defer ghMock.Close()

	oldBase := githubAPIBase
	githubAPIBase = ghMock.URL
	t.Cleanup(func() { githubAPIBase = oldBase })

	gh := githubAccount{GitHubAccount: api.GitHubAccount{Login: "octocat"}, Secret: keys.Secret{Key: keys.Norm("oauth_token"), Real: "gho_test_secret_123", Placeholders: []string{"gho_hutch"}}}
	if err := s.changeGitHub(func(c *githubAccounts) error {
		c.Main, c.Accounts = "octocat", []githubAccount{gh}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	resp2 := doHTTPJSON(t, "GET", ts.URL+"/v1/github/repos", tok.Secret, nil)
	var out2 httpGitReposResp
	_ = json.NewDecoder(resp2.Body).Decode(&out2)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || !out2.Connected || len(out2.Repos) != 2 {
		t.Fatalf("with gh login = %d %+v", resp2.StatusCode, out2)
	}
	if gotAuth != "Bearer gho_test_secret_123" {
		t.Fatalf("GitHub API auth header = %q", gotAuth)
	}
	if !out2.Repos[0].Registered || out2.Repos[1].Registered {
		t.Fatalf("expected Registered=[true, false], got %+v", out2.Repos)
	}
}

func TestHTTPTemplateBoxStartsSetupAgent(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu     sync.Mutex
		ops    []guestproto.ThreadOp
		writes = map[string]string{} // path → content written into the box
	)
	mux := rpc.Mux{
		api.ImageBuild: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ImageBuildParams
			_ = json.Unmarshal(raw, &p)
			return api.Image{Name: p.Name, Sources: []string{"base"}}, nil
		},
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: "running", Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
		api.BoxExec:  func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return rpc.ExitCode(0), nil },
		api.BoxFiles: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return nil, nil },
		api.BoxThreadOp: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ThreadOpParams
			if err := rpc.Decode(raw, &p); err != nil {
				return nil, err
			}
			mu.Lock()
			ops = append(ops, p.Op)
			mu.Unlock()
			return &guestproto.ThreadStatus{N: 1}, nil
		},
	}
	streams := rpc.Streams{
		// The prompt goes in through `sh -c 'cat > "$1"'`: argv ends with the path.
		api.BoxExecIn: func(_ context.Context, raw json.RawMessage, conn net.Conn) error {
			defer conn.Close()
			var p api.ExecParams
			if err := rpc.Decode(raw, &p); err != nil {
				return err
			}
			var in bytes.Buffer
			for {
				var msg guestproto.Input
				if err := wire.Read(conn, &msg); err != nil {
					return err
				}
				if msg.Type == guestproto.InputStdin {
					in.Write(msg.Data)
				}
				if msg.Type == guestproto.InputEOF {
					break
				}
			}
			mu.Lock()
			writes[p.Argv[len(p.Argv)-1]] = in.String()
			mu.Unlock()
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit})
		},
	}
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "homelab", Online: true, CPUs: 32, MemMiB: 65536}, mux, streams)
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin", Scopes: []string{"admin"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	post := func(path string, body any) string {
		t.Helper()
		resp := doHTTPJSON(t, http.MethodPost, ts.URL+path, admin.Secret, body)
		return string(wantStatus(t, resp, resp.StatusCode, path))
	}
	// The prompt hutch init writes for an environment is setupprompt.Render of its slug.
	want, err := setupprompt.Render("demo", true)
	if err != nil {
		t.Fatal(err)
	}
	checkStarted := func(when string, wantOps int) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if got := writes["/workspace/.hutch/SETUP_PROMPT.md"]; got != want {
			t.Fatalf("%s: prompt written into the box differs from hutch init's:\n%q", when, got)
		}
		if len(ops) != wantOps {
			t.Fatalf("%s: thread ops = %d, want %d", when, len(ops), wantOps)
		}
		last := ops[len(ops)-1]
		if last.Op != guestproto.ThreadNew || last.Agent != "claude" || !strings.Contains(strings.Join(last.Argv, "\n"), want) {
			t.Fatalf("%s: thread start = %+v", when, last)
		}
	}

	// Register & boot: the new template box gets the prompt and the default agent on it.
	body := post("/v1/environments", map[string]any{"repos": []map[string]any{{"repo": "github.com/acme/demo"}}, "mode": "template_box"})
	if strings.Contains(body, "thread_error") {
		t.Fatalf("register & boot: %s", body)
	}
	checkStarted("register & boot", 1)
	if e, err := s.store.environmentBySlug("demo"); err != nil || e.RecipeSource != api.RecipeRepo {
		t.Fatalf("a template box's recipe source = %+v, %v", e, err)
	}
	// A recipe Hutch keeps has no repository for a setup agent to write it in.
	post("/v1/environments", map[string]any{"name": "sandbox", "mode": "template_box"})
	mu.Lock()
	if len(ops) != 1 {
		t.Fatalf("a sandbox's template box started an agent: %d ops", len(ops))
	}
	mu.Unlock()

	// Booting the same box again keeps its work: no second agent. Removing it and
	// booting again starts one.
	post("/v1/environments/demo/template-box", map[string]any{})
	mu.Lock()
	if len(ops) != 1 {
		t.Fatalf("booting an existing template box started another agent: %d ops", len(ops))
	}
	mu.Unlock()
	if err := s.store.deleteBox("demo-template", "test"); err != nil {
		t.Fatal(err)
	}
	body = post("/v1/environments/demo/template-box", map[string]any{})
	if !strings.Contains(body, `"thread"`) || strings.Contains(body, "thread_error") {
		t.Fatalf("template-box: %s", body)
	}
	checkStarted("template-box", 2)
}
