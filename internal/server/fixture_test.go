package server

import (
	"encoding/json"
	"testing"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
)

// loginKeysPart is the secrets in an OAuth login's files, with their placeholders.
func loginKeysPart(p, adapter string) string { return loginPart(p, adapter, primaryAccount, "keys") }

// putLoginSecrets stores the secrets of a login whose files are already stored.
func (s *Server) putLoginSecrets(profile, adapter string, secrets []keys.Secret) error {
	data, _ := json.Marshal(secrets)
	_, _, err := s.store.putLayerPart(loginKeysPart(profile, adapter), -1, data)
	return err
}

// syncSecrets stores the secrets found in a login's files, keeping the
// placeholders of those it already had.
func (s *Server) syncSecrets(profile string, a *agents.Adapter, files []guestproto.File) error {
	old, err := s.loginSecrets(profile, a.Name)
	if err != nil {
		return err
	}
	secrets, err := sealLoginSecrets(a, files, old)
	if err != nil {
		return err
	}
	return s.putLoginSecrets(profile, a.Name, secrets)
}

// putLayer stores l as a write of the user layer does, its files apart.
func putLayer(t *testing.T, st *store, l api.UserLayer) {
	t.Helper()
	meta, also, err := splitLayer(l)
	if err == nil {
		_, _, err = st.putLayerPartWith("config", 0, meta, also)
	}
	if err != nil {
		t.Fatal(err)
	}
}
