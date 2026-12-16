package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// profileFields are the flags create and set share: a profile's Git identity,
// default agent and models.
type profileFields struct {
	gitName, gitEmail, defaultAgent string
	models                          []string
}

func (f *profileFields) register(c *cobra.Command) {
	c.Flags().StringVar(&f.gitName, "git-name", "", "Git author name in its boxes (empty: your global Git identity)")
	c.Flags().StringVar(&f.gitEmail, "git-email", "", "Git author email in its boxes (empty: your global Git identity)")
	c.Flags().StringVar(&f.defaultAgent, "default-agent", "", "agent its boxes run when a thread names none (empty: claude)")
	c.Flags().StringArrayVar(&f.models, "model", nil, "an agent's model when a thread names none, as agent=model; agent= removes it (repeatable)")
}

// apply sets the fields whose flags were given on p.
func (f *profileFields) apply(c *cobra.Command, p *api.ProfileParams) error {
	if c.Flags().Changed("git-name") {
		p.GitName = &f.gitName
	}
	if c.Flags().Changed("git-email") {
		p.GitEmail = &f.gitEmail
	}
	if c.Flags().Changed("default-agent") {
		p.DefaultAgent = &f.defaultAgent
	}
	for _, m := range f.models {
		agent, model, ok := strings.Cut(m, "=")
		if !ok || strings.TrimSpace(agent) == "" {
			return fmt.Errorf("--model %q: want agent=model, like codex=gpt-6.1-sol", m)
		}
		if p.Models == nil {
			p.Models = map[string]string{}
		}
		p.Models[strings.TrimSpace(agent)] = strings.TrimSpace(model)
	}
	return nil
}

func profileCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "profile",
		Short: "Manage credential profiles: named sets of logins, API keys and providers boxes take one of",
		Long: `Manage credential profiles.

Each profile holds its own agent logins, API keys and custom providers, and
optionally a Git identity, default agent and models. A box or project takes
exactly one profile (hutch new --profile work); the starred one is the default.
A profile without its own GitHub login gives its boxes none.`,
	}

	var listJSON bool
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List credential profiles; * marks the default",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.CredentialProfilesResult
			if err := rpc.Call(ctx, sess, api.ProfileList, struct{}{}, &res); err != nil {
				return err
			}
			if listJSON {
				return writeJSON(os.Stdout, res)
			}
			return writeTable("\tPROFILE\tDEFAULT AGENT\tMODELS\tGIT IDENTITY", func(w io.Writer) {
				for _, p := range res.Profiles {
					star := ""
					if p.Default {
						star = "*"
					}
					var models []string
					for _, a := range slices.Sorted(maps.Keys(p.Models)) {
						models = append(models, a+"="+p.Models[a])
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", star, p.Name, cmp.Or(p.DefaultAgent, "claude"), cmp.Or(strings.Join(models, ", "), "-"), cmp.Or(gitIdentity(p), "global"))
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

--copy-from copies another profile's API keys, custom providers, default agent
and models. OAuth logins are never copied, so two profiles don't share a
refresh token: sign in to them with hutch login <agent> --profile <name>.`,
		Args: cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			p := api.ProfileParams{Name: args[0], CopyFrom: copyFrom}
			if err := newFields.apply(newCmd, &p); err != nil {
				return err
			}
			var prof api.CredentialProfile
			if err := rpc.Call(ctx, sess, api.ProfileCreate, p, &prof); err != nil {
				return err
			}
			fmt.Printf("Created profile %s. Sign in to it with hutch login <agent> --profile %s; use it with hutch new --profile %s.\n", prof.Name, prof.Name, prof.Name)
			return nil
		}),
	}
	newCmd.Flags().StringVar(&copyFrom, "copy-from", "", "copy this profile's API keys, custom providers, default agent and models (not its OAuth logins)")
	newFields.register(newCmd)

	var setFields profileFields
	var setCmd *cobra.Command
	setCmd = &cobra.Command{
		Use:   "set <name>",
		Short: "Set a credential profile's Git identity, default agent or models",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			p := api.ProfileParams{Name: args[0]}
			if err := setFields.apply(setCmd, &p); err != nil {
				return err
			}
			if p.GitName == nil && p.GitEmail == nil && p.DefaultAgent == nil && p.Models == nil {
				return fmt.Errorf("nothing to set: pass --git-name, --git-email, --default-agent or --model")
			}
			return rpc.Call(ctx, sess, api.ProfileUpdate, p, nil)
		}),
	}
	setFields.register(setCmd)

	renameCmd := &cobra.Command{
		Use:   "rename <name> <new-name>",
		Short: "Rename a credential profile; boxes and projects that take it move with it",
		Args:  cobra.ExactArgs(2),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := rpc.Call(ctx, sess, api.ProfileUpdate, api.ProfileParams{Name: args[0], Rename: args[1]}, nil); err != nil {
				return err
			}
			fmt.Printf("Renamed profile %s to %s.\n", args[0], args[1])
			return nil
		}),
	}

	rmCmd := &cobra.Command{
		Use:   "rm <name>",
		Short: "Delete a credential profile and every login in it",
		Long:  "Delete a credential profile and every login in it. The default profile, and one boxes or projects still take, can't be deleted.",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := rpc.Call(ctx, sess, api.ProfileRm, api.ProfileParams{Name: args[0]}, nil); err != nil {
				return err
			}
			fmt.Printf("Deleted profile %s.\n", args[0])
			return nil
		}),
	}

	defaultCmd := &cobra.Command{
		Use:   "default <name>",
		Short: "Make a credential profile the default, for boxes and projects that name none",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := rpc.Call(ctx, sess, api.ProfileDefault, api.ProfileParams{Name: args[0]}, nil); err != nil {
				return err
			}
			fmt.Printf("%s is the default profile.\n", args[0])
			return nil
		}),
	}

	cmd.AddCommand(listCmd, newCmd, setCmd, renameCmd, rmCmd, defaultCmd)
	return cmd
}

func gitIdentity(p api.CredentialProfile) string {
	switch {
	case p.GitName != "" && p.GitEmail != "":
		return p.GitName + " <" + p.GitEmail + ">"
	case p.GitEmail != "":
		return "<" + p.GitEmail + ">"
	}
	return p.GitName
}
