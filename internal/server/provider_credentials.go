package server

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"strings"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
)

var builtinProviderSpecs = agents.BuiltinProviders()
var builtinCredentialAdapters = agents.Builtin()

func providerFor(a *agents.Adapter, spec *agents.APIKeySpec, kind agents.CredentialKind) string {
	if a == nil {
		return ""
	}
	for id, kinds := range a.Providers {
		p, ok := builtinProviderSpecs[id]
		if ok && slices.Contains(kinds, kind) && (spec == nil || p.KeyEnv == spec.Env) {
			return id
		}
	}
	return ""
}

func providerForKey(a *agents.Adapter, id string) string {
	if a == nil {
		return ""
	}
	spec := a.APIKey
	if _, slot, ok := strings.Cut(id, ":"); ok {
		sl, ok := a.APIKeys[slot]
		if !ok {
			return ""
		}
		spec = &sl
	}
	if spec == nil {
		return ""
	}
	return providerFor(a, spec, agents.CredentialKey)
}

func providerPart(profile, provider string) string {
	return profileParts(profile) + "providers/" + provider + "/"
}

type providerKey struct {
	Value string   `json:"value"`
	Hosts []string `json:"hosts"`
	// Placeholders stand for Value in boxes: one per provider, whichever
	// agent sends it. The first is the one boxes are given.
	Placeholders []string `json:"placeholders,omitempty"`
}

func providerKeyPart(profile, provider string) string {
	return providerPart(profile, provider) + "key"
}

func (s *Server) providerKey(profile, provider string) (providerKey, error) {
	var key providerKey
	p, err := s.store.layerPart(providerKeyPart(profile, provider))
	if err != nil || p.version == 0 {
		return key, err
	}
	return key, json.Unmarshal(p.content, &key)
}

// A box queued here by the upgrade that moved agents' keys to providers has its
// placeholders and files rewritten once, when it is next running and proxied.
const providerBoxRewritePrefix = "migration/provider-box/"

func providerBoxRewritePart(box string) string { return providerBoxRewritePrefix + box }

// rewriteProviderBoxes updates running boxes before installing their new
// proxy table. A failed write leaves the queue entry for the next push or wake.
func (s *Server) rewriteProviderBoxes(ctx context.Context, w *workerConn, boxes []api.Box) {
	pending, err := s.store.layerParts(providerBoxRewritePrefix)
	if err != nil {
		log.Printf("credentials migration: read box rewrite queue: %v", err)
		return
	}
	for _, box := range boxes {
		if box.Worker != w.id || box.State != api.BoxRunning || pending[providerBoxRewritePart(box.ID)].version == 0 {
			continue
		}
		if err := s.rewriteProviderBox(ctx, w, box.ID); err != nil {
			log.Printf("credentials migration: rewrite provider placeholders in %s: %v", box.ID, err)
		}
	}
}

func (s *Server) rewriteProviderBox(ctx context.Context, w *workerConn, box string) error {
	defer s.loginWrites.lock(box)()
	p, err := s.store.layerPart(providerBoxRewritePart(box))
	if err != nil || p.version == 0 || !s.proxied(ctx, w, box) {
		return err
	}
	creds, err := s.store.boxCredentials(box)
	if err != nil {
		return err
	}
	set, err := s.adapters()
	if err != nil {
		return err
	}
	s.keysMu.Lock()
	files, err := s.keyModeFiles(creds, set)
	s.keysMu.Unlock()
	if err != nil {
		return err
	}
	if err := s.boxKeys(ctx, w, box); err != nil {
		return err
	}
	if err := s.writeFiles(ctx, w, box, files); err != nil {
		return err
	}
	return s.finishProviderBoxRewrite(box)
}

func (s *Server) finishProviderBoxRewrite(box string) error {
	part := providerBoxRewritePart(box)
	p, err := s.store.layerPart(part)
	if err != nil || p.version == 0 {
		return err
	}
	log.Printf("credentials migration: rewrote provider placeholders in %s", box)
	return s.store.deleteLayerPart(part)
}
