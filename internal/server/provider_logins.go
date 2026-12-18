package server

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/keys"
)

func legacyLoginPrefix(profile string) string { return profileParts(profile) + "login/" }

func loginPrefix(profile, agent string) string {
	provider := providerFor(builtinCredentialAdapters[agent], nil, agents.CredentialSignIn)
	if provider == "" {
		return legacyLoginPrefix(profile) + agent + "/"
	}
	return providerPart(profile, provider) + "login/" + agent + "/"
}

// ChatGPT's tokens are shared by account ID. Each adapter keeps its own
// selection, file format and placeholder history.
type chatGPTCredential struct {
	Secrets        []keys.Secret                  `json:"secrets"`
	Updated        time.Time                      `json:"updated"`
	ExpiresAt      time.Time                      `json:"expires_at"`
	RefreshAliases map[string]map[string][]string `json:"refresh_aliases,omitempty"`
}

func chatGPTPart(profile, account string) string {
	return providerPart(profile, "openai") + "accounts/" + accountSlot(account)
}

func (s *Server) chatGPTCredential(profile, account string) (chatGPTCredential, error) {
	var cred chatGPTCredential
	p, err := s.store.layerPart(chatGPTPart(profile, account))
	if err != nil || p.version == 0 {
		return cred, err
	}
	return cred, json.Unmarshal(p.content, &cred)
}

func isChatGPT(a *agents.Adapter) bool {
	if providerFor(a, nil, agents.CredentialSignIn) != "openai" {
		return false
	}
	builtin := builtinCredentialAdapters[a.Name]
	// Only share tokens with the built-in ChatGPT host scope and OAuth client.
	return builtin != nil && builtin.OAuth != nil && a.OAuth != nil &&
		a.OAuth.ClientID == builtin.OAuth.ClientID && a.TokenURL == builtin.TokenURL &&
		slices.Equal(a.Hosts, builtin.Hosts) && reflect.DeepEqual(a.Credentials, builtin.Credentials)
}

func chatGPTTokenKey(key string) string {
	switch key {
	case "access":
		return keys.Norm("access_token")
	case "refresh":
		return keys.Norm("refresh_token")
	default:
		return key
	}
}

// shareChatGPTSignIn stores the real tokens once, and returns the remaining
// per-adapter parts with references via their existing placeholders.
func shareChatGPTSignIn(in *storedLogin, cred chatGPTCredential) (chatGPTCredential, error) {
	if !in.updated.Before(cred.Updated) {
		for _, sec := range in.secrets {
			sec.Key = chatGPTTokenKey(sec.Key)
			sec.Placeholders = nil
			i := slices.IndexFunc(cred.Secrets, func(old keys.Secret) bool { return old.Key == sec.Key })
			if i < 0 {
				cred.Secrets = append(cred.Secrets, sec)
			} else {
				cred.Secrets[i] = sec
			}
		}
		cred.Updated, cred.ExpiresAt = in.updated, in.meta.ExpiresAt
	} else {
		// OpenCode has no ID token in its file. Keep the one from Codex
		// if that login was older and is still the only source for it.
		for _, sec := range in.secrets {
			sec.Key = chatGPTTokenKey(sec.Key)
			sec.Placeholders = nil
			if !slices.ContainsFunc(cred.Secrets, func(old keys.Secret) bool { return old.Key == sec.Key }) {
				cred.Secrets = append(cred.Secrets, sec)
			}
		}
	}
	files, err := placeholdered(in.files, in.secrets)
	if err != nil {
		return cred, err
	}
	in.files = files
	in.secrets = slices.Clone(in.secrets)
	for i := range in.secrets {
		in.secrets[i].Real = ""
	}
	return cred, nil
}

func (s *Server) readSharedSignIn(profile, agent string, in *storedLogin) error {
	cred, err := s.chatGPTCredential(profile, in.accountID)
	if err != nil {
		return err
	}
	swaps := map[string]string{}
	for i := range in.secrets {
		sec := &in.secrets[i]
		sec.Key = chatGPTTokenKey(sec.Key)
		j := slices.IndexFunc(cred.Secrets, func(x keys.Secret) bool { return x.Key == sec.Key })
		if j < 0 || len(sec.Placeholders) == 0 {
			return fmt.Errorf("incomplete stored ChatGPT credential")
		}
		canonical := cred.Secrets[j]
		swaps[sec.Placeholders[0]] = canonical.Real
		sec.Real = canonical.Real
		if aliases := cred.RefreshAliases[agent][sec.Key]; len(aliases) > 0 {
			for _, ph := range sec.Placeholders {
				if !slices.Contains(aliases, ph) {
					aliases = append(aliases, ph)
				}
			}
			sec.Placeholders = aliases
		}
	}
	in.files, err = placeholderedBy(in.files, swaps)
	in.meta.ExpiresAt = cred.ExpiresAt
	return err
}

func (s *Server) migrateProviderLogins(profile string) (map[string][]byte, []string, error) {
	prefix := legacyLoginPrefix(profile)
	parts, err := s.store.layerParts(prefix)
	if err != nil {
		return nil, nil, err
	}
	put := map[string][]byte{}
	var del []string
	shared := map[string]chatGPTCredential{}
	set, err := s.adapters()
	if err != nil {
		return nil, nil, err
	}
	for _, part := range slices.Sorted(maps.Keys(parts)) {
		agent, rest, ok := strings.Cut(strings.TrimPrefix(part, prefix), "/")
		dest := loginPrefix(profile, agent)
		if !ok || dest == prefix+agent+"/" {
			continue
		}
		if _, exists := put[dest+rest]; !exists {
			put[dest+rest] = parts[part].content
		}
		del = append(del, part)
		slot, files := strings.CutSuffix(rest, "/files")
		if !files || !isChatGPT(set[agent]) {
			continue
		}
		in, err := s.loadSignInAt(profile, agent, slot, prefix+agent+"/")
		if err != nil {
			return nil, nil, err
		}
		if in == nil {
			continue
		}
		in.accountID = accountHeaders(agent, in.files)["chatgpt-account-id"]
		if in.accountID == "" || len(in.secrets) == 0 ||
			cmp.Or(in.meta.ClientID, set[agent].OAuth.ClientID) != set[agent].OAuth.ClientID || in.meta.ClientSecret != "" {
			continue
		}
		shared[in.accountID], err = shareChatGPTSignIn(in, shared[in.accountID])
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(put, signInParts(profile, agent, slot, in))
	}
	for account, cred := range shared {
		put[chatGPTPart(profile, account)], _ = json.Marshal(cred)
	}
	return put, del, nil
}

// refreshSharedSignIn applies a refresh to the account both adapters project.
func (s *Server) refreshSharedSignIn(profile, account, agent string, changes []keys.Change, expires time.Time) error {
	cred, err := s.chatGPTCredential(profile, account)
	if err != nil || len(cred.Secrets) == 0 || len(changes) > 0 && !refreshes(cred.Secrets, changes) {
		return err
	}
	cred.Secrets = keys.ApplyChanges(cred.Secrets, changes)
	keep := 20
	if cfg, err := s.settings(); err == nil {
		keep = int(cfg.Int("keys.placeholders_kept"))
	}
	if cred.RefreshAliases == nil {
		cred.RefreshAliases = map[string]map[string][]string{}
	}
	aliases := cred.RefreshAliases[agent]
	if aliases == nil {
		aliases = map[string][]string{}
		cred.RefreshAliases[agent] = aliases
	}
	for i := range cred.Secrets {
		sec := &cred.Secrets[i]
		for _, ph := range sec.Placeholders {
			if ph != "" && !slices.Contains(aliases[sec.Key], ph) {
				aliases[sec.Key] = append([]string{ph}, aliases[sec.Key]...)
			}
		}
		aliases[sec.Key] = aliases[sec.Key][:min(len(aliases[sec.Key]), keep)]
		sec.Placeholders = nil
	}
	cred.Updated, cred.ExpiresAt = time.Now().UTC(), expires
	data, _ := json.Marshal(cred)
	_, _, err = s.store.putLayerPart(chatGPTPart(profile, account), -1, data)
	return err
}

// sealSignIn rewrites a shared projection after switching it to another slot.
func sealSignIn(in *storedLogin) (*storedLogin, error) {
	if in.accountID == "" {
		return in, nil
	}
	projection := *in
	_, err := shareChatGPTSignIn(&projection, chatGPTCredential{})
	return &projection, err
}

func sharedLoginName(profile, account string) string {
	return profLogin(profile, accountSlotPrefix+strings.ReplaceAll(url.PathEscape(account), ":", "%3A"))
}

func sharedLoginAccount(name string) (account, agent string, ok bool) {
	escaped, agent, found := strings.Cut(strings.TrimPrefix(name, accountSlotPrefix), ":")
	account, err := url.PathUnescape(escaped)
	return account, agent, found && strings.HasPrefix(name, accountSlotPrefix) && err == nil

}

// moveSignIns removes the shared credential when its last adapter removes it.
func (s *Server) moveSignIns(profile string, put map[string][]byte, del []string) error {
	prefix := providerPart(profile, "openai") + "login/"
	references, err := s.store.layerParts(prefix)
	if err != nil {
		return err
	}
	removed, kept := map[string]bool{}, map[string]bool{}
	for name, part := range references {
		if !strings.HasSuffix(name, "/account") || len(part.content) == 0 {
			continue
		}
		if _, replaced := put[name]; replaced || slices.Contains(del, name) {
			removed[string(part.content)] = true
		} else {
			kept[string(part.content)] = true
		}
	}
	for name, value := range put {
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, "/account") {
			kept[string(value)] = true
		}
	}
	for account := range removed {
		if !kept[account] {
			del = append(del, chatGPTPart(profile, account))
		}
	}
	return s.store.moveLayerParts(put, del, nil)
}
