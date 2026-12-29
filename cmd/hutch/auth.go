package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
)

func modelsCommand() *cobra.Command {
	var asJSON bool
	var profile string
	cmd := &cobra.Command{
		Use:     "models",
		Short:   "List models by provider and the agents that can run them",
		GroupID: "setup",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.ModelsResult
			if err := v1Do(ctx, sess, http.MethodGet, "/v1/models?profile="+url.QueryEscape(profile), nil, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(os.Stdout, res)
			}
			if err := writeTable("PROVIDER\tFROM\tMODEL\tAGENTS\tREASONING EFFORTS", func(w io.Writer) {
				for _, l := range res.Providers {
					for _, m := range l.Models {
						fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", l.Name, l.Source, m.ID, strings.Join(m.Agents, ","), effortColumn(m))
					}
				}
			}); err != nil {
				return err
			}
			for _, l := range res.Providers {
				if l.Note != "" {
					fmt.Fprintf(os.Stderr, "%s: %s\n", l.Name, l.Note)
				}
			}
			return nil
		}),
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile whose providers to list (default: the default profile)")
	return cmd
}

// effortColumn is m's levels, naming the agent where they differ between them.
func effortColumn(m api.Model) string {
	var levels, byAgent []string
	differ := false
	for i, a := range m.Agents {
		own := strings.Join(m.ReasoningEfforts[a], ",")
		if i == 0 {
			levels = m.ReasoningEfforts[a]
		}
		differ = differ || own != strings.Join(levels, ",")
		byAgent = append(byAgent, a+": "+cmp.Or(own, "-"))
	}
	if differ {
		return strings.Join(byAgent, "; ")
	}
	return cmp.Or(strings.Join(levels, ","), "-")
}

func authCommands() *cobra.Command {
	authCmd := &cobra.Command{
		Use:   "auth",
		Short: "Manage credential profiles and their sealed API keys, host-side OAuth logins, custom providers, and usage",
		Long: `Manage credential profiles and the logins in them.

A credential profile (default, work, ci, ...) holds a whole set of agent
logins, API keys and custom providers, with its own default agent and models. A
box takes one profile's logins, never a mix: hutch new --profile work. --profile
here picks the profile to change or show; without it, the default profile.
GitHub accounts are apart from profiles: see hutch github.`,
		GroupID: "setup",
	}
	var profile string
	authCmd.PersistentFlags().StringVar(&profile, "profile", "", "credential profile (default: the default profile)")

	var statusJSON bool
	statusCmd := &cobra.Command{Use: "status", Short: "Show credentials and agents by provider", Args: cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.ProvidersResult
			if err := v1Do(ctx, sess, http.MethodGet, "/v1/providers?profile="+url.QueryEscape(profile), nil, &res); err != nil {
				return err
			}
			if statusJSON {
				return writeJSON(os.Stdout, res)
			}
			fmt.Printf("Profile %s\n", res.Profile)
			if err := writeTable("PROVIDER\tKEY\tACCOUNTS\tAGENTS\tDEFAULT FOR", func(w io.Writer) {
				for _, p := range res.Providers {
					var accounts, names []string
					for _, a := range p.SignIns {
						label := a.Account
						if label == "" {
							label = "(unknown)"
						}
						if a.Active {
							label += " (active)"
						}
						accounts = append(accounts, label+" ["+a.Health+"]")
					}
					for _, a := range p.Agents {
						names = append(names, a.Name)
					}
					var held []string
					for _, k := range p.Keys {
						held = append(held, "…"+k.Hint+map[bool]string{true: " (active)", false: ""}[k.Active])
					}
					key := cmp.Or(strings.Join(held, ", "), map[bool]string{true: "set", false: "-"}[p.KeySet])
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", p.Name, key, strings.Join(accounts, ", "), strings.Join(names, ", "), strings.Join(p.DefaultFor, ", "))
				}
			}); err != nil {
				return err
			}
			if len(res.Agents) > 0 {
				fmt.Println()
				if err := writeTable("AGENT\tDEFAULT CREDENTIAL", func(w io.Writer) {
					for _, a := range res.Agents {
						label := a.Provider
						for _, p := range res.Providers {
							if p.Name == a.Provider {
								label = cmp.Or(p.Label, p.Name)
								break
							}
						}
						fmt.Fprintf(w, "%s\t%s\n", a.Name, credentialLabel(a, label))
					}
				}); err != nil {
					return err
				}
			}
			if len(res.MCPSignIns) > 0 {
				fmt.Println()
				return writeTable("MCP SERVER\tGRANT\tSTATUS\tTARGET", func(w io.Writer) {
					for _, m := range res.MCPSignIns {
						status := m.Health
						if status == "revoked" {
							status = "revoked (sign in again)"
						}
						fmt.Fprintf(w, "%s\tmcp/%s\t%s\t%s\n", m.Name, m.Name, status, strings.Join(m.Hosts, ", "))
					}
				})
			}
			return nil
		})}
	statusCmd.Flags().BoolVar(&statusJSON, "json", false, "print as JSON")
	var apiKeyStdin bool
	setCmd := &cobra.Command{Use: "set <provider>", Short: "Seal an API key for a provider on hutchd and use it; earlier keys stay for `auth use --key`", Args: cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			secret, err := readSecretInput(ctx, "API key for "+args[0]+": ", apiKeyStdin)
			if err != nil {
				return err
			}
			var p api.Provider
			if err := v1Do(ctx, sess, http.MethodPut, v1Path("providers", args[0], "key"), api.ProviderKeyParams{Profile: profile, APIKey: secret}, &p); err != nil {
				return err
			}
			fmt.Printf("Sealed API key for %s; boxes receive a placeholder only.\n", p.Name)
			return nil
		})}
	setCmd.Flags().BoolVar(&apiKeyStdin, "api-key-stdin", false, "read the API key from stdin")
	var rmAPIKey bool
	var rmAccount, rmHint string
	rmCmd := &cobra.Command{Use: "rm <provider>", Short: "Remove a provider key or sign-in", Args: cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			path, query := v1Path("providers", args[0], "sign-ins"), url.Values{"profile": {profile}, "account": {rmAccount}}
			if rmAPIKey {
				path, query = v1Path("providers", args[0], "key"), url.Values{"profile": {profile}, "hint": {rmHint}}
			}
			if rmAPIKey && rmAccount != "" {
				return errors.New("--account cannot be used with --api-key")
			}
			if rmHint != "" && !rmAPIKey {
				return errors.New("--hint needs --api-key")
			}
			if err := v1Do(ctx, sess, http.MethodDelete, path+"?"+query.Encode(), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Removed credential for %s.\n", args[0])
			return nil
		})}
	rmCmd.Flags().BoolVar(&rmAPIKey, "api-key", false, "remove the provider's API key")
	rmCmd.Flags().StringVar(&rmAccount, "account", "", "remove this sign-in account")
	rmCmd.Flags().StringVar(&rmHint, "hint", "", "with --api-key, remove the key ending in these four characters; empty is the one in use")
	var restart bool
	var useKey string
	useCmd := &cobra.Command{Use: "use <provider> [account]", Short: "Select a provider's active sign-in, or with --key its active API key", Args: cobra.RangeArgs(1, 2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if useKey != "" {
				if len(args) != 1 {
					return errors.New("--key takes a provider alone")
				}
				if err := v1Do(ctx, sess, http.MethodPut, v1Path("providers", args[0], "key", "active"), api.ProviderKeyUseParams{Hint: useKey, Profile: profile}, nil); err != nil {
					return err
				}
				fmt.Printf("Selected the key ending …%s for %s.\n", useKey, args[0])
				return nil
			}
			if len(args) != 2 {
				return errors.New("name the account, or --key for an API key")
			}
			var res api.AuthUseResult
			if err := v1Do(ctx, sess, http.MethodPut, v1Path("providers", args[0], "sign-ins", "active"), api.ProviderSignInParams{Account: args[1], Profile: profile}, &res); err != nil {
				return err
			}
			fmt.Printf("Selected %s for %s.\n", args[1], args[0])
			command := fmt.Sprintf("hutch auth use %s %s --profile %s --restart", args[0], args[1], res.Profile)
			return restartAgents(ctx, sess, res.Restart, restart, false, command)
		})}
	useCmd.Flags().BoolVar(&restart, "restart", false, "restart affected running terminals")
	useCmd.Flags().StringVar(&useKey, "key", "", "select the API key ending in these four characters")

	var importYes bool
	importCmd := &cobra.Command{
		Use:   "import",
		Short: "Import non-rotating local API keys and GitHub tokens into hutchd (skips rotating OAuth)",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			home, _ := os.UserHomeDir()
			found, warnings := detectLocalCredentials(home, os.Getenv, ghAuthToken)
			for _, w := range warnings {
				fmt.Fprintln(os.Stderr, "skip:", w)
			}
			if len(found) == 0 {
				fmt.Println("No safe non-rotating local credentials found to import.")
				return nil
			}
			fmt.Println("Found non-rotating local credentials to seal on hutchd:")
			for _, item := range found {
				fmt.Printf("  %s (from %s)\n", item.adapter, item.source)
			}
			if !importYes {
				if !term.IsTerminal(int(os.Stdin.Fd())) {
					return errors.New("not a terminal; pass --yes to import")
				}
				if !confirm("Seal these on hutchd?") {
					return errors.New("not imported")
				}
			}
			for _, item := range found {
				if item.adapter == "gh" {
					if err := addGitHubToken(ctx, sess, item.value); err != nil {
						return fmt.Errorf("import gh: %w", err)
					}
					continue
				}
				provider, _, err := loginProvider(item.adapter)
				if err != nil {
					return err
				}
				var entry api.Provider
				if err := v1Do(ctx, sess, http.MethodPut, v1Path("providers", provider, "key"), api.ProviderKeyParams{Profile: profile, APIKey: item.value}, &entry); err != nil {
					return fmt.Errorf("import %s: %w", provider, err)
				}
				fmt.Printf("  ✓ sealed %s (%s)\n", entry.Name, entry.KeyEnv)
			}
			return nil
		}),
	}
	importCmd.Flags().BoolVar(&importYes, "yes", false, "import without asking")

	var usageJSON bool
	usageCmd := &cobra.Command{
		Use:   "usage",
		Short: "Show per-box, per-login proxied requests and token counts",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.AuthUsageResult
			if err := v1Do(ctx, sess, http.MethodGet, "/v1/auth/usage", nil, &res); err != nil {
				return err
			}
			if usageJSON {
				return writeJSON(os.Stdout, res)
			}
			if len(res.Usage) == 0 {
				fmt.Println("No proxied usage recorded since hutchd started.")
				return nil
			}
			writeTable("BOX\tLOGIN\tREQUESTS\tERRORS\tIN TOKENS\tOUT TOKENS\tLAST USED", func(w io.Writer) {
				for _, u := range res.Usage {
					fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%d\t%s\n",
						u.Box, u.Login, u.Requests, u.Errors, u.InputTokens, u.OutputTokens, ago(u.LastUsed))
				}
			})
			return nil
		}),
	}
	usageCmd.Flags().BoolVar(&usageJSON, "json", false, "print as JSON")

	providerCmd := &cobra.Command{
		Use:   "provider",
		Short: "Configure custom LLM providers and HTTP APIs",
	}
	var (
		provBaseURL  string
		provProtocol string
		provHeader   string
		provEnv      string
		provStdin    bool
	)
	provAddCmd := &cobra.Command{
		Use:   "add <name>",
		Short: "Add a sealed custom provider or HTTP API",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if provBaseURL == "" {
				return errors.New("--base-url is required (e.g. https://openrouter.ai/api/v1)")
			}
			if provProtocol != "anthropic" && provProtocol != "openai" && provProtocol != "http" {
				return errors.New("--protocol must be anthropic, openai, or http")
			}
			secret, err := readSecretInput(ctx, "API key for provider "+args[0]+": ", provStdin)
			if err != nil {
				return err
			}
			var entry api.Provider
			err = v1Do(ctx, sess, http.MethodPost, "/v1/providers", api.ProviderAddParams{
				Name:     args[0],
				Profile:  profile,
				APIKey:   secret,
				BaseURL:  provBaseURL,
				Protocol: provProtocol,
				Header:   provHeader,
				Env:      provEnv,
			}, &entry)
			if err != nil {
				return err
			}
			if entry.Protocol == "http" {
				fmt.Printf("Added HTTP API %s (%s); boxes granted it get a placeholder in %s.\n", args[0], entry.BaseURL, entry.KeyEnv)
				return nil
			}
			fmt.Printf("Added provider %s (%s → %s); use with --provider %s.\n",
				args[0], entry.Protocol, entry.BaseURL, args[0])
			return nil
		}),
	}
	provAddCmd.Flags().StringVar(&provBaseURL, "base-url", "", "provider HTTPS base URL (required)")
	provAddCmd.Flags().StringVar(&provProtocol, "protocol", "", "wire protocol: anthropic, openai, or http (required)")
	provAddCmd.Flags().StringVar(&provHeader, "header", "", "auth header name to substitute (default: Authorization: Bearer for http, X-Api-Key for anthropic)")
	provAddCmd.Flags().StringVar(&provEnv, "env", "", "env var holding the placeholder for protocol http (default: <NAME>_API_KEY)")
	provAddCmd.Flags().BoolVar(&provStdin, "api-key-stdin", false, "read the API key from stdin")

	var provListJSON bool
	provListCmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List configured custom providers",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.ProvidersResult
			if err := v1Do(ctx, sess, http.MethodGet, "/v1/providers?profile="+url.QueryEscape(profile), nil, &res); err != nil {
				return err
			}
			var providers []api.Provider
			for _, e := range res.Providers {
				if e.Custom {
					providers = append(providers, e)
				}
			}
			if provListJSON {
				return writeJSON(os.Stdout, providers)
			}
			if len(providers) == 0 {
				fmt.Println("No custom providers configured. Add one with: hutch auth provider add <name> --base-url ... --protocol openai|anthropic|http")
				return nil
			}
			writeTable("PROVIDER\tPROTOCOL\tBASE URL\tHOSTS\tENV", func(w io.Writer) {
				for _, p := range providers {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", strings.TrimPrefix(p.Name, "provider/"), p.Protocol, p.BaseURL, strings.Join(p.Hosts, ", "), cmp.Or(p.KeyEnv, "-"))
				}
			})
			return nil
		}),
	}
	provListCmd.Flags().BoolVar(&provListJSON, "json", false, "print as JSON")

	provRmCmd := &cobra.Command{
		Use:   "rm <name>",
		Short: "Remove a custom provider",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := v1Do(ctx, sess, http.MethodDelete, v1Path("providers", args[0])+"?profile="+url.QueryEscape(profile), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Removed provider %s.\n", args[0])
			return nil
		}),
	}

	providerCmd.AddCommand(provAddCmd, provListCmd, provRmCmd)
	authCmd.AddCommand(statusCmd, useCmd, setCmd, rmCmd, importCmd, usageCmd, providerCmd, profileCommand())
	return authCmd
}

// runOAuth signs in through the route at path, which answers with how.
func runOAuth(ctx context.Context, sess *yamux.Session, path string, params any, name string) error {
	var start api.AuthOAuthStartResult
	if err := v1Do(ctx, sess, http.MethodPost, path, params, &start); err != nil {
		return err
	}
	login := v1Path("auth", "oauth", start.SessionID)
	var entry api.AuthEntry
	switch start.Flow {
	case agents.OAuthDevice:
		fmt.Printf("Host-side OAuth for %s (no scratch VM; real token never enters boxes):\n", name)
		if start.VerificationURIComplete != "" {
			fmt.Printf("  Open: %s\n", start.VerificationURIComplete)
		} else {
			fmt.Printf("  Open: %s\n", start.VerificationURI)
		}
		fmt.Printf("  Code: %s\n", start.UserCode)
		fmt.Println("Waiting for approval in your browser (Ctrl-C to cancel)...")
		var err error
		if entry, err = waitForDevice(ctx, sess, login); err != nil {
			return err
		}
	case agents.OAuthPKCE:
		fmt.Printf("Host-side PKCE OAuth for %s:\n", name)
		fmt.Printf("  Open: %s\n", start.AuthorizeURL)
		fmt.Print("Paste the redirect URL or authorization code: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		cb := strings.TrimSpace(line)
		if cb == "" {
			return errors.New("cancelled: empty authorization callback")
		}
		if err := v1Do(ctx, sess, http.MethodPost, login+"/complete", map[string]string{"callback_url": cb}, &entry); err != nil {
			return err
		}
	}
	if name == "gh" {
		printGitHubSignIn(entry.Account, entry.Linked)
		return nil
	}
	fmt.Printf("Sealed %s login in profile %s on hutchd (%s); new and running boxes receive placeholders only.\n", entry.Name, entry.Profile, entry.Health)
	return nil
}

func waitForDevice(ctx context.Context, sess *yamux.Session, login string) (api.AuthEntry, error) {
	for {
		var now struct {
			State string        `json:"state"`
			Error string        `json:"error"`
			Entry api.AuthEntry `json:"entry"`
		}
		err := v1Do(ctx, sess, http.MethodGet, login, nil, &now)
		switch {
		case ctx.Err() != nil:
		case err != nil:
			return now.Entry, err
		case now.State == "done":
			return now.Entry, nil
		case now.State == "error":
			return now.Entry, errors.New(now.Error)
		}
		select {
		case <-ctx.Done():
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_ = v1Do(c, sess, http.MethodDelete, login, nil, nil)
			return now.Entry, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func readSecretInput(ctx context.Context, prompt string, fromStdin bool) (string, error) {
	if fromStdin {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
		if err != nil {
			return "", err
		}
		s := strings.TrimSpace(string(b))
		if s == "" {
			return "", errors.New("empty API key on stdin")
		}
		return s, nil
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errors.New("not a terminal; pass --api-key-stdin to pipe the API key")
	}
	fmt.Fprint(os.Stderr, prompt)
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = term.Restore(fd, oldState)
		fmt.Fprintln(os.Stderr)
	}()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return readRawSecret(os.Stdin)
}

func readRawSecret(r io.Reader) (string, error) {
	var buf []byte
	var b [1]byte
	for {
		n, err := r.Read(b[:])
		if n > 0 {
			switch b[0] {
			case 0x03: // Ctrl-C
				return "", errors.New("cancelled")
			case 0x04: // Ctrl-D
				if len(buf) == 0 {
					return "", errors.New("cancelled")
				}
				return strings.TrimSpace(string(buf)), nil
			case '\r', '\n':
				s := strings.TrimSpace(string(buf))
				if s == "" {
					return "", errors.New("empty API key")
				}
				return s, nil
			case 0x7f, '\b': // Backspace
				if len(buf) > 0 {
					buf = buf[:len(buf)-1]
				}
			case 0x15: // Ctrl-U
				buf = buf[:0]
			default:
				if b[0] >= 0x20 && len(buf) < 64<<10 {
					buf = append(buf, b[0])
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(buf) > 0 {
				return strings.TrimSpace(string(buf)), nil
			}
			return "", err
		}
	}
}

type localCredential struct {
	adapter string
	source  string
	value   string
}

// Rotating OAuth files are not imported: a shared refresh token would log laptop and hutchd out of each other.
func detectLocalCredentials(home string, getenv func(string) string, readGH func() string) ([]localCredential, []string) {
	var found []localCredential
	var warnings []string

	if v := strings.TrimSpace(getenv("ANTHROPIC_API_KEY")); v != "" {
		found = append(found, localCredential{adapter: "claude", source: "env ANTHROPIC_API_KEY", value: v})
	}
	if v := strings.TrimSpace(getenv("OPENAI_API_KEY")); v != "" {
		found = append(found, localCredential{adapter: "codex", source: "env OPENAI_API_KEY", value: v})
	}
	if v := strings.TrimSpace(getenv("GH_TOKEN")); v != "" {
		found = append(found, localCredential{adapter: "gh", source: "env GH_TOKEN", value: v})
	} else if v := strings.TrimSpace(getenv("GITHUB_TOKEN")); v != "" {
		found = append(found, localCredential{adapter: "gh", source: "env GITHUB_TOKEN", value: v})
	} else if readGH != nil {
		if v := strings.TrimSpace(readGH()); v != "" {
			found = append(found, localCredential{adapter: "gh", source: "gh auth token", value: v})
		}
	}

	if home != "" {
		for _, rot := range []struct{ adapter, rel string }{
			{"claude", ".claude/.credentials.json"},
			{"codex", ".codex/auth.json"},
			{"agy", ".gemini/antigravity-cli/antigravity-oauth-token"},
		} {
			if _, err := os.Stat(filepath.Join(home, rot.rel)); err == nil {
				warnings = append(warnings, fmt.Sprintf("~/%s contains a rotating OAuth session and is NOT imported (sharing refresh tokens logs one side out); use `hutch login %s` or `hutch auth set %s`", rot.rel, rot.adapter, rot.adapter))
			}
		}
	}
	return found, warnings
}

func ghAuthToken() string {
	out, err := exec.Command("gh", "auth", "token").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func credentialLabel(a api.AgentCredential, provider string) string {
	parts := []string{cmp.Or(provider, "Agent default")}
	switch a.Credential {
	case "key":
		parts = append(parts, "API key")
	case "sign-in":
		parts = append(parts, cmp.Or(a.Account, "subscription"))
	}
	switch a.Protocol {
	case "anthropic":
		parts = append(parts, "Anthropic protocol")
	case "openai":
		parts = append(parts, "OpenAI protocol")
	}
	return strings.Join(parts, " · ")
}
