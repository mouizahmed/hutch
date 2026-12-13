package main

import (
	"fmt"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

func machineRows(w api.Worker, boxes []api.Box, several int, target string) [][2]string {
	awake, total := 0, 0
	for _, b := range boxes {
		if b.Worker == w.ID && b.Kind != api.BoxVersion {
			total++
			if b.State == api.BoxRunning {
				awake++
			}
		}
	}
	state, disk := "offline since "+w.LastSeen.Local().Format(time.DateTime), "-"
	if w.Online {
		state = "online"
		if w.Disk.Total > 0 {
			usedPct := w.Disk.UsedPct
			if usedPct == 0 && w.Disk.Free < w.Disk.Total {
				usedPct = 100 * float64(w.Disk.Total-w.Disk.Free) / float64(w.Disk.Total)
			}
			disk = fmt.Sprintf("%.0f%% used (%d%% free of %d GB)", usedPct, 100*w.Disk.Free/w.Disk.Total, w.Disk.Total>>30)
		}
	}
	label := w.Name
	if w.Lead || several == 1 {
		if target == "" {
			target = "this computer"
		}
		label += " (" + target + ")"
	}
	if w.Draining {
		state += ", draining: takes no new boxes"
	}
	rows := [][2]string{{"Machine", label}}
	if several > 1 {
		role := "worker"
		if w.Lead {
			role = "lead"
		}
		rows = append(rows, [2]string{"Role", role})
	}
	mem := fmt.Sprintf("%.1f of %.1f GB reserved by awake boxes", float64(w.ReservedMiB)/1024, float64(w.MemMiB)/1024)
	if w.Online && w.UsedMiB > 0 {
		mem = fmt.Sprintf("%.1f used, %.1f reserved of %.1f GB", float64(w.UsedMiB)/1024, float64(w.ReservedMiB)/1024, float64(w.MemMiB)/1024)
	}
	rows = append(rows,
		[2]string{"State", state},
		[2]string{"hutchd", w.Version},
		[2]string{"Class", w.Class},
		[2]string{"CPUs", fmt.Sprint(w.CPUs)},
	)
	if w.Online && w.Load != nil {
		rows = append(rows, [2]string{"Load", fmt.Sprintf("%.2f, %.2f, %.2f (1m, 5m, 15m)", w.Load.Load1, w.Load.Load5, w.Load.Load15)})
	}
	rows = append(rows, [2]string{"Memory", mem})
	if w.Online && w.MemPressure != nil {
		rows = append(rows, [2]string{"Pressure", fmt.Sprintf("memory some %.2f%%, full %.2f%% (10s)", w.MemPressure.SomeAvg10, w.MemPressure.FullAvg10)})
	}
	rows = append(rows,
		[2]string{"Disk", disk},
		[2]string{"Boxes", fmt.Sprintf("%d, %d awake", total, awake)},
	)
	return rows
}
