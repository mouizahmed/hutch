package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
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

const providerMigrationPart = "migration/providers"

// foldProviderNameClashes removes old custom entries that now name a built-in.
// Conflicting keys are retained separately for recovery and reported by doctor.
func (s *Server) foldProviderNameClashes() error {
	names, err := s.profileNames()
	if err != nil {
		return err
	}
	put := map[string][]byte{}
	var del []string
	var warnings []string
	for _, profile := range names {
		recs, err := s.authRecords(profile)
		if err != nil {
			return err
		}
		for _, rec := range recs {
			id := strings.TrimPrefix(rec.ID, "provider/")
			spec, builtin := builtinProviderSpecs[id]
			if rec.Kind != "provider" || rec.ID != "provider/"+id || !builtin {
				continue
			}
			secrets, err := s.authSecrets(profile, rec.ID)
			if err != nil {
				return err
			}
			key, err := s.providerKey(profile, id)
			if err != nil {
				return err
			}
			if len(secrets) > 0 && secrets[0].Real != "" {
				if key.Value == "" {
					key = providerKey{Value: secrets[0].Real, Hosts: slices.Clone(spec.Hosts), Placeholders: secrets[0].Placeholders}
					put[providerKeyPart(profile, id)], _ = json.Marshal(key)
				} else {
					part := profileParts(profile) + "provider-clashes/" + id
					put[part], _ = json.Marshal(secrets)
					warnings = append(warnings, fmt.Sprintf("profile %s, provider %s: kept built-in key; conflicting custom key retained in %s", profile, id, part))
				}
			}
			del = append(del, authRecordPart(profile, rec.ID), authKeysPart(profile, rec.ID))
			log.Printf("credentials migration: folded custom provider %s in profile %s", id, profile)
		}
	}
	if len(warnings) > 0 {
		p, err := s.store.layerPart(providerMigrationPart)
		if err != nil {
			return err
		}
		var previous []string
		if p.version != 0 {
			if err := json.Unmarshal(p.content, &previous); err != nil {
				return err
			}
		}
		put[providerMigrationPart], _ = json.Marshal(append(previous, warnings...))
		for _, warning := range warnings {
			log.Printf("credentials migration: %s", warning)
		}
	}
	if len(del) == 0 {
		return nil
	}
	return s.store.moveLayerParts(put, del, nil)
}

func (s *Server) migrateProviderCredentials() error {
	done, err := s.store.layerPart(providerMigrationPart)
	if err != nil || done.version != 0 {
		return err
	}
	names, err := s.profileNames()
	if err != nil {
		return err
	}
	put := map[string][]byte{}
	var del, warnings []string
	for _, profile := range names {
		recs, err := s.authRecords(profile)
		if err != nil {
			return err
		}
		type candidate struct {
			record authRecord
			key    providerKey
		}
		var aliases []candidate
		winners := map[string]candidate{}
		for _, r := range recs {
			if r.Kind != "api_key" {
				continue
			}
			r.Provider = providerForKey(builtinCredentialAdapters[cmp.Or(r.Adapter, r.ID)], r.ID)
			if r.Provider == "" {
				continue
			}
			secrets, err := s.authSecrets(profile, r.ID)
			if err != nil {
				return err
			}
			if len(secrets) == 0 {
				continue
			}
			c := candidate{r, providerKey{Value: secrets[0].Real, Hosts: r.Hosts}}
			aliases = append(aliases, c)
			winner, ok := winners[r.Provider]
			if !ok || r.Updated.After(winner.record.Updated) {
				winners[r.Provider] = c
			}
			for i := range secrets {
				secrets[i].Real = ""
			}
			put[authRecordPart(profile, r.ID)], _ = json.Marshal(r)
			put[authKeysPart(profile, r.ID)], _ = json.Marshal(secrets)
		}
		for _, c := range aliases {
			r := c.record
			winner := winners[r.Provider]
			if c.key.Value != winner.key.Value {
				warnings = append(warnings, fmt.Sprintf("profile %s, provider %s: dropped key from %s and kept key from %s", profile, r.Provider, r.ID, winner.record.ID))
			} else {
				for _, host := range c.key.Hosts {
					if !slices.Contains(winner.key.Hosts, host) {
						winner.key.Hosts = append(winner.key.Hosts, host)
					}
				}
				winners[r.Provider] = winner
			}
		}
		for provider, winner := range winners {
			put[providerKeyPart(profile, provider)], _ = json.Marshal(winner.key)
		}
		loginParts, old, err := s.migrateProviderLogins(profile)
		if err != nil {
			return err
		}
		maps.Copy(put, loginParts)
		del = append(del, old...)
		prefix := profileParts(profile) + "active/"
		active, err := s.store.layerParts(prefix)
		if err != nil {
			return err
		}
		for part, value := range active {
			agent := strings.TrimPrefix(part, prefix)
			method := authMethod(value.content)
			put[activeAuthPart(profile, agent)] = encodeAuthSelection(builtinCredentialAdapters[agent], method)
			del = append(del, part)
		}
	}
	put[providerMigrationPart], _ = json.Marshal(warnings)
	if err := s.store.moveLayerParts(put, del, nil); err != nil {
		return err
	}
	for _, warning := range warnings {
		log.Printf("credentials migration: %s", warning)
	}
	return nil
}

const providerAliasMigrationPart = "migration/provider-aliases"
const providerBoxRewritePrefix = "migration/provider-box/"

func providerBoxRewritePart(box string) string { return providerBoxRewritePrefix + box }

// retireProviderAliases removes the per-agent alias records (<agent>,
// <agent>:<slot>) that migrateProviderCredentials left holding only
// placeholders. It runs once, after migrateAuthSelections has read them to
// infer what each agent uses: nothing but that migration reads them.
//
// Boxes may still hold an alias's placeholder, so each one joins its
// provider key's placeholders, and every box in a profile that had aliases is
// queued to have its placeholders and files rewritten. The deletions and the
// queue are committed together, so a crash leaves them to the next start, and
// boxes that are asleep or on a disconnected worker complete the rewrite when
// they next wake or reconnect.
func (s *Server) retireProviderAliases() error {
	done, err := s.store.layerPart(providerAliasMigrationPart)
	if err != nil || done.version != 0 {
		return err
	}
	records, err := s.allAuthRecords()
	if err != nil {
		return err
	}
	profiles := map[string]bool{}
	carried := map[string]providerKey{}
	var del []string
	for _, r := range records {
		if r.Kind != "api_key" || r.Provider == "" {
			continue
		}
		profiles[r.Profile] = true
		del = append(del, authRecordPart(r.Profile, r.ID), authKeysPart(r.Profile, r.ID))
		secs, err := s.authSecrets(r.Profile, r.ID)
		if err != nil {
			return err
		}
		part := providerKeyPart(r.Profile, r.Provider)
		key, ok := carried[part]
		if !ok {
			if key, err = s.providerKey(r.Profile, r.Provider); err != nil {
				return err
			}
		}
		for _, sec := range secs {
			for _, ph := range sec.Placeholders {
				if !slices.Contains(key.Placeholders, ph) {
					key.Placeholders = append(key.Placeholders, ph)
				}
			}
		}
		carried[part] = key
	}
	put := map[string][]byte{providerAliasMigrationPart: []byte("true")}
	if len(del) == 0 {
		return s.store.putLayerParts(put)
	}
	for part, key := range carried {
		if key.Value != "" {
			put[part], _ = json.Marshal(key)
		}
	}
	boxes, err := s.store.allBoxCredentials()
	if err != nil {
		return err
	}
	queued := 0
	for id, creds := range boxes {
		if profiles[keys.GrantProfile(creds)] {
			put[providerBoxRewritePart(id)] = []byte("true")
			queued++
		}
	}
	if err := s.store.moveLayerParts(put, del, nil); err != nil {
		return err
	}
	log.Printf("credentials migration: retired %d provider key alias records in %d profiles and queued %d boxes for a placeholder rewrite", len(del)/2, len(profiles), queued)
	return nil
}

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
	if err := s.store.deleteLayerPart(part); err != nil {
		return err
	}
	log.Printf("credentials migration: rewrote provider placeholders in %s", box)
	return nil
}
