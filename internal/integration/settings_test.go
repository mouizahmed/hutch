//go:build runtime && linux

package integration

// Each setting an environment or a user may set, checked by its effect for
// every way of making a box it applies to.

import (
	"context"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/config"
)

// settingChecks says where each setting of an environment or user is checked,
// or why it isn't. A new setting fails TestSettingsCovered until it is here.
var settingChecks = map[string]string{
	"agents":                 "TestBuildSettings",
	"autonomy":               "TestEnvironmentSettings, TestUserSettings",
	"base":                   "TestEnvironmentSettings",
	"credentials":            "TestContract, TestUserSettings",
	"default_agent":          "TestEnvironmentSettings",
	"disk.size":              "TestEnvironmentSettings",
	"idle.cpu_threshold":     "TestIdleAndLifetime",
	"idle_timeout":           "TestIdleAndLifetime",
	"image":                  "TestBuildSettings",
	"network.allow":          "TestEnvironmentSettings",
	"network.domains":        "TestContract",
	"network.egress":         "TestContract, TestUserSettings, TestBuildSettings",
	"size.cpu":               "TestContract, TestEnvironmentSettings",
	"size.memory":            "TestContract, TestEnvironmentSettings",
	"template.build_timeout": "TestBuildSettings",

	"template.quiet_timeout":  "untested: how long a publish waits for services that never settle; no box differs",
	"verify.attempts":         "untested: acts on an agent's finished turn, which needs a real agent",
	"verify.ci":               "untested: needs a pull request and a GitHub login",
	"verify.ci_timeout":       "untested: needs a pull request and a GitHub login",
	"verify.timeout":          "untested: acts on an agent's finished turn, which needs a real agent",
	"machine":                 "not a box's setting: the computer's SSH target",
	"mcp.start_timeout":       "not a box's setting: how long doctor waits for an MCP server",
	"keys.identity_hosts":     "untested: needs an outside HTTPS host that records headers",
	"archive_after":           "untested: a day at least; TestContract archives by hand for its cold boot",
	"limits.awake_boxes":      "untested: a limit on the lead, not something a box has",
	"limits.box_max_awake":    "untested: a minute at least of constant work before the lead sleeps a box; no way of making one differs",
	"notify.command":          "not a box's setting: what the lead runs on events",
	"schedules.*.cron":        "TestContract (template/schedule)",
	"schedules.*.environment": "TestContract (template/schedule)",
	"schedules.*.agent":       "untested: which agent a scheduled box starts",
	"schedules.*.prompt":      "TestContract (template/schedule)",
	"mcp_hosts.*":             "untested: where a local MCP server's keys are swapped in, which a box's making doesn't change",
	"mcp_headers.*":           "untested: where a local MCP server's keys are swapped in, which a box's making doesn't change",
}

func TestSettingsCovered(t *testing.T) {
	var seen []string
	for _, k := range config.Keys {
		if !slices.Contains(k.Layers, config.User) && !slices.Contains(k.Layers, config.Environment) || strings.HasPrefix(k.Path, "grants.") {
			continue
		}
		seen = append(seen, k.Path)
		if settingChecks[k.Path] == "" {
			t.Errorf("setting %s has no check: add one and name it in settingChecks", k.Path)
		}
	}
	for path := range settingChecks {
		if !slices.Contains(seen, path) {
			t.Errorf("settingChecks names %s, which isn't a setting", path)
		}
	}
}

// listener serves on a private address that isn't the machine's own, in a
// network namespace of its own, which a box reaches only when network.allow
// names it.
func listener(t *testing.T) string {
	t.Helper()
	const ns, addr = "hutch-suite", "10.231.0.2"
	remote(t, "sh", "-c", quoteRemote("ip netns add "+ns+" && ip link add hsuite0 type veth peer name hsuite1 netns "+ns+
		" && ip addr add 10.231.0.1/24 dev hsuite0 && ip link set hsuite0 up && ip -n "+ns+" addr add "+addr+"/24 dev hsuite1 && ip -n "+ns+" link set hsuite1 up && ip -n "+ns+" route add default via 10.231.0.1"+
		" && systemd-run --quiet --unit "+ns+" --collect ip netns exec "+ns+" python3 -m http.server 18555 --bind "+addr+" --directory /tmp"))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "ssh", os.Getenv("HUTCH_MACHINE"), "sudo sh -c 'systemctl stop "+ns+"; ip netns del "+ns+"'").CombinedOutput()
		if err != nil {
			t.Errorf("remove the listener: %v: %s", err, out)
		}
	})
	// Python looks its address up before it listens, which takes a while.
	remote(t, "curl", "-s", "-o", "/dev/null", "--retry", "50", "--retry-delay", "1", "--retry-max-time", "55", "--retry-all-errors", "--connect-timeout", "2", "-m", "5", "http://"+net.JoinHostPort(addr, "18555")+"/")
	return net.JoinHostPort(addr, "18555")
}

func TestEnvironmentSettings(t *testing.T) {
	s := newSuite(t)
	j := s.judge("settings")
	setConfig(t, "user", `agents = ["claude", "codex"]`)
	target := listener(t)
	e := s.environment("settings", map[string]string{
		"hutch.toml": fmt.Sprintf("default_agent = \"codex\"\nautonomy = \"ask\"\nbase = \"test\"\n[size]\ncpu = 2\nmemory = \"1G\"\n[disk]\nsize = \"9G\"\n[network]\nallow = [%q]\n", target),
	})
	// The user grants what the environment asks for.
	setConfig(t, "user", fmt.Sprintf("grants.%q.network.allow = [%q]\ngrants.%q.network.allow = [%q]", e.ID, target, suiteRepo, target))
	e.mustPublish("")
	testBranch, _, _ := strings.Cut(remoteRef(t, "refs/heads/test"), "\t")
	reach := func(id string) (string, error) {
		return sh(id, fmt.Sprintf("curl --noproxy '*' -s -o /dev/null -w '%%{http_code}' -m 5 http://%s/ || true", target))
	}

	check := func(way, id string, names ...string) {
		for _, name := range names {
			var err error
			switch name {
			case "size":
				var out string
				if out, err = sh(id, `echo "$(nproc) $(df -BG --output=size / | tail -n 1 | tr -dc 0-9)"`); err == nil && out != "2 9" && out != "2 8" {
					err = errorf("has %q vCPUs and GB of disk, want 2 and 9", out)
				}
			case "base":
				var head string
				if head, err = sh(id, "git -C /workspace rev-parse HEAD"); err == nil && head != testBranch {
					err = errorf("starts at %.12s, want branch test at %.12s", head, testBranch)
				}
			case "network.allow":
				var code string
				if code, err = reach(id); err == nil && code != "200" {
					err = errorf("the allowed target answers %q", code)
				}
			case "default_agent", "autonomy":
				var log string
				if log, err = s.agentStarts(id); err != nil {
					break
				}
				for line := range strings.SplitSeq(log, "\n") {
					if name == "default_agent" && !strings.HasPrefix(line, "codex") {
						err = errorf("an agent started as %q, want codex", line)
					}
					if name == "autonomy" && strings.Contains(line, "--dangerously") {
						err = errorf("an agent runs without asking: %q", line)
					}
				}
			}
			j.report(t, way+"/"+name, err)
		}
	}
	id := func(way string) string {
		name := "set-" + strings.ReplaceAll(way, "/", "-") + "-" + s.nonce
		cleanupBox(t, name)
		return name
	}
	terminal := func(box string) error { return s.v1("POST", "/v1/boxes/"+box+"/threads", map[string]any{}, nil) }
	made := map[string]string{}
	create := func(way string, make func(box string) error) string {
		box := id(way)
		err := make(box)
		j.report(t, way+"/create", err)
		if err != nil {
			return ""
		}
		made[way] = box
		return box
	}
	all := []string{"size", "base", "network.allow", "default_agent", "autonomy"}
	for _, y := range []struct {
		way  string
		make func(box string) error
	}{
		{"template/v1", func(box string) error {
			if err := s.v1("POST", "/v1/boxes", map[string]any{"id": box, "environment": e.ID}, nil); err != nil {
				return err
			}
			return terminal(box)
		}},
		{"template/cli", func(box string) error {
			_, err := s.cli("new", "--env", e.Slug, "--name", box)
			return err
		}},
		{"template/mcp", func(box string) error {
			return s.tool("hutch_create_box", map[string]any{"id": box, "environment": e.Slug, "thread": map[string]any{}})
		}},
	} {
		if box := create(y.way, y.make); box != "" {
			check(y.way, box, all...)
		}
	}
	// A copy keeps its source's size, disk and allowed targets; the source is
	// the CLI's box, which has them.
	if source := made["template/cli"]; source != "" {
		s.must("POST", "/v1/boxes/"+source+"/snapshot", nil, nil)
		copies := map[string]func(box string) error{
			"fork/v1": func(box string) error {
				return s.v1("POST", "/v1/boxes/"+source+"/fork", map[string]any{"name": box}, nil)
			},
			"fork/cli": func(box string) error { _, err := s.cli("fork", source, "--name", box); return err },
			"fork/mcp": func(box string) error {
				return s.tool("hutch_fork_box", map[string]any{"box": source, "name": box})
			},
			"from/v1": func(box string) error {
				return s.v1("POST", "/v1/boxes", map[string]any{"id": box, "from": source}, nil)
			},
			"from/cli": func(box string) error {
				_, err := s.cli("new", "--from", source, "--name", box, "--cmd", "sleep 600")
				return err
			},
		}
		for _, way := range slices.Sorted(maps.Keys(copies)) {
			make := copies[way]
			if box := create(way, make); box != "" {
				check(way, box, "size", "network.allow", "default_agent", "autonomy")
				removeBox(t, box)
			}
		}
		works := map[string]func(box string) error{
			"work/v1": func(box string) error {
				return s.v1("POST", "/v1/boxes", map[string]any{"id": box, "from_box": source}, nil)
			},
			"work/cli": func(box string) error {
				_, err := s.cli("new", "--from-box", source, "--name", box, "--cmd", "sleep 600")
				return err
			},
		}
		for _, way := range slices.Sorted(maps.Keys(works)) {
			make := works[way]
			if box := create(way, make); box != "" {
				check(way, box, "size", "network.allow", "default_agent", "autonomy")
				removeBox(t, box)
			}
		}
	}
	// Control: a box that no setting allows the target can't reach it.
	control := id("control")
	s.must("POST", "/v1/boxes", map[string]any{"id": control, "image": "base", "vcpus": 1, "mem_mib": 1024}, nil)
	if code, err := reach(control); err != nil || code == "200" {
		t.Errorf("an unallowed box reaches the private target (%q, %v): network.allow can't be judged", code, err)
	}
	j.finish(t)
}

// agentStarts starts an agent in box every way there is (a terminal from the
// API and from the CLI, a headless run from each) and returns how the stub
// agents in it were started.
func (s *suite) agentStarts(box string) (string, error) {
	if err := s.v1("POST", "/v1/boxes/"+box+"/threads", map[string]any{}, nil); err != nil {
		return "", err
	}
	if _, err := s.cli("terminal", box); err != nil {
		return "", err
	}
	if err := s.v1("POST", "/v1/boxes/"+box+"/run", map[string]any{"prompt": "hi"}, nil); err != nil {
		return "", err
	}
	if _, err := s.cli("run", box, "hi"); err != nil {
		return "", err
	}
	return sh(box, `for i in $(seq 100); do [ "$(wc -l < "$HOME/agent.log")" -ge 4 ] && break; sleep 0.2; done; cat "$HOME/agent.log"`)
}

// remoteRef is a ref of suiteRepo as it is now.
func remoteRef(t *testing.T, ref string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", "ls-remote", "https://"+suiteRepo+".git", ref).Output()
	if err != nil || len(out) == 0 {
		t.Fatalf("git ls-remote %s: %v", ref, err)
	}
	return strings.TrimSpace(string(out))
}

// boxWays is each way of making a box from nothing but an environment or an
// image, by interface.
func (s *suite) boxWays(e *testEnv) map[string]func(box string) error {
	cli := func(args ...string) func(string) error {
		return func(box string) error {
			_, err := s.cli(append(args, "--name", box, "--cmd", "sleep 600")...)
			return err
		}
	}
	create := func(body map[string]any, over string) func(string) error {
		return func(box string) error {
			p := map[string]any{"id": box}
			for k, v := range body {
				p[k] = v
			}
			if over == "mcp" {
				return s.tool("hutch_create_box", p)
			}
			return s.v1("POST", "/v1/boxes", p, nil)
		}
	}
	return map[string]func(string) error{
		"template/v1":       create(map[string]any{"environment": e.ID}, "v1"),
		"template/cli":      cli("new", "--env", e.Slug),
		"template/mcp":      create(map[string]any{"environment": e.Slug}, "mcp"),
		"image/v1":          create(map[string]any{"image": "base", "vcpus": 1, "mem_mib": 1024}, "v1"),
		"image/cli":         cli("new", "--image", "base", "--cpus", "1", "--mem", "1024"),
		"image/mcp":         create(map[string]any{"image": "base", "vcpus": 1, "mem_mib": 1024}, "mcp"),
		"image-default/v1":  create(nil, "v1"),
		"image-default/cli": cli("new"),
		"image-default/mcp": create(nil, "mcp"),
	}
}

// Your own settings hold for every box, however it is made.
func TestUserSettings(t *testing.T) {
	s := newSuite(t)
	j := s.judge("user")
	loginLayer(t)
	setConfig(t, "user", noAgents+"\ncredentials = []")
	e := s.environment("user", map[string]string{"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n"})
	e.mustPublish("")
	// The source from_box takes work from is made before the setting is.
	source := "user-src-" + s.nonce
	cleanupBox(t, source)
	s.must("POST", "/v1/boxes", map[string]any{"id": source, "environment": e.ID}, nil)
	setConfig(t, "user", "network.egress = \"deny\"\nautonomy = \"ask\"")
	t.Cleanup(func() { removeBox(t, defaultTemplate(t)) })
	ways := s.boxWays(e)
	ways["work/v1"] = func(box string) error {
		return s.v1("POST", "/v1/boxes", map[string]any{"id": box, "from_box": source}, nil)
	}
	for _, way := range slices.Sorted(maps.Keys(ways)) {
		make := ways[way]
		box := "user-" + strings.ReplaceAll(way, "/", "-") + "-" + s.nonce
		cleanupBox(t, box)
		err := make(box)
		j.report(t, way+"/create", err)
		if err != nil {
			continue
		}
		got, err := traffic(box, netDeny)
		if err == nil && got != netDeny {
			err = errorf("its traffic is %s, want deny", got)
		}
		j.report(t, way+"/network.egress", err)
		out, err := sh(box, `grep -c hutch "$HOME/.claude.json" 2>/dev/null || true`)
		if err == nil && out != "" && out != "0" {
			err = errorf("has a login though you give boxes none")
		}
		j.report(t, way+"/credentials", err)
		// A box of an image has no agent of its own: the stub stands in.
		_, err = sh(box, `command -v claude >/dev/null || { printf '#!/bin/sh\necho "claude $*" >> "$HOME/agent.log"\ncase "$*" in *json*) exit 0;; esac\nexec sleep infinity\n' | sudo tee /usr/local/bin/claude >/dev/null && sudo chmod 755 /usr/local/bin/claude; }`)
		var log string
		if err == nil {
			log, err = s.agentStarts(box)
		}
		if err == nil && strings.Contains(log, "--dangerously") {
			err = errorf("an agent runs without asking: %q", log)
		}
		j.report(t, way+"/autonomy", err)
		removeBox(t, box)
	}
	j.finish(t)
}

// An environment can't loosen your network setting to its own list
// (HUTCH-327), and can make it stricter.
func TestRequestedNetwork(t *testing.T) {
	s := newSuite(t)
	j := s.judge("requested")
	setConfig(t, "user", `agents = ["claude"]`)
	for _, c := range []struct{ name, user, asks string }{
		{"deny-asks-allowlist", "deny", "[network]\negress = \"allowlist\"\ndomains = [\"registry.npmjs.org\", \"github.com\"]\n"},
		{"allowlist-asks-deny", "allowlist", "[network]\negress = \"deny\"\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			defer s.under(t)()
			// Built before either setting, so the build has a network.
			e := s.environment(c.name, map[string]string{"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n"})
			e.mustPublish("")
			setConfig(t, "user", fmt.Sprintf("network.egress = %q", c.user))
			e.recipe("hutch.toml", "[size]\ncpu = 1\nmemory = \"1G\"\n"+c.asks)
			all := s.boxWays(e)
			for _, way := range slices.Sorted(maps.Keys(all)) {
				make := all[way]
				if !strings.HasPrefix(way, "template/") {
					continue
				}
				box := "req-" + c.name + "-" + strings.ReplaceAll(way, "/", "-") + "-" + s.nonce
				cleanupBox(t, box)
				err := make(box)
				j.report(t, c.name+"/"+way+"/create", err)
				if err != nil {
					continue
				}
				got, err := traffic(box, netDeny)
				if err == nil && got != netDeny {
					err = errorf("you set %s, the environment asks otherwise, and the box's traffic is %s, want deny", c.user, got)
				}
				j.report(t, c.name+"/"+way+"/network.egress", err)
				removeBox(t, box)
			}
		})
	}
	j.finish(t)
}

// What an environment or a user says about how its template is built.
func TestBuildSettings(t *testing.T) {
	s := newSuite(t)
	j := s.judge("build")
	loginLayer(t)
	setConfig(t, "user", `agents = ["claude", "codex"]`)
	size := "[size]\ncpu = 1\nmemory = \"1G\"\n"
	sub := func(name string, f func(t *testing.T) error) {
		t.Run(name, func(t *testing.T) {
			defer s.under(t)()
			j.report(t, name, f(t))
		})
	}
	// From a box of e's new version, the output of script.
	inNew := func(t *testing.T, e *testEnv, script string) (string, error) {
		box := e.Slug + "-box"
		cleanupBox(t, box)
		if err := s.v1("POST", "/v1/boxes", map[string]any{"id": box, "environment": e.ID}, nil); err != nil {
			return "", err
		}
		return sh(box, script)
	}
	onlyCodex := func(out string) error {
		if !strings.Contains(out, "codex: the image has it") || strings.Contains(out, "claude: the image has it") {
			return errorf("the build didn't set up codex alone:\n%s", tail(out))
		}
		return nil
	}
	sub("agents", func(t *testing.T) error {
		out, err := s.environment("agents", map[string]string{"hutch.toml": "agents = [\"codex\"]\n" + size}).publish("")
		if err != nil {
			return err
		}
		return onlyCodex(out)
	})
	sub("user-agents", func(t *testing.T) error {
		setConfig(t, "user", `agents = ["codex"]`)
		out, err := s.environment("uagents", map[string]string{"hutch.toml": size}).publish("")
		if err != nil {
			return err
		}
		return onlyCodex(out)
	})
	// HUTCH-321: a limited environment builds, and its scripts run limited.
	for name, c := range map[string]struct{ network, want string }{
		"deny":      {"egress = \"deny\"\n", "0"},
		"allowlist": {"egress = \"allowlist\"\ndomains = [\"github.com\"]\n", "0"},
	} {
		sub("build-"+name, func(t *testing.T) error {
			e := s.environment(name, map[string]string{
				"hutch.toml": size + "[network]\n" + c.network,
				"verify.sh":  `curl -s -o /dev/null -w '%{http_code}' -m 6 http://example.com > "$HOME/in-build" || true` + "\n",
			})
			if out, err := e.publish(""); err != nil {
				return errorf("%v\n%s", err, tail(out))
			}
			got, err := inNew(t, e, `cat "$HOME/in-build"`)
			if err == nil && got == "200" {
				err = errorf("verify.sh reached example.com, though the environment's network is limited")
			}
			return err
		})
	}
	// Two published images, with and without sudo, which Hutch's own setup calls.
	for name, c := range map[string]struct{ image, check, want string }{
		"image":              {"alpine:3.22", `. /etc/os-release; echo $ID`, "alpine"},
		"image-without-sudo": {"buildpack-deps:trixie-scm", `. /etc/os-release; echo $VERSION_CODENAME`, "trixie"},
	} {
		sub(name, func(t *testing.T) error {
			setConfig(t, "user", noAgents)
			e := s.environment(name, map[string]string{"hutch.toml": "image = \"" + c.image + "\"\n" + size})
			if out, err := e.publish(""); err != nil {
				return errorf("%v\n%s", err, tail(out))
			}
			got, err := inNew(t, e, c.check)
			if err == nil && got != c.want {
				err = errorf("the box runs %q, want the image's %s", got, c.want)
			}
			return err
		})
	}
	sub("image-without-shell", func(t *testing.T) error {
		e := s.environment("shell", map[string]string{"hutch.toml": "image = \"gcr.io/distroless/static-debian12\"\n" + size})
		out, err := e.publish("")
		if err == nil || !strings.Contains(out, "has no /bin/sh") {
			return errorf("want a refusal naming /bin/sh: %v\n%s", err, tail(out))
		}
		return nil
	})
	sub("build_timeout", func(t *testing.T) error {
		e := s.environment("timeout", map[string]string{
			"hutch.toml": size + "[template]\nbuild_timeout = \"1m\"\n",
			"verify.sh":  "sleep 100\n",
		})
		if _, err := e.publish(""); err == nil {
			return errorf("a build longer than template.build_timeout passed")
		}
		return nil
	})
	sub("user-setup", func(t *testing.T) error {
		userSetup(t, `echo ran > "$HOME/user-setup.ran"`)
		e := s.environment("usersetup", map[string]string{"hutch.toml": size})
		if _, err := e.publish(""); err != nil {
			return err
		}
		got, err := inNew(t, e, `cat "$HOME/user-setup.ran"`)
		if err == nil && got != "ran" {
			err = errorf("user-setup.sh didn't run")
		}
		return err
	})
	j.finish(t)
}

// Behaviour of copies and versions that no row of the table holds.
func TestRefusals(t *testing.T) {
	s := newSuite(t)
	j := s.judge("refusals")
	setConfig(t, "user", `agents = ["claude"]`)
	e := s.environment("refusals", map[string]string{"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n"})
	e.secret(".env.local", "KEEP=1\n")
	e.secret("gone.env", "GONE=1\n")
	e.mustPublish("")
	source := "refusals-src-" + s.nonce
	cleanupBox(t, source)
	s.must("POST", "/v1/boxes", map[string]any{"id": source, "environment": e.ID}, nil)
	s.must("PATCH", "/v1/boxes/"+source+"/network", map[string]any{"egress": "deny"}, nil)
	s.must("POST", "/v1/boxes/"+source+"/snapshot", nil, nil)

	// A request that must be refused makes no box.
	refused := func(cell, path string, body map[string]any, box string) {
		cleanupBox(t, box)
		status, reply, err := s.request("POST", path, body)
		switch {
		case err != nil:
		case status < 300:
			err = errorf("answered %d: %s", status, tail(string(reply)))
		default:
			if _, lookup := s.box(box); lookup == nil {
				err = errorf("answered %d but left box %s", status, box)
			}
		}
		j.report(t, cell, err)
		removeBox(t, box)
	}
	name := func(what string) string { return what + "-" + s.nonce }
	refused("fork-size", "/v1/boxes/"+source+"/fork", map[string]any{"name": name("big"), "vcpus": 64, "mem_mib": 900000}, name("big"))
	refused("snapshot-number-fork", "/v1/snapshots/"+source+"@999/fork", map[string]any{"name": name("nf")}, name("nf"))
	refused("snapshot-number-restore", "/v1/snapshots/"+source+"@999/restore", map[string]any{"mode": "new_box", "name": name("nr")}, name("nr"))
	refused("version-copy", "/v1/boxes", map[string]any{"id": name("vc"), "from": e.Slug + "-v1"}, name("vc"))

	// Naming domains alone doesn't open a blocked source's copy.
	box := name("domains")
	cleanupBox(t, box)
	status, _, err := s.request("POST", "/v1/boxes/"+source+"/fork", map[string]any{"name": box, "domains": []string{allowedDomain}})
	if err == nil && status < 300 {
		var got string
		if got, err = traffic(box, netDeny); err == nil && got != netDeny {
			err = errorf("a blocked box's copy asked only for domains, and its traffic is %s", got)
		}
	}
	j.report(t, "fork-domains", err)
	removeBox(t, box)

	// HUTCH-314: applying config removes a removed secret.
	s.must("DELETE", "/v1/environments/"+e.ID+"/secrets/file?path=gone.env", nil, nil)
	err = s.v1("POST", "/v1/environments/"+e.ID+"/apply-config", map[string]any{"boxes": []string{source}}, nil)
	if err == nil {
		var out string
		if out, err = sh(source, `cd /workspace; [ -e .env.local ] || echo kept-missing; [ ! -e gone.env ] || echo removed-still-there`); err == nil && out != "" {
			err = errorf("after apply config: %s", out)
		}
	}
	j.report(t, "removed-secret", err)
	j.finish(t)
}
