package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func mcpLoginCommand() *cobra.Command {
	var (
		name         string
		profile      string
		clientID     string
		clientSecret string
		scope        string
		noBrowser    bool
	)
	cmd := &cobra.Command{
		Use:   "login <url>",
		Short: "Sign in to an OAuth MCP server on hutchd (tokens never enter boxes)",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return fmt.Errorf("listen loopback callback: %w", err)
			}
			defer ln.Close()
			redirectURI := "http://" + ln.Addr().String() + "/callback"

			callbackCh := make(chan string, 1)
			srv := &http.Server{
				ReadHeaderTimeout: 10 * time.Second,
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/callback" {
						http.NotFound(w, r)
						return
					}
					select {
					case callbackCh <- r.URL.String():
					default:
					}
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					_, _ = w.Write([]byte("<!doctype html><title>Hutch</title><p>Sign-in received. You can close this tab and return to your terminal.</p>"))
				}),
			}
			go func() { _ = srv.Serve(ln) }()
			defer func() { _ = srv.Close() }()

			var start api.MCPOAuthStartResult
			if err := rpc.Call(ctx, sess, api.MCPOAuthStart, api.MCPOAuthStartParams{
				Profile:      profile,
				URL:          args[0],
				Name:         name,
				RedirectURI:  redirectURI,
				ClientID:     clientID,
				ClientSecret: clientSecret,
				Scope:        scope,
			}, &start); err != nil {
				return err
			}

			fmt.Fprintf(os.Stderr, "Open this URL to sign in to MCP server %q (%s):\n\n  %s\n\n", start.Name, start.ResourceURL, start.AuthorizeURL)
			if !noBrowser {
				_ = openBrowser(start.AuthorizeURL)
			}
			fmt.Fprintf(os.Stderr, "Waiting for redirect on %s (or paste the redirect URL here):\n", redirectURI)

			if term.IsTerminal(int(os.Stdin.Fd())) {
				go func() {
					line, err := bufio.NewReader(os.Stdin).ReadString('\n')
					if err == nil && strings.TrimSpace(line) != "" {
						select {
						case callbackCh <- strings.TrimSpace(line):
						default:
						}
					}
				}()
			}

			var callback string
			select {
			case callback = <-callbackCh:
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Minute):
				return errors.New("timed out waiting for OAuth callback")
			}

			var entry api.MCPOAuthSignIn
			if err := rpc.Call(ctx, sess, api.MCPOAuthComplete, api.AuthOAuthCompleteParams{
				SessionID:   start.SessionID,
				CallbackURL: callback,
			}, &entry); err != nil {
				return err
			}
			fmt.Printf("Signed in to MCP server %s (profile %s, grant mcp/%s, target %s).\n", entry.Name, entry.Profile, entry.Name, strings.Join(entry.Hosts, ", "))
			return nil
		}),
	}
	cmd.Flags().StringVar(&name, "name", "", "server name for grants (default: derived from URL host)")
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile (default: the default profile)")
	cmd.Flags().StringVar(&clientID, "client-id", "", "pre-registered OAuth client ID (skips dynamic client registration)")
	cmd.Flags().StringVar(&clientSecret, "client-secret", "", "pre-registered OAuth client secret")
	cmd.Flags().StringVar(&scope, "scope", "", "OAuth scopes to request (default: server metadata scopes_supported)")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "print the sign-in URL without opening a browser")
	return cmd
}

func mcpLogoutCommand() *cobra.Command {
	var profile string
	cmd := &cobra.Command{
		Use:   "logout <name>",
		Short: "Sign out of an OAuth MCP server on hutchd and revoke its tokens",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := rpc.Call(ctx, sess, api.MCPOAuthLogout, api.MCPOAuthLogoutParams{
				Profile: profile,
				Name:    args[0],
			}, nil); err != nil {
				return err
			}
			fmt.Printf("Signed out of MCP server %s.\n", args[0])
			return nil
		}),
	}
	cmd.Flags().StringVar(&profile, "profile", "", "credential profile (default: the default profile)")
	return cmd
}

func openBrowser(rawURL string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", rawURL).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL).Start()
	default:
		return exec.Command("xdg-open", rawURL).Start()
	}
}
