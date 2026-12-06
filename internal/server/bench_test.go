package server

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
)

func BenchmarkStoreRemoved10kEvents(b *testing.B) {
	st, err := openStore(filepath.Join(b.TempDir(), "state.db"), durable.NewKey())
	if err != nil {
		b.Fatal(err)
	}
	defer st.db.Close()
	tx, err := st.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now().UTC()
	for i := range 10000 {
		if _, err := tx.Exec(`INSERT INTO events (ts, box_id, kind, message) VALUES (?, ?, ?, ?)`,
			now, fmt.Sprintf("box-%d", i%500), "state", "running"); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO events (ts, box_id, kind, message) VALUES (?, ?, ?, ?)`,
		now, "box-target", api.BoxRm, "removed"); err != nil {
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !st.removed("box-target") {
			b.Fatal("expected removed")
		}
	}
}

func BenchmarkStoreSyncWorkerBoxes50(b *testing.B) {
	st, err := openStore(filepath.Join(b.TempDir(), "state.db"), durable.NewKey())
	if err != nil {
		b.Fatal(err)
	}
	defer st.db.Close()
	if err := st.ensureWorker("w1", "worker-1"); err != nil {
		b.Fatal(err)
	}
	now := time.Now().UTC()
	boxes := make([]api.Box, 50)
	for i := range boxes {
		boxes[i] = api.Box{
			ID:         fmt.Sprintf("box-%02d", i),
			Worker:     "w1",
			State:      "running",
			Image:      "debian:12",
			VCPUs:      2,
			MemMiB:     2048,
			Generation: 1,
			Class:      "fc-1",
			Created:    now,
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := st.syncWorkerBoxes("w1", boxes, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHubUpdate50Boxes(b *testing.B) {
	h := newHub()
	now := time.Now().UTC()
	boxes := make([]api.Box, 50)
	for i := range boxes {
		id := fmt.Sprintf("box-%02d", i)
		boxes[i] = api.Box{
			ID:         id,
			Worker:     "w1",
			State:      "running",
			Image:      "debian:12",
			VCPUs:      2,
			MemMiB:     2048,
			Generation: 1,
			Class:      "fc-1",
			Created:    now,
			Threads: []api.Thread{
				{Box: id, N: 1, Agent: "claude", Title: "work", Created: now, State: api.ThreadWorking},
				{Box: id, N: 2, Title: "shell", Created: now, State: api.ThreadWaiting},
			},
		}
	}
	workers := []api.Worker{
		{
			ID:       "w1",
			Name:     "worker-1",
			Class:    "fc-1",
			Version:  "1.0",
			Online:   true,
			LastSeen: now,
			CPUs:     16,
			MemMiB:   32768,
			Classes:  []string{"fc-1"},
			Disk:     api.Disk{Total: 1 << 40, Free: 1 << 39},
		},
	}
	h.update(boxes, workers)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		h.update(boxes, workers)
	}
}
