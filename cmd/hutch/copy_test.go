//go:build linux

package main

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

// hutch fork and hutch new --from ask for the same copy, of a running box, which
// is saved first, and of a sleeping one, under the same kind of name.
func TestForkAndNewFromMakeTheSameCopy(t *testing.T) {
	asked := testMachine(t)
	run := func(args ...string) {
		t.Helper()
		if out, err := runHutch(t, args...); err != nil {
			t.Fatalf("hutch %v: %v\n%s", args, err, out)
		}
	}
	run("new", "--image", "ubuntu", "--name", "src", "--cpu", "3", "--memory", "3G", "--cmd", "bash")
	booted := asked()[0].(api.BootParams)
	if booted.VCPUs != 3 || booted.MemMiB != 3072 {
		t.Errorf("new --cpu 3 --memory 3G booted %d vCPUs and %d MiB", booted.VCPUs, booted.MemMiB)
	}
	for _, state := range []struct {
		name  string
		saves int
	}{{"running", 1}, {"asleep", 0}} {
		if state.name == "asleep" {
			run("sleep", "src")
		}
		var copies []api.ForkParams
		for _, args := range [][]string{{"fork", "src"}, {"new", "--from", "src", "--cmd", "bash"}} {
			before, saves := len(asked()), 0
			run(args...)
			for _, call := range asked()[before:] {
				switch p := call.(type) {
				case api.IDParams:
					saves++
				case api.ForkParams:
					if !regexp.MustCompile(`^src-fork-[0-9a-f]{4}$`).MatchString(p.ID) {
						t.Errorf("%s: hutch %v named the copy %q", state.name, args, p.ID)
					}
					p.ID, p.Store = "", nil
					copies = append(copies, p)
				}
			}
			if saves != state.saves {
				t.Errorf("%s: hutch %v saved the source %d times, want %d", state.name, args, saves, state.saves)
			}
		}
		if len(copies) != 2 || !reflect.DeepEqual(copies[0], copies[1]) {
			t.Errorf("%s: fork and new --from asked for %+v", state.name, copies)
		}
	}
}

// Every command that sizes a box takes --cpu and --memory, as a size like 8G.
func TestSizeFlags(t *testing.T) {
	for _, args := range [][]string{{"new"}, {"fork"}, {"run"}, {"resize"}, {"template", "build"}, {"template", "publish"}} {
		c, _, err := newRoot().Find(args)
		if err != nil {
			t.Fatal(err)
		}
		cpu, memory := c.Flags().Lookup("cpu"), c.Flags().Lookup("memory")
		if cpu == nil || memory == nil || memory.Value.Type() != "string" || c.Flags().Lookup("cpus") != nil || c.Flags().Lookup("mem") != nil {
			t.Errorf("hutch %v: --cpu %v, --memory %v", args, cpu, memory)
		}
	}
	for value, want := range map[string]int{"": 0, "8G": 8192, "1536M": 1536} {
		if got, err := (&sizeFlags{memory: value}).memMiB(); err != nil || got != want {
			t.Errorf("--memory %q = %d, %v; want %d", value, got, err, want)
		}
	}
	if _, err := (&sizeFlags{memory: "1024"}).memMiB(); err == nil {
		t.Error("--memory 1024 was taken without a unit")
	}
}

func TestNewSaysHowToStartAnAgentThatDidNotStart(t *testing.T) {
	testMachine(t)
	_, err := runHutch(t, "new", "--image", "ubuntu", "--name", "no-terminal", "--cmd", "bash")
	if err == nil || !strings.Contains(err.Error(), "agent didn't start") || !strings.Contains(err.Error(), "hutch terminal no-terminal") {
		t.Fatalf("new = %v, want that the agent didn't start and how to start it", err)
	}
}
