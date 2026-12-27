//go:build runtime && linux

package integration

// Helpers of the suite that judges how boxes are made, copied, moved and
// restored, by what happens inside them.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/apiclient"
	"github.com/mouizahmed/hutch/internal/client"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// suiteRepo is small and public, and its README differs between suiteOldCommit,
// which templates are built at, and its default branch, where boxes must start.
const (
	suiteRepo      = "github.com/octocat/Hello-World"
	suiteOldCommit = "553c2077f0edc3d5dc5d17262f6aa498e69d6f8e"
	suiteHead      = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
)

// noAgents is the user setting that keeps Hutch from installing agents, which it
// does from outside sites, into the default image's template.
const noAgents = `agents = ["hutch-suite-none"]`

// suiteDockerfile has stub agents, which Hutch leaves alone, so a template
// build installs nothing. A stub records how it was started.
const suiteDockerfile = `FROM buildpack-deps:noble-scm
RUN printf '#!/bin/sh\necho "$(basename "$0") $*" >> "$HOME/agent.log"\ncase "$*" in *json*) exit 0;; esac\nexec sleep infinity\n' > /usr/local/bin/claude \
 && chmod 755 /usr/local/bin/claude \
 && for c in codex opencode pi agy google-chrome; do cp /usr/local/bin/claude /usr/local/bin/$c; done \
 && echo stub-image > /etc/hutch-suite-image
`

type suite struct {
	t     *testing.T
	token string
	nonce string
	home  string // HOME and XDG_CONFIG_HOME of every hutch command
	// second is the SSH target of a second machine, where a test connects one.
	second string
}

// newSuite turns on the lead's HTTP API for the length of t, and checks
// afterwards that t left the machine as it found it.
func newSuite(t *testing.T) *suite {
	t.Helper()
	disposableRuntime(t)
	return startSuite(t)
}

func startSuite(t *testing.T) *suite {
	t.Helper()
	s := &suite{t: t, nonce: fmt.Sprintf("%x", time.Now().UnixNano()&0xffffff), home: t.TempDir()}
	before := machineState(t)
	t.Cleanup(func() {
		deadline := time.Now().Add(2 * time.Minute)
		for {
			after := machineState(t)
			if after == before {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("the test left the machine changed:\nbefore: %s\nafter:  %s", before, after)
				return
			}
			time.Sleep(3 * time.Second)
		}
	})
	// The suite has more boxes awake than the default eight, and more than their
	// sizes leave room for: queuing for either would only make it slow.
	setConfig(t, "machine", "limits.awake_boxes = 64\nmachine.overcommit = 4.0")
	setConfig(t, "user", "limits.awake_boxes = 64")
	s.token = listenAPI(t)
	return s
}

// under makes what the suite registers from here belong to the subtest t, and
// returns how to undo that.
func (s *suite) under(t *testing.T) func() {
	parent := s.t
	s.t = t
	return func() { s.t = parent }
}

// cleanupCall is a call a cleanup makes: t's context is already cancelled then.
func cleanupCall(method string, params, result any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return call(ctx, method, params, result)
}

func cleanupV1(method, path string, body, result any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return callV1(ctx, method, path, body, result)
}

// machineState is what a test must put back: boxes (the default template
// aside), environments, settings and the user layer.
func machineState(t *testing.T) string {
	t.Helper()
	var boxes []api.Box
	var environments []api.Environment
	var configs api.Configs
	var user api.UserState
	if err := errors.Join(cleanupCall(api.BoxList, struct{}{}, &boxes), cleanupCall(api.UserGet, struct{}{}, &user),
		cleanupV1("GET", "/v1/environments", nil, &environments), cleanupV1("GET", "/v1/config", nil, &configs)); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, b := range boxes {
		if b.Kind != api.BoxDefault {
			ids = append(ids, b.ID)
		}
	}
	var envs []string
	for _, e := range environments {
		envs = append(envs, e.Slug)
	}
	return fmt.Sprintf("boxes=%v environments=%v user=%q machine=%q files=%d logins=%d", ids, envs,
		strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(configs.User.Content), "version = 1")),
		strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(configs.Machine.Content), "version = 1")),
		len(user.Layer.Files), len(user.Credentials))
}

// setConfig replaces a settings document with its content plus lines for the
// length of t.
func setConfig(t *testing.T, name, lines string) {
	t.Helper()
	var before api.Configs
	mustV1(t, "GET", "/v1/config", nil, &before)
	doc := before.User
	if name == "machine" {
		doc = before.Machine
	}
	content := strings.TrimSpace(doc.Content)
	if content == "" {
		content = "version = 1"
	}
	first, rest, _ := strings.Cut(content, "\n")
	// A key set again replaces what the document has of it.
	for line := range strings.SplitSeq(lines, "\n") {
		key, _, _ := strings.Cut(line, "=")
		rest = strings.Join(slices.DeleteFunc(strings.Split(rest, "\n"), func(have string) bool {
			k, _, _ := strings.Cut(have, "=")
			return strings.TrimSpace(k) == strings.TrimSpace(key)
		}), "\n")
	}
	mustV1(t, "PUT", "/v1/config", api.ConfigPutParams{Name: name, BaseVersion: doc.Version,
		Content: first + "\n" + lines + "\n" + rest + "\n"}, nil)
	t.Cleanup(func() {
		// A later change has been undone by now, which moved the version on.
		var now api.Configs
		err := cleanupV1("GET", "/v1/config", nil, &now)
		if err == nil {
			version := now.User.Version
			if name == "machine" {
				version = now.Machine.Version
			}
			err = cleanupV1("PUT", "/v1/config", api.ConfigPutParams{Name: name, BaseVersion: version, Content: doc.Content}, nil)
		}
		if err != nil {
			t.Errorf("restore %s config: %v", name, err)
		}
	})
}

// listenAPI turns the lead's HTTP API on for the length of t and returns a
// token for it.
func listenAPI(t *testing.T) string {
	t.Helper()
	// Registered first, so it runs once the settings are back.
	t.Cleanup(func() { restartDaemon(t) })
	setConfig(t, "machine", `api.listen = "127.0.0.1:7420"`)
	var token api.TokenCreateResult
	mustV1(t, "POST", "/v1/tokens", api.TokenCreateParams{Name: fmt.Sprintf("runtime-%d", time.Now().UnixNano()), Scopes: []string{"admin"}}, &token)
	restartDaemon(t)
	t.Cleanup(func() {
		if err := cleanupV1("DELETE", "/v1/tokens/"+token.Token.ID, nil, nil); err != nil {
			t.Error(err)
		}
	})
	return token.Secret
}

// request calls /v1 on the machine itself and returns the status and body.
func (s *suite) request(method, path string, body any) (int, []byte, error) {
	return s.send(10*time.Minute, method, path, body)
}

// send is request with headers, for a caller that gives up after limit.
func (s *suite) send(limit time.Duration, method, path string, body any, headers ...string) (int, []byte, error) {
	data := []byte{}
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return 0, nil, err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit+30*time.Second)
	defer cancel()
	curl := fmt.Sprintf("curl -sS --max-time %.1f -X %s -H %s", limit.Seconds(), method, quoteRemote("Authorization: Bearer "+s.token))
	for _, h := range headers {
		curl += " -H " + quoteRemote(h)
	}
	// The body goes over stdin: a remote command line has no room for recipes.
	cmd := exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", os.Getenv("HUTCH_MACHINE"),
		curl+" -H 'Content-Type: application/json' --data-binary @- -w '\\n%{http_code}' "+quoteRemote("http://127.0.0.1:7420"+path))
	cmd.Stdin = bytes.NewReader(data)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return 0, nil, fmt.Errorf("%s %s: %v: %s", method, path, err, stderr.String())
	}
	i := bytes.LastIndexByte(out.Bytes(), '\n')
	var status int
	if _, err := fmt.Sscan(out.String()[i+1:], &status); i < 0 || err != nil {
		return 0, nil, fmt.Errorf("%s %s: no status: %q", method, path, out.String())
	}
	return status, out.Bytes()[:i], nil
}

// v1 is request that wants success.
func (s *suite) v1(method, path string, body, out any) error {
	status, reply, err := s.request(method, path, body)
	if err != nil {
		return err
	}
	if status >= 300 {
		return fmt.Errorf("%s %s: %d %s", method, path, status, reply)
	}
	if out != nil {
		if err := json.Unmarshal(reply, out); err != nil {
			return fmt.Errorf("%s %s: %v: %s", method, path, err, reply)
		}
	}
	return nil
}

func (s *suite) must(method, path string, body, out any) {
	s.t.Helper()
	if err := s.v1(method, path, body, out); err != nil {
		s.t.Fatal(err)
	}
}

// cli runs the hutch CLI as a user with nothing configured on their computer.
func (s *suite) cli(args ...string) (string, error) {
	files := os.Getenv("HUTCH_TEST_FILES")
	if !filepath.IsAbs(files) {
		return "", fmt.Errorf("HUTCH_TEST_FILES must name absolute runtime artifacts")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(files, "hutch"), args...)
	cmd.Dir = s.home
	cmd.Env = append(os.Environ(), "HOME="+s.home, "XDG_CONFIG_HOME="+s.home)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("hutch %s: %v: %s", strings.Join(args, " "), err, tail(string(out)))
	}
	return string(out), nil
}

// mcp calls one tool of `hutch mcp`, over stdio as an agent would.
func (s *suite) mcp(method string, params any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(os.Getenv("HUTCH_TEST_FILES"), "hutch"), "mcp")
	cmd.Dir = s.home
	cmd.Env = append(os.Environ(), "HOME="+s.home, "XDG_CONFIG_HOME="+s.home, "HUTCH_API_URL=", "HUTCH_API_TOKEN=")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		in.Close()
		cancel()
		cmd.Wait()
	}()
	enc := json.NewEncoder(in)
	for _, m := range []map[string]any{
		{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "suite", "version": "1"}}},
		{"jsonrpc": "2.0", "method": "notifications/initialized"},
		{"jsonrpc": "2.0", "id": 2, "method": method, "params": params},
	} {
		if err := enc.Encode(m); err != nil {
			return nil, err
		}
	}
	lines := bufio.NewScanner(out)
	lines.Buffer(make([]byte, 64<<10), 16<<20)
	for lines.Scan() {
		var reply struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(lines.Bytes(), &reply) != nil || reply.ID != 2 {
			continue
		}
		if reply.Error != nil {
			return nil, fmt.Errorf("mcp %s: %s", method, reply.Error.Message)
		}
		return reply.Result, nil
	}
	return nil, fmt.Errorf("mcp %s: no reply: %v", method, lines.Err())
}

func (s *suite) tool(name string, args map[string]any) error {
	raw, err := s.mcp("tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return err
	}
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return err
	}
	if result.IsError {
		var text []string
		for _, c := range result.Content {
			text = append(text, c.Text)
		}
		return fmt.Errorf("mcp %s: %s", name, strings.Join(text, " "))
	}
	return nil
}

// sh runs a script in a box as its user. Unlike inBox it returns its failure.
func sh(id, script string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	sess, err := client.Dial(os.Getenv("HUTCH_MACHINE"), client.Socket)
	if err != nil {
		return "", err
	}
	defer sess.Close()
	var out, errout bytes.Buffer
	code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: id, Argv: []string{"bash", "-c", script}}, &out, &errout)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d", code)
	}
	if err != nil {
		err = fmt.Errorf("exec in %s: %w: %s", id, err, tail(errout.String()+out.String()))
	}
	return strings.TrimSpace(out.String()), err
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 1500 {
		s = "…" + s[len(s)-1500:]
	}
	return s
}

// What an open box, one limited to allowedDomain and a blocked one get from
// probeScript: plain HTTP to example.com, which only goes direct; HTTPS to
// allowedDomain, which the proxy carries; and TCP github.com:22, which it
// never does.
const (
	netOpen      = "open"
	netAllowlist = "allowlist"
	netDeny      = "deny"

	allowedDomain = "registry.npmjs.org"
)

const probeScript = `
f() { [ "$(curl -s -o /dev/null -w '%{http_code}' -m 4 "$1")" = 200 ] && echo -n 1 || echo -n 0; }
f http://example.com >/tmp/p1 & f https://registry.npmjs.org/-/ping >/tmp/p2 &
if timeout 4 bash -c 'exec 3<>/dev/tcp/github.com/22' 2>/dev/null; then t=1; else t=0; fi
wait
echo "$(cat /tmp/p1)$(cat /tmp/p2)$t"`

// traffic is what the box's real traffic can reach. An outside site failing once
// must not read as a policy, so an answer other than want is asked again.
func traffic(id, want string) (string, error) {
	got := ""
	for range 3 {
		out, err := sh(id, probeScript)
		if err != nil {
			return "", err
		}
		switch out {
		case "111":
			got = netOpen
		case "010":
			got = netAllowlist
		case "000":
			got = netDeny
		default:
			got = "http://example.com, https://" + allowedDomain + ", github:22 = " + out
		}
		if got == want {
			break
		}
		time.Sleep(2 * time.Second)
	}
	return got, nil
}

// serveScript listens on port 19555 in a box, for the inbound check.
const serveScript = `perl -MIO::Socket::INET -e 'IO::Socket::INET->new(PeerAddr=>"127.0.0.1:19555") and exit 0; exit 1' 2>/dev/null && exit 0
nohup perl -MIO::Socket::INET -e '$s=IO::Socket::INET->new(Listen=>9,LocalAddr=>"0.0.0.0",LocalPort=>19555,ReuseAddr=>1) or die; while(1){$c=$s->accept or next; sysread($c,$b,4096); print $c "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"; close $c}' >/tmp/serve.log 2>&1 </dev/null &
for i in $(seq 50); do perl -MIO::Socket::INET -e 'IO::Socket::INET->new(PeerAddr=>"127.0.0.1:19555") and exit 0; exit 1' 2>/dev/null && exit 0; sleep 0.1; done; exit 1`

// inbound is whether /v1 lets a request through to a port of the box.
func (s *suite) inbound(id string) (string, error) {
	if _, err := sh(id, serveScript); err != nil {
		return "", err
	}
	status, body, err := s.request("GET", "/v1/boxes/"+id+"/ports/19555", nil)
	switch {
	case err != nil:
		return "", err
	case status == 200 && string(body) == "ok":
		return "proxy", nil
	case status == 403 && bytes.Contains(body, []byte("inbound_locked")):
		return "locked", nil
	}
	return fmt.Sprintf("%d %s", status, body), nil
}

// cleanupBox removes a box when t ends, if it is there.
func cleanupBox(t *testing.T, id string) {
	t.Cleanup(func() { removeBox(t, id) })
}

// cleanupSnapshot is cleanupBox for a snapshot.
func cleanupSnapshot(t *testing.T, s *suite, name string) {
	t.Cleanup(func() {
		if status, body, err := s.request("DELETE", "/v1/snapshots/"+name, nil); err != nil || status != 200 && status != 404 {
			t.Errorf("remove snapshot %s: %d %s %v", name, status, body, err)
		}
	})
}

func removeBox(t *testing.T, id string) {
	err := cleanupV1("DELETE", "/v1/boxes/"+id+"?force=true", nil, nil)
	var refused *apiclient.APIError
	if err == nil || errors.As(err, &refused) && refused.StatusCode == 404 {
		return
	}
	// What a bug leaves may refuse to be removed: its machine can still drop it.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, direct := exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", os.Getenv("HUTCH_MACHINE"), "sudo", "-n", "hutchd", "box", "rm", id).CombinedOutput()
	t.Logf("remove %s: %v; removed on its machine: %v %s", id, err, direct, out)
	restartDaemon(t)
}

type testEnv struct {
	s    *suite
	ID   string
	Slug string
}

// environment makes an environment of suiteRepo, removed when the test ends.
func (s *suite) environment(name string, recipe map[string]string) *testEnv {
	s.t.Helper()
	return s.environmentOf(suiteRepo, name, recipe)
}

func (s *suite) environmentOf(repo, name string, recipe map[string]string) *testEnv {
	s.t.Helper()
	e := &testEnv{s: s, Slug: name + "-" + s.nonce}
	files := map[string]string{"Dockerfile": suiteDockerfile}
	for k, v := range recipe {
		files[k] = v
	}
	var created struct {
		Environment api.Environment `json:"environment"`
	}
	s.must("POST", "/v1/environments", map[string]any{"slug": e.Slug, "repos": []api.EnvironmentRepo{{Repo: repo}}, "recipe": files}, &created)
	e.ID = created.Environment.ID
	t := s.t
	t.Cleanup(func() {
		var boxes []api.Box
		if err := cleanupCall(api.BoxList, struct{}{}, &boxes); err != nil {
			t.Error(err)
		}
		// Whatever the test left in it, work boxes first.
		for _, b := range boxes {
			if b.Environment == e.ID && b.Kind == api.BoxWork {
				removeBox(t, b.ID)
			}
		}
		if status, reply, err := s.request("DELETE", "/v1/environments/"+e.ID+"?force=true", nil); err != nil || status >= 300 && status != http.StatusNotFound {
			t.Errorf("remove environment %s: %d %s %v", e.Slug, status, reply, err)
		}
		// What a failed build or a stray version leaves isn't the environment's.
		if err := cleanupCall(api.BoxList, struct{}{}, &boxes); err != nil {
			t.Error(err)
		}
		for _, b := range boxes {
			if strings.HasPrefix(b.ID, e.Slug+"-") {
				removeBox(t, b.ID)
			}
		}
	})
	return e
}

func (e *testEnv) secret(path, text string) {
	e.s.t.Helper()
	e.s.must("POST", "/v1/environments/"+e.ID+"/secrets/file", map[string]any{"path": path, "text": text}, nil)
}

// recipe saves one recipe file over what is there.
func (e *testEnv) recipe(path, text string) {
	e.s.t.Helper()
	var have struct {
		SHA string `json:"sha"`
	}
	// A file that isn't there yet has no sha.
	_ = e.s.v1("GET", "/v1/environments/"+e.ID+"/recipe/file?path="+path, nil, &have)
	e.s.must("PUT", "/v1/environments/"+e.ID+"/recipe/file", map[string]any{"path": path, "text": text, "sha": have.SHA}, nil)
}

// publish builds the environment at ref with the CLI and freezes it as a new
// template version.
func (e *testEnv) publish(ref string) (string, error) {
	args := []string{"template", "build", "--env", e.Slug}
	if ref != "" {
		args = append(args, "--ref", ref)
	}
	out, err := e.s.cli(args...)
	if err != nil {
		return out, err
	}
	args[1] = "publish"
	more, err := e.s.cli(args...)
	return out + more, err
}

func (e *testEnv) mustPublish(ref string) string {
	e.s.t.Helper()
	out, err := e.publish(ref)
	if err != nil {
		e.s.t.Fatal(err)
	}
	return out
}

func (s *suite) box(id string) (api.Box, error) {
	var b api.Box
	err := s.v1("GET", "/v1/boxes/"+id, nil, &b)
	return b, err
}

// userSetup gives the user layer a user-setup.sh for the length of t.
func userSetup(t *testing.T, script string) {
	t.Helper()
	var before api.UserState
	mustCall(t, api.UserGet, struct{}{}, &before)
	layer := before.Layer
	layer.UserSetup = script
	mustCall(t, api.UserPutConfig, api.UserPutConfigParams{BaseVersion: before.Version, Layer: layer, KeepSecrets: true}, nil)
	t.Cleanup(func() {
		var current api.UserState
		err := cleanupCall(api.UserGet, struct{}{}, &current)
		if err == nil {
			layer := current.Layer
			layer.UserSetup = before.Layer.UserSetup
			err = cleanupCall(api.UserPutConfig, api.UserPutConfigParams{BaseVersion: current.Version, Layer: layer, KeepSecrets: true}, nil)
		}
		if err != nil {
			t.Errorf("restore user-setup.sh: %v", err)
		}
	})
}

// loginLayer gives the machine a synthetic "claude" login, an MCP server's key:
// a box granted it has a placeholder in ~/.claude.json.
func loginLayer(t *testing.T) {
	t.Helper()
	var before api.UserState
	mustCall(t, api.UserGet, struct{}{}, &before)
	if len(before.Credentials) != 0 || len(before.Layer.Files) != 0 {
		t.Fatal("login fixtures require an empty user layer")
	}
	config := `{"mcpServers":{"probe":{"url":"https://credential.invalid/mcp"}}}`
	secret := `{"mcpServers":{"probe":{"env":{"TOKEN":"sk-suite-synthetic-0123456789"}}}}`
	mustCall(t, api.UserPutConfig, map[string]any{"base_version": before.Version,
		"layer":   map[string]any{"files": map[string]any{"claude": []map[string]any{{"path": "~/.claude.json", "data": []byte(config)}}}},
		"secrets": map[string]any{"claude": []map[string]any{{"path": "~/.claude.json", "data": []byte(secret), "merge": true}}},
	}, nil)
	t.Cleanup(func() {
		var current api.UserState
		if err := cleanupCall(api.UserGet, struct{}{}, &current); err != nil {
			t.Error(err)
			return
		}
		if err := cleanupCall(api.UserPutConfig, api.UserPutConfigParams{BaseVersion: current.Version, Layer: before.Layer}, nil); err != nil {
			t.Errorf("restore the user layer: %v", err)
		}
	})
}
