package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/api"
)

type profileFields struct {
	defaultAgent string
	models       []string
	efforts      []string
}

func (f *profileFields) register(c *cobra.Command) {
	c.Flags().StringVar(&f.defaultAgent, "default-agent", "", "agent its boxes run when a thread names none (empty: claude)")
	c.Flags().StringArrayVar(&f.models, "model", nil, "an agent's model when a thread names none, as agent=model; agent= removes it (repeatable)")
	c.Flags().StringArrayVar(&f.efforts, "reasoning-effort", nil, "an agent's reasoning effort when a thread names none, as agent=level; agent= removes it (repeatable)")
}

func (f *profileFields) apply(c *cobra.Command, p *api.ProfileParams) error {
	if c.Flags().Changed("default-agent") {
		p.DefaultAgent = &f.defaultAgent
	}
	var err error
	if p.Models, err = byAgent("--model", "model, like codex=gpt-6.1-sol", f.models); err != nil {
		return err
	}
	p.ReasoningEfforts, err = byAgent("--reasoning-effort", "level, like codex=high", f.efforts)
	return err
}

// byAgent reads a repeated flag's agent=value pairs; nil when it wasn't given.
func byAgent(flag, want string, given []string) (map[string]string, error) {
	var out map[string]string
	for _, g := range given {
		agent, value, ok := strings.Cut(g, "=")
		if !ok || strings.TrimSpace(agent) == "" {
			return nil, fmt.Errorf("%s %q: want agent=%s", flag, g, want)
		}
		if out == nil {
			out = map[string]string{}
		}
		out[strings.TrimSpace(agent)] = strings.TrimSpace(value)
	}
	return out, nil
}

func boxProfileCommand() *cobra.Command {
	var restart bool
	cmd := &cobra.Command{
		Use:   "profile <box> [<profile>]",
		Short: "Show a box's credential profile, or move the box to another",
		Long: `Show a box's credential profile, or move the box to another.

The box keeps its name, files, branch and backups. The first profile's logins
stop working in it at once, and it gets the new one's; a sleeping box isn't
woken, and gets them when it wakes. Its GitHub account is its environment's, so that
doesn't change.

An agent that's already running keeps the login it started with, which no longer
works, until it's restarted. Those terminals are listed, and you're asked whether
to restart each one on its agent's conversation picker. --restart restarts them
all without asking, waking a sleeping box.`,
		GroupID: "boxes",
		Args:    cobra.RangeArgs(1, 2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if len(args) == 1 {
				if restart {
					return errors.New("--restart goes with a profile to move to")
				}
				b, err := findBox(ctx, sess, args[0])
				if err != nil {
					return err
				}
				fmt.Println(cmp.Or(b.Profile, "none: the box was made without logins"))
				return nil
			}
			var res api.BoxProfileResult
			if err := v1Do(ctx, sess, http.MethodPut, v1Path("boxes", args[0], "profile"), map[string]string{"profile": args[1]}, &res); err != nil {
				return err
			}
			when := ""
			if res.Asleep {
				when = "; it's asleep, and gets that profile's logins when it wakes"
			}
			fmt.Printf("%s takes the profile %s%s.\n", res.Box, res.Profile, when)
			ask := !res.Asleep && term.IsTerminal(int(os.Stdin.Fd()))
			return restartAgents(ctx, sess, res.Restart, restart, ask, fmt.Sprintf("hutch profile %s %s --restart", res.Box, res.Profile))
		}),
	}
	cmd.Flags().BoolVar(&restart, "restart", false, "restart the agents running in the box without asking")
	return cmd
}

func restartAgents(ctx context.Context, sess *yamux.Session, threads []api.Thread, all, ask bool, command string) error {
	if len(threads) == 0 {
		return nil
	}
	fmt.Println("These terminals' agents keep the login they started with until they're restarted:")
	for _, t := range threads {
		fmt.Printf("  %s/%d  %s  %s\n", t.Box, t.N, t.Agent, t.Title)
	}
	ask = !all && ask
	if !all && !ask {
		fmt.Printf("Restart them with %s.\n", command)
		return nil
	}
	for _, t := range threads {
		if ask && !confirm(fmt.Sprintf("Restart %s in %s/%d and choose its conversation again?", t.Agent, t.Box, t.N)) {
			continue
		}
		var now api.Thread
		if err := v1Do(ctx, sess, http.MethodPost, threadPath(t.Box, t.N, "resume")+"?restart=1", nil, &now); err != nil {
			return fmt.Errorf("restart %s/%d: %w", t.Box, t.N, err)
		}
		fmt.Printf("Restarted %s/%d: hutch attach %s/%d opens its conversations.\n", t.Box, t.N, now.Box, now.N)
	}
	return nil
}

func profileCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "profile",
		Short: "Manage credential profiles: named sets of logins, API keys and providers boxes take one of",
		Long: `Manage credential profiles.

Each profile holds its own agent logins, API keys and custom providers, and
optionally a default agent and models. A box takes exactly one profile (hutch
new --profile work); the starred one is the default. GitHub is apart from them:
see hutch github.`,
	}

	var listJSON bool
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List credential profiles; * marks the default",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.CredentialProfilesResult
			if err := v1Do(ctx, sess, http.MethodGet, "/v1/credential-profiles", nil, &res); err != nil {
				return err
			}
			if listJSON {
				return writeJSON(os.Stdout, res)
			}
			return writeTable("\tPROFILE\tDEFAULT AGENT\tMODELS\tREASONING", func(w io.Writer) {
				for _, p := range res.Profiles {
					star := ""
					if p.Default {
						star = "*"
					}
					var models []string
					for _, a := range slices.Sorted(maps.Keys(p.Models)) {
						models = append(models, a+"="+p.Models[a])
					}
					var efforts []string
					for _, a := range slices.Sorted(maps.Keys(p.ReasoningEfforts)) {
						efforts = append(efforts, a+"="+p.ReasoningEfforts[a])
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", star, p.Name, cmp.Or(p.DefaultAgent, "claude"), cmp.Or(strings.Join(models, ", "), "-"), cmp.Or(strings.Join(efforts, ", "), "-"))
				}
			})
		}),
	}
	listCmd.Flags().BoolVar(&listJSON, "json", false, "print as JSON")

	var copyFrom string
	var newFields profileFields
	var newCmd *cobra.Command
	newCmd = &cobra.Command{
		Use:   "new <name>",
		Short: "Create a credential profile",
		Long: `Create a credential profile.

--copy-from copies another profile's API keys, custom providers, default agent,
models and reasoning efforts. OAuth logins are never copied, so two profiles don't share a
refresh token: sign in to them with hutch login <agent> --profile <name>.`,
		Args: cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			p := api.ProfileParams{Name: args[0], CopyFrom: copyFrom}
			if err := newFields.apply(newCmd, &p); err != nil {
				return err
			}
			var prof api.CredentialProfile
			if err := v1Do(ctx, sess, http.MethodPost, "/v1/credential-profiles", p, &prof); err != nil {
				return err
			}
			fmt.Printf("Created profile %s. Sign in to it with hutch login <agent> --profile %s; use it with hutch new --profile %s.\n", prof.Name, prof.Name, prof.Name)
			return nil
		}),
	}
	newCmd.Flags().StringVar(&copyFrom, "copy-from", "", "copy this profile's API keys, custom providers, default agent, models and reasoning efforts (not its OAuth logins)")
	newFields.register(newCmd)

	var setFields profileFields
	var providers []string
	var setCmd *cobra.Command
	setCmd = &cobra.Command{
		Use:   "set <name>",
		Short: "Set a credential profile's default agent, models or reasoning efforts",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			var p api.ProfileParams
			if err := setFields.apply(setCmd, &p); err != nil {
				return err
			}
			type selection struct {
				agent string
				api.AgentProviderParams
			}
			selections := make([]selection, 0, len(providers))
			for _, given := range providers {
				agent, provider, ok := strings.Cut(given, "=")
				if !ok || strings.TrimSpace(agent) == "" || strings.TrimSpace(provider) == "" {
					return fmt.Errorf("--provider %q: want agent=provider", given)
				}
				provider, credential, explicit := strings.Cut(strings.TrimSpace(provider), ":")
				if provider == "" || explicit && credential != "sign-in" && credential != "key" {
					return fmt.Errorf("--provider %q: want agent=provider[:sign-in|:key]", given)
				}
				selections = append(selections, selection{strings.TrimSpace(agent), api.AgentProviderParams{Provider: provider, Credential: credential, Profile: args[0]}})
			}
			if p.DefaultAgent == nil && p.Models == nil && p.ReasoningEfforts == nil && len(selections) == 0 {
				return fmt.Errorf("nothing to set: pass --default-agent, --model, --reasoning-effort or --provider")
			}
			if p.DefaultAgent != nil || p.Models != nil || p.ReasoningEfforts != nil {
				if err := v1Do(ctx, sess, http.MethodPatch, v1Path("credential-profiles", args[0]), map[string]any{"default_agent": p.DefaultAgent, "models": p.Models, "reasoning_efforts": p.ReasoningEfforts}, nil); err != nil {
					return err
				}
			}
			for _, s := range selections {
				if err := v1Do(ctx, sess, http.MethodPut, v1Path("agents", s.agent, "provider"), s.AgentProviderParams, nil); err != nil {
					return err
				}
			}
			return nil
		}),
	}
	setFields.register(setCmd)
	setCmd.Flags().StringArrayVar(&providers, "provider", nil, "an agent default provider, as agent=provider[:sign-in|:key] (repeatable)")

	renameCmd := &cobra.Command{
		Use:   "rename <name> <new-name>",
		Short: "Rename a credential profile; boxes and environments that take it move with it",
		Args:  cobra.ExactArgs(2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := v1Do(ctx, sess, http.MethodPatch, v1Path("credential-profiles", args[0]), map[string]string{"rename": args[1]}, nil); err != nil {
				return err
			}
			fmt.Printf("Renamed profile %s to %s.\n", args[0], args[1])
			return nil
		}),
	}

	rmCmd := &cobra.Command{
		Use:   "rm <name>",
		Short: "Delete a credential profile and every login in it",
		Long:  "Delete a credential profile and every login in it. The default profile, and one boxes or environments still take, can't be deleted.",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := v1Do(ctx, sess, http.MethodDelete, v1Path("credential-profiles", args[0]), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Deleted profile %s.\n", args[0])
			return nil
		}),
	}

	defaultCmd := &cobra.Command{
		Use:   "default <name>",
		Short: "Make a credential profile the default, for boxes and environments that name none",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := v1Do(ctx, sess, http.MethodPost, v1Path("credential-profiles", args[0], "default"), nil, nil); err != nil {
				return err
			}
			fmt.Printf("%s is the default profile.\n", args[0])
			return nil
		}),
	}

	cmd.AddCommand(listCmd, newCmd, setCmd, renameCmd, rmCmd, defaultCmd)
	return cmd
}
