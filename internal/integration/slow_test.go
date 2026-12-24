//go:build runtime && linux

package integration

// What only time shows: idle boxes sleep when the settings say, and boxes with
// a lifetime are removed, however they were made.

import (
	"strings"
	"testing"
	"time"
)

func TestIdleAndLifetime(t *testing.T) {
	s := newSuite(t)
	j := s.judge("idle")
	setConfig(t, "user", `agents = ["claude"]`)
	hutchTOML := func(idle string) string {
		return "idle_timeout = \"" + idle + "\"\n[idle]\ncpu_threshold = \"100%\"\n[size]\ncpu = 2\nmemory = \"1G\"\n"
	}
	e := s.environment("idle", map[string]string{"hutch.toml": hutchTOML("1m")})
	e.mustPublish("")

	boxes := map[string]string{} // way to box
	create := func(way string, extra string, make func(box string) error) string {
		box := "idle-" + strings.ReplaceAll(way, "/", "-") + extra + "-" + s.nonce
		cleanupBox(t, box)
		if err := make(box); err != nil {
			j.report(t, way+"/create"+extra, err)
			return ""
		}
		return box
	}
	cli := func(args ...string) func(string) error {
		return func(box string) error {
			_, err := s.cli(append(args, "--name", box)...)
			return err
		}
	}
	v1 := func(path, key string, body map[string]any) func(string) error {
		return func(box string) error {
			body[key] = box
			return s.v1("POST", path, body, nil)
		}
	}
	mcp := func(tool, key string, args map[string]any) func(string) error {
		return func(box string) error {
			args[key] = box
			return s.tool(tool, args)
		}
	}
	// A copy of a box that is just falling asleep fails, which isn't what this
	// checks: the source is used first, so it is awake.
	source := ""
	add := func(way string, make func(string) error) {
		if source != "" {
			if _, err := sh(source, "true"); err != nil {
				t.Fatal(err)
			}
		}
		if box := create(way, "", make); box != "" {
			boxes[way] = box
		}
	}

	add("template/cli", cli("new", "--env", e.Slug, "--cmd", "sleep 600"))
	if source = boxes["template/cli"]; source == "" {
		t.Fatal("no source to copy")
	}
	s.must("POST", "/v1/boxes/"+source+"/snapshot", nil, nil)
	add("template/v1", v1("/v1/boxes", "id", map[string]any{"environment": e.ID}))
	add("template/mcp", mcp("hutch_create_box", "id", map[string]any{"environment": e.Slug}))
	add("work/v1", v1("/v1/boxes", "id", map[string]any{"from_box": source}))
	add("work/cli", cli("new", "--from-box", source, "--cmd", "sleep 600"))

	// The environment's idle time changes; copies keep their source's.
	e.recipe("hutch.toml", hutchTOML("1h"))
	add("fork/v1", v1("/v1/boxes/"+source+"/fork", "name", map[string]any{}))
	add("fork/cli", cli("fork", source))
	add("fork/mcp", mcp("hutch_fork_box", "name", map[string]any{"box": source}))
	add("from/v1", v1("/v1/boxes", "id", map[string]any{"from": source}))
	add("from/cli", cli("new", "--from", source, "--cmd", "sleep 600"))
	control := create("control", "", cli("new", "--env", e.Slug, "--cmd", "sleep 600"))

	// Lifetimes: asked for, and never copied from a source that has one.
	expiring := map[string]string{}
	lasting := map[string]string{}
	ttlSource := create("source", "-ttl", v1("/v1/boxes", "id", map[string]any{"environment": e.ID, "ttl": "3m"}))
	if ttlSource == "" {
		t.Fatal("no source with a lifetime")
	}
	s.must("POST", "/v1/boxes/"+ttlSource+"/snapshot", nil, nil)
	for way, make := range map[string]func(string) error{
		"fork/v1":  v1("/v1/boxes/"+ttlSource+"/fork", "name", map[string]any{}),
		"fork/cli": cli("fork", ttlSource),
		"fork/mcp": mcp("hutch_fork_box", "name", map[string]any{"box": ttlSource}),
		"from/v1":  v1("/v1/boxes", "id", map[string]any{"from": ttlSource}),
		"from/cli": cli("new", "--from", ttlSource, "--cmd", "sleep 600"),
		"work/v1":  v1("/v1/boxes", "id", map[string]any{"from_box": ttlSource}),
	} {
		if box := create(way, "-ttl-copy", make); box != "" {
			lasting[way] = box
		}
	}

	for way, make := range map[string]func(string) error{
		"template/v1":  v1("/v1/boxes", "id", map[string]any{"environment": e.ID, "ttl": "2m"}),
		"template/cli": cli("new", "--env", e.Slug, "--cmd", "sleep 600", "--ttl", "2m"),
		"template/mcp": mcp("hutch_create_box", "id", map[string]any{"environment": e.Slug, "ttl": "2m"}),
		"image/v1":     v1("/v1/boxes", "id", map[string]any{"image": "base", "vcpus": 1, "mem_mib": 1024, "ttl": "2m"}),
		"fork/v1":      v1("/v1/boxes/"+ttlSource+"/fork", "name", map[string]any{"ttl": "2m"}),
		"fork/cli":     cli("fork", ttlSource, "--ttl", "2m"),
		"fork/mcp":     mcp("hutch_fork_box", "name", map[string]any{"box": ttlSource, "ttl": "2m"}),
	} {
		if box := create(way, "-ttl", make); box != "" {
			expiring[way] = box
		}
	}
	asleep := func() map[string]bool {
		out := map[string]bool{}
		deadline := time.Now().Add(4 * time.Minute)
		for len(out) < len(boxes) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Second)
			for way, box := range boxes {
				if b, err := s.box(box); err == nil && b.State.Sleeping() {
					out[way] = true
				}
			}
		}
		return out
	}
	// The last lifetime starts no later than now.
	passed := time.Now().Add(3*time.Minute + 30*time.Second)
	slept := asleep()
	for way := range boxes {
		var err error
		if !slept[way] {
			err = errorf("still awake 4 minutes after it was left, with idle_timeout = 1m")
		}
		j.report(t, way+"/idle_timeout", err)
	}
	if b, err := s.box(control); err != nil || b.State.Sleeping() {
		t.Errorf("a box with idle_timeout = 1h slept (%v): sleeping can't be judged", err)
	}

	time.Sleep(time.Until(passed))
	for way, box := range expiring {
		var err error
		if _, lookup := s.box(box); lookup == nil {
			err = errorf("still there after its ttl")
		}
		j.report(t, way+"/ttl", err)
	}
	for way, box := range lasting {
		_, err := s.box(box)
		j.report(t, way+"/ttl-not-copied", err)
	}

	// A loop that keeps one of two vCPUs busy is idle under a threshold of 100%.
	for way, box := range boxes {
		if !slept[way] {
			delete(boxes, way)
			continue
		}
		if _, err := sh(box, "nohup bash -c 'while :; do :; done' >/dev/null 2>&1 </dev/null &"); err != nil {
			j.report(t, way+"/idle.cpu_threshold", err)
			delete(boxes, way)
		}
	}
	busy := asleep()
	for way := range boxes {
		var err error
		if !busy[way] {
			err = errorf("still awake with half its CPU busy, with idle.cpu_threshold = 100%%")
		}
		j.report(t, way+"/idle.cpu_threshold", err)
	}
	j.finish(t)
}
