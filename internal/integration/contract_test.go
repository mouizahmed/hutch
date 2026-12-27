//go:build runtime && linux

package integration

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

// TestContract makes a box every way there is and checks each row of the
// contract by its effect: as made, after sleep and wake, a daemon restart, a
// cold boot and a resize.
func TestContract(t *testing.T) {
	s := newSuite(t)
	j := s.judge("contract")
	loginLayer(t)
	setConfig(t, "user", noAgents)
	size := batchSize(t)
	// A process of root's that user-setup.sh leaves running in the default
	// image's template, so a box can show it has that template's memory.
	userSetup(t, `command -v sudo >/dev/null || exit 0; sudo -b sh -c 'trap "" PIPE; n=$(cat /proc/sys/kernel/random/uuid); mkfifo -m 666 /tmp/default.fifo; while :; do echo $n > /tmp/default.fifo; sleep 0.2; done' >/dev/null 2>&1`)
	w := s.publishedEnvironment("contract")
	control := "control-" + w.nonce
	cleanupBox(t, control)
	w.must("POST", "/v1/boxes", map[string]any{"id": control, "image": w.image, "vcpus": 1, "mem_mib": 1024}, nil)
	controlled := func(when string) {
		t.Helper()
		if got, err := traffic(control, netOpen); err != nil || got != netOpen {
			t.Fatalf("%s: the open control box gets %q (%v): the outside sites can't be judged", when, got, err)
		}
	}
	controlled("at the start")
	// The default image's boxes all wake from one save of its template.
	reference := "default-" + w.nonce
	cleanupBox(t, reference)
	w.must("POST", "/v1/boxes", map[string]any{"id": reference}, nil)
	w.defaultRef = mustObserve(t, reference)
	b, err := w.box(reference)
	if err != nil || w.defaultRef["default"] == "" {
		t.Fatalf("the default image's box isn't the fixture expected: %v %v", err, w.defaultRef)
	}
	w.defaultRef["cpus"], w.defaultRef["mem"] = fmt.Sprint(b.VCPUs), fmt.Sprint(b.MemMiB)
	mustV1(t, "DELETE", "/v1/boxes/"+reference+"?force=true", nil, nil)
	t.Cleanup(func() { removeBox(t, defaultTemplate(t)) })

	full := ways()
	all := append(full, networkOnly()...)
	// CI splits the ways between machines, and a person may ask for some.
	only := envList("HUTCH_TEST_WAYS")
	shard, shards := 1, 1
	if v := os.Getenv("HUTCH_TEST_SHARD"); v != "" {
		if _, err := fmt.Sscanf(v, "%d/%d", &shard, &shards); err != nil || shard < 1 || shard > shards {
			t.Fatalf("HUTCH_TEST_SHARD=%q: want like 1/2", v)
		}
	}
	j.skipped = map[string]bool{}
	n := -1
	all = slices.DeleteFunc(all, func(y way) bool {
		n++
		skip := n%shards != shard-1 || only != nil && !slices.ContainsFunc(only, func(p string) bool { return strings.HasPrefix(y.name, p) })
		if skip {
			j.skipped[y.name] = true
		}
		return skip
	})
	for start := 0; start < len(all); start += size {
		batch := all[start:min(start+size, len(all))]
		var boxes []made
		// One at a time: a copy is of its source as it is when it is made.
		for i, y := range batch {
			m, err := w.makeBox(y, start+i)
			if err != nil {
				j.report(t, y.name+"/create@made", err)
				continue
			}
			j.report(t, y.name+"/create@made", nil)
			boxes = append(boxes, m)
		}
		controlled("before checking")
		started := time.Now()
		phase := func(name string, before func(m made) error) {
			defer func() {
				t.Logf("batch %d: %s checked %s after it was made", start/size, name, time.Since(started).Round(time.Second))
			}()
			if before != nil {
				each(boxes, func(m made) {
					if err := before(m); err != nil {
						t.Errorf("%s before %s: %v", m.id, name, err)
					}
				})
			}
			settle()
			each(boxes, func(m made) {
				for prop, err := range w.check(m, name) {
					j.report(t, m.way+"/"+prop+"@"+name, err)
				}
			})
		}
		phase("made", nil)
		phase("wake", func(m made) error {
			if err := cleanupCall(api.BoxSleep, api.IDParams{ID: m.id}, nil); err != nil {
				return err
			}
			return cleanupCall(api.BoxWake, api.IDParams{ID: m.id}, nil)
		})
		restartDaemon(t)
		phase("restart", nil)
		// The other two are of the whole table: the network-only boxes stop here.
		boxes = slices.DeleteFunc(boxes, func(m made) bool {
			if len(m.props) == len(allProps) {
				return false
			}
			w.changedAsleep(t, j, m)
			removeBox(t, m.id)
			return true
		})
		phase("cold", func(m made) error {
			if err := cleanupCall(api.BoxSleep, api.IDParams{ID: m.id}, nil); err != nil {
				return err
			}
			remote(t, "hutchd", "box", "archive", m.id)
			return cleanupCall(api.BoxWake, api.IDParams{ID: m.id}, nil)
		})
		for i := range boxes {
			boxes[i].want.mem += 256
		}
		phase("resize", func(m made) error {
			if err := cleanupCall(api.BoxSleep, api.IDParams{ID: m.id}, nil); err != nil {
				return err
			}
			if err := cleanupV1("POST", "/v1/boxes/"+m.id+"/resize", map[string]int{"vcpus": m.want.vcpus, "mem_mib": m.want.mem}, nil); err != nil {
				return err
			}
			return cleanupCall(api.BoxWake, api.IDParams{ID: m.id}, nil)
		})
		each(boxes, func(m made) { w.changedAsleep(t, j, m) })
		for _, m := range boxes {
			removeBox(t, m.id)
		}
		controlled("after checking")
	}
	j.finish(t)
}

// changedAsleep blocks a sleeping box's network, and opens it again, and wakes
// it both times.
func (w *world) changedAsleep(t *testing.T, j *judge, m made) {
	for _, change := range []struct{ name, egress, want string }{{"blocked-asleep", "deny", netDeny}, {"opened-asleep", "open", netOpen}} {
		err := func() error {
			if err := cleanupCall(api.BoxSleep, api.IDParams{ID: m.id}, nil); err != nil {
				return err
			}
			if err := w.v1("PATCH", "/v1/boxes/"+m.id+"/network", map[string]any{"egress": change.egress}, nil); err != nil {
				return err
			}
			if err := cleanupCall(api.BoxWake, api.IDParams{ID: m.id}, nil); err != nil {
				return err
			}
			got, err := traffic(m.id, change.want)
			if err == nil && got != change.want {
				err = errorf("its traffic is %s after %s was set while it slept", got, change.egress)
			}
			return err
		}()
		j.report(t, m.way+"/network@"+change.name, err)
	}
}

func defaultTemplate(t *testing.T) string {
	var boxes []api.Box
	if err := cleanupCall(api.BoxList, struct{}{}, &boxes); err != nil {
		t.Error(err)
	}
	for _, b := range boxes {
		if b.Kind == api.BoxDefault {
			return b.ID
		}
	}
	return "hutch-default-none"
}
