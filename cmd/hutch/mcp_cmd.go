package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func mcpCommand() *cobra.Command {
	var (
		apiURL   string
		apiToken string
		httpAddr string
	)

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Start the Hutch MCP server (stdio or Streamable HTTP)",
		Long: `Start the Hutch Model Context Protocol (MCP) server so coding agents and ADEs
can manage Hutch sandboxes and run headless tasks as MCP tools.

By default, serves MCP over stdio using your local or SSH Hutch connection.
Set --url (or HUTCH_API_URL) to connect via the HTTP API instead, or --http
to serve MCP over Streamable HTTP.`,
		GroupID: "setup",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			url := strings.TrimSpace(apiURL)
			if url == "" {
				url = strings.TrimSpace(os.Getenv("HUTCH_API_URL"))
			}
			token := strings.TrimSpace(apiToken)
			if token == "" {
				token = strings.TrimSpace(os.Getenv("HUTCH_API_TOKEN"))
			}

			srv := mcpserver.NewProxy(mcpForward(url, token))

			if addr := strings.TrimSpace(httpAddr); addr != "" {
				return serveMCPHTTP(cmd.Context(), srv, addr)
			}
			err := srv.ServeStdio(cmd.Context(), os.Stdin, os.Stdout)
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		},
	}

	cmd.Flags().StringVar(&apiURL, "url", "", "Hutch HTTP API base URL (default: HUTCH_API_URL; if empty, uses local/SSH RPC)")
	cmd.Flags().StringVar(&apiToken, "token", "", "Hutch HTTP API bearer token (default: HUTCH_API_TOKEN)")
	cmd.Flags().StringVar(&httpAddr, "http", "", "serve MCP over Streamable HTTP on this address (e.g. 127.0.0.1:7422) instead of stdio; clients need the bearer token it prints, or HUTCH_MCP_TOKEN")

	return cmd
}

// mcpForward sends each MCP message to hutchd's own MCP server: through the
// HTTP API's /mcp when apiURL is set, and otherwise over a Hutch connection,
// dialed again when it drops (hutchd restarted, or the link went idle).
func mcpForward(apiURL, apiToken string) mcpserver.Forward {
	if u := strings.TrimRight(strings.TrimSpace(apiURL), "/"); u != "" {
		return func(ctx context.Context, msg []byte) ([]byte, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, u+"/mcp", bytes.NewReader(msg))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+apiToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
			switch {
			case err != nil:
				return nil, err
			case resp.StatusCode == http.StatusAccepted:
				return nil, nil
			case resp.StatusCode != http.StatusOK:
				return nil, fmt.Errorf("hutch API: %s: %s", resp.Status, strings.TrimSpace(string(body)))
			}
			return bytes.TrimSpace(body), nil
		}
	}
	var (
		mu   sync.Mutex
		sess *yamux.Session
	)
	return func(ctx context.Context, msg []byte) ([]byte, error) {
		for retried := false; ; retried = true {
			mu.Lock()
			if sess == nil || sess.IsClosed() {
				s, err := connectContext(ctx)
				if err != nil {
					mu.Unlock()
					return nil, err
				}
				sess = s
			}
			cur := sess
			mu.Unlock()
			var out json.RawMessage
			err := rpc.Call(ctx, cur, api.MCPMessage, json.RawMessage(msg), &out)
			if err != nil && !retried && cur.IsClosed() && ctx.Err() == nil {
				continue
			}
			if string(bytes.TrimSpace(out)) == "null" {
				out = nil
			}
			return out, err
		}
	}
}

func serveMCPHTTP(ctx context.Context, srv *mcpserver.Server, addr string) error {
	// This listener acts with all your authority over Hutch, so it takes a
	// bearer token (HUTCH_MCP_TOKEN, or one made now) and refuses browsers:
	// any page you visit could otherwise POST to it.
	token := strings.TrimSpace(os.Getenv("HUTCH_MCP_TOKEN"))
	if token == "" {
		b := make([]byte, 24)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		token = "hm_" + hex.EncodeToString(b)
	}
	h := mcpAuth(token, srv.HTTPHandler())
	mux := http.NewServeMux()
	mux.Handle("/mcp", h)
	mux.Handle("/", h)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{Handler: mux}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	fmt.Fprintf(os.Stderr, "hutch mcp listening on http://%s/mcp\n", ln.Addr().String())
	if os.Getenv("HUTCH_MCP_TOKEN") == "" {
		fmt.Fprintf(os.Stderr, "clients send: Authorization: Bearer %s\n(set HUTCH_MCP_TOKEN to choose it)\n", token)
	}
	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// mcpAuth admits requests with the bearer token and without an Origin header:
// MCP clients don't send one, browsers always do on cross-origin requests.
func mcpAuth(token string, next http.Handler) http.Handler {
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			http.Error(w, "browsers may not use this endpoint", http.StatusForbidden)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
