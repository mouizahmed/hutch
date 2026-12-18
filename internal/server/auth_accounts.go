package server

import (
	"cmp"
	"encoding/json"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// An agent keeps one sign-in per account in a profile, told apart by the
// account its provider names (an email, login or account ID). The active one
// is primaryAccount, the one boxes, the keys proxy and refreshes use. Each
// other is kept under accountSlot with its files, keys and meta, and isn't
// refreshed. Making one active swaps them, and the newly active sign-in takes
// over the active one's placeholders: the copies boxes hold then stand for its
// tokens, so running agents use it on their next request.
const accountSlotPrefix = "account:"

func accountSlot(label string) string { return accountSlotPrefix + url.PathEscape(label) }

type storedLogin struct {
	label     string
	accountID string
	slot      string
	files     []guestproto.File
	secrets   []keys.Secret
	meta      authMeta
	updated   time.Time
}

// loadSignIn is the sign-in kept in slot, or nil.
func (s *Server) loadSignIn(prof, agent, slot string) (*storedLogin, error) {
	in, err := s.loadSignInAt(prof, agent, slot, loginPrefix(prof, agent))
	if err == nil && in != nil && in.accountID != "" {
		err = s.readSharedSignIn(prof, agent, in)
	}
	return in, err
}

func (s *Server) loadSignInAt(prof, agent, slot, prefix string) (*storedLogin, error) {
	fp, err := s.store.layerPart(prefix + slot + "/files")
	if err != nil || len(fp.content) == 0 {
		return nil, err
	}
	in := &storedLogin{slot: slot, updated: fp.updated}
	if err := json.Unmarshal(fp.content, &in.files); err != nil {
		return nil, err
	}
	kp, err := s.store.layerPart(prefix + slot + "/keys")
	if err != nil {
		return nil, err
	}
	if len(kp.content) > 0 {
		if err := json.Unmarshal(kp.content, &in.secrets); err != nil {
			return nil, err
		}
	}
	if in.meta, err = s.accountMeta(prof, agent, slot); err != nil {
		return nil, err
	}
	ref, err := s.store.layerPart(prefix + slot + "/account")
	if err != nil {
		return nil, err
	}
	in.accountID = string(ref.content)
	in.label = cmp.Or(loginAccount(in.files), in.meta.Account)
	return in, nil
}

// otherSignIns is an agent's sign-ins besides the active one, by label.
func (s *Server) otherSignIns(prof, agent string) ([]*storedLogin, error) {
	prefix := loginPrefix(prof, agent)
	parts, err := s.store.layerParts(prefix + accountSlotPrefix)
	if err != nil {
		return nil, err
	}
	var out []*storedLogin
	for name := range parts {
		slot, ok := strings.CutSuffix(strings.TrimPrefix(name, prefix), "/files")
		if !ok {
			continue
		}
		in, err := s.loadSignIn(prof, agent, slot)
		if err != nil {
			return nil, err
		}
		if in != nil {
			out = append(out, in)
		}
	}
	slices.SortFunc(out, func(a, b *storedLogin) int { return strings.Compare(a.label, b.label) })
	return out, nil
}

func signInParts(prof, agent, slot string, in *storedLogin) map[string][]byte {
	files, _ := json.Marshal(in.files)
	secrets, _ := json.Marshal(in.secrets)
	meta, _ := json.Marshal(in.meta)
	return map[string][]byte{
		loginPart(prof, agent, slot, "files"):   files,
		loginPart(prof, agent, slot, "keys"):    secrets,
		accountMetaPart(prof, agent, slot):      meta,
		loginPart(prof, agent, slot, "account"): []byte(in.accountID),
	}
}

func signInPartNames(prof, agent, slot string) []string {
	return []string{loginPart(prof, agent, slot, "files"), loginPart(prof, agent, slot, "keys"), accountMetaPart(prof, agent, slot), loginPart(prof, agent, slot, "account")}
}

// keepOtherSignIn makes way for a new sign-in to label as the active one: the
// active sign-in to another account moves beside it, and a stored one to label
// gives way to it. Without both labels to tell them apart, the new sign-in
// replaces the active one, as when there was one sign-in per agent.
func (s *Server) keepOtherSignIn(prof, agent, label string) (map[string][]byte, []string, error) {
	put := map[string][]byte{}
	if label == "" {
		return put, nil, nil
	}
	cur, err := s.loadSignIn(prof, agent, primaryAccount)
	if err != nil {
		return nil, nil, err
	}
	if cur != nil && cur.label != "" && cur.label != label {
		projection, err := sealSignIn(cur)
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(put, signInParts(prof, agent, accountSlot(cur.label), projection))
	}
	return put, signInPartNames(prof, agent, accountSlot(label)), nil
}

// storedSignIn is the stored sign-in to label besides the active one.
func (s *Server) storedSignIn(prof, agent, label string) (*storedLogin, error) {
	others, err := s.otherSignIns(prof, agent)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(others, func(in *storedLogin) bool { return in.label == label }); i >= 0 {
		return others[i], nil
	}
	return nil, rpc.Errorf(rpc.NotFound, "%s has no sign-in to %s in %s", agent, label, prof)
}

// activateSignIn makes next, a stored sign-in, the active one, keeping the
// active one beside it unless drop. Called with keysMu held.
func (s *Server) activateSignIn(prof, agent string, next *storedLogin, drop bool) error {
	cur, err := s.loadSignIn(prof, agent, primaryAccount)
	if err != nil {
		return err
	}
	put := map[string][]byte{}
	if cur != nil {
		keep := 20
		if cfg, err := s.settings(); err == nil {
			keep = int(cfg.Int("keys.placeholders_kept"))
		}
		next.secrets = takePlaceholders(next.secrets, cur.secrets, keep)
		if !drop {
			projection, err := sealSignIn(cur)
			if err != nil {
				return err
			}
			put = signInParts(prof, agent, accountSlot(cur.label), projection)
		}
	}
	projection, err := sealSignIn(next)
	if err != nil {
		return err
	}
	maps.Copy(put, signInParts(prof, agent, primaryAccount, projection))
	return s.moveSignIns(prof, put, signInPartNames(prof, agent, next.slot))
}

// takePlaceholders gives each of next's secrets the placeholders of from's
// secret of the same key, after its own newest, which carries its own claims
// when it's a JWT: boxes are written that one from now on.
func takePlaceholders(next, from []keys.Secret, keep int) []keys.Secret {
	out := slices.Clone(next)
	for i, sec := range out {
		j := slices.IndexFunc(from, func(f keys.Secret) bool { return f.Key == sec.Key })
		if j < 0 || len(sec.Placeholders) == 0 {
			continue
		}
		ph := []string{sec.Placeholders[0]}
		for _, p := range append(slices.Clone(from[j].Placeholders), sec.Placeholders[1:]...) {
			if !slices.Contains(ph, p) {
				ph = append(ph, p)
			}
		}
		out[i].Placeholders = ph[:min(len(ph), max(keep, 1))]
	}
	return out
}

// refreshes reports whether a refresh's changes are to secrets: one of them
// had the old value, or has the new one already (a retried store).
func refreshes(secrets []keys.Secret, changes []keys.Change) bool {
	return slices.ContainsFunc(changes, func(c keys.Change) bool {
		return c.Old != "" && slices.ContainsFunc(secrets, func(x keys.Secret) bool {
			return x.Key == c.Key && (x.Real == c.Old || x.Real == c.New)
		})
	})
}

// codexAuthMarker tells Codex's background servers which login they were
// started with (stopServersScript): the method, and the account once Codex
// has more than one sign-in. Called with keysMu held.
func (s *Server) codexAuthMarker(prof string, method authMethod) (string, error) {
	if method != signInMethod {
		return string(method), nil
	}
	others, err := s.otherSignIns(prof, "codex")
	if err != nil || len(others) == 0 {
		return string(method), err
	}
	cur, err := s.loadSignIn(prof, "codex", primaryAccount)
	if err != nil || cur == nil {
		return string(method), err
	}
	return "login/" + accountSlot(cur.label), nil
}

// rmSignIn removes an agent's sign-in to label, or the active one without a
// label; removing the active one makes another active. It reports false, and
// does nothing, when that's the agent's only sign-in. Called with keysMu held.
func (s *Server) rmSignIn(prof, agent, label string) (bool, error) {
	cur, err := s.loadSignIn(prof, agent, primaryAccount)
	if err != nil {
		return false, err
	}
	others, err := s.otherSignIns(prof, agent)
	if err != nil {
		return false, err
	}
	if label == "" || cur != nil && cur.label == label {
		if len(others) == 0 {
			return false, nil
		}
		return true, s.activateSignIn(prof, agent, others[0], true)
	}
	in, err := s.storedSignIn(prof, agent, label)
	if err != nil {
		return false, err
	}
	return true, s.moveSignIns(prof, nil, signInPartNames(prof, agent, in.slot))
}

// claudeAccountMoves approves, for Claude Code, going on with a conversation
// started under any of prof's Claude sign-ins under any other. Claude Code
// notices the account in ~/.claude.json change and, on the next message, asks
// whether the session may move to it. A switch between sign-ins is meant to
// carry running conversations over, so boxes hold the answer already.
func (s *Server) claudeAccountMoves(prof string) ([]guestproto.File, error) {
	cur, err := s.loadSignIn(prof, "claude", primaryAccount)
	if err != nil || cur == nil {
		return nil, err
	}
	others, err := s.otherSignIns(prof, "claude")
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, in := range append([]*storedLogin{cur}, others...) {
		if id := claudeLoginID(in.files); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	moves := map[string]bool{}
	for _, from := range ids {
		for _, to := range ids {
			if from != to {
				moves[from+">"+to] = true
			}
		}
	}
	if len(moves) == 0 {
		return nil, nil
	}
	data, _ := json.Marshal(map[string]any{"approvedAccountMoves": moves})
	return []guestproto.File{{Path: "~/.claude.json", Mode: 0o600, Data: data, Merge: true}}, nil
}

// claudeLoginID is how Claude Code names a sign-in's account in
// approvedAccountMoves, from the sign-in's ~/.claude.json, or "".
func claudeLoginID(files []guestproto.File) string {
	for _, f := range files {
		if f.Path != "~/.claude.json" {
			continue
		}
		var d struct {
			OAuthAccount struct {
				Account string `json:"accountUuid"`
				Org     string `json:"organizationUuid"`
			} `json:"oauthAccount"`
		}
		if json.Unmarshal(f.Data, &d) == nil && d.OAuthAccount.Account != "" && d.OAuthAccount.Org != "" {
			return "login:" + d.OAuthAccount.Account + ":" + d.OAuthAccount.Org
		}
	}
	return ""
}

// accountHeaders are the request headers the keys proxy sets for agent's
// active sign-in, from its files. Codex sends its ChatGPT account ID beside its
// token, from the auth.json it started with, and won't load another account's
// while it runs; OpenCode sends the one stored with its sign-in. The proxy
// sends the active one's, so a switch between sign-ins reaches them running.
func accountHeaders(agent string, files []guestproto.File) map[string]string {
	var id string
	for _, f := range files {
		switch {
		case agent == "codex" && f.Path == "~/.codex/auth.json":
			var d struct {
				Tokens struct {
					AccountID string `json:"account_id"`
				} `json:"tokens"`
			}
			if json.Unmarshal(f.Data, &d) == nil {
				id = d.Tokens.AccountID
			}
		case agent == "opencode" && f.Path == openCodeLoginPath:
			// OpenCode sends its stored sign-in's metadata.accountID.
			var d []struct {
				Value struct {
					Metadata struct {
						AccountID string `json:"accountID"`
					} `json:"metadata"`
				} `json:"value"`
			}
			if json.Unmarshal(f.Data, &d) == nil && len(d) > 0 {
				id = d[0].Value.Metadata.AccountID
			}
		}
		if id != "" {
			return map[string]string{"chatgpt-account-id": id}
		}
	}
	return nil
}
