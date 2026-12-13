package server

import (
	"fmt"
	"slices"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

const (
	metricRetention     = time.Hour
	maxMetricSamples    = 900
	memPressureHighPct  = 10.0
	memPressureClearPct = 5.0
	diskHysteresisPct   = 5.0
)

type metricHistory struct {
	samples  []api.WorkerMetricSample
	memHigh  bool
	diskHigh bool
}

func cloneLoad(l *api.LoadAvg) *api.LoadAvg {
	if l == nil {
		return nil
	}
	c := *l
	return &c
}

func clonePressure(p *api.MemoryPressure) *api.MemoryPressure {
	if p == nil {
		return nil
	}
	c := *p
	return &c
}

func normalizeDisk(d api.Disk) api.Disk {
	if d.Total <= 0 {
		return d
	}
	if d.Used == 0 && d.Free <= d.Total {
		d.Used = max(int64(0), d.Total-d.Free)
	}
	if d.UsedPct == 0 && d.Used > 0 {
		d.UsedPct = 100 * float64(d.Used) / float64(d.Total)
	}
	return d
}

func evalThreshold(val, high, clear float64, active bool) (next bool, transitioned bool, state string) {
	if !active {
		if val >= high {
			return true, true, "high"
		}
		return false, false, ""
	}
	if val <= clear {
		return false, true, "recovered"
	}
	return true, false, ""
}

func (s *Server) recordWorkerMetrics(workerID string, at time.Time, disk api.Disk, memTotal, memAvail int, load *api.LoadAvg, pressure *api.MemoryPressure) {
	if disk.Total <= 0 && memTotal <= 0 && load == nil && pressure == nil {
		return
	}
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	disk = normalizeDisk(disk)
	usedMiB := 0
	if memTotal > 0 {
		usedMiB = max(0, memTotal-memAvail)
	}
	sample := api.WorkerMetricSample{
		At:          at,
		Load:        cloneLoad(load),
		MemPressure: clonePressure(pressure),
		MemTotalMiB: memTotal,
		MemUsedMiB:  usedMiB,
		Disk:        disk,
	}

	var diskReserve float64
	if cfg, err := s.settings(); err == nil {
		diskReserve = cfg.Percent("machine.disk_reserve")
	}

	var events []api.MachineThresholdEvent

	s.mu.Lock()
	if s.workerMetrics == nil {
		s.workerMetrics = map[string]*metricHistory{}
	}
	h := s.workerMetrics[workerID]
	if h == nil {
		h = &metricHistory{}
		s.workerMetrics[workerID] = h
	}
	h.samples = append(h.samples, sample)
	latest := h.samples[len(h.samples)-1].At
	for _, x := range h.samples {
		if x.At.After(latest) {
			latest = x.At
		}
	}
	cutoff := latest.Add(-metricRetention)
	kept := h.samples[:0]
	for _, x := range h.samples {
		if !x.At.Before(cutoff) {
			kept = append(kept, x)
		}
	}
	if len(kept) > maxMetricSamples {
		kept = kept[len(kept)-maxMetricSamples:]
	}
	h.samples = slices.Clone(kept)

	machine := workerID
	if w := s.workers[workerID]; w != nil {
		if disk.Total > 0 {
			w.info.Disk = disk
		}
		if memTotal > 0 {
			w.memTotal, w.memAvailable = memTotal, memAvail
		}
		w.load = cloneLoad(load)
		w.memPressure = clonePressure(pressure)
		if w.info.Name != "" {
			machine = w.info.Name
		}
	}

	if pressure != nil {
		next, changed, state := evalThreshold(pressure.SomeAvg10, memPressureHighPct, memPressureClearPct, h.memHigh)
		h.memHigh = next
		if changed {
			detail := fmt.Sprintf("%s memory pressure %s: PSI some avg10=%.2f%% (threshold %.0f%%)", machine, state, pressure.SomeAvg10, memPressureHighPct)
			if state == "recovered" {
				detail = fmt.Sprintf("%s memory pressure recovered: PSI some avg10=%.2f%% (clear <= %.0f%%)", machine, pressure.SomeAvg10, memPressureClearPct)
			}
			events = append(events, api.MachineThresholdEvent{
				WorkerID:  workerID,
				Machine:   machine,
				Resource:  "memory_pressure",
				State:     state,
				Value:     pressure.SomeAvg10,
				Threshold: memPressureHighPct,
				Detail:    detail,
			})
		}
	}

	if disk.Total > 0 && diskReserve > 0 {
		high := 100 - diskReserve
		clearPct := max(0, high-diskHysteresisPct)
		next, changed, state := evalThreshold(disk.UsedPct, high, clearPct, h.diskHigh)
		h.diskHigh = next
		if changed {
			detail := fmt.Sprintf("%s disk use %s: %.1f%% used (threshold %.0f%%)", machine, state, disk.UsedPct, high)
			if state == "recovered" {
				detail = fmt.Sprintf("%s disk use recovered: %.1f%% used (clear <= %.0f%%)", machine, disk.UsedPct, clearPct)
			}
			events = append(events, api.MachineThresholdEvent{
				WorkerID:  workerID,
				Machine:   machine,
				Resource:  "disk",
				State:     state,
				Value:     disk.UsedPct,
				Threshold: high,
				Detail:    detail,
			})
		}
	}
	s.mu.Unlock()

	for i := range events {
		ev := events[i]
		s.store.event("", "machine-threshold", ev.Detail)
		s.events.send(api.Event{Type: api.EventMachineThreshold, MachineThreshold: &ev})
	}
}

func (s *Server) machineMetrics(id string) (api.WorkerMetricsResponse, error) {
	known := false
	s.mu.Lock()
	if s.workers[id] != nil {
		known = true
	}
	s.mu.Unlock()
	if !known {
		ws, err := s.store.workers()
		if err != nil {
			return api.WorkerMetricsResponse{}, err
		}
		for _, w := range ws {
			if w.ID == id && !w.Gone {
				known = true
				break
			}
		}
	}
	if !known {
		return api.WorkerMetricsResponse{}, fmt.Errorf("no machine %q", id)
	}
	s.mu.Lock()
	var samples []api.WorkerMetricSample
	if h := s.workerMetrics[id]; h != nil {
		samples = make([]api.WorkerMetricSample, len(h.samples))
		for i, smp := range h.samples {
			smp.Load = cloneLoad(smp.Load)
			smp.MemPressure = clonePressure(smp.MemPressure)
			samples[i] = smp
		}
	} else {
		samples = []api.WorkerMetricSample{}
	}
	s.mu.Unlock()
	return api.WorkerMetricsResponse{WorkerID: id, Samples: samples}, nil
}
