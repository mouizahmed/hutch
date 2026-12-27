//go:build runtime && linux

package integration

// The world the contract is checked in: one published environment, sources to
// copy, every way of making a box, and what each box must have.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

const observeScript = `
s() { [ -f "$1" ] && sha256sum "$1" | cut -c1-12; }
echo "disk=$(s "$HOME/disk.marker")"
echo "image=$(cat /etc/hutch-suite-image 2>/dev/null)"
[ -p /tmp/svc.fifo ] && echo "svc=$(timeout 3 head -n1 /tmp/svc.fifo)"
[ -p /tmp/src.fifo ] && echo "src=$(timeout 3 head -n1 /tmp/src.fifo)"
echo "ram=$(cat /dev/shm/template.ram 2>/dev/null)"
echo "head=$(git -C /workspace rev-parse HEAD 2>/dev/null)"
echo "branch=$(git -C /workspace branch --show-current 2>/dev/null)"
echo "wip=$(s /workspace/wip.txt)"
echo "secret=$(s /workspace/.env.local)"
echo "oncreate=$(cat "$HOME/oncreate.log" 2>/dev/null | tr '\n' ' ')"
echo "cpus=$(nproc)"
echo "mem=$(awk '/MemTotal/{print int($2/1024)}' /proc/meminfo)"
echo "logins=$(grep -c hutch "$HOME/.claude.json" 2>/dev/null)"
[ -p /tmp/default.fifo ] && echo "default=$(timeout 3 head -n1 /tmp/default.fifo)"
true`

func observe(id string) (map[string]string, error) {
	out, err := sh(id, observeScript)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		k, v, _ := strings.Cut(line, "=")
		m[k] = strings.TrimSpace(v)
	}
	return m, nil
}

func sum(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text)))[:12] }

// The rows of the contract table. A box made for its network alone has the last
// three.
var (
	allProps     = []string{"disk", "memory", "code", "secret", "oncreate", "logins", "size", "ttl", "config", "network", "reported", "inbound"}
	networkProps = []string{"network", "reported", "inbound"}
)

// want is what a box must have. An empty string is something it must not have.
type want struct {
	disk, image, svc, src, ram, head, branch, wip, secret, oncreate string
	// The template's service, where newer secrets must have restarted it.
	oldSvc string
	def                                                        string // the memory of the default image's template
	network, inbound                                           string
	logins                                                     bool
	vcpus, mem                                                 int
	config                                                     int // recorded config version
	oldConfig                                                  int // and what it is if the box has the version's secrets
}

type made struct {
	id, way string
	props   []string
	want    want
}

// A way of making a box. from says what it starts from, and so what the box
// must have: "template", "work" (Git work copied from a running box), "image",
// "image-default", "cloud", or the name of a source to copy.
type way struct {
	name, from string
	make       func(w *world, id, source string) error
}

type world struct {
	*suite
	env        *testEnv
	laptop     string // the checkout with work of its own the next hutch cloud takes
	templateID string
	template   map[string]string // what the published template box had
	secretNow  string
	configNow  int
	configThen int // the published version's
	sources    map[string]string
	saved      map[string]api.Box // by source, the box a snapshot was saved from, as it was
	defaultRef map[string]string // a box of the default image, made first
	sourceHead string
	image      string // the suite's image on the machine, for boxes without an environment
	ran        string // the box /v1/run made, which names it itself
}

const (
	suiteSecretOld    = "TOKEN=old\n"
	suiteSecretNow    = "TOKEN=current\n"
	suiteSecretEdited = "TOKEN=edited-in-the-source\n"
)

// publishedEnvironment is an environment whose template was built from an older
// commit and secret than it has now, and has its network limit set only since.
func (s *suite) publishedEnvironment(name string) *world {
	s.t.Helper()
	w := &world{suite: s, sources: map[string]string{}, saved: map[string]api.Box{}}
	w.env = s.environment(name, map[string]string{
		"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n[disk]\nsize = \"10G\"\n",
		// A reader that closes the pipe late must not end the service: its next ID
		// would look like lost memory.
		"services":     `trap '' PIPE; n=$(cat /proc/sys/kernel/random/uuid); mkfifo /tmp/svc.fifo 2>/dev/null; while :; do echo "$n" > /tmp/svc.fifo; sleep 0.2; done` + "\n",
		"on-create.sh": "hostname >> \"$HOME/oncreate.log\"\n",
		"verify.sh":    "echo template-" + s.nonce + " > \"$HOME/disk.marker\"\necho template-" + s.nonce + " > /dev/shm/template.ram\n",
	})
	w.env.secret(".env.local", suiteSecretOld)
	if _, err := s.cli("template", "build", "--env", w.env.Slug, "--ref", suiteOldCommit); err != nil {
		s.t.Fatal(err)
	}
	w.templateID = w.env.Slug + "-template"
	var err error
	if w.template, err = observe(w.templateID); err != nil {
		s.t.Fatal(err)
	}
	if w.template["svc"] == "" || w.template["disk"] == "" || w.template["logins"] == "0" || w.template["head"] != suiteOldCommit {
		s.t.Fatalf("the template box isn't the fixture expected: %v", w.template)
	}
	if _, err := s.cli("template", "publish", "--env", w.env.Slug, "--ref", suiteOldCommit); err != nil {
		s.t.Fatal(err)
	}
	// The image the version was built from serves boxes made without one.
	w.image = remote(s.t, "sh", "-c", quoteRemote("ls /var/lib/hutch/images | grep '^"+w.env.Slug+"-'"))
	w.configThen = w.configVersion()
	// Everything below is newer than the version.
	w.secretNow = suiteSecretNow
	w.env.secret(".env.local", w.secretNow)
	w.env.recipe("hutch.toml", "[size]\ncpu = 1\nmemory = \"1G\"\n[disk]\nsize = \"10G\"\n[network]\negress = \"allowlist\"\ndomains = [\"registry.npmjs.org\", \"github.com\"]\n")
	w.configNow = w.configVersion()
	return w
}

func (w *world) configVersion() int {
	w.t.Helper()
	var detail struct {
		Environment api.Environment `json:"environment"`
	}
	w.must("GET", "/v1/environments/"+w.env.ID, nil, &detail)
	return detail.Environment.ConfigVersion
}

// source makes the named box to copy: "deny" is blocked and locked, "open" has
// an open network although its environment's is limited now, "bare" is blocked
// and outside any environment. "-asleep" sleeps, and "-snapshot" is a snapshot of
// one that was changed and deleted since.
func (w *world) source(name string) string {
	w.t.Helper()
	if id := w.sources[name]; id != "" {
		return id
	}
	id := "src-" + name + "-" + w.nonce
	kind, saved := strings.CutSuffix(name, "-snapshot")
	kind, asleep := strings.CutSuffix(kind, "-asleep")
	cleanupBox(w.t, id)
	if kind == "bare" {
		w.must("POST", "/v1/boxes", map[string]any{"id": id, "image": w.image, "vcpus": 1, "mem_mib": 1024, "egress": "deny", "ttl": "6h"}, nil)
	} else {
		w.must("POST", "/v1/boxes", map[string]any{"id": id, "environment": w.env.ID, "ttl": "6h"}, nil)
		// A size of its own, set before anything holds memory: a resize drops it.
		if kind == "deny" {
			mustCall(w.t, api.BoxSleep, api.IDParams{ID: id}, nil)
			mustCall(w.t, api.BoxResize, api.ResizeParams{ID: id, VCPUs: 2, MemMiB: 1536}, nil)
			mustCall(w.t, api.BoxWake, api.IDParams{ID: id}, nil)
		}
		inBox(w.t, id, `cd /workspace
git checkout -q -B suite-work
echo committed > committed.txt && git add committed.txt
git -c user.name=suite -c user.email=suite@example.com commit -qm work
echo uncommitted-$1 > wip.txt
printf 'TOKEN=edited-in-the-source\n' > .env.local`, name)
	}
	inBox(w.t, id, `echo "source $1" > "$HOME/disk.marker"
nohup bash -c 'trap "" PIPE; n=$(cat /proc/sys/kernel/random/uuid); mkfifo /tmp/src.fifo 2>/dev/null; while :; do echo "$n" > /tmp/src.fifo; sleep 0.2; done' >/dev/null 2>&1 </dev/null &
sleep 0.3`, name)
	egress, lock := "deny", "locked"
	if kind == "open" {
		egress, lock = "open", "proxy"
	}
	w.must("PATCH", "/v1/boxes/"+id+"/network", map[string]any{"egress": egress, "inbound": lock}, nil)
	if saved {
		w.sources[name+"#had"] = encode(mustObserve(w.t, id))
		var err error
		if w.saved[name], err = w.box(id); err != nil {
			w.t.Fatal(err)
		}
		snapshot := "saved-" + name + "-" + w.nonce
		w.must("POST", "/v1/snapshots", map[string]any{"box": id, "name": snapshot}, nil)
		cleanupSnapshot(w.t, w.suite, snapshot)
		inBox(w.t, id, `echo later > "$HOME/disk.marker"; echo later > /dev/shm/template.ram; rm -f /workspace/wip.txt`)
		removeBox(w.t, id)
		id = snapshot
	}
	if asleep {
		// What the box holds is read while it runs.
		w.sources[name+"#had"] = encode(mustObserve(w.t, id))
		mustCall(w.t, api.BoxSleep, api.IDParams{ID: id}, nil)
	}
	w.sources[name] = id
	return id
}

func encode(m map[string]string) string {
	var lines []string
	for k, v := range m {
		lines = append(lines, k+"="+v)
	}
	return strings.Join(lines, "\n")
}

func decode(s string) map[string]string {
	m := map[string]string{}
	for line := range strings.SplitSeq(s, "\n") {
		k, v, _ := strings.Cut(line, "=")
		m[k] = v
	}
	return m
}

func mustObserve(t *testing.T, id string) map[string]string {
	t.Helper()
	m, err := observe(id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// expect is what a box made by y from source must have. It also gives a running
// source something written since its last checkpoint, which a copy must have.
func (w *world) expect(y way, id, source string) want {
	w.t.Helper()
	t := w.template
	// From the template: the environment's settings and secrets as they are now.
	env := want{disk: t["disk"], image: "stub-image", oldSvc: t["svc"], ram: t["ram"], head: suiteHead, branch: "hutch/" + id,
		secret: sum(w.secretNow), oncreate: t["oncreate"] + " " + id, network: netAllowlist, inbound: "proxy",
		logins: true, vcpus: 1, mem: 1024, config: w.configNow, oldConfig: w.configThen}
	switch y.from {
	case "template":
		return env
	case "cloud":
		w.checkout(id)
		env.head, env.wip, env.branch = w.sourceHead, sum("laptop\n"), "suite-laptop"
		return env
	case "image":
		return want{image: "stub-image", network: netOpen, inbound: "proxy", logins: true, vcpus: 1, mem: 1024}
	case "image-default":
		ref := w.defaultRef
		return want{def: ref["default"], network: netOpen, inbound: "proxy", logins: true, vcpus: atoi(ref["cpus"]), mem: atoi(ref["mem"])}
	}
	had := decode(w.sources[y.from+"#had"])
	kind, saved := strings.CutSuffix(y.from, "-snapshot")
	kind, asleep := strings.CutSuffix(kind, "-asleep")
	if y.from == "work" || strings.HasPrefix(y.from, "work-") {
		kind = strings.TrimPrefix(y.from, "work-")
	}
	if !asleep && !saved {
		inBox(w.t, source, `echo "since the checkpoint, for $1" > "$HOME/disk.marker"`, id)
		had = mustObserve(w.t, source)
	}
	network, lock := netDeny, "locked"
	if kind == "open" {
		network, lock = netAllowlist, "proxy" // the stricter: the environment's now
	}
	if strings.HasPrefix(y.from, "work") {
		env.head, env.wip, env.branch, env.network, env.inbound = had["head"], had["wip"], had["branch"], network, lock
		return env
	}
	b := w.saved[y.from]
	if !saved {
		var err error
		if b, err = w.box(source); err != nil {
			w.t.Fatal(err)
		}
	}
	c := want{disk: had["disk"], image: had["image"], svc: had["svc"], src: had["src"], ram: had["ram"], head: had["head"], wip: had["wip"],
		secret: had["secret"], oncreate: had["oncreate"], network: network, inbound: lock, logins: had["logins"] != "0" && had["logins"] != "",
		vcpus: b.VCPUs, mem: b.MemMiB, config: b.ConfigVersion, oldConfig: b.ConfigVersion}
	if c.head != "" {
		c.branch = "hutch/" + id
		if saved {
			c.secret = sum(w.secretNow) // not what was made of it in the box
		}
	}
	return c
}

func atoi(s string) int {
	var n int
	fmt.Sscan(s, &n)
	return n
}

// check returns what is wrong with each row of the box, nil where nothing is.
func (w *world) check(m made, phase string) map[string]error {
	got := map[string]error{}
	fail := func(err error) map[string]error {
		for _, p := range m.props {
			got[p] = err
		}
		return got
	}
	wn := m.want
	seen := map[string]string{}
	if slices.Contains(m.props, "disk") {
		var err error
		if seen, err = observe(m.id); err != nil {
			return fail(err)
		}
	}
	box, err := w.box(m.id)
	if err != nil {
		return fail(err)
	}
	is := func(prop string, pairs ...string) {
		if !slices.Contains(m.props, prop) {
			return
		}
		var wrong []string
		for i := 0; i < len(pairs); i += 2 {
			if seen[pairs[i]] != pairs[i+1] {
				wrong = append(wrong, fmt.Sprintf("%s is %q, want %q", pairs[i], seen[pairs[i]], pairs[i+1]))
			}
		}
		got[prop] = nil
		if len(wrong) > 0 {
			got[prop] = fmt.Errorf("%s", strings.Join(wrong, "; "))
		}
	}
	is("disk", "disk", wn.disk, "image", wn.image)
	// A cold boot and a resize drop memory, so what is in it isn't checked then.
	if phase == "made" || phase == "wake" || phase == "restart" || phase == "move" {
		switch {
		case wn.def != "":
			is("memory", "default", wn.def)
		case wn.oldSvc != "":
			is("memory", "ram", wn.ram, "src", wn.src)
			// It read the secrets the template had.
			if got["memory"] == nil && (seen["svc"] == "" || seen["svc"] == wn.oldSvc) && slices.Contains(m.props, "memory") {
				got["memory"] = fmt.Errorf("the service is %q, not restarted since the template's", seen["svc"])
			}
		default:
			is("memory", "svc", wn.svc, "src", wn.src, "ram", wn.ram)
		}
	}
	is("code", "head", wn.head, "branch", wn.branch, "wip", wn.wip)
	is("secret", "secret", wn.secret)
	is("oncreate", "oncreate", strings.TrimSpace(wn.oncreate))
	if slices.Contains(m.props, "logins") {
		got["logins"] = nil
		if has := seen["logins"] != "" && seen["logins"] != "0"; has != wn.logins {
			got["logins"] = fmt.Errorf("has the login: %v, want %v", has, wn.logins)
		}
	}
	if slices.Contains(m.props, "size") {
		got["size"] = nil
		cpus, mem := atoi(seen["cpus"]), atoi(seen["mem"])
		visible := wn.vcpus
		if os.Getenv("HUTCH_TEST_BACKEND") == "gvisor" {
			visible = max(visible, 2) // gVisor shows no fewer, and holds it to its quota
		}
		// The box's kernel keeps some memory to itself: a 64th tracks the rest.
		if cpus != visible || mem > wn.mem || mem < wn.mem-wn.mem/64-200 || box.VCPUs != wn.vcpus || box.MemMiB != wn.mem {
			got["size"] = fmt.Errorf("has %d vCPUs and %d MiB (reported %d and %d), want %d and %d", cpus, mem, box.VCPUs, box.MemMiB, wn.vcpus, wn.mem)
		}
	}
	if slices.Contains(m.props, "ttl") {
		got["ttl"] = nil
		if box.Expires != nil {
			got["ttl"] = fmt.Errorf("expires at %s, though no lifetime was asked for", box.Expires)
		}
	}
	if slices.Contains(m.props, "config") {
		got["config"] = nil
		version := wn.config
		if seen["secret"] != sum(w.secretNow) {
			version = wn.oldConfig
		}
		if box.ConfigVersion != version {
			got["config"] = fmt.Errorf("records config version %d, want %d", box.ConfigVersion, version)
		}
	}
	actual, err := traffic(m.id, wn.network)
	if err != nil {
		return fail(err)
	}
	got["network"] = nil
	if actual != wn.network {
		got["network"] = fmt.Errorf("its traffic is %s, want %s", actual, wn.network)
	}
	in, err := w.inbound(m.id)
	if err != nil {
		return fail(err)
	}
	got["inbound"] = nil
	if in != wn.inbound {
		got["inbound"] = fmt.Errorf("inbound is %s, want %s", in, wn.inbound)
	}
	var reported struct {
		Egress, Inbound, Applied string
	}
	if err := w.v1("GET", "/v1/boxes/"+m.id+"/network", nil, &reported); err != nil {
		return fail(err)
	}
	got["reported"] = nil
	// What Hutch says must be what is in force, whatever that should have been.
	if reported.Egress != actual || reported.Applied != "live" || (in == "locked") != (reported.Inbound == "locked") {
		got["reported"] = fmt.Errorf("reports egress %s/%s, inbound %s, but has %s, %s", reported.Egress, reported.Applied, reported.Inbound, actual, in)
	}
	return got
}

// ── the ways ─────────────────────────────────────────────────────────────────

func post(path string, body func(id, source string) map[string]any) func(*world, string, string) error {
	return func(w *world, id, source string) error {
		p := strings.ReplaceAll(path, "SOURCE", source)
		return w.v1("POST", p, body(id, source), nil)
	}
}

func hutch(args ...string) func(*world, string, string) error {
	return func(w *world, id, source string) error {
		full := make([]string, len(args))
		for i, a := range args {
			full[i] = strings.NewReplacer("SOURCE", source, "IMAGE", w.image, "ID", id, "ENV", w.env.Slug).Replace(a)
		}
		_, err := w.cli(full...)
		return err
	}
}

func tool(name string, args func(w *world, id, source string) map[string]any) func(*world, string, string) error {
	return func(w *world, id, source string) error { return w.tool(name, args(w, id, source)) }
}

// runOnce is POST /v1/run keeping its box, which the answer names.
func runOnce(body func(w *world, source string) map[string]any) func(*world, string, string) error {
	return func(w *world, _, source string) error {
		p := body(w, source)
		p["command"], p["keep"] = "true", true
		var reply struct {
			Box string `json:"box"`
		}
		err := w.v1("POST", "/v1/run", p, &reply)
		w.ran = reply.Box
		return err
	}
}

// runOnceTool is hutch_run_once keeping its box.
func runOnceTool(body func(w *world, source string) map[string]any) func(*world, string, string) error {
	return func(w *world, _, source string) error {
		p := body(w, source)
		p["command"], p["keep"] = "true", true
		raw, err := w.mcp("tools/call", map[string]any{"name": "hutch_run_once", "arguments": p})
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
		var reply struct {
			Box string `json:"box"`
		}
		if result.IsError || len(result.Content) == 0 || json.Unmarshal([]byte(result.Content[0].Text), &reply) != nil || reply.Box == "" {
			return fmt.Errorf("hutch_run_once: %s", raw)
		}
		w.ran = reply.Box
		return nil
	}
}

// runPush is hutch run --push, which copies a folder into the new box.
func runPush(args ...string) func(*world, string, string) error {
	return func(w *world, id, source string) error {
		dir := filepath.Join(w.home, "push-"+id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "pushed.txt"), []byte("pushed\n"), 0o644); err != nil {
			return err
		}
		full := []string{"run", "--push", dir, "--keep", "--name", id}
		for _, a := range args {
			full = append(full, strings.NewReplacer("SOURCE", source, "IMAGE", w.image).Replace(a))
		}
		_, err := w.cli(append(full, "--", "true")...)
		return err
	}
}

func cloud(w *world, id, _ string) error {
	_, err := w.cli("cloud", w.laptop, "--no-session", "--name", id, "--env", w.env.Slug)
	return err
}

// scheduled lets the lead make the box itself, at the next minute.
func scheduled(w *world, _, _ string) error {
	name := "sched" + w.nonce
	var before api.Configs
	mustCall(w.t, api.ConfigGet, struct{}{}, &before)
	content := strings.TrimSpace(before.User.Content)
	if content == "" {
		content = "version = 1"
	}
	var written, restored api.ConfigPutResult
	mustCall(w.t, api.ConfigPut, api.ConfigPutParams{Name: "user", BaseVersion: before.User.Version,
		Content: fmt.Sprintf("%s\n[schedules.%s]\ncron = \"* * * * *\"\nenvironment = %q\nprompt = \"suite\"\n", content, name, w.env.Slug)}, &written)
	// Removed as soon as one box is there, or there is another every minute.
	defer func() {
		mustCall(w.t, api.ConfigPut, api.ConfigPutParams{Name: "user", BaseVersion: written.Doc.Version, Content: before.User.Content}, &restored)
	}()
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		var boxes []api.Box
		if err := w.v1("GET", "/v1/boxes", nil, &boxes); err != nil {
			return err
		}
		i := slices.IndexFunc(boxes, func(b api.Box) bool { return strings.HasPrefix(b.ID, name+"-") && b.Branch != "" })
		if i >= 0 {
			w.ran = boxes[i].ID
			return nil
		}
		time.Sleep(3 * time.Second)
	}
	return fmt.Errorf("the schedule made no box in 3 minutes")
}

// cloudTool is hutch_move_to_box, which the MCP server over stdio has.
func cloudTool(w *world, id, _ string) error {
	return w.tool("hutch_move_to_box", map[string]any{"dir": w.laptop, "name": id, "no_session": true})
}

// checkout is a new clone of suiteRepo with a commit and a file nobody else has:
// hutch cloud stashes what it took, so each box gets its own.
func (w *world) checkout(id string) {
	w.t.Helper()
	w.laptop = filepath.Join(w.home, "laptop-"+id)
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "HOME="+w.home, "GIT_AUTHOR_NAME=suite", "GIT_AUTHOR_EMAIL=suite@example.com", "GIT_COMMITTER_NAME=suite", "GIT_COMMITTER_EMAIL=suite@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			w.t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("clone", "-q", "https://"+suiteRepo+".git", w.laptop)
	git("-C", w.laptop, "checkout", "-q", "-b", "suite-laptop")
	git("-C", w.laptop, "commit", "-q", "--allow-empty", "-m", "laptop work")
	if err := os.WriteFile(filepath.Join(w.laptop, "wip.txt"), []byte("laptop\n"), 0o644); err != nil {
		w.t.Fatal(err)
	}
	w.sourceHead = git("-C", w.laptop, "rev-parse", "HEAD")
}

// ways are every way of making a box. A new one must be added here, or the
// coverage test fails.
func ways() []way {
	envBody := func(id, _ string) map[string]any { return map[string]any{"id": id} }
	all := []way{
		{"template/v1", "template", func(w *world, id, _ string) error {
			return w.v1("POST", "/v1/boxes", map[string]any{"id": id, "environment": w.env.ID}, nil)
		}},
		{"template/cli", "template", hutch("new", "--env", "ENV", "--name", "ID", "--cmd", "sleep 600")},
		{"template/schedule", "template", scheduled},
		{"template/mcp", "template", tool("hutch_create_box", func(w *world, id, _ string) map[string]any {
			return map[string]any{"id": id, "environment": w.env.Slug}
		})},
		{"cloud/cli", "cloud", cloud},
		{"cloud/mcp", "cloud", cloudTool},
		{"image/v1", "image", func(w *world, id, _ string) error {
			return w.v1("POST", "/v1/boxes", map[string]any{"id": id, "image": w.image, "vcpus": 1, "mem_mib": 1024}, nil)
		}},
		{"image/cli", "image", hutch("new", "--image", "IMAGE", "--cpu", "1", "--memory", "1G", "--name", "ID", "--cmd", "sleep 600")},
		{"image/mcp", "image", tool("hutch_create_box", func(w *world, id, _ string) map[string]any {
			return map[string]any{"id": id, "image": w.image, "vcpus": 1, "mem_mib": 1024}
		})},
		{"image-run/v1", "image", runOnce(func(w *world, _ string) map[string]any {
			return map[string]any{"image": w.image, "vcpus": 1, "mem_mib": 1024}
		})},
		{"image-run/mcp", "image", runOnceTool(func(w *world, _ string) map[string]any { return map[string]any{"image": w.image} })},
		{"image-run/cli", "image", runPush("--image", "IMAGE", "--cpu", "1", "--memory", "1G")},
		{"image-default/v1", "image-default", post("/v1/boxes", envBody)},
		{"image-default/cli", "image-default", hutch("new", "--name", "ID", "--cmd", "sleep 600")},
		{"image-default/mcp", "image-default", tool("hutch_create_box", func(_ *world, id, _ string) map[string]any {
			return map[string]any{"id": id}
		})},
	}
	// A batch of one is named ID-1.
	batch := func(name string, make func(*world, string, string) error) way {
		return way{name, "template", func(w *world, id, source string) error {
			w.ran = id + "-1"
			return make(w, id, source)
		}}
	}
	all = append(all,
		batch("batch/v1", func(w *world, id, _ string) error {
			return w.v1("POST", "/v1/boxes/batch", map[string]any{"id": id, "count": 1, "environment": w.env.ID}, nil)
		}),
		batch("batch/cli", func(w *world, id, source string) error {
			cleanupBox(w.t, id+"-2")
			return hutch("new", "--env", "ENV", "--name", "ID", "--count", "2", "--cmd", "sleep 600")(w, id, source)
		}),
		batch("batch/mcp", tool("hutch_create_boxes", func(w *world, id, _ string) map[string]any {
			return map[string]any{"id": id, "count": 1, "environment": w.env.Slug}
		})),
	)
	work := func(w, _ string, make func(*world, string, string) error) way { return way{w, "work", make} }
	all = append(all,
		work("work/v1", "", post("/v1/boxes", func(id, s string) map[string]any { return map[string]any{"id": id, "work_from": s} })),
		work("work/cli", "", hutch("new", "--work-from", "SOURCE", "--name", "ID", "--cmd", "sleep 600")),
		work("work/mcp", "", tool("hutch_create_box", func(_ *world, id, s string) map[string]any { return map[string]any{"id": id, "work_from": s} })),
	)
	// Each way of copying a box, of a running and of a sleeping source, and of a
	// snapshot.
	copies := []way{
		{"fork/v1", "", post("/v1/boxes/SOURCE/fork", func(id, _ string) map[string]any { return map[string]any{"name": id} })},
		{"fork/cli", "", hutch("fork", "SOURCE", "--name", "ID")},
		{"fork/mcp", "", tool("hutch_fork_box", func(_ *world, id, s string) map[string]any { return map[string]any{"box": s, "name": id} })},
		{"from/v1", "", post("/v1/boxes", func(id, s string) map[string]any { return map[string]any{"id": id, "from": s} })},
		{"from/cli", "", hutch("new", "--from", "SOURCE", "--name", "ID", "--cmd", "sleep 600")},
		{"from/mcp", "", tool("hutch_create_box", func(_ *world, id, s string) map[string]any { return map[string]any{"id": id, "from": s} })},
		{"run-from/v1", "", runOnce(func(_ *world, source string) map[string]any { return map[string]any{"from": source} })},
		{"run-from/mcp", "", runOnceTool(func(_ *world, source string) map[string]any { return map[string]any{"from": source} })},
		{"run-from/cli", "", runPush("--from", "SOURCE")},
	}
	for _, state := range []struct{ suffix, source string }{{"-running", "deny"}, {"-asleep", "deny-asleep"}, {"-snapshot", "deny-snapshot"}} {
		for _, c := range copies {
			kind, iface, _ := strings.Cut(c.name, "/")
			// /v1/run and hutch run fork a sleeping box only.
			if strings.HasPrefix(kind, "run-from") && state.suffix == "-running" {
				continue
			}
			all = append(all, way{kind + state.suffix + "/" + iface, state.source, c.make})
		}
	}
	return all
}

// sourceFor is the box y copies or takes work from, "" when it needs none.
func (w *world) sourceFor(from string) string {
	switch from {
	case "template", "cloud", "image", "image-default":
		return ""
	case "work":
		return w.source("deny")
	case "work-open":
		return w.source("open")
	}
	return w.source(from)
}

// networkOnly is each way of copying again, of an open source whose environment
// is limited now, and of a blocked box outside any environment.
func networkOnly() []way {
	var out []way
	for _, y := range ways() {
		switch {
		case y.from == "work":
			out = append(out, way{"open-" + y.name, "work-open", y.make})
		case strings.HasPrefix(y.from, "deny"):
			suffix := strings.TrimPrefix(y.from, "deny")
			out = append(out, way{"open-" + y.name, "open" + suffix, y.make}, way{"bare-" + y.name, "bare" + suffix, y.make})
		}
	}
	return out
}

// makeBox runs way y. A box that could not be made fails every row.
func (w *world) makeBox(y way, n int) (made, error) {
	w.t.Helper()
	source := w.sourceFor(y.from)
	m := made{id: fmt.Sprintf("%s-%d-%s", strings.NewReplacer("/", "-", "image-default", "default").Replace(y.name), n, w.nonce), way: y.name, props: allProps}
	if strings.HasPrefix(y.name, "open-") || strings.HasPrefix(y.name, "bare-") {
		m.props = networkProps
	}
	m.want = w.expect(y, m.id, source)
	if y.name == "image-run/mcp" {
		m.want.vcpus, m.want.mem = 4, 8192 // it takes no size, so size.* decide
	}
	w.ran = ""
	cleanupBox(w.t, m.id)
	err := y.make(w, m.id, source)
	if w.ran != "" {
		m.want.oncreate = strings.Replace(m.want.oncreate, m.id, w.ran, 1)
		m.id = w.ran
		if m.want.branch != "" {
			m.want.branch = "hutch/" + m.id
		}
		cleanupBox(w.t, m.id)
	}
	return m, err
}

// batchSize is how many boxes the machine checks at once, beside the sources.
func batchSize(t *testing.T) int {
	t.Helper()
	var workers []api.Worker
	mustCall(t, api.WorkerList, struct{}{}, &workers)
	if workers[0].MemMiB >= 15<<10 {
		return 8
	}
	return 4
}

func each(boxes []made, f func(m made)) {
	var wg sync.WaitGroup
	for _, m := range boxes {
		wg.Go(func() { f(m) })
	}
	wg.Wait()
}

// restartDaemon restarts the lead and waits for its machines. Cleanups call it,
// after t's context is cancelled, so it has its own.
func restartDaemon(t *testing.T) {
	t.Helper()
	remote(t, "systemctl", "restart", "hutchd")
	waitForDaemon(t)
}

func waitForDaemon(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		var workers []api.Worker
		err := call(ctx, api.WorkerList, struct{}{}, &workers)
		cancel()
		if err == nil && len(workers) > 0 && !slices.ContainsFunc(workers, func(w api.Worker) bool { return !w.Online && !w.Gone }) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("hutchd did not come back: %v %+v", err, workers)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// settle waits until every box is reported as it was left, as after a restart.
func settle() { time.Sleep(3 * time.Second) }
