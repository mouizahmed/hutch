package server

// Every setting an environment or a user may set, checked by its effect for
// every way of making a box or a terminal. The worker here records what it is
// told and runs the Git scripts for real; internal/integration checks the same
// on a real machine.

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/mcpserver"
)

// settingsElsewhere are the settings that the ways of making a box don't
// differ in, or that another test covers, and why. A setting of an environment
// or user is here or in wayChecks: a new one fails until it is.
var settingsElsewhere = map[string]string{
	"agents":                  "a build's: the integration suite's TestBuildSettings",
	"image":                   "a build's: TestBuildSettings",
	"template.build_timeout":  "a build's: TestBuildSettings",
	"template.quiet_timeout":  "a publish's wait for services",
	"verify.attempts":         "acts on an agent's finished turn (verify_test.go)",
	"verify.ci":               "as verify.attempts",
	"verify.ci_timeout":       "as verify.attempts",
	"verify.timeout":          "as verify.attempts",
	"machine":                 "the computer's SSH target, not a box's",
	"mcp.start_timeout":       "how long doctor waits for an MCP server",
	"mcp_hosts.*":             "where a box's MCP keys are swapped in, whichever way it was made (mcp_servers_test.go)",
	"mcp_headers.*":           "as mcp_hosts.*",
	"keys.identity_hosts":     "where the lead sends a box's identity, by name",
	"archive_after":           "when the lead drops a sleeping box's memory",
	"limits.awake_boxes":      "a limit on the lead, not something a box has",
	"limits.box_max_awake":    "as limits.awake_boxes",
	"notify.command":          "what the lead runs on events",
	"schedules.*.cron":        "when a schedule makes a box; the way itself is checked here",
	"schedules.*.environment": "as schedules.*.cron",
	"schedules.*.agent":       "schedule_test.go",
	"schedules.*.prompt":      "schedule_test.go",
}

// What kind of box a way makes, which decides where its settings come from.
const (
	wayTemplate = "template" // from its environment's version
	wayWork     = "work"     // with another box's Git work
	wayCopy     = "copy"     // keeps its source's
	wayImage    = "image"    // in no environment
)

// wayBox is one box made, and what a check reads of it.
type wayBox struct {
	v        *repoVM
	id, kind string
	release  string        // the commit on the release branch
	idles    time.Duration // the idle time its environment gives it
}

func (b wayBox) env() bool { return b.kind != wayImage }

// wayChecks are each setting's effect on a box, in the scenario where the
// environment sets it and in the one where you do, over the environment.
var wayChecks = map[string]struct {
	environment func(t *testing.T, b wayBox)
	yours       func(t *testing.T, b wayBox)
}{
	"autonomy": {
		environment: func(t *testing.T, b wayBox) { b.terminals(t, b.env(), "") },
		yours:       func(t *testing.T, b wayBox) { b.terminals(t, true, "") },
	},
	"default_agent": {
		environment: func(t *testing.T, b wayBox) {
			agent := "claude"
			if b.env() {
				agent = "codex"
			}
			b.terminals(t, b.env(), agent)
		},
	},
	"idle_timeout": {environment: func(t *testing.T, b wayBox) {
		want := 10 * time.Minute
		if b.env() {
			want = b.idles
		}
		if got := b.idle().Timeout; got != want {
			t.Errorf("%s: idle_timeout %s, want %s", b.id, got, want)
		}
	}},
	"idle.cpu_threshold": {environment: func(t *testing.T, b wayBox) {
		want := 5.0
		if b.env() {
			want = 40
		}
		if got := b.idle().CPUThreshold; got != want {
			t.Errorf("%s: idle.cpu_threshold %v, want %v", b.id, got, want)
		}
	}},
	"base": {environment: func(t *testing.T, b wayBox) {
		// A box with another's work starts where that work is.
		if b.kind != wayTemplate {
			return
		}
		if head := gitIn(t, b.v.ws(b.id), "rev-parse", "HEAD"); head != b.release {
			t.Errorf("%s: at %.12s, want the release branch's %.12s", b.id, head, b.release)
		}
		if got, err := b.v.s.store.box(b.id); err != nil || got.Base != "release" {
			t.Errorf("%s: base %q %v, want release", b.id, got.Base, err)
		}
	}},
	"credentials": {
		environment: func(t *testing.T, b wayBox) {
			want := "claude"
			if !b.env() {
				want = "*"
			}
			b.logins(t, want)
		},
		yours: func(t *testing.T, b wayBox) { b.logins(t, "") },
	},
	"network.egress": {
		environment: func(t *testing.T, b wayBox) { b.egress(t, "allowlist [go.dev]", "open []") },
		yours:       func(t *testing.T, b wayBox) { b.egress(t, "deny []", "deny []") },
	},
	"network.domains": {environment: func(t *testing.T, b wayBox) { b.egress(t, "allowlist [go.dev]", "open []") }},
	"network.allow": {
		environment: func(t *testing.T, b wayBox) { b.allow(t, b.env()) },
		// Not granted, so not given.
		yours: func(t *testing.T, b wayBox) { b.allow(t, false) },
	},
	"size.cpu": {environment: func(t *testing.T, b wayBox) {
		if p, ok := b.boot(); ok && p.VCPUs != 4 {
			t.Errorf("%s: booted with %d vCPUs, want size.cpu's 4", b.id, p.VCPUs)
		}
	}},
	"size.memory": {environment: func(t *testing.T, b wayBox) {
		if p, ok := b.boot(); ok && p.MemMiB != 8192 {
			t.Errorf("%s: booted with %d MiB, want size.memory's 8192", b.id, p.MemMiB)
		}
	}},
	"disk.size": {environment: func(t *testing.T, b wayBox) {
		if p, ok := b.boot(); ok && p.DiskBytes != 50<<30 {
			t.Errorf("%s: booted with a %d byte disk, want disk.size's 50G", b.id, p.DiskBytes)
		}
	}},
}

func (b wayBox) boot() (api.BootParams, bool) {
	b.v.mu.Lock()
	defer b.v.mu.Unlock()
	p, ok := b.v.boots[b.id]
	return p, ok
}

func (b wayBox) idle() api.Idle {
	b.v.mu.Lock()
	defer b.v.mu.Unlock()
	return b.v.idles[b.id]
}

// terminals checks every terminal and headless run started in the box: each
// asks before acting when asks, and runs agent when one is named.
func (b wayBox) terminals(t *testing.T, asks bool, agent string) {
	t.Helper()
	b.v.mu.Lock()
	defer b.v.mu.Unlock()
	ran := slices.Clone(b.v.started[b.id])
	for _, c := range b.v.ran {
		if first, _, _ := strings.Cut(c.argv, " "); c.box == b.id && (strings.Contains(c.argv, "--output-format") || strings.Contains(c.argv, "codex exec")) && first != "" {
			ran = append(ran, c.argv)
		}
	}
	if len(ran) == 0 {
		t.Errorf("%s: no terminal or run to check", b.id)
	}
	for _, argv := range ran {
		if full := strings.Contains(argv, "--dangerously"); full == asks {
			t.Errorf("%s: agent asks = %v, want %v: %s", b.id, !full, asks, argv)
		}
		if agent != "" && !strings.Contains(argv, agent) {
			t.Errorf("%s: ran %s, want %s", b.id, argv, agent)
		}
	}
}

func (b wayBox) logins(t *testing.T, want string) {
	t.Helper()
	got, err := b.v.s.store.boxCredentials(b.id)
	if err != nil || strings.Join(unqualifiedGrants(got), ",") != want {
		t.Errorf("%s: logins %v %v, want [%s]", b.id, got, err, want)
	}
}

func (b wayBox) egress(t *testing.T, inEnvironment, outside string) {
	t.Helper()
	mode, domains, _ := b.v.s.store.boxNetwork(b.id)
	got, want := string(mode)+" ["+strings.Join(domains, " ")+"]", inEnvironment
	if !b.env() {
		want = outside
	}
	b.v.mu.Lock()
	defer b.v.mu.Unlock()
	if got != want || b.v.egress[b.id] != mode {
		t.Errorf("%s: network %s (its machine has %s), want %s", b.id, got, b.v.egress[b.id], want)
	}
}

func (b wayBox) allow(t *testing.T, has bool) {
	t.Helper()
	if got := b.v.s.store.boxAllow(b.id); slices.Contains(got, "10.0.0.5:5432") != has {
		t.Errorf("%s: network.allow %v, want the target: %v", b.id, got, has)
	}
}

func TestEverySettingIsCovered(t *testing.T) {
	for _, k := range config.Keys {
		if !slices.Contains(k.Layers, config.User) && !slices.Contains(k.Layers, config.Environment) || strings.HasPrefix(k.Path, "grants.") {
			continue
		}
		_, here := wayChecks[k.Path]
		if here == (settingsElsewhere[k.Path] != "") {
			t.Errorf("setting %s: check what it does to a box in wayChecks, or say in settingsElsewhere why not (one of the two)", k.Path)
		}
	}
}

func TestEveryWayOfMakingABoxGetsItsSettings(t *testing.T) {
	const allow = `"10.0.0.5:5432"`
	t.Run("environment", func(t *testing.T) {
		everyWay(t, "default_agent = \"codex\"\nautonomy = \"ask\"\nidle_timeout = \"3h\"\nidle.cpu_threshold = \"40%\"\nbase = \"release\"\ncredentials = [\"claude\"]\n"+
			"network.egress = \"allowlist\"\nnetwork.domains = [\"go.dev\"]\nnetwork.allow = ["+allow+"]\n",
			"[grants.\"github.com/acme/app\"]\nnetwork.allow = ["+allow+"]\nnetwork.domains = [\"go.dev\"]\n", nil, false)
	})
	t.Run("yours", func(t *testing.T) {
		everyWay(t, "autonomy = \"full\"\nnetwork.egress = \"open\"\ncredentials = [\"claude\"]\nnetwork.allow = ["+allow+"]\n",
			"autonomy = \"ask\"\ncredentials = []\nnetwork.egress = \"deny\"\n",
			[]string{"autonomy", "credentials", "network.allow", "network.egress"}, true)
	})
}

// everyWay makes a box every way there is in an environment with hutch.toml,
// under your settings user, and runs each setting's check on it. without names
// what the environment asks for and isn't given.
func everyWay(t *testing.T, hutch, user string, without []string, yours bool) {
	v := newRepoVM(t, "app")
	s := v.s
	if _, _, err := s.store.putConfig("machine", 0, "version = 1\nlimits.awake_boxes = 100\n"); err != nil {
		t.Fatal(err)
	}
	(&copyEnv{s: s}).settings(t, user)
	gitIn(t, v.tmp+"/work/app", "checkout", "-qb", "release")
	v.push("app", "release", "release\n")
	release := gitIn(t, v.tmp+"/work/app", "rev-parse", "HEAD")
	gitIn(t, v.tmp+"/work/app", "push", "-q", "origin", "release")
	gitIn(t, v.tmp+"/work/app", "checkout", "-q", "main")
	env := v.environment("app", map[string]string{".": "app"})
	recipe := func(text string) {
		if _, err := s.store.editRecipe(env.ID, "test", func(files map[string][]byte) error {
			files["hutch.toml"] = []byte(text)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	recipe(hutch)
	v.snapshot("app", map[string]any{})
	admin, err := s.createToken(api.TokenCreateParams{Name: "ways"})
	if err != nil {
		t.Fatal(err)
	}
	mcp := &tokenMCPBackend{s: s, tok: &admin.Token}
	ctx := t.Context()

	post := func(path string, body any) (out struct {
		ID       string              `json:"id"`
		Box      string              `json:"box"`
		Withheld []api.ConfigSetting `json:"withheld"`
	}) {
		t.Helper()
		res := doHTTPJSON(t, http.MethodPost, v.url+path, v.token, body)
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		if res.StatusCode >= 300 {
			t.Errorf("POST %s %v: %d %s", path, body, res.StatusCode, data)
		}
		_ = json.Unmarshal(data, &out)
		return out
	}
	// What the CLI calls: it sends what its flags say and nothing else.
	rpcBox := func(call func(context.Context) (any, error)) []api.ConfigSetting {
		t.Helper()
		res, err := call(ctx)
		if err != nil {
			t.Error(err)
			return nil
		}
		b, _ := res.(api.Box)
		return b.Withheld
	}
	fork := func(p api.ForkParams) []api.ConfigSetting {
		return rpcBox(func(ctx context.Context) (any, error) { return s.boxFork(ctx, mustJSON(p), nil) })
	}
	boot := func(p api.BootParams) []api.ConfigSetting {
		return rpcBox(func(ctx context.Context) (any, error) { return s.boxBoot(ctx, mustJSON(p), nil) })
	}
	mcpCreate := func(req mcpserver.CreateBoxRequest) []api.ConfigSetting {
		t.Helper()
		res, err := mcp.CreateBox(ctx, req)
		if err != nil {
			t.Error(err)
			return nil
		}
		out, _ := res.(mcpserver.CreateBoxResult)
		return out.Withheld
	}

	// Every way of starting an agent, in a box however it was made.
	terminals := func(box string) {
		t.Helper()
		post("/v1/boxes/"+box+"/threads", map[string]any{}) // the console's and /v1's
		if _, err := s.threadNew(ctx, mustJSON(api.ThreadParams{Box: box}), nil); err != nil {
			t.Errorf("hutch terminal in %s: %v", box, err)
		}
		post("/v1/boxes/"+box+"/run", map[string]any{"prompt": "hi"})
		if _, err := mcp.RunAgent(ctx, mcpserver.RunAgentRequest{Box: box, Prompt: "hi"}); err != nil {
			t.Errorf("hutch_run_agent in %s: %v", box, err)
		}
		// hutch run's.
		if _, err := s.collectHeadlessRun(ctx, api.RunParams{ID: box, Prompt: "hi"}); err != nil {
			t.Errorf("hutch run in %s: %v", box, err)
		}
	}

	// The source of the copies and the Git work, made before the settings change.
	const source = "source"
	withheld := map[string][]api.ConfigSetting{}
	withheld["POST /v1/boxes"] = post("/v1/boxes", map[string]any{"id": source, "environment": env.ID, "thread": map[string]any{}}).Withheld
	type way struct {
		kind string
		make func(id string)
	}
	ways := map[string]way{
		"v1": {wayTemplate, func(id string) {
			post("/v1/boxes", map[string]any{"id": id, "environment": env.ID, "thread": map[string]any{}})
		}},
		"cli": {wayTemplate, func(id string) { withheld["box.fork"] = fork(api.ForkParams{ID: id, Environment: env.ID}) }},
		"cloud": {wayTemplate, func(id string) {
			fork(api.ForkParams{ID: id, Environment: env.ID, Branch: "release", Commit: release, Delta: &api.Delta{}})
		}},
		"mcp": {wayTemplate, func(id string) {
			withheld["hutch_create_box"] = mcpCreate(mcpserver.CreateBoxRequest{ID: id, Environment: env.Slug, Thread: &mcpserver.CreateBoxThread{}})
		}},
		"work-v1":  {wayWork, func(id string) { post("/v1/boxes", map[string]any{"id": id, "from_box": source}) }},
		"work-cli": {wayWork, func(id string) { fork(api.ForkParams{ID: id, FromBox: source}) }},
		"work-mcp": {wayWork, func(id string) { mcpCreate(mcpserver.CreateBoxRequest{ID: id, FromBox: source}) }},

		"fork-v1": {wayCopy, func(id string) { post("/v1/boxes/"+source+"/fork", map[string]any{"name": id}) }},
		"fork-cli": {wayCopy, func(id string) {
			rpcBox(func(ctx context.Context) (any, error) {
				return s.boxForkNow(ctx, mustJSON(api.ForkParams{Source: source, ID: id}), nil)
			})
		}},
		"fork-mcp": {wayCopy, func(id string) {
			if _, err := mcp.ForkBox(ctx, mcpserver.ForkBoxRequest{Box: source, Name: id}); err != nil {
				t.Error(err)
			}
		}},
		"from-v1":          {wayCopy, func(id string) { post("/v1/boxes", map[string]any{"id": id, "from": source}) }},
		"from-cli":         {wayCopy, func(id string) { fork(api.ForkParams{ID: id, Source: source}) }},
		"from-mcp":         {wayCopy, func(id string) { mcpCreate(mcpserver.CreateBoxRequest{ID: id, From: source}) }},
		"snapshot-fork":    {wayCopy, func(id string) { post("/v1/snapshots/"+source+"@1/fork", map[string]any{"name": id}) }},
		"snapshot-restore": {wayCopy, func(id string) { post("/v1/snapshots/"+source+"@1/restore", map[string]any{"name": id}) }},

		"image-v1":  {wayImage, func(id string) { post("/v1/boxes", map[string]any{"id": id, "image": "node"}) }},
		"image-cli": {wayImage, func(id string) { boot(api.BootParams{ID: id, Image: "node", Agents: true}) }},
		"image-mcp": {wayImage, func(id string) { mcpCreate(mcpserver.CreateBoxRequest{ID: id, Image: "node"}) }},
		"base-v1":   {wayImage, func(id string) { post("/v1/boxes", map[string]any{"id": id}) }},
		"base-cli":  {wayImage, func(id string) { boot(api.BootParams{ID: id, Image: api.DefaultImage, Agents: true}) }},
		"base-mcp":  {wayImage, func(id string) { mcpCreate(mcpserver.CreateBoxRequest{ID: id}) }},
	}
	check := func(id, kind string) {
		t.Helper()
		b := wayBox{v: v, id: id, kind: kind, release: release, idles: 2 * time.Hour}
		if kind == wayCopy || id == source {
			b.idles = 3 * time.Hour
		}
		for _, name := range slices.Sorted(maps.Keys(wayChecks)) {
			c := wayChecks[name].environment
			if yours {
				c = wayChecks[name].yours
			}
			if c != nil {
				c(t, b)
			}
		}
	}
	terminals(source)
	check(source, wayTemplate)
	// The environment's idle time changes: copies keep their source's.
	recipe(strings.Replace(hutch, `"3h"`, `"2h"`, 1))
	for _, name := range slices.Sorted(maps.Keys(ways)) {
		w := ways[name]
		w.make(name)
		if _, err := s.store.box(name); err != nil {
			t.Errorf("%s: no box: %v", name, err)
			continue
		}
		terminals(name)
		check(name, w.kind)
		// Image boxes are large: the machine has room for a few.
		if err := s.removeBox(ctx, name); err != nil {
			t.Error(err)
		}
	}
	// run_once's boxes, kept to be read.
	for body, kind := range map[string]string{"image": wayImage, "from": wayCopy} {
		of := map[string]string{"image": "node", "from": source}[body]
		box := post("/v1/run", map[string]any{body: of, "command": "true", "keep": true}).Box
		terminals(box)
		check(box, kind)
		if err := s.removeBox(ctx, box); err != nil {
			t.Error(err)
		}
	}
	// A schedule's box.
	s.startScheduled(ctx, scheduleTask{Name: "nightly", Cron: "@daily", Environment: env.ID, Prompt: "go"}, time.Date(2026, 12, 24, 2, 0, 0, 0, time.Local))
	scheduled := scheduledBoxID("nightly", time.Date(2026, 12, 24, 2, 0, 0, 0, time.Local))
	if _, err := s.store.box(scheduled); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	check(scheduled, wayTemplate)

	// What the environment asked for and didn't get is in every answer that
	// makes a box of it, and in the dry run.
	res := doHTTPJSON(t, http.MethodPost, v.url+"/v1/boxes", v.token, map[string]any{"environment": env.ID, "dry_run": true, "thread": map[string]any{}})
	plan := readBody[boxPlanHTTPResponse](t, res)
	withheld["dry run"] = plan.Withheld
	for way, got := range withheld {
		var keys []string
		for _, w := range got {
			keys = append(keys, w.Key)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, without) {
			t.Errorf("%s: withheld %v, want %v", way, keys, without)
		}
	}
	want := "codex"
	if yours {
		want = "claude"
	}
	if plan.Agent != want || plan.Autonomy != "ask" {
		t.Errorf("dry run: %s with autonomy %s, want %s asking", plan.Agent, plan.Autonomy, want)
	}
}
