package server

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A provider holds several API keys in a profile, one in use. The one in use
// is stored where the single key always was, so everything that reads a
// provider's key keeps working; the others are spare keys beside it. All of
// them stand behind the provider's one placeholder, so switching changes what
// the proxy swaps in and no box needs rewriting.

func providerSparePart(profile, provider string) string {
	return providerPart(profile, provider) + "spare"
}

// spareKeys are the provider's keys that aren't in use.
func (s *Server) spareKeys(profile, provider string) ([]string, error) {
	p, err := s.store.layerPart(providerSparePart(profile, provider))
	if err != nil || p.version == 0 {
		return nil, err
	}
	var out []string
	return out, json.Unmarshal(p.content, &out)
}

func (s *Server) putSpareKeys(profile, provider string, spare []string) error {
	part := providerSparePart(profile, provider)
	if len(spare) == 0 {
		return s.store.deleteLayerPart(part)
	}
	data, _ := json.Marshal(spare)
	_, _, err := s.store.putLayerPart(part, -1, data)
	return err
}

// heldKeys is the provider's key in use, "" if none, and its spare keys. A
// custom provider that doesn't exist is an error.
func (s *Server) heldKeys(profile, name string) (string, []string, error) {
	var active string
	if _, builtin := builtinProviderSpecs[name]; builtin {
		key, err := s.providerKey(profile, name)
		if err != nil {
			return "", nil, err
		}
		active = key.Value
	} else {
		s.keysMu.Lock()
		rec, err := s.authRecord(profile, "provider/"+name)
		var secs []keys.Secret
		if err == nil && rec == nil {
			err = rpc.Errorf(rpc.NotFound, "no provider %q", name)
		}
		if err == nil {
			secs, err = s.authSecrets(profile, rec.ID)
		}
		s.keysMu.Unlock()
		if err != nil {
			return "", nil, err
		}
		if len(secs) > 0 {
			active = secs[0].Real
		}
	}
	spare, err := s.spareKeys(profile, name)
	return active, spare, err
}

// setProviderKey seals value as the key in use, keeping the provider's placeholders.
func (s *Server) setProviderKey(ctx context.Context, profile, name, value string) error {
	if builtin, ok := builtinProviderSpecs[name]; ok {
		return s.storeProviderKey(ctx, profile, name, value, slices.Clone(builtin.Hosts))
	}
	s.keysMu.Lock()
	rec, err := s.authRecord(profile, "provider/"+name)
	s.keysMu.Unlock()
	if err != nil {
		return err
	}
	if rec == nil {
		return rpc.Errorf(rpc.NotFound, "no provider %q", name)
	}
	rec.Updated = time.Now().UTC()
	return s.storeProvider(ctx, *rec, value)
}

// addProviderKey seals value and makes it the key in use; the one that was
// stays as a spare. Two different keys can't end alike, since the end is
// what tells them apart.
func (s *Server) addProviderKey(ctx context.Context, profile, name, value string) error {
	s.keyOps.Lock()
	defer s.keyOps.Unlock()
	active, spare, err := s.heldKeys(profile, name)
	if err != nil {
		return err
	}
	if value == active {
		return nil
	}
	for _, k := range append(slices.Clone(spare), active) {
		if k != value && k != "" && keyHint(k) == keyHint(value) {
			return rpc.Errorf(rpc.Conflict, "%s already has a different key ending …%s; remove it first", name, keyHint(k))
		}
	}
	spare = slices.DeleteFunc(slices.Clone(spare), func(k string) bool { return k == value })
	if active != "" {
		spare = append(spare, active)
	}
	if err := s.setProviderKey(ctx, profile, name, value); err != nil {
		return err
	}
	return s.putSpareKeys(profile, name, spare)
}

// useProviderKey makes the key ending in hint the one in use.
func (s *Server) useProviderKey(ctx context.Context, profile, name, hint string) error {
	s.keyOps.Lock()
	defer s.keyOps.Unlock()
	active, spare, err := s.heldKeys(profile, name)
	if err != nil {
		return err
	}
	if active != "" && keyHint(active) == hint {
		return nil
	}
	i := slices.IndexFunc(spare, func(k string) bool { return keyHint(k) == hint })
	if i < 0 {
		return rpc.Errorf(rpc.NotFound, "%s has no key ending …%s", name, hint)
	}
	next := spare[i]
	spare = slices.Delete(slices.Clone(spare), i, i+1)
	if active != "" {
		spare = append(spare, active)
	}
	if err := s.setProviderKey(ctx, profile, name, next); err != nil {
		return err
	}
	return s.putSpareKeys(profile, name, spare)
}

// removeKeyWithHint removes the key ending in hint, or the one in use when
// hint is empty. Removing the one in use puts a spare in its place.
func (s *Server) removeKeyWithHint(ctx context.Context, profile, name, hint string) error {
	s.keyOps.Lock()
	defer s.keyOps.Unlock()
	active, spare, err := s.heldKeys(profile, name)
	if err != nil {
		return err
	}
	if hint != "" && (active == "" || keyHint(active) != hint) {
		i := slices.IndexFunc(spare, func(k string) bool { return keyHint(k) == hint })
		if i < 0 {
			return rpc.Errorf(rpc.NotFound, "%s has no key ending …%s", name, hint)
		}
		return s.putSpareKeys(profile, name, slices.Delete(slices.Clone(spare), i, i+1))
	}
	if len(spare) > 0 {
		if err := s.setProviderKey(ctx, profile, name, spare[0]); err != nil {
			return err
		}
		return s.putSpareKeys(profile, name, spare[1:])
	}
	if _, builtin := builtinProviderSpecs[name]; builtin {
		return s.removeProviderKey(ctx, profile, name)
	}
	return s.removeCustomKey(ctx, profile, name)
}

// keyList is the keys a provider holds as the API shows them, by hint.
func keyList(active string, spare []string) []api.ProviderKey {
	var out []api.ProviderKey
	for _, k := range append(slices.Clone(spare), active) {
		if k != "" {
			out = append(out, api.ProviderKey{Hint: keyHint(k), Active: k == active})
		}
	}
	slices.SortFunc(out, func(a, b api.ProviderKey) int { return strings.Compare(a.Hint, b.Hint) })
	return out
}
