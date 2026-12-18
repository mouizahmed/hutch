package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/mouizahmed/hutch/internal/rpc"
)

// modelsCommand lists the models each login and provider offers.
func modelsCommand() *cobra.Command {
	var asJSON bool
	var profile string
	cmd := &cobra.Command{
		Use:     "models",
		Short:   "List the models each login and provider offers, and the agents that can run them",
		GroupID: "setup",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.ModelsResult
			if err := rpc.Call(ctx, sess, api.ModelsList, api.AuthStatusParams{Profile: profile}, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(os.Stdout, res)
			}
			if err := writeTable("LOGIN\tFROM\tMODEL\tAGENTS", func(w io.Writer) {
				for _, l := range res.Lists {
					for _, m := range l.Models {
						fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", l.Name, l.Source, m.ID, strings.Join(m.Agents, ","))
					}
				}
			}); err != nil {
				return err
			}
			for _, l := range res.Lists {
				if l.Note != "" {
					fmt.Fprintf(os.Stderr, "%s: %s\n", l.Name, l.Note)
				}
			}
			return nil
		}),
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile whose logins and providers to list (default: the default profile)")
	return cmd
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
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show a profile's auth health, expiry, providers, and gateway keys",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.AuthStatusResult
			if err := rpc.Call(ctx, sess, api.AuthStatus, api.AuthStatusParams{Profile: profile}, &res); err != nil {
				return err
			}
			if statusJSON {
				return writeJSON(os.Stdout, res)
			}
			if len(res.Entries) == 0 {
				fmt.Printf("No auth entries in profile %s.\n", res.Profile)
				return nil
			}
			fmt.Printf("Profile %s\n", res.Profile)
			writeTable("NAME\tMODE\tACTIVE\tHEALTH\tACCOUNT\tEXPIRES\tTARGET", func(w io.Writer) {
				for _, e := range res.Entries {
					exp := "-"
					if !e.ExpiresAt.IsZero() {
						if d := time.Until(e.ExpiresAt).Round(time.Minute); d > 0 {
							exp = "in " + d.String()
						} else {
							exp = "expired"
						}
					}
					target := strings.Join(e.Hosts, ", ")
					if e.BaseURL != "" {
						target = e.BaseURL
					}
					account := cmp.Or(e.Account, "-")
					active := ""
					if e.Active {
						active = "*"
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.Name, e.Kind, active, e.Health, account, exp, target)
				}
			})
			return nil
		}),
	}
	statusCmd.Flags().BoolVar(&statusJSON, "json", false, "print as JSON")

	var restart bool
	useCmd := &cobra.Command{
		Use:   "use <agent> <account|sign-in|api-key>",
		Short: "Switch the active credential for an agent",
		Long: `Switch the active credential for an agent: one of its sign-ins, by the
account hutch auth status shows, or its API key. sign-in is the active sign-in.
Switching between two sign-ins of Claude, Codex or OpenCode is live: running
agents use the other account on their next request. Antigravity's terminals
restart. OpenCode's API keys stay in use beside its sign-in, so it switches
only between accounts.`,
		Args: cobra.ExactArgs(2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			var res api.AuthUseResult
			p := api.AuthUseParams{Name: args[0], Method: args[1], Profile: profile}
			if p.Method != "sign-in" && p.Method != "api-key" {
				p.Method, p.Account = "sign-in", args[1]
			}
			if err := rpc.Call(ctx, sess, api.AuthUse, p, &res); err != nil {
				return err
			}
			fmt.Printf("%s in %s now uses %s.\n", p.Name, res.Profile, args[1])
			command := fmt.Sprintf("hutch auth use %s %s --profile %s --restart", p.Name, args[1], res.Profile)
			return restartAgents(ctx, sess, res.Restart, restart, false, command)
		}),
	}
	useCmd.Flags().BoolVar(&restart, "restart", false, "restart running terminals for this agent")

	var (
		apiKeyStdin bool
		baseURL     string
		hostsFlag   string
		headerFlag  string
		envFlag     string
		baseURLEnv  string
	)
	setCmd := &cobra.Command{
		Use:   "set <adapter>[:<slot>]",
		Short: "Seal an API key on hutchd; boxes receive a placeholder only",
		Long: "Seal an API key on hutchd; boxes receive a placeholder only.\n\n" +
			"Multi-provider agents (opencode, pi) declare named provider slots that are injected simultaneously into boxes:\n" +
			"  hutch auth set opencode:anthropic\n" +
			"  hutch auth set opencode:openai\n" +
			"  hutch auth set opencode:openrouter\n" +
			"  hutch auth set opencode:gemini\n" +
			"  hutch auth set opencode:xai\n" +
			"  hutch auth set opencode:mistral\n\n" +
			"--profile seals it in a credential profile other than the default:\n" +
			"  hutch auth set claude --profile work",
		Args: cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			secret, err := readSecretInput(ctx, "API key for "+args[0]+": ", apiKeyStdin)
			if err != nil {
				return err
			}
			var hosts []string
			for _, h := range strings.Split(hostsFlag, ",") {
				if h = strings.TrimSpace(h); h != "" {
					hosts = append(hosts, h)
				}
			}
			var entry api.AuthEntry
			err = rpc.Call(ctx, sess, api.AuthSet, api.AuthSetParams{
				Name:       args[0],
				Profile:    profile,
				Kind:       "api_key",
				APIKey:     secret,
				BaseURL:    baseURL,
				Hosts:      hosts,
				Header:     headerFlag,
				Env:        envFlag,
				BaseURLEnv: baseURLEnv,
			}, &entry)
			if err != nil {
				return err
			}
			fmt.Printf("Sealed API key for %s in profile %s (%s → %s); boxes receive a placeholder only.\n",
				entry.Name, entry.Profile, entry.Env, strings.Join(entry.Hosts, ", "))
			return nil
		}),
	}
	setCmd.Flags().BoolVar(&apiKeyStdin, "api-key-stdin", false, "read the API key from stdin")
	setCmd.Flags().StringVar(&baseURL, "base-url", "", "optional HTTPS gateway URL")
	setCmd.Flags().StringVar(&hostsFlag, "hosts", "", "comma-separated allowed HTTPS hosts (overrides adapter defaults)")
	setCmd.Flags().StringVar(&headerFlag, "header", "", "additional auth header name to substitute")
	setCmd.Flags().StringVar(&envFlag, "env", "", "environment variable name injected into boxes")
	setCmd.Flags().StringVar(&baseURLEnv, "base-url-env", "", "environment variable name for --base-url")

	var rmProvider, rmAPIKey bool
	var rmAccount string
	rmCmd := &cobra.Command{
		Use:   "rm <name>",
		Short: "Remove a stored login, key, or provider from a profile and revoke it across workers",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			kind := ""
			if rmProvider {
				kind = "provider"
			} else if rmAPIKey {
				kind = "api_key"
			}
			if err := rpc.Call(ctx, sess, api.AuthRm, api.AuthRmParams{Name: args[0], Kind: kind, Profile: profile, Account: rmAccount}, nil); err != nil {
				return err
			}
			if rmAccount != "" {
				fmt.Printf("Removed %s's sign-in to %s.\n", args[0], rmAccount)
				return nil
			}
			fmt.Printf("Removed auth for %s.\n", args[0])
			return nil
		}),
	}
	rmCmd.Flags().BoolVar(&rmProvider, "provider", false, "remove a custom provider")
	rmCmd.Flags().BoolVar(&rmAPIKey, "api-key", false, "remove only the sealed API key and keep the sign-in")
	rmCmd.Flags().StringVar(&rmAccount, "account", "", "remove only the sign-in to this account; if it's active, another one becomes active")

	var (
		oauthFlow     string
		oauthClientID string
		oauthDevURL   string
		oauthAuthURL  string
		oauthTokURL   string
		oauthRedirect string
		oauthScope    string
	)
	oauthLoginCmd := &cobra.Command{
		Use:   "login <adapter>",
		Short: "Run host-side OAuth (Device Flow or PKCE) directly on hutchd with zero VM",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			return runHostOAuth(ctx, sess, api.AuthOAuthStartParams{
				Adapter:     args[0],
				Profile:     profile,
				Flow:        agents.OAuthFlow(oauthFlow),
				ClientID:    oauthClientID,
				DeviceURL:   oauthDevURL,
				AuthURL:     oauthAuthURL,
				TokenURL:    oauthTokURL,
				RedirectURI: oauthRedirect,
				Scope:       oauthScope,
			})
		}),
	}
	oauthLoginCmd.Flags().StringVar(&oauthFlow, "flow", "", "OAuth flow: device or pkce (default: adapter's [oauth].flow)")
	oauthLoginCmd.Flags().StringVar(&oauthClientID, "client-id", "", "override OAuth client_id")
	oauthLoginCmd.Flags().StringVar(&oauthDevURL, "device-url", "", "override device authorization URL")
	oauthLoginCmd.Flags().StringVar(&oauthAuthURL, "auth-url", "", "override PKCE authorization URL")
	oauthLoginCmd.Flags().StringVar(&oauthTokURL, "token-url", "", "override OAuth token URL")
	oauthLoginCmd.Flags().StringVar(&oauthRedirect, "redirect-uri", "", "override PKCE redirect URI")
	oauthLoginCmd.Flags().StringVar(&oauthScope, "scope", "", "override OAuth scopes")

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
				var entry api.AuthEntry
				if err := rpc.Call(ctx, sess, api.AuthSet, api.AuthSetParams{
					Name:    item.adapter,
					Profile: profile,
					Kind:    "api_key",
					APIKey:  item.value,
				}, &entry); err != nil {
					return fmt.Errorf("import %s: %w", item.adapter, err)
				}
				fmt.Printf("  ✓ sealed %s (%s)\n", entry.Name, entry.Env)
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
			if err := rpc.Call(ctx, sess, api.AuthUsage, struct{}{}, &res); err != nil {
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
		Short: "Configure custom LLM providers and gateways (OpenRouter, Vercel AI Gateway, LiteLLM)",
	}
	var (
		provBaseURL  string
		provProtocol string
		provHeader   string
		provStdin    bool
	)
	provAddCmd := &cobra.Command{
		Use:   "add <name-or-preset>",
		Short: "Add a sealed custom provider or preset for use with --provider",
		Long:  "Add a custom provider. Run 'hutch auth provider presets' for preset names. Presets supply URL and protocol defaults that flags can override. For other names, specify --base-url and --protocol.",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			secret, err := readSecretInput(ctx, "API key for provider "+args[0]+": ", provStdin)
			if err != nil {
				return err
			}
			var entry api.AuthEntry
			err = rpc.Call(ctx, sess, api.AuthSet, api.AuthSetParams{
				Name:     args[0],
				Profile:  profile,
				Kind:     "provider",
				APIKey:   secret,
				BaseURL:  provBaseURL,
				Protocol: provProtocol,
				Header:   provHeader,
			}, &entry)
			if err != nil {
				return err
			}
			fmt.Printf("Added provider %s (%s → %s); use with --provider %s.\n",
				args[0], entry.Protocol, entry.BaseURL, args[0])
			return nil
		}),
	}
	provAddCmd.Flags().StringVar(&provBaseURL, "base-url", "", "provider HTTPS base URL (defaults from the preset)")
	provAddCmd.Flags().StringVar(&provProtocol, "protocol", "", "wire protocol: anthropic or openai (defaults from the preset)")
	provAddCmd.Flags().StringVar(&provHeader, "header", "", "additional auth header name to substitute")
	provAddCmd.Flags().BoolVar(&provStdin, "api-key-stdin", false, "read the API key from stdin")

	var provListJSON bool
	provListCmd := &cobra.Command{
		Use:   "list",
		Short: "List configured custom providers",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.AuthStatusResult
			if err := rpc.Call(ctx, sess, api.AuthStatus, api.AuthStatusParams{Profile: profile}, &res); err != nil {
				return err
			}
			var providers []api.AuthEntry
			for _, e := range res.Entries {
				if e.Kind == "provider" {
					providers = append(providers, e)
				}
			}
			if provListJSON {
				return writeJSON(os.Stdout, providers)
			}
			if len(providers) == 0 {
				fmt.Println("No custom providers configured. List available presets with: hutch auth provider presets")
				return nil
			}
			writeTable("PROVIDER\tPROTOCOL\tBASE URL\tHOSTS", func(w io.Writer) {
				for _, p := range providers {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", strings.TrimPrefix(p.Name, "provider/"), p.Protocol, p.BaseURL, strings.Join(p.Hosts, ", "))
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
			if err := rpc.Call(ctx, sess, api.AuthRm, api.AuthRmParams{Name: args[0], Kind: "provider", Profile: profile}, nil); err != nil {
				return err
			}
			fmt.Printf("Removed provider %s.\n", args[0])
			return nil
		}),
	}

	provPresetsCmd := &cobra.Command{
		Use:   "presets",
		Short: "List custom provider presets served by hutchd",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var presets []api.ProviderPreset
			if err := rpc.Call(ctx, sess, api.ProviderPresets, struct{}{}, &presets); err != nil {
				return err
			}
			return writeTable("PRESET\tPROTOCOL\tBASE URL\tAGENTS", func(w io.Writer) {
				for _, p := range presets {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", p.Name, p.Protocol, p.BaseURL, strings.Join(p.Agents, ", "))
				}
			})
		}),
	}

	providerCmd.AddCommand(provAddCmd, provListCmd, provRmCmd, provPresetsCmd)
	authCmd.AddCommand(statusCmd, useCmd, setCmd, rmCmd, oauthLoginCmd, importCmd, usageCmd, providerCmd, profileCommand())
	return authCmd
}

func runHostOAuth(ctx context.Context, sess *yamux.Session, params api.AuthOAuthStartParams) error {
	var start api.AuthOAuthStartResult
	if err := rpc.Call(ctx, sess, api.AuthOAuthStart, params, &start); err != nil {
		return err
	}
	var cb string
	switch start.Flow {
	case agents.OAuthDevice:
		fmt.Printf("Host-side OAuth for %s (no scratch VM; real token never enters boxes):\n", params.Adapter)
		if start.VerificationURIComplete != "" {
			fmt.Printf("  Open: %s\n", start.VerificationURIComplete)
		} else {
			fmt.Printf("  Open: %s\n", start.VerificationURI)
		}
		fmt.Printf("  Code: %s\n", start.UserCode)
		fmt.Println("Waiting for approval in your browser (Ctrl-C to cancel)...")
	case agents.OAuthPKCE:
		fmt.Printf("Host-side PKCE OAuth for %s:\n", params.Adapter)
		fmt.Printf("  Open: %s\n", start.AuthorizeURL)
		fmt.Print("Paste the redirect URL or authorization code: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		cb = strings.TrimSpace(line)
		if cb == "" {
			return errors.New("cancelled: empty authorization callback")
		}
	}
	var entry api.AuthEntry
	if err := rpc.Call(ctx, sess, api.AuthOAuthComplete, api.AuthOAuthCompleteParams{
		SessionID:   start.SessionID,
		CallbackURL: cb,
	}, &entry); err != nil {
		return err
	}
	if params.Adapter == "gh" {
		printGitHubSignIn(entry.Account, entry.Linked)
		return nil
	}
	fmt.Printf("Sealed %s login in profile %s on hutchd (%s); new and running boxes receive placeholders only.\n", entry.Name, entry.Profile, entry.Health)
	return nil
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

// detectLocalCredentials finds safe, non-rotating local credentials to import
// into hutchd and explicitly warns against importing rotating OAuth files whose
// shared refresh tokens would cause mutual logouts between laptop and hutchd.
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
