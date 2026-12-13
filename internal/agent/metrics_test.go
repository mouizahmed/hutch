package agent

import (
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestParseLoadAvg(t *testing.T) {
	got, err := parseLoadAvg("1.42 0.85 0.50 3/412 19842\n")
	if err != nil {
		t.Fatalf("parseLoadAvg failed: %v", err)
	}
	want := api.LoadAvg{Load1: 1.42, Load5: 0.85, Load15: 0.50}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	for _, bad := range []string{"", "0.1 0.2", "0.1 x 0.3", "-1.0 0.2 0.3", "NaN 0.1 0.2", "Inf 0.1 0.2"} {
		if _, err := parseLoadAvg(bad); err == nil {
			t.Errorf("parseLoadAvg(%q) succeeded, want error", bad)
		}
	}
}

func TestParseMemoryPressure(t *testing.T) {
	raw := "some avg10=12.34 avg60=5.67 avg300=1.23 total=987654\nfull avg10=2.50 avg60=1.00 avg300=0.25 total=12345\n"
	got, ok := parseMemoryPressure(raw)
	if !ok {
		t.Fatal("parseMemoryPressure returned ok=false")
	}
	want := api.MemoryPressure{SomeAvg10: 12.34, FullAvg10: 2.50}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	// Only `some` line present (common on some kernels/cgroups).
	got, ok = parseMemoryPressure("some avg10=0.45 avg60=0.10 avg300=0.00 total=42\n")
	if !ok || got.SomeAvg10 != 0.45 || got.FullAvg10 != 0 {
		t.Fatalf("some-only: got %+v ok=%v", got, ok)
	}

	// Unavailable or malformed PSI returns ok=false.
	for _, bad := range []string{"", "garbage", "some avg60=1.00\n", "some avg10=NaN\n", "some avg10=-1.0\n"} {
		if got, ok := parseMemoryPressure(bad); ok {
			t.Errorf("parseMemoryPressure(%q) = %+v, ok=true; want ok=false", bad, got)
		}
	}
}
