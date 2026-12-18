package server

import (
	"cmp"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"

	"github.com/mouizahmed/hutch/internal/agents"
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
