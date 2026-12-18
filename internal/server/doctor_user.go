package server

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/auth"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/userlayer"
)

// doctorUser checks every credential profile's logins, the default one's agent,
// and the user layer without waking boxes, starting an agent, or contacting a provider. Its
// output never includes credential values.
func (s *Server) doctorUser(defaultAgent string) []api.Check {
	prof, err := s.resolveProfile("")
	if err != nil {
		return []api.Check{{Area: "user", Name: "profiles", Status: "fail", Detail: "credential profiles could not be read", Fix: "hutch auth profile list"}}
	}
	if defaultAgent == "" {
		defaultAgent = s.profileDefaultAgent(prof)
	}
	// Login capture and token refresh update files and placeholders together.
	// Do not diagnose a mismatch while that update is still in progress.
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	var checks []api.Check
	add := func(name, status, detail, fix string) {
		checks = append(checks, api.Check{Area: "user", Name: name, Status: status, Detail: detail, Fix: fix})
	}
	layer, _, err := s.userLayer()
	if err != nil {
		add("config", "fail", "stored user layer could not be read", "hutch user sync")
		return checks
	}
	set, err := agents.Load(layer.Adapters)
	if err != nil {
		add("adapters", "fail", "stored adapters could not be loaded", "check ~/.config/hutch/agents, then hutch user sync")
		return checks
	}
	if a := set[defaultAgent]; a == nil || !a.Agent() {
		add("default agent", "fail", fmt.Sprintf("%q does not name an agent adapter", defaultAgent), "hutch auth profile set "+prof+" --default-agent <agent>; hutch user sync for custom adapters")
	} else {
		add("default agent", "ok", defaultAgent, "")
	}
	checks = append(checks, s.doctorLogins(set, prof, defaultAgent)...)
	// Other profiles need no login of their own, but one they have should work.
	if names, err := s.profileNames(); err == nil {
		for _, other := range names {
			if other == prof {
				continue
			}
			for _, c := range s.doctorLogins(set, other, "") {
				c.Name += " in " + other
				if strings.HasPrefix(c.Fix, "hutch login ") || strings.HasPrefix(c.Fix, "hutch auth ") {
					c.Fix += " --profile " + other
				}
				checks = append(checks, c)
			}
		}
	}
	if c, err := s.githubAccounts(); err != nil {
		add("GitHub accounts", "fail", "stored accounts could not be read", "hutch login gh")
	} else {
		for _, a := range c.Accounts {
			add("GitHub account "+a.Login, "ok", "signed in; its boxes get a placeholder", "")
		}
	}
	// Check that no synced remote gateway config file leaks plaintext secrets.
	var leakyGateways []string
	var sealedGateways int
	for _, a := range set.Sorted() {
		if gw, _ := s.gatewayState(a.Name); gw != nil && len(gw.Secrets) > 0 {
			sealedGateways++
		}
		for _, src := range a.Config {
			if len(src.Gateway) == 0 {
				continue
			}
			for _, f := range layer.Files[a.Name] {
				if f.Path != src.File {
					continue
				}
				var doc map[string]any
				if json.Unmarshal(f.Data, &doc) != nil {
					continue
				}
				for _, field := range src.Gateway {
					if v, ok := agents.MCPField(doc, field); ok {
						if str, ok := v.(string); ok && userlayer.GatewaySecret(field, str) {
							leakyGateways = append(leakyGateways, a.Name+":"+field)
						}
					}
				}
				env, _ := doc["env"].(map[string]any)
				for name, v := range env {
					if str, _ := v.(string); userlayer.Secret(name, str) && !slices.Contains(src.Gateway, "env."+name) {
						leakyGateways = append(leakyGateways, a.Name+":env."+name)
					}
				}
			}
		}
	}
	if len(leakyGateways) > 0 {
		add("gateway keys", "fail", "plaintext gateway secret(s) in synced config: "+strings.Join(leakyGateways, ", "), "re-run hutch user sync to move gateway secrets behind the keys proxy")
	} else if sealedGateways > 0 {
		add("gateway keys", "ok", fmt.Sprintf("%d adapter gateway(s) sealed with proxy placeholders", sealedGateways), "")
	}
	proxied, real, err := s.mcpLogins(set)
	if err != nil {
		add("MCP keys", "fail", "stored MCP credentials could not be read", "hutch user sync")
	} else if len(real) > 0 {
		add("MCP keys", "warn", fmt.Sprintf("%d credential value(s) cannot use HTTPS header substitution and remain real in granted boxes", len(real)), "declare mcp_hosts.<server> for header tokens; plain HTTP and native OAuth client secrets require native authentication")
	} else if len(proxied) > 0 {
		add("MCP keys", "ok", fmt.Sprintf("%d server(s) have HTTPS targets for token substitution", len(proxied)), "")
	}
	for _, a := range set.Sorted() {
		if a.MCP == nil {
			continue
		}
		for _, f := range layer.Files[a.Name] {
			if a.MCP.Matches(f.Path) && len(agents.MCPServers(f.Path, f.Data, a.MCP.Key)) > 0 {
				add("MCP readiness", "ok", "servers configured; hutch doctor --template starts them and checks they answer", "")
				return checks
			}
		}
	}
	return checks
}

// doctorLogins checks one profile's logins. A missing one counts only for
// defaultAgent, when it's given. Needs keysMu.
func (s *Server) doctorLogins(set agents.Set, prof, defaultAgent string) []api.Check {
	var checks []api.Check
	add := func(name, status, detail, fix string) {
		checks = append(checks, api.Check{Area: "user", Name: name, Status: status, Detail: detail, Fix: fix})
	}
	stored, err := s.profileLogins(prof)
	if err != nil {
		add("logins", "fail", "stored logins could not be read", "hutch login <agent>")
		return checks
	}
	logins := map[string][]guestproto.File{}
	for _, c := range stored {
		if set[c.Part] == nil {
			add("login "+c.Part, "warn", "captured login has no matching adapter", "restore its custom adapter and run hutch user sync")
			continue
		}
		logins[c.Part] = c.Files
	}
	s.mu.Lock()
	revoked := map[string]bool{}
	for k, v := range s.revoked {
		if p, l := splitProfLogin(k); p == prof {
			revoked[l] = v
		}
	}
	s.mu.Unlock()
	recs, _ := s.authRecords(prof)
	recByID := map[string]authRecord{}
	providers := 0
	for _, r := range recs {
		recByID[r.ID] = r
		if r.Kind == "provider" {
			providers++
		}
	}
	now := time.Now().UTC()
	for _, a := range set.Sorted() {
		files, exists := logins[a.Name]
		rec, hasRec := recByID[a.Name]
		var key providerKey
		provider := providerForKey(a, a.Name)
		if provider != "" && !hasRec {
			key, _ = s.providerKey(prof, provider)
		}
		if !exists && !hasRec && key.Value == "" && a.Name != defaultAgent {
			continue // Other built-in agents and GitHub are optional.
		}
		if key.Value != "" {
			if len(key.Placeholders) == 0 {
				add("login "+a.Name, "fail", "stored API key placeholder is missing", "hutch auth set "+provider)
			} else {
				add("login "+a.Name, "ok", fmt.Sprintf("sealed API key (%s → %s)", builtinProviderSpecs[provider].KeyEnv, strings.Join(key.Hosts, ", ")), "")
			}
			continue
		}
		if hasRec {
			secs, err := s.authSecrets(prof, a.Name)
			if err != nil || len(secs) == 0 || len(secs[0].Placeholders) == 0 {
				add("login "+a.Name, "fail", "stored API key placeholder is missing", "hutch auth set "+a.Name)
			} else if rec.Kind == "api_key" {
				add("login "+a.Name, "ok", fmt.Sprintf("sealed API key (%s → %s)", rec.Env, strings.Join(rec.Hosts, ", ")), "")
			} else {
				exp := rec.ExpiresAt
				if exp.IsZero() {
					exp = s.inferExpiry(prof, a.Name, secs)
				}
				switch auth.EvaluateHealth(rec.Kind, exp, revoked[a.Name], now, authExpiringLead) {
				case auth.HealthRevoked:
					add("login "+a.Name, "fail", "OAuth login was revoked by provider", "hutch login "+a.Name)
				case auth.HealthExpired:
					add("login "+a.Name, "fail", "OAuth token expired", "hutch login "+a.Name)
				case auth.HealthExpiring:
					add("login "+a.Name, "warn", "OAuth token expires within 15m (proactive refresh pending)", "hutch auth status")
				default:
					add("login "+a.Name, "ok", "host-side OAuth login sealed with placeholders", "")
				}
			}
			continue
		}
		if !exists {
			if len(a.Credentials) == 0 && a.APIKey == nil {
				add("login "+a.Name, "ok", "adapter does not declare a Hutch-managed login", "")
			} else {
				add("login "+a.Name, "warn", "no login captured for the default agent", "hutch login "+a.Name+" or hutch auth set "+a.Name)
			}
			continue
		}
		secrets, err := s.loginSecrets(prof, a.Name)
		if err != nil {
			add("login "+a.Name, "fail", "stored proxy credentials could not be read", "hutch login "+a.Name)
			continue
		}
		c := capturedLoginCheck(a, files, secrets)
		if c.Status == "ok" {
			exp := s.inferExpiry(prof, a.Name, secrets)
			switch auth.EvaluateHealth("oauth", exp, revoked[a.Name], now, expiringLead(a, secrets)) {
			case auth.HealthRevoked:
				c.Status, c.Detail, c.Fix = "fail", "OAuth refresh was refused by provider (invalid_grant)", "hutch login "+a.Name
			case auth.HealthExpired:
				c.Status, c.Detail, c.Fix = "warn", "access token expired (will refresh on next use or proactively)", "hutch login "+a.Name
			case auth.HealthExpiring:
				c.Status, c.Detail = "ok", "captured token fields and proxy placeholders match (token expiring soon; refresh queued)"
			}
		}
		checks = append(checks, c)
	}
	if providers > 0 {
		add("providers", "ok", fmt.Sprintf("%d sealed custom provider(s) configured", providers), "")
	}
	return checks
}

func capturedLoginCheck(a *agents.Adapter, files []guestproto.File, secrets []keys.Secret) api.Check {
	c := api.Check{Area: "user", Name: "login " + a.Name, Status: "ok", Detail: "captured token fields and proxy placeholders match; provider validity not checked"}
	found, err := loginValues(a, files)
	if err != nil || len(found) == 0 {
		c.Status, c.Detail, c.Fix = "warn", "captured files contain none of the adapter's declared token fields", "hutch login "+a.Name
		return c
	}
	for real, key := range found {
		if !slices.ContainsFunc(secrets, func(sec keys.Secret) bool {
			return sec.Real == real && keys.Norm(sec.Key) == key && len(sec.Placeholders) > 0 && sec.Placeholders[0] != "" && sec.Placeholders[0] != real
		}) {
			c.Status, c.Detail, c.Fix = "fail", "captured token fields do not have matching proxy placeholders", "hutch login "+a.Name
			return c
		}
	}
	return c
}
