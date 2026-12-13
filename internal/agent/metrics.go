//go:build linux

package agent

import (
	"context"
	"log"
	"os"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/worker"
)

const metricsInterval = 5 * time.Second

func sampleLoadAvg() *api.LoadAvg {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return nil
	}
	load, err := parseLoadAvg(string(b))
	if err != nil {
		return nil
	}
	return &load
}

func sampleMemoryPressure() *api.MemoryPressure {
	b, err := os.ReadFile("/proc/pressure/memory")
	if err != nil {
		return nil
	}
	mp, ok := parseMemoryPressure(string(b))
	if !ok {
		return nil
	}
	return &mp
}

func collectHostMetrics(root string) api.WorkerMetricsParams {
	total, avail := worker.HostMemory()
	return api.WorkerMetricsParams{
		At:           time.Now().UTC(),
		Disk:         diskUsage(root),
		MemTotal:     total,
		MemAvailable: avail,
		Load:         sampleLoadAvg(),
		MemPressure:  sampleMemoryPressure(),
	}
}

func (m *monitor) reportMetrics(ctx context.Context, server *atomic.Pointer[yamux.Session]) {
	sess := server.Load()
	if sess == nil || m.w == nil {
		return
	}
	p := collectHostMetrics(m.w.Root)
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := rpc.Call(rctx, sess, api.WorkerMetrics, p, nil); err != nil {
		log.Printf("metrics: report: %v", err)
	}
}
