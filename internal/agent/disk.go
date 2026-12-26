//go:build linux

package agent

import (
	"context"
	"errors"
	"log"
	"os"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/worker"
)

// diskCheckEvery is how often the worker reads its disk. A box can write
// gigabytes between two idle checks, so this is much shorter.
const diskCheckEvery = 5 * time.Second

// diskFrozen decides, from the free share of the worker's disk, whether its
// boxes should be frozen. They freeze below half of reserve (machine.disk_reserve,
// where the machine stops taking new boxes) and run again above reserve, so a
// disk hovering at one value doesn't freeze and thaw them at every reading.
// A reserve of 0 never freezes.
func diskFrozen(freePct, reserve float64, frozen bool) bool {
	switch {
	case reserve <= 0:
		return false
	case freePct < reserve/2:
		return true
	case freePct >= reserve:
		return false
	}
	return frozen
}

// watchDisk freezes the running boxes when the disk they write to is nearly
// full, so no guest sees an I/O error and remounts its root read-only, and runs
// them again when space returns. A frozen VM writes nothing; a sleep would need
// room for its snapshot, which a full disk doesn't have.
func (m *monitor) watchDisk(ctx context.Context) {
	t := time.NewTicker(diskCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.guardDisk(ctx, diskUsage(m.w.Root))
		}
	}
}

// syncDisks puts what gVisor boxes write on disk every few seconds, as a Firecracker
// box's own kernel does (writeSoonArgs): the host's leaves it for 30 s.
func (m *monitor) syncDisks(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		boxes, err := m.w.List()
		if err != nil {
			log.Printf("write boxes' disks out: %v", err)
			continue
		}
		var all sync.WaitGroup
		for _, b := range boxes {
			if b.State != worker.Running || b.GVisor == "" {
				continue
			}
			all.Go(func() {
				if err := m.w.SyncDisk(b.ID); err != nil && !errors.Is(err, os.ErrNotExist) {
					log.Printf("%s: write its disk out: %v", b.ID, err)
				}
			})
		}
		all.Wait()
	}
}

func (m *monitor) guardDisk(ctx context.Context, d api.Disk) {
	if d.Total <= 0 {
		return
	}
	pct := 100 * float64(d.Free) / float64(d.Total)
	m.diskMu.Lock()
	frozen := m.diskFrozen
	m.diskMu.Unlock()
	want := diskFrozen(pct, m.settings.Load().DiskReserve, frozen)
	if !want && !frozen {
		return
	}
	boxes, err := m.w.List()
	if err != nil {
		return
	}
	var paused, resumed []string
	for _, b := range boxes {
		switch {
		case want:
			ok, err := m.w.PauseForDisk(ctx, b.ID)
			if err != nil {
				log.Printf("disk: pause %s: %v", b.ID, err)
			} else if ok {
				log.Printf("disk: %.1f%% free; paused %s", pct, b.ID)
				paused = append(paused, b.ID)
			}
		case frozen:
			ok, err := m.w.ResumeFromDisk(ctx, b.ID)
			if err != nil {
				log.Printf("disk: resume %s: %v", b.ID, err)
			} else if ok {
				log.Printf("disk: %.1f%% free; resumed %s", pct, b.ID)
				resumed = append(resumed, b.ID)
			}
		}
	}
	m.diskMu.Lock()
	m.diskFrozen = want
	m.diskPaused = append(m.diskPaused, paused...)
	m.diskResumed = append(m.diskResumed, resumed...)
	m.diskMu.Unlock()
	if len(paused)+len(resumed) > 0 {
		m.kick()
	}
}

// takeDisk hands the report the boxes frozen and thawed since the last one.
func (m *monitor) takeDisk(r *api.Report) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	r.DiskPaused, r.DiskResumed = m.diskPaused, m.diskResumed
	m.diskPaused, m.diskResumed = nil, nil
}
