package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/link"
	"github.com/mouizahmed/hutch/internal/rpc"
)

var configLayers = map[string]config.Layer{"machine": config.Machine, "user": config.User}

func (s *Server) configGet(ctx context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	var c api.Configs
	var err error
	if c.Machine, err = s.store.config("machine"); err != nil {
		return nil, err
	}
	if c.User, err = s.store.config("user"); err != nil {
		return nil, err
	}
	ws, err := s.store.workers()
	if err != nil {
		return nil, err
	}
	c.On = map[string]api.ConfigDoc{}
	for _, w := range ws {
		if !w.Gone {
			if c.On[w.Name], err = s.store.config(machineDoc(w.ID)); err != nil {
				return nil, err
			}
		}
	}
	return c, nil
}

// machineDoc names the config holding one machine's own machine-layer values.
func machineDoc(workerID string) string { return "machine/" + workerID }

// machineNamed finds a machine by name (or ID).
func (s *Server) machineNamed(name string) (api.Worker, error) {
	ws, err := s.store.workers()
	if err != nil {
		return api.Worker{}, err
	}
	for _, w := range ws {
		if !w.Gone && (w.Name == name || w.ID == name) {
			return w, nil
		}
	}
	return api.Worker{}, fmt.Errorf("no machine %q (hutch machine lists them)", name)
}

func (s *Server) configPut(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ConfigPutParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	layer, ok := configLayers[p.Name]
	if !ok {
		return nil, fmt.Errorf("no config %q", p.Name)
	}
	d, err := config.Parse(layer, p.Name+" config", []byte(p.Content))
	if err != nil {
		return nil, err
	}
	name := p.Name
	if p.On != "" {
		w, err := s.machineNamed(p.On)
		if err != nil {
			return nil, err
		}
		if p.Name != "machine" {
			return nil, errors.New("only machine config is set per machine")
		}
		for _, k := range d.Keys() {
			if !config.PerMachine(k) {
				return nil, fmt.Errorf("%s is the same on every machine: set it with --machine, not --on", k)
			}
		}
		name = machineDoc(w.ID)
	}
	doc, conflict, err := s.store.putConfig(name, p.BaseVersion, p.Content)
	if err != nil {
		return nil, err
	}
	if !conflict {
		s.syncLinkAddress()
		for _, w := range s.connectedWorkers() {
			s.sendWorkerSettings(ctx, w)
		}
		s.pushKeys(ctx, nil)
	}
	return api.ConfigPutResult{Doc: doc, Conflict: conflict}, nil
}

// configSetUser sets one key of your config (the user layer hutchd keeps), or
// with value nil removes it, as hutch config set and unset do. The console sets
// each agent's default model and the default agent with it. A change made
// meanwhile is read again and the edit reapplied, so it never overwrites one.
func (s *Server) configSetUser(ctx context.Context, key string, value *string) (api.ConfigDoc, error) {
	path, err := config.SplitPath(key)
	if err != nil {
		return api.ConfigDoc{}, rpc.Errorf(rpc.Invalid, "%w", err)
	}
	k := config.Lookup(path)
	if k == nil {
		return api.ConfigDoc{}, rpc.Errorf(rpc.Invalid, "unknown key %s", key)
	}
	if !slices.Contains(k.Layers, config.User) {
		return api.ConfigDoc{}, rpc.Errorf(rpc.Invalid, "%s isn't set in your config", key)
	}
	var raw any
	if value != nil {
		if raw, err = k.FromString(*value); err == nil {
			_, err = k.Parse(raw)
		}
		if err != nil {
			return api.ConfigDoc{}, rpc.Errorf(rpc.Invalid, "%s: %w", key, err)
		}
	}
	for range 3 {
		doc, err := s.store.config("user")
		if err != nil {
			return api.ConfigDoc{}, err
		}
		text := []byte(doc.Content)
		if value == nil {
			text, err = config.Remove(text, path)
		} else {
			if strings.TrimSpace(string(text)) == "" {
				text = fmt.Appendf(nil, "version = %d\n", config.Version)
			}
			text, err = config.Set(text, path, raw)
		}
		if err != nil {
			return api.ConfigDoc{}, rpc.Errorf(rpc.Invalid, "%s: %w", key, err)
		}
		params, err := json.Marshal(api.ConfigPutParams{Name: "user", BaseVersion: doc.Version, Content: string(text)})
		if err != nil {
			return api.ConfigDoc{}, err
		}
		res, err := s.configPut(ctx, params, nil)
		if err != nil {
			return api.ConfigDoc{}, rpc.Errorf(rpc.Invalid, "%w", err)
		}
		if put := res.(api.ConfigPutResult); !put.Conflict {
			return put.Doc, nil
		}
	}
	return api.ConfigDoc{}, errors.New("your config kept changing; try again")
}

// configExplain resolves the effective configuration across machine, optional
// per-machine override, user, and optional environment layers, using the same
// resolution and output shape as `hutch config explain --json`.
func (s *Server) configExplain(environment, machine string) (api.ConfigExplainResult, error) {
	mDoc, err := s.store.config("machine")
	if err != nil {
		return api.ConfigExplainResult{}, err
	}
	srv, err := config.Parse(config.Machine, "machine config", []byte(mDoc.Content))
	if err != nil {
		return api.ConfigExplainResult{}, err
	}
	machineName := ""
	if machine != "" {
		w, err := s.machineNamed(machine)
		if err != nil {
			return api.ConfigExplainResult{}, rpc.Errorf(rpc.NotFound, "%s", err.Error())
		}
		machineName = w.Name
		ownDoc, err := s.store.config(machineDoc(w.ID))
		if err != nil {
			return api.ConfigExplainResult{}, err
		}
		own, err := config.Parse(config.Machine, w.Name+"'s machine config", []byte(ownDoc.Content))
		if err != nil {
			return api.ConfigExplainResult{}, err
		}
		srv = config.Overlay(srv, own)
	}
	uDoc, err := s.store.config("user")
	if err != nil {
		return api.ConfigExplainResult{}, err
	}
	usr, err := config.Parse(config.User, "user config", []byte(uDoc.Content))
	if err != nil {
		return api.ConfigExplainResult{}, err
	}
	docs := []*config.Doc{srv, usr}
	environmentID := ""
	if environment != "" {
		e, err := s.lookupEnvironment(environment)
		if err != nil {
			return api.ConfigExplainResult{}, err
		}
		// Grants are kept under the repository, as a checkout names it.
		environmentID = cmp.Or(e.RootRepo(), e.ID)
		text, err := s.environmentTOML(e)
		if err != nil {
			return api.ConfigExplainResult{}, err
		}
		pdoc, err := config.Parse(config.Environment, "hutch.toml", text)
		if err != nil {
			return api.ConfigExplainResult{}, err
		}
		docs = append(docs, pdoc)
	}
	c := config.New(docs...)
	c.EnvironmentID = environmentID
	return api.ExplainConfig(c, machineName), nil
}

// localID is this machine's worker ID.
func (s *Server) localID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.local
}

// ownAddress is machine.address as machine id's own config sets it (--on).
// One set for every machine names whichever machine led when it was set, so
// it's never taken for another's.
func (s *Server) ownAddress(id string) string {
	d, err := s.store.config(machineDoc(id))
	if err != nil {
		return ""
	}
	doc, err := config.Parse(config.Machine, "its own machine config", []byte(d.Content))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(config.New(doc).String("machine.address"))
}

// syncLinkAddress gives the lead record this machine's own machine.address
// once it's set or changed, so hutch config set --on <lead> machine.address
// moves where workers dial.
func (s *Server) syncLinkAddress() {
	addr := s.ownAddress(s.localID())
	l, err := s.store.link()
	if addr == "" || !link.Dialable(addr) || err != nil || l == nil || l.address == addr {
		return
	}
	if _, err := s.store.ensureLink(addr); err != nil {
		log.Printf("link address %s: %v", addr, err)
		return
	}
	log.Printf("link address: workers now dial %s", addr)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.checkLead(ctx); err != nil && !errors.Is(err, errNotLead) {
			log.Printf("lead record: %v", err)
		}
	}()
}

// settings resolves the machine and user layers as this machine has them, the
// config the server acts on.
func (s *Server) settings() (*config.Config, error) {
	s.mu.Lock()
	local := s.local
	s.mu.Unlock()
	return s.settingsOn(local)
}

// settingsOn resolves the config for one machine: its own machine-layer values
// over every machine's.
func (s *Server) settingsOn(workerID string) (*config.Config, error) {
	gen := s.store.configGen.Load()
	if c, ok := s.settingsCache.Load(workerID); ok && c.(cachedSettings).gen == gen {
		return c.(cachedSettings).cfg, nil
	}
	cfg, err := s.readSettings(workerID)
	if err == nil {
		s.settingsCache.Store(workerID, cachedSettings{gen, cfg})
	}
	return cfg, err
}

// machineSettings resolves the shared machine layer alone (cached by configGen).
func (s *Server) machineSettings() (*config.Config, error) {
	const cacheKey = "\x00machine"
	gen := s.store.configGen.Load()
	if c, ok := s.settingsCache.Load(cacheKey); ok && c.(cachedSettings).gen == gen {
		return c.(cachedSettings).cfg, nil
	}
	d, err := s.store.config("machine")
	if err != nil {
		return nil, err
	}
	doc, err := config.Parse(config.Machine, "machine config", []byte(d.Content))
	if err != nil {
		return nil, err
	}
	cfg := config.New(doc)
	s.settingsCache.Store(cacheKey, cachedSettings{gen, cfg})
	return cfg, nil
}

type cachedSettings struct {
	gen int64
	cfg *config.Config
}

// readSettings parses the config documents for one machine.
func (s *Server) readSettings(workerID string) (*config.Config, error) {
	var docs []*config.Doc
	for name, layer := range configLayers {
		d, err := s.store.config(name)
		if err != nil {
			return nil, err
		}
		doc, err := config.Parse(layer, name+" config", []byte(d.Content))
		if err != nil {
			return nil, err
		}
		if name == "machine" && workerID != "" {
			if d, err = s.store.config(machineDoc(workerID)); err != nil {
				return nil, err
			}
			own, err := config.Parse(layer, "its own machine config", []byte(d.Content))
			if err != nil {
				return nil, err
			}
			doc = config.Overlay(doc, own)
		}
		docs = append(docs, doc)
	}
	return config.New(docs...), nil
}

// sendWorkerSettings sends a worker the server settings it uses, the bucket, and
// the keys of the environments whose boxes it hosts.
func (s *Server) sendWorkerSettings(ctx context.Context, w *workerConn) {
	p, err := s.workerSettings(ctx, w)
	if err != nil {
		log.Printf("worker %s: settings: %v", w.id, err)
		return
	}
	if w.sess == nil {
		return // a test's worker
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := rpc.Call(ctx, w.sess, api.WorkerSettings, p, nil); err != nil {
		log.Printf("worker %s: settings: %v", w.id, err)
	}
}

// workerSettings are a worker's settings. Only the lead's own worker gets the
// bucket's key; the others get URLs for what they do in the bucket without the
// lead, and ask the lead for the rest.
func (s *Server) workerSettings(ctx context.Context, w *workerConn) (api.WorkerSettingsParams, error) {
	c, err := s.settingsOn(w.id)
	if err != nil {
		return api.WorkerSettingsParams{}, err
	}
	p := api.NewWorkerSettings(c)
	if v := s.vault.Load(); v != nil {
		s.mu.Lock()
		local := w.id == s.local
		s.mu.Unlock()
		if local {
			cfg := v.cfg
			p.Bucket = &cfg
		} else {
			p.BucketURLs = s.bucketURLs(v, w.id)
			if w.info.Link < 2 {
				log.Printf("worker %s: hutchd %s can't write to the bucket without its key: upgrade it, or its boxes' snapshots stay on it", w.id, w.info.Version)
			}
		}
		p.Keys = map[string][]byte{}
		s.mu.Lock()
		environments := maps.Clone(w.environments)
		s.mu.Unlock()
		for environment := range environments {
			k := s.master.EnvironmentKey(environment)
			p.Keys[environment] = k[:]
			// A removed template's record isn't written again.
			if !strings.HasPrefix(environment, durable.SharedPrefix) || s.templateRecorded(environment) {
				s.environmentRecord(ctx, environment)
			}
		}
	}
	return p, nil
}

type hostEnvironmentKey struct {
	w           *workerConn
	environment string
}

var hostEnvironmentInFlight sync.Map // hostEnvironmentKey -> chan struct{}

// hostEnvironment gives a worker an environment's key, and its boxes' logins, before it
// gets the environment's boxes. Concurrent callers for the same worker and environment
// wait until the key RPCs finish.
func (s *Server) hostEnvironment(ctx context.Context, w *workerConn, environment string) {
	if environment == "" {
		return
	}
	key := hostEnvironmentKey{w: w, environment: environment}
	s.mu.Lock()
	known := w.environments[environment]
	if !known {
		w.environments[environment] = true
		done := make(chan struct{})
		hostEnvironmentInFlight.Store(key, done)
		s.mu.Unlock()
		defer func() {
			hostEnvironmentInFlight.Delete(key)
			close(done)
		}()
		s.sendWorkerSettings(ctx, w)
		s.pushKeys(ctx, w)
		return
	}
	ch, waiting := hostEnvironmentInFlight.Load(key)
	s.mu.Unlock()
	if waiting {
		select {
		case <-ch.(chan struct{}):
		case <-ctx.Done():
		}
	}
}

// runNoBoxes sets machine.run_boxes = false in machine id's own config, which
// has no box runtime; set to true, it's set back on its next connection.
func (s *Server) runNoBoxes(id string) error {
	c, err := s.settingsOn(id)
	if err != nil || !c.Bool("machine.run_boxes") {
		return err
	}
	d, err := s.store.config(machineDoc(id))
	if err != nil {
		return err
	}
	p, _ := config.SplitPath("machine.run_boxes")
	text, err := config.Set([]byte(d.Content), p, false)
	if err != nil {
		return err
	}
	_, conflict, err := s.store.putConfig(machineDoc(id), d.Version, string(text))
	if err == nil && conflict {
		return s.runNoBoxes(id) // it was changed as this one was read
	}
	return err
}
