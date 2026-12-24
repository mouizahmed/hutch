package server

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Environment secrets are sealed with the environment's key, so a copy of the database alone
// doesn't expose them.
func (s *Server) secretsKey(environment string) (durable.Key, string) {
	return s.master.EnvironmentKey(environment), "secrets/" + environment
}

// environmentSecretFiles returns the stored secrets of an environment and their digest.
func (s *Server) environmentSecretFiles(environment string) ([]guestproto.File, string, error) {
	digest, sealed, err := s.store.environmentSecrets(environment)
	if err != nil || sealed == nil {
		return nil, digest, err
	}
	k, aad := s.secretsKey(environment)
	plain, err := k.Open(aad, sealed)
	if err != nil {
		return nil, "", err
	}
	var files []guestproto.File
	if err := json.Unmarshal(plain, &files); err != nil {
		return nil, "", err
	}
	return files, digest, nil
}

func (s *Server) secretsGet(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.EnvironmentParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	var err error
	if p.Environment, err = s.resolveEnvironmentRef(p.Environment); err != nil {
		return nil, err
	}
	files, digest, err := s.environmentSecretFiles(p.Environment)
	if err != nil {
		return nil, err
	}
	for i := range files {
		files[i].Data = nil
	}
	return api.Secrets{Environment: p.Environment, Digest: digest, Files: files}, nil
}

func (s *Server) secretsPut(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.Secrets
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	e, err := s.lookupEnvironment(p.Environment)
	if err != nil {
		return nil, err
	}
	p.Environment = e.ID
	seen := make(map[string]bool, len(p.Files))
	for _, f := range p.Files {
		if seen[f.Path] {
			return nil, fmt.Errorf("duplicate secret path %q", f.Path)
		}
		seen[f.Path] = true
	}
	plain, err := json.Marshal(p.Files)
	if err != nil {
		return nil, err
	}
	k, aad := s.secretsKey(p.Environment)
	sealed := k.Seal(aad, plain)
	res := api.Secrets{Environment: p.Environment, Digest: api.SecretsDigest(p.Files)}
	if e.Isolated && len(p.Files) > 0 {
		res.Warning = "this environment is isolated, but the code in its boxes can read these files: don't store anything you wouldn't give that code"
	}
	return res, s.store.putEnvironmentSecrets(p.Environment, res.Digest, sealed)
}
