package config

import (
	"fmt"
	"github.com/BurntSushi/toml"
	"github.com/mouizahmed/hutch/internal/cron"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Layer is where a value comes from, lowest precedence first.
type Layer int

const (
	Default Layer = iota
	Machine
	User
	Environment
	Flag
)

func (l Layer) String() string {
	return [...]string{"default", "machine", "user", "environment", "flag"}[l]
}

type Kind int

const (
	String Kind = iota
	Bool
	Int
	Duration
	Size
	Percent
	Enum
	List
	Float
	Cron
)

// Key is one setting in the schema. Values are kept as TOML decodes them (string,
// int64, bool, []any) and parsed by Kind: Duration to time.Duration, Size to bytes
// (int64), Percent to float64, List to []string.
type Key struct {
	Path     string // dotted; a "*" segment stands for any name, as in grants.*.autonomy
	Kind     Kind
	Default  any
	Layers   []Layer
	Enum     []string // for Enum; least to most permissive for request keys
	Min, Max string   // inclusive bounds, written like values
	// Request keys from an environment only take effect up to the user's own value plus
	// what the user granted that environment.
	Request bool
	Doc     string
	Check   func(v any) error
	// Internal is a tunable the console folds away.
	Internal bool
	// Restart: hutchd reads it as it starts, or as a link comes up, not on a change.
	Restart bool

	section       int
	segs          []string
	defaultParsed any
}

var (
	machine         = []Layer{Machine}
	user            = []Layer{User}
	environment     = []Layer{Environment}
	userEnvironment = []Layer{User, Environment}
	machineUser     = []Layer{Machine, User}
)

var Keys = []*Key{
	{Path: "machine", Kind: String, Layers: user,
		Doc: "your machine's SSH target, like me@hetzner (set by hutch setup or join); kept on each computer, never synced"},
	{Path: "default_agent", Kind: String, Layers: environment,
		Doc: "agent for the environment's new threads without --agent or --cmd (empty: the credential profile's default agent)"},
	{Path: "agents", Kind: List, Layers: userEnvironment,
		Doc: "agents to install into templates (empty: every built-in agent)"},

	{Path: "size.cpu", Kind: Int, Default: int64(4), Min: "1", Max: "64", Layers: userEnvironment,
		Doc: "vCPUs of a template and its boxes, and of a box from an image"},
	{Path: "size.memory", Kind: Size, Default: "8G", Min: "1G", Max: "512G", Layers: userEnvironment,
		Doc: "memory of a template and its boxes, and of a box from an image"},
	{Path: "disk.size", Kind: Size, Default: "50G", Min: "8G", Max: "16T", Layers: environment,
		Doc: "disk of a template and its boxes (sparse)"},
	{Path: "idle_timeout", Kind: Duration, Default: "10m", Min: "1m", Max: "7d", Layers: environment,
		Doc: "a box sleeps after this long without activity"},
	{Path: "idle.cpu_threshold", Kind: Percent, Default: "5%", Min: "0%", Max: "100%", Layers: environment,
		Doc: "CPU use of a box's vCPUs above which it counts as active"},
	{Path: "base", Kind: String, Layers: environment,
		Doc: "branch a box made from the template starts from; empty means the repo's default branch"},

	{Path: "verify.attempts", Kind: Int, Default: int64(3), Min: "0", Max: "20", Layers: userEnvironment,
		Doc: "when an agent finishes a turn unwatched, a failure of verify.sh or of its pull request's checks goes back to the agent, this many times in all before you're told; 0 turns it off"},
	{Path: "verify.timeout", Kind: Duration, Default: "10m", Min: "10s", Max: "2h", Layers: userEnvironment,
		Doc: "how long verify.sh may run after an agent's turn before it counts as failed"},
	{Path: "verify.ci", Kind: Bool, Default: true, Layers: userEnvironment,
		Doc: "after verify.sh, wait for the checks of the branch's open pull request (through gh in the box) and send a failure back to the agent, from the same verify.attempts"},
	{Path: "verify.ci_timeout", Kind: Duration, Default: "30m", Min: "1m", Max: "6h", Layers: userEnvironment,
		Doc: "how long a round waits for a pull request's checks to finish before telling you they're still running"},

	{Path: "autonomy", Kind: Enum, Enum: []string{"ask", "full"}, Default: "full", Layers: userEnvironment, Request: true,
		Doc: "full: agents run without asking for permission; ask: they ask"},
	{Path: "credentials", Kind: List, Default: []any{"*"}, Layers: userEnvironment, Request: true,
		Doc: "logins boxes get; * means all of them"},
	{Path: "mcp_hosts.*", Kind: List, Layers: user,
		Doc: "hosts an MCP server that runs in the box (by its name) uses its keys with: boxes get placeholders for them, swapped toward these hosts only"},
	{Path: "mcp_headers.*", Kind: List, Layers: user,
		Doc: "HTTP header names a local MCP server (by its name) sends its keys in, besides Authorization and X-Api-Key: placeholders are swapped in these headers toward the server's hosts"},
	{Path: "network.allow", Kind: List, Layers: environment, Request: true,
		Doc: "private targets (host:port) boxes may reach"},
	{Path: "network.egress", Kind: Enum, Enum: []string{"deny", "allowlist", "open"}, Default: "open", Layers: userEnvironment, Request: true,
		Doc: "open: any public address; allowlist: direct outbound traffic is dropped and HTTPS proxy allows only network.domains, granted login hosts, and network.allow; deny: only granted login hosts and network.allow"},
	{Path: "network.domains", Kind: List, Layers: userEnvironment, Request: true,
		Doc: "DNS domains (and subdomains, e.g. proxy.golang.org or *.npmjs.org) boxes may reach when network.egress = \"allowlist\""},

	{Path: "template.build_timeout", Kind: Duration, Default: "1h", Min: "1m", Max: "24h", Layers: environment,
		Doc: "a template build that runs longer fails"},
	{Path: "template.quiet_timeout", Kind: Duration, Default: "2m", Min: "1s", Max: "1h", Layers: environment,
		Doc: "how long publishing a template waits for the environment's services to be up"},
	{Path: "image", Kind: String, Layers: environment,
		Doc: "a published image (like node:22) the template is built from, instead of the recipe's Dockerfile"},
	{Path: "desktop", Kind: Bool, Default: false, Layers: environment,
		Doc: "gives the template and its boxes a Linux desktop, which the agents' browser opens on; needs an image with apt-get"},

	{Path: "retention.template_versions", Kind: Int, Default: int64(3), Min: "1", Max: "100", Layers: machine,
		Doc: "template versions kept per environment, besides those boxes were forked from"},
	{Path: "machine.memory_margin", Kind: Percent, Default: "10%", Min: "0%", Max: "50%", Layers: machine,
		Doc: "RAM held back for the host"},
	{Path: "machine.overcommit", Kind: Float, Default: 1.0, Min: "1", Max: "4", Layers: machine,
		Doc: "1 means every box reserves its full size, and nothing is ever slept or moved for memory; above 1, boxes are placed by measured peak use, with their full sizes allowed up to this multiple of a worker's memory, and boxes may be slept or moved under pressure"},
	{Path: "machine.memory_high", Kind: Percent, Default: "80%", Min: "50%", Max: "95%", Layers: machine,
		Doc: "with overcommit: past this share of the machine's memory, it takes no new boxes, reclaims guest memory, sleeps idle boxes, then moves working ones"},
	{Path: "machine.memory_critical", Kind: Percent, Default: "90%", Min: "60%", Max: "98%", Layers: machine,
		Doc: "with overcommit: past this, with nowhere to move, the least recently active working box sleeps and you're notified"},
	{Path: "machine.pressure_stall", Kind: Duration, Default: "50ms", Min: "10ms", Max: "1s", Internal: true, Layers: machine,
		Doc: "with overcommit: when tasks on the machine stall on memory this long within a second, it handles pressure at once instead of at the next check"},
	{Path: "machine.peak_window", Kind: Duration, Default: "1h", Min: "5m", Max: "7d", Layers: machine,
		Doc: "with overcommit: a box counts at its highest measured memory use over this window"},
	{Path: "machine.disk_reserve", Kind: Percent, Default: "10%", Min: "0%", Max: "50%", Layers: machine,
		Doc: "free disk below which the machine takes no new boxes; below half of it, running boxes are paused until it is back above it"},
	{Path: "machine.sandbox_start", Kind: Size, Default: "1G", Min: "128M", Max: "64G", Layers: machine,
		Doc: "on a gVisor machine, where boxes are admitted by the memory they use, what a starting box counts for until its use shows"},
	{Path: "machine.max_boxes", Kind: Int, Default: int64(0), Min: "0", Max: "10000", Layers: machine,
		Doc: "most awake boxes on the machine; 0 means only its memory, CPUs, and disk limit it"},
	{Path: "machine.run_boxes", Kind: Bool, Default: true, Layers: machine,
		Doc: "false makes a machine coordinate only: no new boxes are placed or moved there, and doctor skips its box checks"},
	{Path: "placement.order", Kind: Enum, Enum: []string{"fill", "spread"}, Default: "fill", Layers: machine,
		Doc: "among machines a new box fits: fill the fullest, keeping others free, or spread to the emptiest"},
	{Path: "placement.move_queued_after", Kind: Duration, Default: "10m", Min: "0s", Max: "7d", Layers: machine,
		Doc: "a box waking on a machine at machine.max_boxes moves to another of its class with room after this; 0s keeps it queued"},
	{Path: "machine.build_cache", Kind: Size, Default: "20G", Min: "1G", Max: "16T", Layers: machine,
		Doc: "disk the image builder keeps for cached layers"},
	{Path: "machine.registry_mirrors", Kind: List, Layers: machine,
		Doc: "Docker Hub mirror hosts tried before Docker Hub; empty uses Docker Hub directly"},
	{Path: "machine.address", Kind: String, Layers: machine,
		Doc: "the address other machines dial when this machine leads (default: the SSH host the CLI reaches it by)"},
	{Path: "machine.link_port", Kind: Int, Default: int64(7443), Min: "1", Max: "65535", Restart: true, Layers: machine,
		Doc: "the worker link's port on the lead; open only once a second machine is added"},
	{Path: "api.listen", Kind: String, Restart: true, Layers: machine,
		Doc: "HTTP/JSON API, Web Console, and MCP listen address, like 127.0.0.1:7420 (empty disables the HTTP API); an address one machine has goes in its own config (--on)"},
	{Path: "api.preview_listen", Kind: String, Restart: true, Layers: machine,
		Doc: "listen address for box port previews, their own origin so a previewed app can't act as you in the console; empty: the port after api.listen"},
	{Path: "api.preview_ports", Kind: String, Default: "7500-7999", Layers: machine, Check: checkPortRange,
		Doc: "ports previews take, one for each box port previewed, unless reached on a loopback address: open them in a firewall or proxy along with the preview listener"},
	{Path: "api.hosts", Kind: List, Layers: machine,
		Doc: "names the HTTP API, console and previews answer to, like homelab.tailnet.ts.net; IP addresses and localhost always work, and other names are refused so a DNS-rebinding page can't reach them"},
	{Path: "api.tailscale_allow", Kind: List, Layers: machine, Check: checkTailscaleAllow,
		Doc: "Tailscale logins (you@example.com) and tags (tag:ops) let in over the tailnet: an allowed caller opens the console with no sign-in, anyone else is refused even with a token; empty: off, tokens and sessions only"},
	{Path: "api.web", Kind: Bool, Default: true, Layers: machine,
		Doc: "serve the embedded Hutch Web Console on api.listen"},
	{Path: "machines.heartbeat", Kind: Duration, Default: "10s", Min: "1s", Max: "5m", Internal: true, Restart: true, Layers: machine,
		Doc: "keepalive on each worker link"},
	{Path: "machines.unreachable_after", Kind: Duration, Default: "30s", Min: "5s", Max: "1h", Internal: true, Restart: true, Layers: machine,
		Doc: "a silent worker gets no new boxes or wakes after this"},
	{Path: "machines.reconnect_max", Kind: Duration, Default: "30s", Min: "1s", Max: "1h", Internal: true, Layers: machine,
		Doc: "longest wait between a worker's reconnect attempts"},
	{Path: "machines.lost_notify_after", Kind: Duration, Default: "5m", Min: "10s", Max: "7d", Layers: machine,
		Doc: "you're notified, with hutch machine rm --lost, when a worker stays unreachable this long; its boxes are never restored elsewhere without that"},
	{Path: "machines.handover_timeout", Kind: Duration, Default: "1m", Min: "5s", Max: "1h", Layers: machine,
		Doc: "how long a planned handover (hutch machine lead) waits for changes under way before it's called off"},
	{Path: "machines.lead_check", Kind: Duration, Default: "30s", Min: "5s", Max: "1h", Internal: true, Layers: machine,
		Doc: "how often the lead, and a worker without one, read the lead record in the bucket"},
	{Path: "machines.enroll_ttl", Kind: Duration, Default: "15m", Min: "1m", Max: "24h", Layers: machine,
		Doc: "how long a hutch machine add token stays valid"},
	{Path: "idle.check_interval", Kind: Duration, Default: "15s", Min: "1s", Max: "5m", Internal: true, Layers: machine,
		Doc: "how often the machine checks boxes for activity"},
	{Path: "threads.check_interval", Kind: Duration, Default: "1s", Min: "250ms", Max: "1m", Internal: true, Layers: machine,
		Doc: "how often the machine reads awake boxes' thread states, between fuller checks"},
	{Path: "ports.wake_wait", Kind: Duration, Default: "30s", Min: "1s", Max: "10m", Internal: true, Layers: machine,
		Doc: "how long a connection to a sleeping box's port waits for it to wake"},
	{Path: "ports.parked_max", Kind: Int, Default: int64(100), Min: "1", Max: "100000", Internal: true, Layers: machine,
		Doc: "connections waiting for boxes to wake, at most, on a machine"},
	{Path: "doctor.cleanup_timeout", Kind: Duration, Default: "1m", Min: "5s", Max: "1h", Internal: true, Layers: machine,
		Doc: "how long doctor --template may take to remove each of its test boxes"},
	{Path: "doctor.fingerprint_timeout", Kind: Duration, Default: "5m", Min: "10s", Max: "1h", Internal: true, Layers: machine,
		Doc: "how long doctor --template may take to fingerprint a test build"},
	{Path: "doctor.mcp_timeout", Kind: Duration, Default: "5m", Min: "10s", Max: "1h", Internal: true, Layers: machine,
		Doc: "how long doctor --template may take to check every MCP server"},
	{Path: "mcp.start_timeout", Kind: Duration, Default: "1m", Min: "1s", Max: "30m", Layers: machineUser,
		Doc: "how long one MCP server may take to start and answer doctor's check (npx downloads count)"},
	{Path: "keys.refresh_timeout", Kind: Duration, Default: "1m", Min: "5s", Max: "10m", Internal: true, Layers: machine,
		Doc: "how long a login refresh upstream, and storing its result, may take; it carries on when the box stops waiting"},
	{Path: "keys.placeholders_kept", Kind: Int, Default: int64(20), Min: "1", Max: "1000", Internal: true, Layers: machine,
		Doc: "a refreshed JWT's newest placeholders that stay valid; older ones go, as boxes are written the newest when they wake"},
	{Path: "keys.refresh_reuse", Kind: Duration, Default: "1m", Min: "0s", Max: "1h", Internal: true, Layers: machine,
		Doc: "a box's login refresh this soon after another box's is answered with that one, not refreshed again"},
	{Path: "keys.identity_renew", Kind: Duration, Default: "1m", Min: "0s", Max: "4m", Internal: true, Layers: machine,
		Doc: "a box's identity token from the lead is renewed this long before it expires (it lasts five minutes)"},
	{Path: "keys.identity_hosts", Kind: List, Layers: user,
		Doc: "exact HTTPS hosts that receive X-Hutch-Identity, a signed five-minute JWT naming the calling box and environment"},
	{Path: "threads.echo_window", Kind: Duration, Default: "1s", Min: "0s", Max: "1m", Internal: true, Layers: machine,
		Doc: "output this soon after you type in a thread is your typing echoed, not the thread working"},
	{Path: "threads.working_window", Kind: Duration, Default: "5s", Min: "1s", Max: "10m", Internal: true, Layers: machine,
		Doc: "a thread with output this recent counts as working"},
	{Path: "threads.redraw_window", Kind: Duration, Default: "2s", Min: "0s", Max: "1m", Internal: true, Layers: machine,
		Doc: "output this soon after a terminal attaches to a box is its apps redrawing, not work"},

	{Path: "checkpoint.first_after", Kind: Duration, Default: "2m", Min: "30s", Max: "24h", Layers: machine,
		Doc: "a new box takes its first checkpoint after this long active, so it soon has a save to recover from"},
	{Path: "checkpoint.interval", Kind: Duration, Default: "15m", Min: "1m", Max: "24h", Layers: machine,
		Doc: "awake, active boxes are backed up to the bucket this often: the most work losing the machine loses"},
	{Path: "archive_after", Kind: Duration, Default: "30d", Min: "1d", Max: "3650d", Layers: user,
		Doc: "a box asleep this long drops its memory and keeps its disk; waking it is a cold boot"},
	{Path: "machine.chunk_cache", Kind: Percent, Default: "30%", Min: "0%", Max: "90%", Layers: machine,
		Doc: "share of the machine's disk for chunks downloaded from the bucket"},
	{Path: "retention.box_checkpoints", Kind: Int, Default: int64(3), Min: "1", Max: "100", Layers: machine,
		Doc: "backups kept in the bucket per box"},
	{Path: "backup.interval", Kind: Duration, Default: "1m", Min: "10s", Max: "1h", Layers: machine,
		Doc: "how often the machine backs up its database to the bucket, when it changed"},
	{Path: "backup.warn_after", Kind: Duration, Default: "5m", Min: "1m", Max: "24h", Layers: machine,
		Doc: "you are notified when the bucket has taken no write for this long, and hutch doctor warns when changes have waited this long for a backup"},
	{Path: "retention.box_heads", Kind: Duration, Default: "30d", Min: "1d", Max: "3650d", Layers: machine,
		Doc: "on a bucket with Object Lock, how long each box backup's head stays locked, so nobody can roll the box back by deleting its newest backups"},
	{Path: "retention.backups", Kind: Duration, Default: "30d", Min: "1d", Max: "3650d", Layers: machine,
		Doc: "backups of the machine's database are kept this long: all from the last hour, then one per hour for a day, then one per day"},
	{Path: "gc.interval", Kind: Duration, Default: "24h", Min: "1h", Max: "30d", Layers: machine,
		Doc: "how often the machine deletes bucket chunks nothing uses"},
	{Path: "limits.awake_boxes", Kind: Int, Default: int64(8), Min: "0", Max: "10000", Layers: machineUser,
		Doc: "boxes awake at once; past it, boxes queue (the machine's value caps yours)"},
	{Path: "limits.box_max_awake", Kind: Duration, Default: "8h", Min: "1m", Max: "365d", Layers: machineUser,
		Doc: "a box awake this long without a break is put to sleep, even mid-task (the machine's value caps yours)"},
	{Path: "schedules.*.cron", Kind: Cron, Layers: user,
		Doc: "when the lead starts this scheduled task: a five-field cron expression (minute hour day-of-month month day-of-week) or a macro like @daily, in the lead's local time"},
	{Path: "schedules.*.environment", Kind: String, Layers: user,
		Doc: "the environment a scheduled task's box starts from, as hutch env lists it, like github.com/me/repo"},
	{Path: "schedules.*.agent", Kind: String, Layers: user,
		Doc: "the agent a scheduled task runs (default: the default agent of the environment's credential profile)"},
	{Path: "schedules.*.prompt", Kind: String, Layers: user,
		Doc: "what a scheduled task's agent is asked to do"},
	{Path: "notify.command", Kind: String, Layers: user,
		Doc: "command the machine runs on events, with HUTCH_EVENT, HUTCH_BOX, HUTCH_TITLE, HUTCH_MESSAGE set"},

	{Path: "gc.grace", Kind: Duration, Default: "24h", Min: "1h", Max: "30d", Internal: true, Layers: machine,
		Doc: "chunks younger than this are never deleted, so a sweep can't race an upload"},
}

// Sections group the settings, in the order the reference and the console list
// them. A setting is in the one with its longest matching prefix.
var Sections = []struct {
	Title, Intro string // Intro is the reference's, in Markdown
	prefixes     []string
}{
	{"Boxes", "Each box's size, and when it sleeps. The server applies these however a box is made; a copy keeps its source's size and idle settings (see [where settings apply](../configuration.md#where-they-apply)).", []string{"default_agent", "agents", "models", "size", "disk", "idle_timeout", "idle", "base", "limits"}},
	{"Access", "What boxes may use. An environment can only request these: see [grants](../configuration.md#grants).", []string{"autonomy", "credentials", "network", "mcp_hosts", "mcp_headers", "keys"}},
	{"Verification", "What happens when an agent finishes a turn: the recipe's `verify.sh`, then the checks of its branch's pull request.", []string{"verify"}},
	{"Scheduled tasks", "Tasks the lead starts on a schedule; see [scheduled tasks](../configuration.md#scheduled-tasks).", []string{"schedules"}},
	{"Templates", "", []string{"template", "image", "desktop", "retention.template_versions"}},
	{"The machine", "Memory, disk, and placement on each machine.", []string{"machine", "placement"}},
	{"HTTP API", "Control plane HTTP/JSON API and MCP server.", []string{"api"}},
	{"Several machines", "", []string{"machines"}},
	{"Backups", "", []string{"checkpoint", "archive_after", "backup", "retention", "gc"}},
	{"Activity and ports", "How Hutch tells a working box or terminal from an idle one, and waits for wakes.", []string{"threads", "ports"}},
	{"Doctor and MCP checks", "", []string{"doctor", "mcp"}},
	{"Notifications", "", []string{"notify"}},
	{"Grants", "Written by Hutch when you grant an environment more than your own settings; see [grants](../configuration.md#grants).", []string{"grants"}},
}

// Section is the index in Sections of the one k is in.
func (k *Key) Section() int { return k.section }

func sectionOf(path string) int {
	best, bestLen := -1, 0
	for i, s := range Sections {
		for _, p := range s.prefixes {
			if (path == p || strings.HasPrefix(path, p+".")) && len(p) > bestLen {
				best, bestLen = i, len(p)
			}
		}
	}
	if best < 0 {
		panic("config: no section for " + path)
	}
	return best
}

var (
	exactKeys    map[string]*Key
	wildcardKeys []*Key
)

func init() {
	for _, k := range Keys {
		if !k.Request {
			continue
		}
		Keys = append(Keys, &Key{Path: "grants.*." + k.Path, Kind: k.Kind, Enum: k.Enum, Layers: user,
			Doc: "granted to this environment: " + k.Doc})
	}
	exactKeys = make(map[string]*Key, len(Keys))
	for _, k := range Keys {
		if k.Default != nil {
			v, err := k.Parse(k.Default)
			if err != nil {
				panic(fmt.Sprintf("config: default of %s: %v", k.Path, err))
			}
			k.defaultParsed = v
		}
		k.segs = strings.Split(k.Path, ".")
		k.section = sectionOf(k.Path)
		if slices.Contains(k.segs, "*") {
			wildcardKeys = append(wildcardKeys, k)
		} else {
			exactKeys[k.Path] = k
		}
	}
}

func Lookup(path []string) *Key {
	if len(path) == 1 {
		if k, ok := exactKeys[path[0]]; ok && len(k.segs) == 1 {
			return k
		}
	} else if len(path) > 1 {
		if k, ok := exactKeys[strings.Join(path, ".")]; ok && len(k.segs) == len(path) {
			return k
		}
	}
	for _, k := range wildcardKeys {
		if len(k.segs) != len(path) {
			continue
		}
		match := true
		for i, s := range k.segs {
			if s != "*" && s != path[i] {
				match = false
				break
			}
		}
		if match {
			return k
		}
	}
	return nil
}

func (k *Key) allowed(l Layer) bool { return slices.Contains(k.Layers, l) }

// PerMachine reports whether a machine-layer key can differ between machines
// (hutch config set --on): machine.* keys, and the HTTP API's addresses and
// names, which are one machine's and move with the lead otherwise.
func PerMachine(path string) bool {
	switch path {
	case "api.listen", "api.preview_listen", "api.preview_ports", "api.hosts":
		return true
	}
	return strings.HasPrefix(path, "machine.")
}

func (k *Key) Parse(raw any) (any, error) {
	v, err := k.parse(raw)
	if err != nil {
		return nil, err
	}
	if k.Min != "" && k.compare(v, k.Min) < 0 {
		return nil, fmt.Errorf("below the minimum %s", k.Min)
	}
	if k.Max != "" && k.compare(v, k.Max) > 0 {
		return nil, fmt.Errorf("above the maximum %s", k.Max)
	}
	if k.Check != nil {
		if err := k.Check(v); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// PortRange reads a range of ports like 7500-7999.
func PortRange(s string) (lo, hi int, err error) {
	a, b, _ := strings.Cut(s, "-")
	lo, aerr := strconv.Atoi(a)
	hi, berr := strconv.Atoi(b)
	if aerr != nil || berr != nil || lo < 1 || hi > 65535 || lo > hi {
		return 0, 0, fmt.Errorf("%q isn't a range of ports, like 7500-7999", s)
	}
	return lo, hi, nil
}

func checkPortRange(v any) error {
	_, _, err := PortRange(v.(string))
	return err
}

// checkTailscaleAllow vets api.tailscale_allow: each entry is a login, with no
// spaces, or tag:<name>, a tag as Tailscale writes them.
func checkTailscaleAllow(v any) error {
	for _, e := range v.([]string) {
		if tag, ok := strings.CutPrefix(e, "tag:"); ok {
			if !validTag(tag) {
				return fmt.Errorf("%q isn't a Tailscale tag: want tag: then a letter, then letters, digits or dashes", e)
			}
			continue
		}
		if e == "" || strings.ContainsAny(e, " \t\r\n,") {
			return fmt.Errorf("%q isn't a Tailscale login, like you@example.com, or a tag, like tag:ops", e)
		}
	}
	return nil
}

func validTag(s string) bool {
	if s == "" || !(s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z') {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// kind is how a Kind's values are read: parse checks a TOML-decoded value and
// returns its parsed form; fromString turns a command-line value into the raw
// form a TOML file would hold.
type kind struct {
	name       string
	parse      func(k *Key, raw any) (any, error)
	fromString func(s string) (any, error)
}

// kinds drives every Kind; a Kind missing here panics on first use.
var kinds = [...]kind{
	String: {name: "string", parse: parseString, fromString: rawString},
	Bool: {
		name: "bool",
		parse: func(_ *Key, raw any) (any, error) {
			if b, ok := raw.(bool); ok {
				return b, nil
			}
			return nil, fmt.Errorf("want true or false, got %s", Display(raw))
		},
		fromString: func(s string) (any, error) { return strconv.ParseBool(s) },
	},
	Int: {
		name: "int",
		parse: func(_ *Key, raw any) (any, error) {
			if n, ok := raw.(int64); ok {
				return n, nil
			}
			return nil, fmt.Errorf("want a whole number, got %s", Display(raw))
		},
		fromString: func(s string) (any, error) { return strconv.ParseInt(s, 10, 64) },
	},
	Duration: {name: "duration", parse: stringThen(func(s string) (any, error) { return ParseDuration(s) }), fromString: rawString},
	Size:     {name: "size", parse: stringThen(func(s string) (any, error) { return ParseSize(s) }), fromString: rawString},
	Percent:  {name: "percent", parse: stringThen(func(s string) (any, error) { return parsePercent(s) }), fromString: rawString},
	Enum: {
		name: "enum",
		parse: func(k *Key, raw any) (any, error) {
			s, err := parseString(k, raw)
			if err != nil {
				return nil, err
			}
			if !slices.Contains(k.Enum, s.(string)) {
				return nil, fmt.Errorf("want one of %s, got %q", strings.Join(k.Enum, ", "), s)
			}
			return s, nil
		},
		fromString: rawString,
	},
	List: {
		name: "list",
		parse: func(_ *Key, raw any) (any, error) {
			items, ok := raw.([]any)
			if !ok {
				return nil, fmt.Errorf("want a list of strings, got %s", Display(raw))
			}
			out := make([]string, len(items))
			for i, it := range items {
				s, ok := it.(string)
				if !ok {
					return nil, fmt.Errorf("want a list of strings, got %s", Display(raw))
				}
				out[i] = s
			}
			return out, nil
		},
		// Lists are comma-separated, or written as TOML arrays.
		fromString: func(s string) (any, error) {
			if t := strings.TrimSpace(s); strings.HasPrefix(t, "[") {
				var m map[string]any
				if _, err := toml.Decode("v = "+t, &m); err != nil {
					return nil, fmt.Errorf("invalid list %s", t)
				}
				return m["v"], nil
			}
			items := []any{}
			for _, it := range strings.Split(s, ",") {
				if it = strings.TrimSpace(it); it != "" {
					items = append(items, it)
				}
			}
			return items, nil
		},
	},
	// Cron is kept as written, once it parses.
	Cron: {name: "cron", parse: stringThen(func(s string) (any, error) {
		if _, err := cron.Parse(s); err != nil {
			return nil, err
		}
		return s, nil
	}), fromString: rawString},
	Float: {
		name: "float",
		parse: func(_ *Key, raw any) (any, error) {
			switch n := raw.(type) {
			case float64:
				if !math.IsNaN(n) && !math.IsInf(n, 0) {
					return n, nil
				}
			case int64:
				return float64(n), nil
			case string:
				if f, err := strconv.ParseFloat(n, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
					return f, nil
				}
			}
			return nil, fmt.Errorf("want a finite number, got %s", Display(raw))
		},
		fromString: func(s string) (any, error) { return strconv.ParseFloat(s, 64) },
	},
}

func parseString(_ *Key, raw any) (any, error) {
	s, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("want a string, got %s", Display(raw))
	}
	return s, nil
}

func stringThen(fn func(string) (any, error)) func(*Key, any) (any, error) {
	return func(k *Key, raw any) (any, error) {
		s, err := parseString(k, raw)
		if err != nil {
			return nil, err
		}
		return fn(s.(string))
	}
}

func rawString(s string) (any, error) { return s, nil }

func (k *Key) parse(raw any) (any, error) { return kinds[k.Kind].parse(k, raw) }

func (k *Key) compare(v any, bound string) int {
	var b any
	if k.Kind == Int {
		n, _ := strconv.ParseInt(bound, 10, 64)
		b = n
	} else {
		b, _ = k.parse(bound)
	}
	switch v := v.(type) {
	case int64:
		return cmp(v, b.(int64))
	case time.Duration:
		return cmp(v, b.(time.Duration))
	case float64:
		return cmp(v, b.(float64))
	}
	return 0
}

func cmp[T int64 | time.Duration | float64](a, b T) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// TypeName is k's Kind as the API names it.
func (k *Key) TypeName() string { return kinds[k.Kind].name }

// FromString turns a command-line value into the raw form a TOML file would hold.
// Lists are comma-separated, or written as TOML arrays.
func (k *Key) FromString(s string) (any, error) { return kinds[k.Kind].fromString(s) }

var units = []struct {
	suffix string
	d      time.Duration
}{
	{"mo", 30 * 24 * time.Hour}, {"ms", time.Millisecond}, {"s", time.Second}, {"m", time.Minute},
	{"h", time.Hour}, {"d", 24 * time.Hour}, {"w", 7 * 24 * time.Hour},
}

// ParseDuration reads durations like "90s", "10m", "1h30m", "30d", "13mo".
func ParseDuration(s string) (time.Duration, error) {
	in := s
	var total time.Duration
	for s != "" {
		i := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == 0 {
			return 0, fmt.Errorf("invalid duration %q", in)
		}
		n, err := strconv.ParseInt(s[:i], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: overflow", in)
		}
		s = s[i:]
		found := false
		for _, u := range units {
			if strings.HasPrefix(s, u.suffix) {
				if n > math.MaxInt64/int64(u.d) {
					return 0, fmt.Errorf("invalid duration %q: overflow", in)
				}
				part := time.Duration(n) * u.d
				if total > math.MaxInt64-part {
					return 0, fmt.Errorf("invalid duration %q: overflow", in)
				}
				total += part
				s = s[len(u.suffix):]
				found = true
				break
			}
		}
		if !found {
			return 0, fmt.Errorf("invalid duration %q (use s, m, h, d, w, mo)", in)
		}
	}
	if in == "" {
		return 0, fmt.Errorf("empty duration")
	}
	return total, nil
}

// ParseSize reads sizes like "512M", "8G", "1T" (powers of 1024) and returns bytes.
func ParseSize(s string) (int64, error) {
	mult := map[byte]float64{'K': 1 << 10, 'M': 1 << 20, 'G': 1 << 30, 'T': 1 << 40}
	t := strings.TrimSuffix(strings.ToUpper(s), "B")
	if t == "" {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	m, ok := mult[t[len(t)-1]]
	if !ok {
		return 0, fmt.Errorf("invalid size %q (use K, M, G, T)", s)
	}
	n, err := strconv.ParseFloat(t[:len(t)-1], 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	bytes := math.Round(n * m)
	if math.IsNaN(bytes) || math.IsInf(bytes, 0) || bytes < 0 || bytes >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("size %q overflows", s)
	}
	return int64(bytes), nil
}

func parsePercent(s string) (float64, error) {
	n, err := strconv.ParseFloat(strings.TrimSuffix(s, "%"), 64)
	if err != nil || !strings.HasSuffix(s, "%") || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, fmt.Errorf("invalid percentage %q (like 5%%)", s)
	}
	return n, nil
}

func Display(raw any) string {
	switch v := raw.(type) {
	case nil:
		return "(unset)"
	case string:
		return v
	case []any:
		items := make([]string, len(v))
		for i, it := range v {
			items[i] = Display(it)
		}
		return "[" + strings.Join(items, ", ") + "]"
	}
	return fmt.Sprint(raw)
}

func literal(raw any) string {
	switch v := raw.(type) {
	case string:
		return quote(v)
	case []any:
		items := make([]string, len(v))
		for i, it := range v {
			items[i] = literal(it)
		}
		return "[" + strings.Join(items, ", ") + "]"
	}
	return fmt.Sprint(raw)
}

func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "\\u%04X", r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
