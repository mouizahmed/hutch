package server

import (
	"context"
	"encoding/json"
	"log"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func (s *Server) pinImage(name string) func() {
	if name == api.DefaultImage {
		return func() {}
	}
	s.imageMu.Lock()
	if s.imagePins == nil {
		s.imagePins = make(map[string]int)
	}
	s.imagePins[name]++
	s.imageMu.Unlock()
	return func() {
		s.imageMu.Lock()
		s.imagePins[name]--
		if s.imagePins[name] == 0 {
			delete(s.imagePins, name)
		}
		s.imageMu.Unlock()
		go s.sweepImages()
	}
}

func (s *Server) imageKeepList() ([]string, error) {
	keep := maps.Clone(s.imagePins)
	if keep == nil {
		keep = make(map[string]int)
	}
	ids, err := s.store.environments()
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		e, err := s.store.environment(id)
		if err != nil {
			return nil, err
		}
		r, err := s.store.recipe(id, 0)
		if err != nil {
			return nil, err
		}
		cfg, err := s.settingsWith(e, r.files["hutch.toml"])
		if err != nil {
			return nil, err
		}
		keep[templateImageName(e.Slug, api.TemplateParams{Image: cfg.String("image"), Recipe: r.files})]++
		v, err := s.store.latestTemplate(id)
		if err != nil {
			return nil, err
		}
		if v.Version > 0 {
			raw, err := s.store.templateParams(id, v.Version)
			if err != nil {
				return nil, err
			}
			var p api.TemplateParams
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				return nil, err
			}
			keep[templateImageName(e.Slug, p)]++
		}
	}
	return slices.Sorted(maps.Keys(keep)), nil
}

// sweepAgain is when a machine that was building an image is swept again: a build
// that was called off goes on there for a moment.
var sweepAgain = 10 * time.Second

func (s *Server) sweepImages(workers ...*workerConn) {
	// A build or boot must register before the list is made or start after its sweep.
	s.imageMu.Lock()
	defer s.imageMu.Unlock()
	if len(workers) == 0 {
		s.mu.Lock()
		workers = slices.Collect(maps.Values(s.workers))
		s.mu.Unlock()
	}
	keep, err := s.imageKeepList()
	if err != nil {
		log.Printf("keep images: %v", err)
		return
	}
	var all sync.WaitGroup
	for _, w := range workers {
		all.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			busy := false
			if err := rpc.Call(ctx, w.sess, api.ImageSweep, keep, &busy); err != nil {
				log.Printf("sweep images on %s: %v", w.id, err)
			} else if busy {
				time.AfterFunc(sweepAgain, func() { s.sweepImages(w) })
			}
		})
	}
	all.Wait()
}
