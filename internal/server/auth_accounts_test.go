package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

type rtErr struct{}

func (rtErr) RoundTrip(*http.Request) (*http.Response, error) { return nil, errors.New("offline") }

// signInClaude signs in to Claude in profile as email, as hutch login does.
func signInClaude(t *testing.T, s *Server, profile, email, access, refresh string) api.AuthEntry {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"account": map[string]any{"uuid": "uuid-" + email, "email_address": email}, "organization": map[string]any{"uuid": "org-" + email}})
	tok := &auth.Token{AccessToken: access, RefreshToken: refresh, Raw: raw}
	e, err := s.storeHostOAuthToken(t.Context(), &oauthSession{adapter: "claude", profile: profile, flow: agents.OAuthPKCE}, tok)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// claudeSignIns is the profile's Claude sign-ins: account label → active.
func claudeSignIns(t *testing.T, s *Server, profile string) map[string]bool {
	t.Helper()
	entries, err := s.collectAuthStatus(profile)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, e := range entries {
		if e.Name == "claude" && e.Kind == "oauth" {
			out[e.Account] = e.Active
		}
	}
	return out
}

// proxiedReal is the real token the keys proxy swaps in for placeholder of the
// profile's Claude login, or "" when it swaps none.
func proxiedReal(t *testing.T, s *Server, profile, placeholder string) string {
	t.Helper()
	tbl, err := s.keysTable()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range tbl.Logins {
		if l.Name != profLogin(profile, "claude") {
			continue
		}
		for _, sec := range l.Secrets {
			if slices.Contains(sec.Placeholders, placeholder) {
				return sec.Real
			}
		}
	}
	return ""
}

func boxAccessToken(t *testing.T, m *moveBoxes, box string) string {
	t.Helper()
	var f struct {
		OAuth struct {
			AccessToken string `json:"accessToken"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal([]byte(m.read(box, ".claude/.credentials.json")), &f); err != nil || f.OAuth.AccessToken == "" {
		t.Fatalf("%s has no Claude login: %v", box, err)
	}
	return f.OAuth.AccessToken
}

func TestSeveralClaudeSignIns(t *testing.T) {
	m := newMoveBoxes(t)
	m.s.authHTTPClient = &http.Client{Transport: rtErr{}}
	ctx := t.Context()
	m.box(t, "b1", "work:claude")
	if err := m.s.store.setThreads("b1", []api.Thread{{Box: "b1", N: 1, Agent: "claude", State: api.ThreadWorking}}); err != nil {
		t.Fatal(err)
	}
	ph := boxAccessToken(t, m, "b1")
	if got := proxiedReal(t, m.s, "work", ph); got != "sk-ant-oat01-work-access-0001" {
		t.Fatalf("before: proxy swaps in %q", got)
	}

	// A sign-in to another account is kept beside the first and becomes active.
	if e := signInClaude(t, m.s, "work", "second@example.com", "sk-ant-oat01-second-access-02", "sk-ant-ort01-second-refresh-02"); !e.Active || e.Account != "second@example.com" {
		t.Fatalf("second sign-in = %+v", e)
	}
	if got := claudeSignIns(t, m.s, "work"); len(got) != 2 || got["me@acme.example"] || !got["second@example.com"] {
		t.Fatalf("after adding: %v", got)
	}
	if got := proxiedReal(t, m.s, "work", ph); got != "sk-ant-oat01-second-access-02" {
		t.Fatalf("after adding: proxy swaps in %q", got)
	}

	// Signing in again to a stored account updates it and makes it active.
	signInClaude(t, m.s, "work", "me@acme.example", "sk-ant-oat01-work-access-0002", "sk-ant-ort01-work-refresh-0002")
	if got := claudeSignIns(t, m.s, "work"); len(got) != 2 || !got["me@acme.example"] || got["second@example.com"] {
		t.Fatalf("after updating: %v", got)
	}
	if got := proxiedReal(t, m.s, "work", ph); got != "sk-ant-oat01-work-access-0002" {
		t.Fatalf("after updating: proxy swaps in %q", got)
	}

	// Switching is live: the running box keeps its terminals, its next request
	// carries the other account's token, and its files name the other account.
	raw, _ := json.Marshal(api.AuthUseParams{Name: "claude", Profile: "work", Account: "second@example.com"})
	res, err := m.s.authUse(ctx, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := res.(api.AuthUseResult); len(r.Restart) != 0 {
		t.Fatalf("restart = %+v", r.Restart)
	}
	if got := proxiedReal(t, m.s, "work", boxAccessToken(t, m, "b1")); got != "sk-ant-oat01-second-access-02" {
		t.Fatalf("after switching: the box's rewritten placeholder swaps in %q", got)
	}
	// Claude Code asks before a conversation moves to another account; the
	// box has approved moves between the profile's sign-ins both ways.
	var cfg struct {
		Account struct {
			Email string `json:"emailAddress"`
		} `json:"oauthAccount"`
		Moves map[string]bool `json:"approvedAccountMoves"`
	}
	if err := json.Unmarshal([]byte(m.read("b1", ".claude.json")), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Account.Email != "second@example.com" {
		t.Fatalf("after switching: .claude.json names %q", cfg.Account.Email)
	}
	me, second := "login:uuid-me@acme.example:org-me@acme.example", "login:uuid-second@example.com:org-second@example.com"
	if len(cfg.Moves) != 2 || !cfg.Moves[me+">"+second] || !cfg.Moves[second+">"+me] {
		t.Fatalf("approvedAccountMoves = %v", cfg.Moves)
	}
	if got := proxiedReal(t, m.s, "work", ph); got != "sk-ant-oat01-second-access-02" {
		t.Fatalf("after switching: proxy swaps in %q", got)
	}
	if got := claudeSignIns(t, m.s, "work"); !got["second@example.com"] || got["me@acme.example"] {
		t.Fatalf("after switching: %v", got)
	}
	// A new box gets the active account's files.
	m.box(t, "b2", "work:claude")
	if got := m.read("b2", ".claude.json"); !strings.Contains(got, "second@example.com") {
		t.Fatalf("new box: .claude.json = %s", got)
	}
	if got := proxiedReal(t, m.s, "work", boxAccessToken(t, m, "b2")); got != "sk-ant-oat01-second-access-02" {
		t.Fatalf("new box: proxy swaps in %q", got)
	}

	// A refresh of the account switched away from lands on it, not on the
	// active one, so its rotated refresh token isn't lost.
	refresh := api.KeysRefreshedParams{Adapter: "work:claude", Changes: []keys.Change{
		{Key: keys.Norm("refreshToken"), Old: "sk-ant-ort01-work-refresh-0002", New: "sk-ant-ort01-work-refresh-0003", Placeholder: "made-up-placeholder-3"},
		{Key: keys.Norm("accessToken"), Old: "sk-ant-oat01-work-access-0002", New: "sk-ant-oat01-work-access-0003", Placeholder: "made-up-placeholder-4"},
	}}
	if err := m.s.storeRefresh(&refresh); err != nil {
		t.Fatal(err)
	}
	if got := proxiedReal(t, m.s, "work", ph); got != "sk-ant-oat01-second-access-02" {
		t.Fatalf("after the other's refresh: proxy swaps in %q", got)
	}

	// Removing the active sign-in makes the other active, with the refreshed tokens.
	raw, _ = json.Marshal(api.AuthRmParams{Name: "claude", Profile: "work", Account: "second@example.com"})
	if _, err := m.s.authRm(ctx, raw, nil); err != nil {
		t.Fatal(err)
	}
	if got := claudeSignIns(t, m.s, "work"); len(got) != 1 || !got["me@acme.example"] {
		t.Fatalf("after removing: %v", got)
	}
	if got := proxiedReal(t, m.s, "work", ph); got != "sk-ant-oat01-work-access-0003" {
		t.Fatalf("after removing: proxy swaps in %q", got)
	}
	if got := m.read("b1", ".claude.json"); !strings.Contains(got, "me@acme.example") || proxiedReal(t, m.s, "work", boxAccessToken(t, m, "b1")) != "sk-ant-oat01-work-access-0003" {
		t.Fatalf("after removing: .claude.json = %s", got)
	}
	raw, _ = json.Marshal(api.AuthUseParams{Name: "claude", Profile: "work", Account: "nobody@example.com"})
	if _, err := m.s.authUse(ctx, raw, nil); rpc.KindOf(err) != rpc.NotFound {
		t.Fatalf("unknown account: %v", err)
	}

	// Removing the last one removes the sign-in.
	raw, _ = json.Marshal(api.AuthRmParams{Name: "claude", Profile: "work", Account: "me@acme.example"})
	if _, err := m.s.authRm(ctx, raw, nil); err != nil {
		t.Fatal(err)
	}
	if got := claudeSignIns(t, m.s, "work"); len(got) != 1 || got[""] {
		t.Fatalf("after removing the last: %v", got)
	}
}

// Codex sends its auth.json's account ID with each request, so a switch
// between its sign-ins rewrites boxes' files and restarts its terminals.
func TestSwitchingCodexSignInsRestarts(t *testing.T) {
	m := newMoveBoxes(t)
	ctx := t.Context()
	signIn := func(email, account string) {
		t.Helper()
		idToken := fakeJWT(map[string]any{"email": email, "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": account}})
		tok := &auth.Token{AccessToken: "made-up-access-" + account, RefreshToken: "made-up-refresh-" + account, IDToken: idToken}
		if _, err := m.s.storeHostOAuthToken(ctx, &oauthSession{adapter: "codex", profile: "work", flow: agents.OAuthDevice}, tok); err != nil {
			t.Fatal(err)
		}
	}
	signIn("one@example.com", "acct-one")
	signIn("two@example.com", "acct-two")
	m.box(t, "b1", "work:codex")
	if err := m.s.store.setThreads("b1", []api.Thread{{Box: "b1", N: 1, Agent: "codex", State: api.ThreadWorking}}); err != nil {
		t.Fatal(err)
	}
	if got := m.read("b1", ".codex/auth.json"); !strings.Contains(got, "acct-two") {
		t.Fatalf("before: auth.json = %s", got)
	}
	raw, _ := json.Marshal(api.AuthUseParams{Name: "codex", Profile: "work", Account: "one@example.com"})
	res, err := m.s.authUse(ctx, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := res.(api.AuthUseResult); len(r.Restart) != 1 || r.Restart[0].N != 1 {
		t.Fatalf("restart = %+v", r.Restart)
	}
	if got := m.read("b1", ".codex/auth.json"); !strings.Contains(got, "acct-one") {
		t.Fatalf("after: auth.json = %s", got)
	}
	// Its background server, started with the other account, is stopped.
	if !strings.Contains(m.env["b1"], "HUTCH_CODEX_AUTH=login/"+accountSlot("one@example.com")+"\n") {
		t.Fatalf("env = %s", m.env["b1"])
	}
}
