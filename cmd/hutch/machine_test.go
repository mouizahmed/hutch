package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestMachineRowsAndJSON(t *testing.T) {
	w := api.Worker{
		ID:          "w1",
		Name:        "hutch-test",
		Class:       "linux/fc-1.16",
		Version:     "v0.3.0",
		Online:      true,
		Lead:        true,
		CPUs:        4,
		MemMiB:      8192,
		UsedMiB:     3072,
		ReservedMiB: 2048,
		Disk:        api.Disk{Total: 100 << 30, Free: 60 << 30, Used: 40 << 30, UsedPct: 40},
		Load:        &api.LoadAvg{Load1: 1.25, Load5: 0.90, Load15: 0.45},
		MemPressure: &api.MemoryPressure{SomeAvg10: 2.50, FullAvg10: 0.15},
	}
	boxes := []api.Box{
		{ID: "b1", Worker: "w1", State: api.BoxRunning},
		{ID: "b2", Worker: "w1", State: api.BoxAsleep},
	}
	rows := machineRows(w, boxes, 1, "ubuntu@test")
	find := func(k string) string {
		i := slices.IndexFunc(rows, func(r [2]string) bool { return r[0] == k })
		if i < 0 {
			t.Fatalf("missing row %q in %+v", k, rows)
		}
		return rows[i][1]
	}
	if got := find("Load"); got != "1.25, 0.90, 0.45 (1m, 5m, 15m)" {
		t.Errorf("Load = %q", got)
	}
	if got := find("Pressure"); got != "memory some 2.50%, full 0.15% (10s)" {
		t.Errorf("Pressure = %q", got)
	}
	if got := find("Disk"); !strings.Contains(got, "40% used") || !strings.Contains(got, "60% free of 100 GB") {
		t.Errorf("Disk = %q", got)
	}
	if got := find("Memory"); !strings.Contains(got, "3.0 used, 2.0 reserved of 8.0 GB") {
		t.Errorf("Memory = %q", got)
	}

	// JSON output carries load and mem_pressure.
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"load1":1.25`) || !strings.Contains(string(b), `"some_avg10":2.5`) {
		t.Errorf("JSON = %s", b)
	}

	// Offline worker omits Load and Pressure rows.
	offline := api.Worker{ID: "w2", Name: "off", Online: false, LastSeen: time.Unix(1_700_000_000, 0)}
	offRows := machineRows(offline, nil, 2, "")
	for _, r := range offRows {
		if r[0] == "Load" || r[0] == "Pressure" {
			t.Errorf("offline worker included %q row: %+v", r[0], r)
		}
	}
}

func TestSSHTarget(t *testing.T) {
	if got := sshTarget(api.Worker{Name: "lead220", SSH: "ubuntu@203.0.113.7"}); got != "ubuntu@203.0.113.7" {
		t.Errorf("with SSH target: got %q, want ubuntu@203.0.113.7", got)
	}
	if got := sshTarget(api.Worker{Name: "hutch-vps"}); got != "hutch-vps" {
		t.Errorf("without SSH target: got %q, want hutch-vps", got)
	}
}
