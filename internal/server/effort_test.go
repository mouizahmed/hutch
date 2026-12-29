package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

type launched struct {
	mu   sync.Mutex
	argv [][]string
}

func (l *launched) add(argv []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.argv = append(l.argv, argv)
}

// take is the one command launched since the last take.
func (l *launched) take(t *testing.T) []string {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.argv) != 1 {
		t.Fatalf("launched %q, want one command", l.argv)
	}
	argv := l.argv[0]
	l.argv = nil
	return argv
}

// effortServer has a box b1 and records what is launched in it.
func effortServer(t *testing.T) (*Server, *launched) {
	t.Helper()
	s := newTestServer(t)
	l := &launched{}
	serveWorkerWithStreams(t, s, "w1", api.Worker{Name: "host", Online: true, CPUs: 8, MemMiB: 16384}, rpc.Mux{
		api.BoxGuestVersion: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return 4, nil },
		api.BoxExec: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return rpc.ExitCode(0), nil
		},
		// A box that should have been refused is made, and counted.
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			if err := rpc.Decode(raw, &p); err != nil {
				return nil, err
			}
			return api.Box{ID: p.ID, State: "running", Image: p.Image}, nil
		},
		api.BoxThreadOp: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.ThreadOpParams
			if err := rpc.Decode(raw, &p); err != nil {
				return nil, err
			}
			l.add(p.Op.Argv)
			return &guestproto.ThreadStatus{N: 1}, nil
		},
	}, rpc.Streams{
		api.BoxExecIn: func(_ context.Context, raw json.RawMessage, conn net.Conn) error {
			defer conn.Close()
			var p api.ExecParams
			if err := rpc.Decode(raw, &p); err != nil {
				return err
			}
			l.add(p.Argv)
			var in guestproto.Input
			_ = wire.Read(conn, &in)
			return wire.Write(conn, guestproto.Response{Type: guestproto.RespExit})
		},
	})
	testBox(t, s)
	return s, l
}

// listed records agent's own model list, as the default template does.
func listed(t *testing.T, s *Server, agent string, lines ...string) {
	t.Helper()
	data, _ := json.Marshal(parseModelIDs(strings.Join(lines, "\n")))
	if _, _, err := s.store.putLayerPart(agentModelsPrefix+agent, -1, data); err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, s *Server, p api.RunParams) error {
	t.Helper()
	p.ID, p.Prompt = "b1", "hi"
	return s.runHeadless(t.Context(), p, func(headless.Event) error { return nil })
}

// A headless run changes to the box's folder first.
const inDir = `sh -c cd "$1" && shift && exec "$@" _ /workspace `

func TestReasoningEffortOnEveryLaunch(t *testing.T) {
	s, l := effortServer(t)
	for _, c := range []struct {
		agent, model, effort                     string
		terminal, resume, headless, headlessNext string
	}{
		{
			"codex", "gpt-x", "persistent",
			"codex --dangerously-bypass-approvals-and-sandbox -c model_reasoning_effort=persistent --model gpt-x hi",
			"codex resume s1 --dangerously-bypass-approvals-and-sandbox -c model_reasoning_effort=persistent",
			"codex exec --json --dangerously-bypass-approvals-and-sandbox -c model_reasoning_effort=persistent --model gpt-x hi",
			"codex exec resume s1 --json --dangerously-bypass-approvals-and-sandbox -c model_reasoning_effort=persistent --model gpt-x hi",
		},
		{
			"claude", "opus", "xhigh",
			"claude --dangerously-skip-permissions --effort xhigh --model opus hi",
			"claude --resume s1 --dangerously-skip-permissions --effort xhigh",
			"claude -p --output-format stream-json --verbose --dangerously-skip-permissions --effort xhigh --model opus hi",
			"claude -p --resume s1 --output-format stream-json --verbose --dangerously-skip-permissions --effort xhigh --model opus hi",
		},
		{
			"pi", "openai/gpt-x", "high",
			"pi --thinking high --model openai/gpt-x hi",
			"pi --session s1 --thinking high",
			"pi --mode json --thinking high --model openai/gpt-x hi",
			"pi --mode json --session s1 --thinking high --model openai/gpt-x hi",
		},
		{
			"agy", "gemini-x", "low",
			"agy --dangerously-skip-permissions --effort low --model gemini-x --prompt-interactive=hi",
			"agy --conversation s1 --dangerously-skip-permissions --effort low",
			"agy --output-format json --dangerously-skip-permissions --effort low --model gemini-x --print=hi",
			"agy --conversation s1 --output-format json --dangerously-skip-permissions --effort low --model gemini-x --print=hi",
		},
		{
			"opencode", "openai/gpt-x", "high",
			`env OPENCODE_CONFIG_CONTENT={"model":"openai/gpt-x#high"} opencode --standalone --prompt=hi`,
			"opencode --session s1",
			"opencode run --format json --model openai/gpt-x#high hi",
			"opencode run --session s1 --format json --model openai/gpt-x#high hi",
		},
	} {
		check := func(what, want string) {
			t.Helper()
			if got := strings.Join(l.take(t), " "); got != want {
				t.Errorf("%s %s:\n got %s\nwant %s", c.agent, what, got, want)
			}
		}
		p := api.ThreadParams{Box: "b1", Agent: c.agent, Model: c.model, ReasoningEffort: c.effort, Prompt: "hi"}
		if _, err := s.startThread(t.Context(), p, false); err != nil {
			t.Fatalf("%s: %v", c.agent, err)
		}
		check("terminal", c.terminal)
		resumed := api.ThreadParams{Box: "b1", Agent: c.agent, ReasoningEffort: c.effort, Resume: "s1"}
		if c.agent == "opencode" {
			// Its effort is part of the model, and its terminal resume names none.
			resumed.ReasoningEffort = ""
		}
		if _, err := s.startThread(t.Context(), resumed, false); err != nil {
			t.Fatalf("%s resume: %v", c.agent, err)
		}
		check("resume", c.resume)
		r := api.RunParams{Agent: c.agent, Model: c.model, ReasoningEffort: c.effort}
		if err := run(t, s, r); err != nil {
			t.Fatalf("%s run: %v", c.agent, err)
		}
		check("headless", inDir+c.headless)
		r.SessionID = "s1"
		if err := run(t, s, r); err != nil {
			t.Fatalf("%s run resume: %v", c.agent, err)
		}
		check("headless resume", inDir+c.headlessNext)
	}
}

func saveEfforts(t *testing.T, s *Server, efforts, models map[string]string) {
	t.Helper()
	if _, err := s.updateProfile(t.Context(), api.ProfileParams{Name: defaultProfile, ReasoningEfforts: efforts, Models: models}); err != nil {
		t.Fatal(err)
	}
}

var tokens atomic.Int32

func post(t *testing.T, s *Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	token, err := s.createToken(api.TokenCreateParams{Name: "t" + strconv.Itoa(int(tokens.Add(1)))})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token.Secret)
	rec := httptest.NewRecorder()
	s.HTTPHandler().ServeHTTP(rec, req)
	return rec
}

func TestSavedReasoningEffort(t *testing.T) {
	s, l := effortServer(t)
	saveEfforts(t, s, map[string]string{"codex": "persistent"}, nil)
	want := func(effort string) {
		t.Helper()
		if argv := l.take(t); !slices.Contains(argv, "model_reasoning_effort="+effort) {
			t.Errorf("launched %q, want effort %s", argv, effort)
		}
	}
	for _, c := range []struct{ path, body string }{
		{"/v1/boxes/b1/threads", `{"agent":"codex"%s}`},
		{"/v1/boxes/b1/run", `{"agent":"codex","prompt":"hi"%s}`},
	} {
		for given, effort := range map[string]string{"": "persistent", `,"reasoning_effort":"low"`: "low", `,"reasoning_effort":"persistent"`: "persistent"} {
			if rec := post(t, s, c.path, strings.Replace(c.body, "%s", given, 1)); rec.Code >= 300 {
				t.Fatalf("%s %s: %d %s", c.path, given, rec.Code, rec.Body)
			}
			want(effort)
		}
	}
	// A finished terminal's picker takes it too.
	if err := s.store.setThreads("b1", []api.Thread{{Box: "b1", N: 1, Agent: "codex", State: api.ThreadExited}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.threadResume(t.Context(), api.ThreadTarget{Box: "b1", N: 1}); err != nil {
		t.Fatal(err)
	}
	want("persistent")

	if _, err := s.createProfile(t.Context(), api.ProfileParams{Name: "copy", CopyFrom: defaultProfile}); err != nil {
		t.Fatal(err)
	}
	if got := s.profileEffort("copy", "codex"); got != "persistent" {
		t.Errorf("copied effort = %q", got)
	}
	saveEfforts(t, s, map[string]string{"codex": ""}, nil)
	if got := s.profileEffort(defaultProfile, "codex"); got != "" {
		t.Errorf("removed effort = %q", got)
	}
	for _, bad := range []map[string]string{{"gh": "high"}, {"codex": "very high"}} {
		if _, err := s.updateProfile(t.Context(), api.ProfileParams{Name: defaultProfile, ReasoningEfforts: bad}); rpc.KindOf(err) != rpc.Invalid {
			t.Errorf("saving %v: %v", bad, err)
		}
	}
}

// A level the model is known not to take is refused before anything starts.
func TestUnsupportedReasoningEffort(t *testing.T) {
	s, l := effortServer(t)
	listed(t, s, "codex", "big\tlow,high,persistent", "small\tlow", "unread")
	refusal := `codex model small doesn't take reasoning effort "high": it takes low`
	boxes := func() int {
		all, err := s.store.boxes()
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}
	before := boxes()
	refused := func(what, path, body string) {
		t.Helper()
		rec := post(t, s, path, body)
		var got struct{ Error string }
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if rec.Code != http.StatusBadRequest || got.Error != refusal {
			t.Errorf("%s: %d %s", what, rec.Code, rec.Body)
		}
		if len(l.argv) != 0 || boxes() != before {
			t.Errorf("%s: launched %q, %d boxes", what, l.argv, boxes())
		}
	}
	asked := `,"reasoning_effort":"high"`
	for _, inherited := range []bool{false, true} {
		if inherited {
			saveEfforts(t, s, map[string]string{"codex": "high"}, map[string]string{"codex": "small"})
			asked = ""
		}
		refused("terminal", "/v1/boxes/b1/threads", `{"agent":"codex","model":"small"`+asked+`}`)
		refused("run", "/v1/boxes/b1/run", `{"agent":"codex","prompt":"hi","model":"small"`+asked+`}`)
		refused("streamed run", "/v1/boxes/b1/run", `{"agent":"codex","prompt":"hi","stream":true,"model":"small"`+asked+`}`)
		refused("new box", "/v1/boxes", `{"id":"nb","image":"ubuntu","thread":{"agent":"codex","model":"small"`+asked+`}}`)
		// hutch new's check, before it makes the box.
		err := s.validateThreadProvider(api.ThreadParams{Agent: "codex", Model: "small", ReasoningEffort: strings.Trim(strings.TrimPrefix(asked, `,"reasoning_effort":`), `"`)})
		if rpc.KindOf(err) != rpc.Invalid || err.Error() != refusal {
			t.Errorf("preflight = %v", err)
		}
	}
	// The same level with the other model, and any level with a model whose
	// levels can't be read.
	for _, model := range []string{"big", "unread", "never-listed"} {
		if _, err := s.startThread(t.Context(), api.ThreadParams{Box: "b1", Agent: "codex", Model: model}, false); err != nil {
			t.Errorf("%s: %v", model, err)
		}
		l.take(t)
	}
	if _, err := s.startThread(t.Context(), api.ThreadParams{Box: "b1", Cmd: "bash", ReasoningEffort: "low"}, false); err != nil {
		t.Errorf("a command ignores it here: %v", err)
	}
	l.take(t)
	if rec := post(t, s, "/v1/boxes/b1/threads", `{"cmd":"bash","reasoning_effort":"low"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("cmd with an effort: %d %s", rec.Code, rec.Body)
	}
	// The level goes onto a command line, so it is one word.
	if _, err := s.startThread(t.Context(), api.ThreadParams{Box: "b1", Agent: "codex", ReasoningEffort: "low --yolo"}, false); rpc.KindOf(err) != rpc.Invalid {
		t.Errorf("two words: %v", err)
	}
	// OpenCode names the effort in the model, so it can't take one without.
	if err := run(t, s, api.RunParams{Agent: "opencode", ReasoningEffort: "high"}); rpc.KindOf(err) != rpc.Invalid {
		t.Errorf("opencode without a model: %v", err)
	}
}

func TestModelListsReasoningEfforts(t *testing.T) {
	s := newTestServer(t)
	listed(t, s, "codex", "big\tlow,persistent", "small\tlow", "unread")
	listed(t, s, "claude", "opus\tlow,max")
	listed(t, s, "opencode", "anthropic/claude-x\tnone,low")
	listed(t, s, "pi", "anthropic/claude-x\toff,minimal")
	res, err := s.modelLists(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, list := range res.Lists {
		for _, m := range list.Models {
			for agent, levels := range m.ReasoningEfforts {
				got[agent+" "+m.ID] = strings.Join(levels, ",")
			}
		}
	}
	for model, want := range map[string]string{
		"codex big": "low,persistent", "codex small": "low", "codex unread": "",
		// Claude Code's list comes from the others', its levels from itself.
		"claude opus": "low,max", "claude claude-x": "",
		"opencode anthropic/claude-x": "none,low", "pi anthropic/claude-x": "off,minimal",
	} {
		if got[model] != want {
			t.Errorf("%s: levels %q, want %q", model, got[model], want)
		}
	}
}

// An Anthropic key's list carries each model's levels, and an endpoint
// provider's config is told the level it has to accept.
func TestProviderReasoningEfforts(t *testing.T) {
	var effort map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"supported":true,"max":{"supported":true},"low":{"supported":true},"xhigh":null,"high":{"supported":false}}`), &effort); err != nil {
		t.Fatal(err)
	}
	if got := supportedEfforts(effort); !slices.Equal(got, []string{"low", "max"}) {
		t.Errorf("levels = %q", got)
	}
	rec := &authRecord{Protocol: "openai", BaseURL: "https://gateway.example/v1"}
	launch := openCodeProviderLaunch("gw", "m", "persistent", rec, "ph")
	if env := strings.Join(launch.env, " "); !strings.Contains(env, `"model":"hutch-gw/m#persistent"`) ||
		!strings.Contains(env, `"variants":[{"id":"persistent","settings":{"reasoningEffort":"persistent"}}]`) || launch.model != "hutch-gw/m" {
		t.Errorf("opencode = %q %q", launch.model, env)
	}
	rec.Protocol = "anthropic"
	if env := strings.Join(openCodeProviderLaunch("gw", "m", "low", rec, "ph").env, " "); !strings.Contains(env, `"settings":{"effort":"low"}`) {
		t.Errorf("opencode on anthropic = %q", env)
	}
	pi, err := piProviderLaunch("gw", "m", "max", rec, "ph")
	if err != nil || !strings.Contains(string(pi.files[0].Data), `"reasoning":true,"thinkingLevelMap":{"max":"max"}`) {
		t.Errorf("pi = %s, %v", pi.files[0].Data, err)
	}
}
