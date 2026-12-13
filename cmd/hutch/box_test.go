package main

import (
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestBoxSummaryNamesTheMachineNotTheWorker(t *testing.T) {
	b := api.Box{ID: "np169", State: api.BoxAsleep, VCPUs: 1, MemMiB: 1024, Worker: "w-92dbb6dfc744"}
	if got, want := boxSummary(b), "np169  asleep, 1 vCPU, 1 GB"; got != want {
		t.Fatalf("single machine: got %q, want %q", got, want)
	}
	b.Machine = "hutch-test-intel2"
	if got, want := boxSummary(b), "np169  asleep, 1 vCPU, 1 GB, on hutch-test-intel2"; got != want {
		t.Fatalf("multi machine: got %q, want %q", got, want)
	}
}
