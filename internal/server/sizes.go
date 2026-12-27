package server

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func (s *Server) sizesList(ctx context.Context, current api.BoxSize, _ *rpc.Out) (any, error) {
	return s.sizeFits(ctx, current, "")
}

// imageBoxSize is what a box from image gets when none is asked for.
func (s *Server) imageBoxSize(image string) (api.BoxSize, error) {
	cfg, err := s.settings()
	if err != nil {
		return api.BoxSize{}, err
	}
	if image != api.DefaultImage {
		return api.BoxSize{CPU: int(cfg.Int("size.cpu")), MemMiB: int(cfg.Size("size.memory") >> 20)}, nil
	}
	vcpus, memMiB, err := setSize(cfg)
	template := s.defaultTemplateSize()
	return api.BoxSize{CPU: cmp.Or(vcpus, template.vcpus), MemMiB: cmp.Or(memMiB, template.memMiB)}, err
}

// sizeFits lists the sizes with current marked, or when none is given, the size
// of a new box from image, else your configured size.
func (s *Server) sizeFits(ctx context.Context, current api.BoxSize, image string) ([]api.SizeFit, error) {
	if current == (api.BoxSize{}) {
		cfg, err := s.settings()
		if err != nil {
			return nil, err
		}
		current = api.BoxSize{CPU: int(cfg.Int("size.cpu")), MemMiB: int(cfg.Size("size.memory") >> 20)}
		if image != "" {
			if current, err = s.imageBoxSize(image); err != nil {
				return nil, err
			}
		}
	}
	if current.CPU <= 0 || current.MemMiB <= 0 {
		return nil, rpc.Errorf(rpc.Invalid, "cpu and mem_mib must both be positive integers")
	}

	res, err := s.workerList(ctx, nil, nil)
	if err != nil {
		return nil, err
	}
	sizes := api.BoxSizes(current)
	fits := make([]api.SizeFit, 0, len(sizes))
	for _, sz := range sizes {
		memory := mib(sz.MemMiB)
		if sz.MemMiB%1024 != 0 {
			memory = fmt.Sprintf("%d MiB", sz.MemMiB)
		}
		fits = append(fits, api.SizeFit{
			CPU: sz.CPU, Memory: memory, Current: sz == current, Fits: map[string]int{},
		})
	}

	for _, w := range res.([]api.Worker) {
		if w.Gone || !w.Online || w.MemMiB <= 0 {
			continue
		}
		cfg, err := s.settingsOn(w.ID)
		if err != nil {
			return nil, err
		}
		canRun := !w.Draining && !w.NoBoxes && cfg.Bool("machine.run_boxes")
		margin := cfg.Percent("machine.memory_margin") / 100
		gvisor := api.GVisorClass(w.Class)
		for i, sz := range sizes {
			count := 0
			if canRun {
				count = sz.CountFits(w.CPUs, w.MemMiB, w.ReservedMiB, margin, gvisor)
			}
			fits[i].Fits[w.Name] = count
			if gvisor {
				fits[i].Caps = append(fits[i].Caps, w.Name)
			}
		}
	}
	return fits, nil
}

func (s *Server) httpSizes(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	var current api.BoxSize
	q := r.URL.Query()
	if q.Has("cpu") || q.Has("mem_mib") {
		cpu, cpuErr := strconv.Atoi(q.Get("cpu"))
		memory, memErr := strconv.Atoi(q.Get("mem_mib"))
		if cpuErr != nil || memErr != nil || cpu <= 0 || memory <= 0 {
			writeJSONError(w, http.StatusBadRequest, "cpu and mem_mib must both be positive integers")
			return
		}
		current = api.BoxSize{CPU: cpu, MemMiB: memory}
	}
	res, err := s.sizeFits(r.Context(), current, q.Get("image"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
