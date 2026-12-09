package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/apiclient"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
	"github.com/mouizahmed/hutch/internal/wire"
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

			backend := selectMCPBackend(url, token)
			if closer, ok := backend.(io.Closer); ok {
				defer closer.Close()
			}
			srv := mcpserver.New(backend, version.String())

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

func selectMCPBackend(apiURL, apiToken string) mcpserver.Backend {
	if u := strings.TrimSpace(apiURL); u != "" {
		return apiclient.NewMCPBackend(apiclient.New(u, strings.TrimSpace(apiToken)))
	}
	return newRPCMCPBackend(connectContext)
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

// rpcMCPBackend implements mcpserver.Backend directly over Hutch's yamux RPC
// session with automatic reconnection after daemon restarts or idle drops.
type rpcMCPBackend struct {
	mu   sync.Mutex
	sess *yamux.Session
	dial func(context.Context) (*yamux.Session, error)
}

var _ mcpserver.Backend = (*rpcMCPBackend)(nil)

func newRPCMCPBackend(dial func(context.Context) (*yamux.Session, error)) *rpcMCPBackend {
	return &rpcMCPBackend{dial: dial}
}

func (b *rpcMCPBackend) Close() error {
	b.mu.Lock()
	sess := b.sess
	b.sess = nil
	b.mu.Unlock()
	if sess != nil {
		return sess.Close()
	}
	return nil
}

func (b *rpcMCPBackend) getSession(ctx context.Context) (*yamux.Session, error) {
	b.mu.Lock()
	if b.sess != nil && !b.sess.IsClosed() {
		s := b.sess
		b.mu.Unlock()
		return s, nil
	}
	b.mu.Unlock()

	s, err := b.dial(ctx)
	if err != nil {
		return nil, err
	}

	b.mu.Lock()
	if b.sess != nil && !b.sess.IsClosed() {
		existing := b.sess
		b.mu.Unlock()
		_ = s.Close()
		return existing, nil
	}
	b.sess = s
	b.mu.Unlock()
	return s, nil
}

func (b *rpcMCPBackend) invalidate(sess *yamux.Session) {
	b.mu.Lock()
	if b.sess == sess {
		b.sess = nil
	}
	b.mu.Unlock()
	if sess != nil {
		_ = sess.Close()
	}
}

func (b *rpcMCPBackend) withSession(ctx context.Context, fn func(*yamux.Session) error) error {
	sess, err := b.getSession(ctx)
	if err != nil {
		return err
	}
	err = fn(sess)
	if err == nil || ctx.Err() != nil {
		return err
	}
	if !sess.IsClosed() && !isSessionClosedErr(err) {
		return err
	}
	b.invalidate(sess)
	sess, dialErr := b.getSession(ctx)
	if dialErr != nil {
		return err
	}
	return fn(sess)
}

func isSessionClosedErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "session shutdown") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe")
}

func apiBoxToMCP(b api.Box) mcpserver.BoxInfo {
	return mcpserver.BoxInfo{
		ID:       b.ID,
		State:    string(b.State),
		Machine:  b.Machine,
		Worker:   b.Worker,
		Image:    b.Image,
		Branch:   b.Branch,
		VCPUs:    b.VCPUs,
		MemMiB:   b.MemMiB,
		Changes:  b.Changes,
		Unpushed: b.Unpushed,
	}
}

func (b *rpcMCPBackend) ListBoxes(ctx context.Context) ([]mcpserver.BoxInfo, error) {
	var boxes []api.Box
	err := b.withSession(ctx, func(sess *yamux.Session) error {
		return rpc.Call(ctx, sess, api.BoxList, struct{}{}, &boxes)
	})
	if err != nil {
		return nil, err
	}
	out := make([]mcpserver.BoxInfo, 0, len(boxes))
	for _, box := range boxes {
		if box.Kind == api.BoxVersion {
			continue
		}
		out = append(out, apiBoxToMCP(box))
	}
	return out, nil
}

func (b *rpcMCPBackend) GetBox(ctx context.Context, id string) (mcpserver.BoxInfo, error) {
	var boxes []api.Box
	err := b.withSession(ctx, func(sess *yamux.Session) error {
		return rpc.Call(ctx, sess, api.BoxList, struct{}{}, &boxes)
	})
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	for _, box := range boxes {
		if box.ID == id {
			return apiBoxToMCP(box), nil
		}
	}
	return mcpserver.BoxInfo{}, fmt.Errorf("no box %q", id)
}

func (b *rpcMCPBackend) CreateBox(ctx context.Context, req mcpserver.CreateBoxRequest) (mcpserver.BoxInfo, error) {
	id := strings.TrimSpace(req.ID)
	if id == "" {
		id = "box-" + randomHexBytes(4)
	}
	var box api.Box
	if strings.TrimSpace(req.Project) != "" {
		err := b.withSession(ctx, func(sess *yamux.Session) error {
			creds := []string{"*"}
			var idle api.Idle
			if cfg, cerr := loadConfig(ctx, sess); cerr == nil {
				if c := cfg.List("credentials"); len(c) > 0 {
					creds = c
				}
				idle = api.Idle{Timeout: cfg.Duration("idle_timeout"), CPUThreshold: cfg.Percent("idle.cpu_threshold")}
			}
			return rpc.Call(ctx, sess, api.BoxFork, api.ForkParams{
				ID:          id,
				Project:     strings.TrimSpace(req.Project),
				Base:        strings.TrimSpace(req.Branch),
				Worker:      strings.TrimSpace(req.Worker),
				Idle:        idle,
				Credentials: creds,
			}, &box)
		})
		if err != nil {
			return mcpserver.BoxInfo{}, err
		}
		return apiBoxToMCP(box), nil
	}

	image := strings.TrimSpace(req.Image)
	if image == "" {
		image = api.DefaultImage
	}
	vcpus, mem := req.VCPUs, req.MemMiB
	if image != api.DefaultImage {
		// The default image's boxes fork its template at the template's size.
		if vcpus <= 0 {
			vcpus = 2
		}
		if mem <= 0 {
			mem = 2048
		}
	}
	err := b.withSession(ctx, func(sess *yamux.Session) error {
		return rpc.Call(ctx, sess, api.BoxBoot, api.BootParams{
			ID:     id,
			Image:  image,
			VCPUs:  vcpus,
			MemMiB: mem,
			Worker: strings.TrimSpace(req.Worker),
			Agents: true,
		}, &box)
	})
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	return apiBoxToMCP(box), nil
}

func (b *rpcMCPBackend) WakeBox(ctx context.Context, id string) (mcpserver.BoxInfo, error) {
	var box api.Box
	err := b.withSession(ctx, func(sess *yamux.Session) error {
		return rpc.Call(ctx, sess, api.BoxWake, api.IDParams{ID: id}, &box)
	})
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	return apiBoxToMCP(box), nil
}

func (b *rpcMCPBackend) SleepBox(ctx context.Context, id string) (mcpserver.BoxInfo, error) {
	var box api.Box
	err := b.withSession(ctx, func(sess *yamux.Session) error {
		return rpc.Call(ctx, sess, api.BoxSleep, api.IDParams{ID: id}, &box)
	})
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	return apiBoxToMCP(box), nil
}

func (b *rpcMCPBackend) RemoveBox(ctx context.Context, id string) error {
	return b.withSession(ctx, func(sess *yamux.Session) error {
		return rpc.Call(ctx, sess, api.BoxRm, api.IDParams{ID: id}, nil)
	})
}

func (b *rpcMCPBackend) Exec(ctx context.Context, req mcpserver.ExecRequest) (mcpserver.ExecResult, error) {
	argv := req.Argv
	if len(argv) == 0 && strings.TrimSpace(req.Command) != "" {
		argv = []string{"sh", "-lc", req.Command}
	}
	if len(argv) == 0 {
		return mcpserver.ExecResult{}, errors.New("command or argv is required")
	}
	user := strings.TrimSpace(req.User)
	if user == "" {
		user = "dev"
	}
	if dir := strings.TrimSpace(req.Dir); dir != "" {
		argv = append([]string{"sh", "-c", `cd "$1" && shift && exec "$@"`, "_", dir}, argv...)
	}

	var (
		stdout, stderr bytes.Buffer
		code           int
	)
	err := b.withSession(ctx, func(sess *yamux.Session) error {
		stdout.Reset()
		stderr.Reset()
		var execErr error
		code, execErr = rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{
			ID:   req.Box,
			Argv: argv,
			User: user,
		}, &stdout, &stderr)
		return execErr
	})
	if err != nil {
		return mcpserver.ExecResult{}, err
	}
	return mcpserver.ExecResult{
		ExitCode: code,
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
	}, nil
}

func (b *rpcMCPBackend) RunAgent(ctx context.Context, req mcpserver.RunAgentRequest) (mcpserver.RunAgentResult, error) {
	var res mcpserver.RunAgentResult
	err := b.withSession(ctx, func(sess *yamux.Session) error {
		conn, err := rpc.OpenStream(ctx, sess, api.BoxRun, api.RunParams{
			ID:        req.Box,
			Prompt:    req.Prompt,
			Agent:     req.Agent,
			Model:     req.Model,
			Autonomy:  agents.Autonomy(req.Autonomy),
			SessionID: req.SessionID,
			Dir:       req.Dir,
		})
		if err != nil {
			return err
		}
		defer conn.Close()

		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()

		var (
			textParts []string
			resultTxt string
			stderrBuf strings.Builder
			toolSeen  = map[string]bool{}
			gotEvent  bool
		)
		res = mcpserver.RunAgentResult{}

		for {
			var frame struct {
				headless.Event
				Error string `json:"error"`
			}
			if err := wire.Read(conn, &frame); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				if gotEvent {
					res.IsError = true
					break
				}
				return err
			}
			if string(frame.Type) == rpc.FrameError && frame.Error != "" && frame.Text == "" {
				return errors.New(frame.Error)
			}
			gotEvent = true
			ev := frame.Event
			if ev.SessionID != "" {
				res.SessionID = ev.SessionID
			}
			switch ev.Type {
			case headless.EventText:
				if ev.Text != "" {
					textParts = append(textParts, ev.Text)
				}
			case headless.EventResult:
				if ev.Text != "" {
					resultTxt = ev.Text
				}
				if ev.IsError {
					res.IsError = true
				}
			case headless.EventToolUse:
				if ev.ToolName != "" && !toolSeen[ev.ToolName] {
					toolSeen[ev.ToolName] = true
					res.ToolsUsed = append(res.ToolsUsed, ev.ToolName)
				}
			case headless.EventStderr:
				stderrBuf.WriteString(ev.Text)
			case headless.EventError:
				res.IsError = true
				if resultTxt == "" && ev.Text != "" {
					textParts = append(textParts, ev.Text)
				}
			case headless.EventExit:
				if ev.ExitCode != nil {
					res.ExitCode = *ev.ExitCode
				}
				if ev.IsError {
					res.IsError = true
				}
			case headless.EventSession, headless.EventThinking, headless.EventToolResult:
				// Nothing to do for these.
			}
		}

		if resultTxt != "" {
			res.Text = resultTxt
		} else {
			res.Text = strings.Join(textParts, "")
		}
		res.Stderr = stderrBuf.String()
		return nil
	})
	if err != nil {
		return mcpserver.RunAgentResult{}, err
	}
	return res, nil
}

const (
	mcpWorkspaceDir    = "/workspace"
	mcpStdinChunkBytes = 64 << 10
	mcpReadFileScript  = `p=$1
if [ -d "$p" ]; then
  printf 'D\n'
  ls -1A -- "$p"
elif [ -f "$p" ]; then
  printf 'F\n'
  head -c 4194304 -- "$p"
else
  exit 44
fi`
	mcpDiffStatusMarker = "\n__HUTCH_STATUS__\n"
	mcpDiffBodyMarker   = "\n__HUTCH_DIFF__\n"
	mcpGitDiffScript    = `cd /workspace && git rev-parse --abbrev-ref HEAD 2>/dev/null || true
printf '\n__HUTCH_STATUS__\n'
git status --porcelain 2>/dev/null || true
printf '\n__HUTCH_DIFF__\n'
git diff HEAD 2>/dev/null || git diff 2>/dev/null || true`
)

func resolveWorkspacePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "." {
		return mcpWorkspaceDir
	}
	if strings.HasPrefix(p, "/") {
		return path.Clean(p)
	}
	return path.Clean(path.Join(mcpWorkspaceDir, p))
}

func (b *rpcMCPBackend) ReadFile(ctx context.Context, box, rawPath string) (mcpserver.FileContent, error) {
	resolved := resolveWorkspacePath(rawPath)
	res, err := b.Exec(ctx, mcpserver.ExecRequest{
		Box:  box,
		Argv: []string{"sh", "-c", mcpReadFileScript, "_", resolved},
		User: "dev",
	})
	if err != nil {
		return mcpserver.FileContent{}, err
	}
	if res.ExitCode == 44 {
		return mcpserver.FileContent{}, fmt.Errorf("path not found: %s", resolved)
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("read file failed with exit code %d", res.ExitCode)
		}
		return mcpserver.FileContent{}, errors.New(msg)
	}
	if strings.HasPrefix(res.Stdout, "D\n") {
		body := strings.TrimSuffix(res.Stdout[2:], "\n")
		entries := []string{}
		if body != "" {
			entries = strings.Split(body, "\n")
		}
		return mcpserver.FileContent{
			Path:    resolved,
			IsDir:   true,
			Entries: entries,
		}, nil
	}
	if strings.HasPrefix(res.Stdout, "F\n") {
		return mcpserver.FileContent{
			Path:    resolved,
			IsDir:   false,
			Content: res.Stdout[2:],
		}, nil
	}
	return mcpserver.FileContent{
		Path:    resolved,
		IsDir:   false,
		Content: res.Stdout,
	}, nil
}

func (b *rpcMCPBackend) WriteFile(ctx context.Context, box, rawPath, content string) error {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return errors.New("path is required")
	}
	resolved := resolveWorkspacePath(rawPath)
	return b.withSession(ctx, func(sess *yamux.Session) error {
		wc, err := rpc.OpenStream(ctx, sess, api.BoxExecIn, api.ExecParams{
			ID:   box,
			Argv: []string{"sh", "-c", `mkdir -p "$(dirname "$1")" && cat > "$1"`, "_", resolved},
			User: "dev",
		})
		if err != nil {
			return err
		}
		defer wc.Close()

		stop := context.AfterFunc(ctx, func() { _ = wc.Close() })
		defer stop()

		data := []byte(content)
		for off := 0; off < len(data); off += mcpStdinChunkBytes {
			end := off + mcpStdinChunkBytes
			if end > len(data) {
				end = len(data)
			}
			if err := wire.Write(wc, guestproto.Input{
				Type: guestproto.InputStdin,
				Data: data[off:end],
			}); err != nil {
				return err
			}
		}
		if err := wire.Write(wc, guestproto.Input{Type: guestproto.InputEOF}); err != nil {
			return err
		}

		var stderrBuf strings.Builder
		for {
			var resp guestproto.Response
			if err := wire.Read(wc, &resp); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			switch resp.Type {
			case guestproto.RespStderr:
				stderrBuf.Write(resp.Data)
			case guestproto.RespError:
				return errors.New(resp.Error)
			case guestproto.RespExit:
				if resp.ExitCode != 0 {
					msg := strings.TrimSpace(stderrBuf.String())
					if msg == "" {
						msg = fmt.Sprintf("write file failed with exit code %d", resp.ExitCode)
					}
					return errors.New(msg)
				}
				return nil
			}
		}
	})
}

func (b *rpcMCPBackend) GitDiff(ctx context.Context, box string) (mcpserver.GitDiffResult, error) {
	res, err := b.Exec(ctx, mcpserver.ExecRequest{
		Box:  box,
		Argv: []string{"sh", "-c", mcpGitDiffScript},
		User: "dev",
	})
	if err != nil {
		return mcpserver.GitDiffResult{}, err
	}
	out := res.Stdout
	var branch, status, diff string
	if idx := strings.Index(out, mcpDiffStatusMarker); idx >= 0 {
		branch = strings.TrimSpace(out[:idx])
		rest := out[idx+len(mcpDiffStatusMarker):]
		if idx2 := strings.Index(rest, mcpDiffBodyMarker); idx2 >= 0 {
			status = rest[:idx2]
			diff = rest[idx2+len(mcpDiffBodyMarker):]
		} else {
			status = rest
		}
	} else {
		diff = out
	}
	return mcpserver.GitDiffResult{
		Branch: branch,
		Status: status,
		Diff:   diff,
	}, nil
}

func randomHexBytes(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
