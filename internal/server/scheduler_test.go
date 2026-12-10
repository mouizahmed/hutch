package server

import (
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

// The fullest worker that fits comes first, so lightly used ones empty out.
func TestChoose(t *testing.T) {
	box := need{memMiB: 4096, vcpus: 2, class: "intel"}
	cs := []candidate{
		{id: "home-roomy", freeMiB: 20000, admitMiB: 4096, cpus: 8, diskOK: true, classes: []string{"intel"}},
		{id: "home-full", freeMiB: 5000, admitMiB: 4096, cpus: 8, diskOK: true, classes: []string{"intel"}},
		{id: "home-tight", freeMiB: 3000, admitMiB: 4096, cpus: 8, diskOK: true, classes: []string{"intel"}},
		{id: "home-diskfull", freeMiB: 6000, admitMiB: 4096, cpus: 8, diskOK: false, classes: []string{"intel"}},
	}
	pick := func(cs []candidate, n need) string {
		if i := choose(cs, n); i >= 0 {
			return cs[i].id
		}
		return ""
	}
	if got := pick(cs, box); got != "home-full" {
		t.Fatalf("got %s, want the fullest worker that fits", got)
	}

	// A fork needs its snapshot class; a template already on a worker beats fullness.
	fork := need{memMiB: 4096, vcpus: 2, class: "intel", strict: true, version: "app-v3"}
	cs = []candidate{
		{id: "amd", freeMiB: 5000, admitMiB: 4096, cpus: 8, diskOK: true, classes: []string{"amd"}},
		{id: "intel-roomy", freeMiB: 20000, admitMiB: 4096, cpus: 8, diskOK: true, classes: []string{"intel"}, hasVersion: true},
		{id: "intel-full", freeMiB: 5000, admitMiB: 4096, cpus: 8, diskOK: true, classes: []string{"intel"}},
	}
	if got := pick(cs, fork); got != "intel-roomy" {
		t.Fatalf("got %s, want the worker holding the template", got)
	}
	if got := pick(cs[:1], fork); got != "" {
		t.Fatalf("got %s, want no worker of another class for a fork", got)
	}
}

// machine.disk_reserve: a machine whose free disk is below the reserve takes no
// boxes, before snapshots fill it.
func TestDiskAboveReserve(t *testing.T) {
	for _, c := range []struct {
		d    api.Disk
		want bool
	}{
		{api.Disk{Total: 100, Free: 50}, true},
		{api.Disk{Total: 100, Free: 10}, true},
		{api.Disk{Total: 100, Free: 9}, false},
		{api.Disk{Total: 100, Free: 0}, false},
		{api.Disk{}, true}, // reports no disk
	} {
		if got := diskAboveReserve(c.d, 0.10); got != c.want {
			t.Errorf("%+v: got %v, want %v", c.d, got, c.want)
		}
	}
	if (candidate{freeMiB: 8192, admitMiB: 4096, cpus: 4}).why(need{vcpus: 2}) != "disk below machine.disk_reserve" {
		t.Fatal("a machine below its disk reserve took a box")
	}
}

// A template isn't snapshotted while a service is down or just restarted: every
// box from it would start with that service down.
func TestServicesDown(t *testing.T) {
	now := time.Now()
	st := []guestproto.ServiceStatus{
		{Name: "db", PID: 10, Since: now.Add(-time.Minute)},
		{Name: "web", PID: 11, Since: now.Add(-time.Second), Fails: 4},
		{Name: "worker", PID: 0, Fails: 1},
	}
	down := servicesDown(st, now)
	if len(down) != 2 || !strings.HasPrefix(down[0], "web (restarted 4 times") || !strings.HasPrefix(down[1], "worker (restarted 1 times") {
		t.Fatalf("got %q", down)
	}
	if down := servicesDown(st[:1], now); len(down) != 0 {
		t.Fatalf("a settled service counted as down: %q", down)
	}
}
