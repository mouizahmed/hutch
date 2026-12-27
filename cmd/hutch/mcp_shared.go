package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
)

func mcpTarget(rawURL, command string, args []string) string {
	if rawURL != "" {
		return rawURL
	}
	return strings.TrimSpace(command + " " + strings.Join(args, " "))
}

func parseKVPairs(pairs []string, flag string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(pairs))
	for _, raw := range pairs {
		k, v, ok := strings.Cut(raw, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid --%s %q: want KEY=VALUE", flag, raw)
		}
		out[k] = v
	}
	return out, nil
}

func mcpAddCommand() *cobra.Command {
	var (
		profile     string
		transport   string
		rawURL      string
		command     string
		args        []string
		headers     []string
		env         []string
		keyHosts    []string
		keyHeaders  []string
		environment string
	)
	cmd := &cobra.Command{
		Use:   "add <name>",
		Short: "Add or update a shared MCP server across all MCP-capable agents",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, cmdArgs []string) error {
			hdrMap, err := parseKVPairs(headers, "header")
			if err != nil {
				return err
			}
			envMap, err := parseKVPairs(env, "env")
			if err != nil {
				return err
			}
			var out api.MCPServer
			if err := v1Do(ctx, sess, http.MethodPut, v1Path("mcp", cmdArgs[0]), api.MCPPutParams{
				Profile:     profile,
				Transport:   transport,
				URL:         rawURL,
				Command:     command,
				Args:        args,
				Headers:     hdrMap,
				Env:         envMap,
				KeyHosts:    keyHosts,
				KeyHeaders:  keyHeaders,
				Environment: environment,
			}, &out); err != nil {
				return err
			}
			scope := "all environments"
			if out.Environment != "" {
				scope = "environment " + environmentSlug(ctx, sess)(out.Environment)
			}
			fmt.Printf("Saved shared MCP server %s (%s, profile %s, grant %s, %s).\n", out.Name, out.Transport, out.Profile, out.Grant, scope)
			return nil
		}),
	}
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile (default: the default profile)")
	cmd.Flags().StringVar(&transport, "transport", "", "transport: http, sse, or stdio (default: inferred from --url or --command)")
	cmd.Flags().StringVar(&rawURL, "url", "", "remote MCP server URL (http:// or https://)")
	cmd.Flags().StringVar(&command, "command", "", "local stdio MCP server command")
	cmd.Flags().StringArrayVar(&args, "arg", nil, "argument for local stdio command (repeatable)")
	cmd.Flags().StringArrayVar(&headers, "header", nil, "sealed HTTP header KEY=VALUE (repeatable)")
	cmd.Flags().StringArrayVar(&env, "env", nil, "sealed env var KEY=VALUE for stdio (repeatable)")
	cmd.Flags().StringArrayVar(&keyHosts, "key-host", nil, "HTTPS host[:port] a stdio server sends its keys to (repeatable)")
	cmd.Flags().StringArrayVar(&keyHeaders, "key-header", nil, "HTTP header a stdio server sends its keys in (repeatable)")
	cmd.Flags().StringVar(&environment, "environment", "", "optional environment scope (default: all environments)")
	return cmd
}

func mcpListCommand() *cobra.Command {
	var (
		profile     string
		environment string
		asJSON      bool
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List shared MCP servers configured on hutchd",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.MCPListResult
			if err := v1Do(ctx, sess, http.MethodGet, "/v1/mcp?"+url.Values{"profile": {profile}, "environment": {environment}}.Encode(), nil, &res); err != nil {
				return err
			}
			if asJSON {
				return printJSON(res)
			}
			if len(res.Servers) == 0 {
				fmt.Printf("No shared MCP servers configured (profile %s).\n", res.Profile)
				return nil
			}
			slug := environmentSlug(ctx, sess)
			for _, s := range res.Servers {
				target := mcpTarget(s.URL, s.Command, s.Args)
				var tags []string
				tags = append(tags, s.Transport)
				if s.Environment != "" {
					tags = append(tags, "environment:"+slug(s.Environment))
				}
				if s.SignIn != nil {
					tags = append(tags, "oauth:"+s.SignIn.Health)
				}
				if len(s.HeaderNames) > 0 {
					tags = append(tags, "headers:"+strings.Join(s.HeaderNames, ","))
				}
				if len(s.EnvNames) > 0 {
					tags = append(tags, "env:"+strings.Join(s.EnvNames, ","))
				}
				if len(s.KeyHosts) > 0 {
					tags = append(tags, "key_hosts:"+strings.Join(s.KeyHosts, ","))
				}
				if len(s.KeyHeaders) > 0 {
					tags = append(tags, "key_headers:"+strings.Join(s.KeyHeaders, ","))
				}
				fmt.Printf("%-20s  %s  [%s]\n", s.Name, target, strings.Join(tags, " "))
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile (default: the default profile)")
	cmd.Flags().StringVar(&environment, "environment", "", "filter to servers applying to this environment")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	return cmd
}

func mcpRmCommand() *cobra.Command {
	var profile string
	cmd := &cobra.Command{
		Use:   "rm <name>",
		Short: "Remove a shared MCP server from a profile",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := v1Do(ctx, sess, http.MethodDelete, v1Path("mcp", args[0])+"?profile="+url.QueryEscape(profile), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Removed shared MCP server %s.\n", args[0])
			return nil
		}),
	}
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile (default: the default profile)")
	return cmd
}

func mcpImportCommand() *cobra.Command {
	var (
		profile     string
		agent       string
		name        string
		environment string
		all         bool
		asJSON      bool
	)
	cmd := &cobra.Command{
		Use:   "import",
		Short: "List or promote MCP servers found in synced agent configs",
		Args:  cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var found api.MCPFoundResult
			if err := v1Do(ctx, sess, http.MethodGet, "/v1/mcp/found?"+url.Values{"profile": {profile}, "agent": {agent}}.Encode(), nil, &found); err != nil {
				return err
			}
			if name == "" && !all {
				if asJSON {
					return printJSON(found)
				}
				if len(found.Servers) == 0 {
					fmt.Println("No MCP servers found in synced agent configs.")
					return nil
				}
				for _, s := range found.Servers {
					target := mcpTarget(s.URL, s.Command, s.Args)
					status := "available"
					if s.Added {
						status = "added"
					}
					extra := ""
					if s.OAuth {
						extra = " oauth"
					}
					fmt.Printf("%-20s  [%s]  %s  (%s%s)\n", s.Name, s.Agent, target, status, extra)
				}
				return nil
			}
			promoted := 0
			for _, s := range found.Servers {
				if name != "" && s.Name != name {
					continue
				}
				if all && s.Added {
					continue
				}
				var res api.MCPPromoteResult
				if err := v1Do(ctx, sess, http.MethodPost, "/v1/mcp/found/promote", api.MCPPromoteParams{
					Profile:     found.Profile,
					Agent:       s.Agent,
					Name:        s.Name,
					File:        s.File,
					Environment: environment,
				}, &res); err != nil {
					return err
				}
				promoted++
				note := ""
				if res.OAuthHint && res.Server.URL != "" {
					note = fmt.Sprintf(" (sign in with: hutch mcp login %s --name %s)", res.Server.URL, res.Server.Name)
				}
				fmt.Printf("Added %s from %s.%s\n", res.Server.Name, s.Agent, note)
				if name != "" {
					break
				}
			}
			if promoted == 0 {
				if name != "" {
					return fmt.Errorf("MCP server %q not found in synced agent configs", name)
				}
				fmt.Println("Nothing new to import.")
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile (default: the default profile)")
	cmd.Flags().StringVar(&agent, "agent", "", "filter to servers from this agent")
	cmd.Flags().StringVar(&name, "name", "", "promote the named server")
	cmd.Flags().StringVar(&environment, "environment", "", "optional environment scope for promoted server(s)")
	cmd.Flags().BoolVar(&all, "all", false, "promote all found servers not yet added")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON when listing")
	return cmd
}
