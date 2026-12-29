//go:build runtime && linux

package integration

// Deleting an environment while something runs in it.

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

// left is what the machines have of an environment that's gone, "" for nothing: by
// its slug, and mirrors by its ID.
func (s *suite) left(e *testEnv) (string, error) {
	out, err := s.across(fmt.Sprintf(`cd /var/lib/hutch; ls -d boxes/*%[1]s* boxes/.*%[1]s* boxes/doctor-* boxes/.trash-* images/%[1]s-* mirrors/%[2]s jail/*/*%[1]s* 2>/dev/null
ps -eo args= | grep -E "(firecracker|runsc).*%[1]s" | grep -v grep; true`, e.Slug, e.ID))
	return strings.Join(out, "\n"), err
}

func (s *suite) work(e *testEnv, kind string) <-chan error {
	post := func(path string) func() error {
		return func() error { return s.v1("POST", "/v1/environments/"+e.ID+path, map[string]any{}, nil) }
	}
	return goDo(map[string]func() error{
		"box": func() error {
			return s.v1("POST", "/v1/boxes", map[string]any{"id": "busy-" + e.Slug, "environment": e.ID}, nil)
		},
		"build":   func() error { _, err := s.cli("template", "build", "--env", e.Slug); return err },
		"publish": func() error { _, err := s.cli("template", "publish", "--env", e.Slug); return err },
		"doctor":  post("/doctor"),
		// Made with other agents than there are now, its version is refreshed when a box
		// is made of it, which then goes.
		"refresh": func() error {
			id := "stale-" + e.Slug
			if err := s.v1("POST", "/v1/boxes", map[string]any{"id": id, "environment": e.ID}, nil); err != nil {
				return err
			}
			return s.v1("DELETE", "/v1/boxes/"+id+"?force=true", nil, nil)
		},
	}[kind])
}

func TestEnvironmentDeletes(t *testing.T) {
	s := newSuite(t)
	j := s.judge("environment-delete")
	setConfig(t, "user", noAgents)
	recipe := map[string]string{"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n", "on-create.sh": "sleep 3\n"}
	for n, c := range []struct {
		kind  string
		after time.Duration // the work has run for
		kill  string        // hutchd is killed at its first call on this, or after a time
	}{
		{"box", 500 * time.Millisecond, ""},
		{"box", 500 * time.Millisecond, "20ms"},
		{"box", 500 * time.Millisecond, "-v1"},
		{"build", 2 * time.Second, ""},
		{"build", 8 * time.Second, "20ms"},
		{"build", 8 * time.Second, "-template"},
		{"publish", 12 * time.Second, ""},
		{"publish", 12 * time.Second, "200ms"},
		{"doctor", 8 * time.Second, ""},
		{"doctor", 8 * time.Second, "20ms"},
		{"refresh", 0, ""},
		{"refresh", 0, "50ms"},
	} {
		cell := fmt.Sprintf("%s-%d", c.kind, n)
		t.Run(cell, func(t *testing.T) {
			defer s.under(t)()
			if c.kind == "refresh" {
				setConfig(t, "user", noAgents)
			}
			e := s.environment(fmt.Sprintf("gone%d", n), recipe)
			e.mustPublish("")
			if c.kind == "refresh" {
				setConfig(t, "user", `agents = ["claude"]`)
			}
			cleanupBox(t, "busy-"+e.Slug)
			if c.kind != "box" {
				e.recipe("on-create.sh", "sleep 60\n") // so that a build of it still runs
			}
			var working <-chan error
			start := func() {
				working = s.work(e, c.kind)
				if c.kind == "refresh" {
					if err := <-working; err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(c.after)
			}
			// strace takes longer to start than a box to be made.
			late := c.kind == "box" && c.kill == "-v1"
			if !late {
				start()
			}
			remove := func() error {
				if late {
					start()
				}
				return s.v1("DELETE", "/v1/environments/"+e.ID+"?force=true", nil, nil)
			}
			var err error
			began := time.Now()
			if wait, perr := time.ParseDuration(c.kill); perr == nil {
				done := goDo(remove)
				time.Sleep(wait)
				remote(t, "systemctl", "kill", "--kill-who=main", "--signal=KILL", "hutchd")
				err = <-done
				waitForDaemon(t)
			} else if c.kill != "" {
				kerr := killAt(t, boxesDir+e.Slug+c.kill, func() error { err = remove(); return err })
				// A box made before the delete reached it is refused, and hutchd wasn't killed.
				for try := 0; late && try < 3 && kerr != nil && err != nil && strings.Contains(err.Error(), "remove its boxes first"); try++ {
					<-working
					if err := s.v1("DELETE", "/v1/boxes/busy-"+e.Slug+"?force=true", nil, nil); err != nil {
						t.Fatal(err)
					}
					kerr = killAt(t, boxesDir+e.Slug+c.kill, func() error { err = remove(); return err })
				}
				if kerr != nil {
					t.Fatal(kerr)
				}
			} else {
				err = remove()
			}
			t.Logf("%s, deleted %s in: %v after %s", c.kind, c.after, err, time.Since(began).Round(time.Millisecond))
			if c.kind != "refresh" {
				t.Logf("the work: %v", <-working)
			}
			j.report(t, cell, func() error {
				if c.kill == "" && err != nil && !strings.Contains(err.Error(), "remove its boxes first") {
					return errorf("refused: %v", err)
				}
				return s.finishDelete(e, true)
			}())
		})
	}
	j.finish(t)
}

// finishDelete is that e is whole, and can then be deleted, or gone; and that nothing
// of it is left then, its name included.
func (s *suite) finishDelete(e *testEnv, published bool) error {
	var detail struct {
		Templates []api.Template `json:"templates"`
	}
	status, reply, err := s.request("GET", "/v1/environments/"+e.ID, nil)
	if err != nil {
		return err
	}
	var boxes []api.Box
	if err := cleanupCall(api.BoxList, struct{}{}, &boxes); err != nil {
		return err
	}
	if status == 200 {
		if err := json.Unmarshal(reply, &detail); err != nil {
			return err
		}
		if published && len(detail.Templates) == 0 {
			return errorf("it's there without its template")
		}
		// One that was finished before the delete began.
		for _, b := range boxes {
			if b.Environment != e.ID || b.Kind != api.BoxWork || strings.HasPrefix(b.ID, "doctor-") {
				continue
			}
			if err := s.v1("DELETE", "/v1/boxes/"+b.ID+"?force=true", nil, nil); err != nil {
				return err
			}
		}
		if err := s.v1("DELETE", "/v1/environments/"+e.ID+"?force=true", nil, nil); err != nil {
			return errorf("it's there, and can't be deleted: %v", err)
		}
	} else if status != 404 {
		return errorf("%d %s", status, reply)
	}
	if err := cleanupCall(api.BoxList, struct{}{}, &boxes); err != nil {
		return err
	}
	if i := slices.IndexFunc(boxes, func(b api.Box) bool { return strings.Contains(b.ID, e.Slug) || strings.HasPrefix(b.ID, "doctor-") }); i >= 0 {
		return errorf("%s is listed", boxes[i].ID)
	}
	for deadline := time.Now().Add(settleLimit); ; time.Sleep(time.Second) {
		left, err := s.left(e)
		if err == nil && left == "" {
			break
		}
		if time.Now().After(deadline) {
			return errorf("left of it: %s %v", left, err)
		}
	}
	var again struct {
		Environment api.Environment `json:"environment"`
	}
	if err := s.v1("POST", "/v1/environments", map[string]any{"slug": e.Slug}, &again); err != nil {
		return errorf("its name isn't free: %v", err)
	}
	return s.v1("DELETE", "/v1/environments/"+again.Environment.ID+"?force=true", nil, nil)
}
