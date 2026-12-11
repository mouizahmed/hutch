package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
	"github.com/mouizahmed/hutch/internal/webui"
	"github.com/mouizahmed/hutch/internal/wire"
)

const (
	maxHTTPJSONBodyBytes = 16 << 20 // 16 MiB
	maxReadFileBytes     = 4 << 20  // 4 MiB
	stdinChunkBytes      = 64 << 10 // 64 KiB
)

// HTTPHandler returns the HTTP/JSON + SSE + MCP control plane handler.
// handoverGate holds every request that can change state to the same pause as
// RPC calls (handover.go), so a lead handover copies a database nothing is
// writing to.
func (s *Server) handoverGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		if !s.gate.enter() {
			writeJSONErrorCode(w, http.StatusServiceUnavailable, "handover", "this machine is handing the lead to another: try again in a minute")
			return
		}
		defer s.gate.leave()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) HTTPHandler() http.Handler {
	mux := http.NewServeMux()

	// Unauthenticated health, OpenAPI spec, and browser session endpoints.
	mux.HandleFunc("GET /v1/health", s.httpHealth)
	mux.HandleFunc("GET /v1/openapi.json", s.httpOpenAPI)
	mux.HandleFunc("POST /v1/session", s.httpSessionCreate)
	mux.HandleFunc("GET /v1/session", s.withAuth("", s.httpSessionGet))
	mux.HandleFunc("DELETE /v1/session", s.httpSessionDelete)

	// Workers, projects, snapshots, agents.
	mux.HandleFunc("GET /v1/workers", s.withAuth("boxes:read", s.httpWorkers))
	mux.HandleFunc("POST /v1/workers/enroll", s.withAuth("admin", s.httpWorkerEnroll))
	mux.HandleFunc("POST /v1/workers/{id}/drain", s.withAuth("admin", s.httpWorkerDrain(true)))
	mux.HandleFunc("POST /v1/workers/{id}/undrain", s.withAuth("admin", s.httpWorkerDrain(false)))
	mux.HandleFunc("DELETE /v1/workers/{id}", s.withAuth("admin", s.httpWorkerRemove))
	mux.HandleFunc("GET /v1/workers/{id}/logs", s.withAuth("admin", s.httpWorkerLogs))
	mux.HandleFunc("GET /v1/projects", s.withAuth("boxes:read", s.httpProjects))
	mux.HandleFunc("GET /v1/projects/repos", s.withAuth("boxes:read", s.httpProjectRepos))
	mux.HandleFunc("POST /v1/projects", s.withAuth("boxes:write", s.httpProjectCreate))
	mux.HandleFunc("DELETE /v1/projects", s.withAuth("admin", s.httpProjectDelete))
	mux.HandleFunc("GET /v1/projects/detail", s.withAuth("boxes:read", s.httpProjectDetail))
	mux.HandleFunc("POST /v1/projects/template-box", s.withAuth("boxes:write", s.httpProjectTemplateBox))
	mux.HandleFunc("POST /v1/projects/template-build", s.withAuth("boxes:write", s.httpProjectTemplateBuild))
	mux.HandleFunc("POST /v1/projects/template-snapshot", s.withAuth("boxes:write", s.httpProjectTemplateSnapshot))
	mux.HandleFunc("POST /v1/projects/doctor", s.withAuth("admin", s.httpProjectDoctor))
	mux.HandleFunc("GET /v1/projects/secrets", s.withAuth("admin", s.httpProjectSecretsGet))
	mux.HandleFunc("PUT /v1/projects/secrets", s.withAuth("admin", s.httpProjectSecretsPut))
	mux.HandleFunc("POST /v1/projects/secrets/file", s.withAuth("admin", s.httpProjectSecretUpsert))
	mux.HandleFunc("DELETE /v1/projects/secrets/file", s.withAuth("admin", s.httpProjectSecretDelete))
	mux.HandleFunc("GET /v1/agents", s.withAuth("boxes:read", s.httpListAgents))
	mux.HandleFunc("GET /v1/snapshots", s.withAuth("boxes:read", s.httpListSnapshots))
	mux.HandleFunc("POST /v1/snapshots/{sid}/fork", s.withAuth("boxes:write", s.httpForkSnapshot))
	mux.HandleFunc("POST /v1/snapshots/{sid}/restore", s.withAuth("boxes:write", s.httpRestoreSnapshot))

	// Boxes CRUD & lifecycle.
	mux.HandleFunc("GET /v1/boxes", s.withAuth("boxes:read", s.httpListBoxes))
	mux.HandleFunc("POST /v1/boxes", s.withAuth("boxes:write", s.httpCreateBox))
	mux.HandleFunc("POST /v1/run", s.withAuth("boxes:write", s.httpRunOnce))
	mux.HandleFunc("GET /v1/boxes/{id}", s.withBoxAuth("boxes:read", s.httpGetBox))
	mux.HandleFunc("DELETE /v1/boxes/{id}", s.withBoxAuth("boxes:write", s.httpDeleteBox))
	mux.HandleFunc("POST /v1/boxes/{id}/wake", s.withBoxAuth("boxes:write", s.httpWakeBox))
	mux.HandleFunc("POST /v1/boxes/{id}/sleep", s.withBoxAuth("boxes:write", s.httpSleepBox))
	mux.HandleFunc("POST /v1/boxes/{id}/fork", s.withBoxAuth("boxes:write", s.httpForkBox))
	mux.HandleFunc("POST /v1/boxes/{id}/snapshot", s.withBoxAuth("boxes:write", s.httpSnapshotBox))
	mux.HandleFunc("GET /v1/boxes/{id}/network", s.withBoxAuth("boxes:read", s.httpBoxNetworkGet))
	mux.HandleFunc("PATCH /v1/boxes/{id}/network", s.withBoxAuth("boxes:write", s.httpBoxNetworkPatch))

	// Execution, headless agent runs, files, git diff, threads.
	mux.HandleFunc("POST /v1/boxes/{id}/exec", s.withBoxAuth("exec", s.httpExecBox))
	mux.HandleFunc("GET /v1/boxes/{id}/commands/{cid}", s.withBoxAuth("exec", s.httpGetCommand))
	mux.HandleFunc("POST /v1/boxes/{id}/run", s.withBoxAuth("run", s.httpRunBox))
	mux.HandleFunc("GET /v1/boxes/{id}/files", s.withBoxAuth("boxes:read", s.httpReadFile))
	mux.HandleFunc("PUT /v1/boxes/{id}/files", s.withBoxAuth("boxes:write", s.httpWriteFile))
	mux.HandleFunc("GET /v1/boxes/{id}/diff", s.withBoxAuth("boxes:read", s.httpDiffBox))
	mux.HandleFunc("GET /v1/boxes/{id}/threads", s.withBoxAuth("boxes:read", s.httpListThreads))
	mux.HandleFunc("POST /v1/boxes/{id}/threads", s.withBoxAuth("boxes:write", s.httpCreateThread))
	mux.HandleFunc("PATCH /v1/boxes/{id}/threads/{n}", s.withBoxAuth("boxes:write", s.httpRenameThread))
	mux.HandleFunc("DELETE /v1/boxes/{id}/threads/{n}", s.withBoxAuth("boxes:write", s.httpDeleteThread))
	mux.HandleFunc("GET /v1/boxes/{id}/console", s.withBoxAuth("boxes:read", s.httpBoxConsole))
	mux.HandleFunc("GET /v1/boxes/{id}/status", s.withBoxAuth("boxes:read", s.httpBoxStatus))
	mux.HandleFunc("GET /v1/boxes/{id}/ports/{port}/link", s.withBoxAuth("boxes:read", s.httpPortPreviewLink))

	s.registerBoxOpRoutes(mux)
	s.registerWorkspaceRoutes(mux)
	s.registerGitRoutes(mux)

	// WebSocket PTY attach and HTTP port preview proxy (supports ?token= for browsers).
	mux.HandleFunc("GET /v1/boxes/{id}/attach", s.withBoxAuthQuery("exec", s.httpAttachBox))
	mux.HandleFunc("/v1/boxes/{id}/ports/{port}", s.withBoxAuthQuery("boxes:read", s.httpProxyPort))
	mux.HandleFunc("/v1/boxes/{id}/ports/{port}/{rest...}", s.withBoxAuthQuery("boxes:read", s.httpProxyPort))

	// Live SSE event stream.
	mux.HandleFunc("GET /v1/events", s.withAuth("events", s.httpEvents))

	// Config, auth health, and token management (admin only).
	mux.HandleFunc("GET /v1/config", s.withAuth("admin", s.httpConfigGet))
	mux.HandleFunc("PUT /v1/config", s.withAuth("admin", s.httpConfigPut))
	mux.HandleFunc("POST /v1/config/validate", s.withAuth("admin", s.httpConfigValidate))
	mux.HandleFunc("GET /v1/auth/status", s.withAuth("admin", s.httpAuthStatus))
	mux.HandleFunc("GET /v1/auth/usage", s.withAuth("admin", s.httpAuthUsage))
	mux.HandleFunc("POST /v1/auth", s.withAuth("admin", s.httpAuthSet))
	mux.HandleFunc("DELETE /v1/auth", s.withAuth("admin", s.httpAuthRm))
	mux.HandleFunc("GET /v1/auth/oauth", s.withAuth("admin", s.httpOAuthAdapters))
	mux.HandleFunc("POST /v1/auth/oauth", s.withAuth("admin", s.httpOAuthStart))
	mux.HandleFunc("GET /v1/auth/oauth/{id}", s.withAuth("admin", s.httpOAuthStatus))
	mux.HandleFunc("POST /v1/auth/oauth/{id}/complete", s.withAuth("admin", s.httpOAuthComplete))
	mux.HandleFunc("DELETE /v1/auth/oauth/{id}", s.withAuth("admin", s.httpOAuthCancel))
	mux.HandleFunc("GET /v1/user", s.withAuth("admin", s.httpUserGet))
	mux.HandleFunc("GET /v1/user/file", s.withAuth("admin", s.httpUserFile))
	mux.HandleFunc("PUT /v1/user/file", s.withAuth("admin", s.httpUserPutFile))
	mux.HandleFunc("DELETE /v1/user/file", s.withAuth("admin", s.httpUserDeleteFile))
	mux.HandleFunc("PUT /v1/user/mcp", s.withAuth("admin", s.httpUserPutMCP))
	mux.HandleFunc("DELETE /v1/user/mcp", s.withAuth("admin", s.httpUserDeleteMCP))
	mux.HandleFunc("PUT /v1/user/identity", s.withAuth("admin", s.httpUserPutIdentity))
	mux.HandleFunc("GET /v1/tokens", s.withAuth("admin", s.httpListTokens))
	mux.HandleFunc("POST /v1/tokens", s.withAuth("admin", s.httpCreateToken))
	mux.HandleFunc("DELETE /v1/tokens/{id}", s.withAuth("admin", s.httpDeleteToken))

	// Mounted MCP Streamable HTTP endpoint (token-scoped backend).
	mux.HandleFunc("POST /mcp", s.httpMCP)
	mux.HandleFunc("GET /mcp", s.httpMCP)
	mux.HandleFunc("DELETE /mcp", s.httpMCP)

	// Embedded Hutch Web Console SPA (enabled by default when api.listen is set).
	uiHandler := webui.Handler()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !s.webEnabled() {
			http.NotFound(w, r)
			return
		}
		uiHandler.ServeHTTP(w, r)
	})

	return s.hostCheck(s.handoverGate(mux))
}

// hostCheck refuses a request whose Host header doesn't name this machine: an
// IP address, localhost, or a name in api.hosts. A name nobody configured is
// how a DNS-rebinding page, which can point its own name at this machine,
// would reach the API from your browser.
func (s *Server) hostCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.hostAllowed(r.Host) {
			writeJSONErrorCode(w, http.StatusForbidden, "host_forbidden",
				fmt.Sprintf("%q isn't a name for this machine; to reach Hutch by it, add it to api.hosts", r.Host))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) hostAllowed(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if net.ParseIP(host) != nil || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	cfg, err := s.settings()
	return err == nil && slices.ContainsFunc(cfg.List("api.hosts"), func(n string) bool {
		return strings.EqualFold(strings.TrimSuffix(n, "."), host)
	})
}

func (s *Server) apiInfo(_ context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	listen, active := s.httpAPIStatus()
	return api.APIInfoResult{
		Listen:        listen,
		PreviewListen: s.resolvePreviewListen(),
		WebEnabled:    s.webEnabled(),
		Active:        active,
		Version:       version.String(),
	}, nil
}

func (s *Server) httpAPIStatus() (listen string, active bool) {
	s.mu.Lock()
	listen = s.httpListen
	active = s.httpActive
	s.mu.Unlock()
	if listen == "" {
		listen = strings.TrimSpace(s.cfg.HTTPListen)
		if listen == "" {
			if cfg, err := s.settings(); err == nil {
				listen = strings.TrimSpace(cfg.String("api.listen"))
			}
		}
	}
	return listen, active
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeJSONError answers with the one error shape: {"error", "code"}, the code
// named after the status.
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSONErrorCode(w, status, "", msg)
}

// writeJSONErrorCode answers with a code more specific than the status's.
func writeJSONErrorCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": cmp.Or(code, statusCode(status))})
}

func statusCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return string(rpc.Invalid)
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return string(rpc.NotFound)
	case http.StatusConflict:
		return string(rpc.Conflict)
	case http.StatusRequestEntityTooLarge:
		return "too_large"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusServiceUnavailable:
		return "unavailable"
	}
	if status >= 500 {
		return "internal"
	}
	return "error"
}

// writeErr answers with err, its status set by its rpc.Kind.
func writeErr(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	kind := rpc.KindOf(err)
	status := http.StatusInternalServerError
	switch kind {
	case rpc.NotFound:
		status = http.StatusNotFound
	case rpc.Conflict, rpc.ThreadExited, rpc.NotAnAgent:
		status = http.StatusConflict
	case rpc.Invalid:
		status = http.StatusBadRequest
	case "":
	}
	writeJSONErrorCode(w, status, string(kind), err.Error())
}

func decodeJSONBody(r *http.Request, dst any, allowEmpty bool) error {
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxHTTPJSONBodyBytes+1))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if len(body) > maxHTTPJSONBodyBytes {
		return fmt.Errorf("request body exceeds limit")
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("empty request body")
	}
	return json.Unmarshal(trimmed, dst)
}

func bearerSecret(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) < 7 || !strings.EqualFold(h[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}

// requireAuth is the request's token: a bearer token, the console's session
// cookie (same-origin only for writes), or, with query, ?token= for browser
// WebSockets and previews, which can't set headers. It answers the request
// itself and returns nil when there's none.
func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request, query bool) *api.APIToken {
	secret, fromCookie := bearerSecret(r), false
	if c, err := r.Cookie(sessionCookieName); secret == "" && err == nil {
		secret, fromCookie = strings.TrimSpace(c.Value), true
	}
	if secret == "" && query {
		secret, fromCookie = strings.TrimSpace(r.URL.Query().Get("token")), false
	}
	if secret == "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return nil
	}
	if fromCookie && r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOriginAllowed(r) {
		writeJSONErrorCode(w, http.StatusForbidden, "origin_forbidden", "cross-origin cookie request rejected")
		return nil
	}
	tok, err := s.authenticateToken(secret)
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return nil
	}
	return tok
}

type authedHandler func(w http.ResponseWriter, r *http.Request, tok *api.APIToken)

// auth wraps fn with requireAuth and a scope check; with box, the token must
// also allow the {id} box.
func (s *Server) auth(scope string, box, query bool, fn authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := s.requireAuth(w, r, query)
		switch {
		case tok == nil:
		case scope != "" && !tok.HasScope(scope), box && (r.PathValue("id") == "" || !tok.AllowsBox(r.PathValue("id"))):
			writeJSONError(w, http.StatusForbidden, "forbidden")
		default:
			fn(w, r, tok)
		}
	}
}

func (s *Server) withAuth(scope string, fn authedHandler) http.HandlerFunc {
	return s.auth(scope, false, false, fn)
}

func (s *Server) withBoxAuth(scope string, fn authedHandler) http.HandlerFunc {
	return s.auth(scope, true, false, fn)
}

// withBoxAuthQuery is withBoxAuth that also takes ?token=.
func (s *Server) withBoxAuthQuery(scope string, fn authedHandler) http.HandlerFunc {
	return s.auth(scope, true, true, fn)
}

func (s *Server) httpHealth(w http.ResponseWriter, _ *http.Request) {
	listen, _ := s.httpAPIStatus()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"version":    version.String(),
		"api_listen": listen,
	})
}

func (s *Server) httpWorkers(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	res, err := s.workerList(r.Context(), nil, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	workers := res.([]api.Worker)
	if workers == nil {
		workers = []api.Worker{}
	}
	writeJSON(w, http.StatusOK, workers)
}

func (s *Server) listBoxesForToken(ctx context.Context, tok *api.APIToken) ([]api.Box, error) {
	res, err := s.boxList(ctx, nil, nil)
	if err != nil {
		return nil, err
	}
	all := res.([]api.Box)
	out := make([]api.Box, 0, len(all))
	for _, b := range all {
		if b.Kind == api.BoxVersion {
			continue
		}
		if tok.AllowsBox(b.ID) {
			out = append(out, b)
		}
	}
	return out, nil
}

func (s *Server) getBoxByID(ctx context.Context, id string) (api.Box, error) {
	res, err := s.boxList(ctx, nil, nil)
	if err != nil {
		return api.Box{}, err
	}
	for _, b := range res.([]api.Box) {
		if b.ID == id {
			return b, nil
		}
	}
	return api.Box{}, rpc.Errorf(rpc.NotFound, "no box %q", id)
}

func (s *Server) httpListBoxes(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	boxes, err := s.listBoxesForToken(r.Context(), tok)
	if err != nil {
		writeErr(w, err)
		return
	}
	for i := range boxes {
		boxes[i] = s.enrichBox(boxes[i])
	}
	writeJSON(w, http.StatusOK, boxes)
}

type createBoxHTTPRequest struct {
	ID        string   `json:"id"`
	Project   string   `json:"project"`
	Image     string   `json:"image"`
	Branch    string   `json:"branch"`
	Worker    string   `json:"worker"`
	VCPUs     int      `json:"vcpus"`
	MemMiB    int      `json:"mem_mib"`
	DiskBytes int64    `json:"disk_bytes"`
	From      string   `json:"from"`
	Egress    string   `json:"egress"`
	Domains   []string `json:"domains"`
	// TTL, like "1h", is how long the box lives before the lead removes it.
	TTL string `json:"ttl"`
	// Thread starts a terminal (an agent or a command) once the box exists.
	Thread *createThreadOpts `json:"thread,omitempty"`
	// DryRun returns the placement plan for a project box and starts nothing.
	DryRun bool `json:"dry_run,omitempty"`
}

// createBoxHTTPResponse is the created box, plus the terminal started in it
// when the request asked for one. A failed terminal leaves the box in place.
type createBoxHTTPResponse struct {
	api.Box
	Thread      *api.Thread `json:"thread,omitempty"`
	ThreadError string      `json:"thread_error,omitempty"`
}

// validateEgressRequest checks a requested policy; the mode stays empty when
// none was asked for.
func validateEgressRequest(egress string, domains []string) (keys.EgressMode, []string, error) {
	var mode keys.EgressMode
	if strings.TrimSpace(egress) != "" {
		m, err := keys.ParseEgressMode(egress)
		if err != nil {
			return "", nil, err
		}
		mode = m
	}
	if mode == keys.EgressDeny && len(domains) > 0 {
		return "", nil, fmt.Errorf("network.domains must be empty when network.egress = \"deny\"")
	}
	var norm []string
	for _, d := range domains {
		nd, err := keys.NormalizeDomain(d)
		if err != nil {
			return "", nil, err
		}
		norm = append(norm, nd)
	}
	return mode, norm, nil
}

func (s *Server) createBoxFromReq(ctx context.Context, tok *api.APIToken, req createBoxHTTPRequest) (api.Box, int, error) {
	id := strings.TrimSpace(req.ID)
	if id == "" {
		id = "box-" + randomHex(4)
	}
	if !tok.AllowsBox(id) {
		return api.Box{}, http.StatusForbidden, errors.New("forbidden")
	}
	// A fork copies its source's files and logins, so the token must reach the
	// source too. A project box carries the project's secret files, which only
	// a token for every box (as admin's are) may read.
	if req.From != "" && !tok.AllowsBox(req.From) {
		return api.Box{}, http.StatusForbidden, fmt.Errorf("forbidden: this token can't reach %s", req.From)
	}
	if req.Project != "" && len(tok.Boxes) > 0 {
		return api.Box{}, http.StatusForbidden, errors.New("forbidden: a token limited to some boxes can't start project boxes, which hold the project's secrets")
	}
	egressMode, domains, err := validateEgressRequest(req.Egress, req.Domains)
	if err != nil {
		return api.Box{}, http.StatusBadRequest, err
	}
	if req.Project != "" || req.From != "" {
		raw, err := json.Marshal(api.ForkParams{
			ID:          id,
			Project:     req.Project,
			Source:      req.From,
			Base:        req.Branch,
			Worker:      req.Worker,
			Credentials: []string{"*"},
			Egress:      egressMode,
			Domains:     domains,
			TTL:         req.TTL,
		})
		if err != nil {
			return api.Box{}, http.StatusInternalServerError, err
		}
		res, err := s.boxFork(ctx, raw, nil)
		if err != nil {
			return api.Box{}, 0, err
		}
		box := res.(api.Box)
		if egressMode != "" || len(domains) > 0 {
			_ = s.store.setBoxNetwork(box.ID, egressMode, domains, api.InboundProxy)
		}
		return s.enrichBox(box), http.StatusCreated, nil
	}

	image := strings.TrimSpace(req.Image)
	if image == "" {
		image = api.DefaultImage
	}
	vcpus, mem := req.VCPUs, req.MemMiB
	if image != api.DefaultImage {
		// The default template has a size; another image boots at this one.
		if vcpus <= 0 {
			vcpus = 2
		}
		if mem <= 0 {
			mem = 2048
		}
	}
	raw, err := json.Marshal(api.BootParams{
		ID:          id,
		Image:       image,
		VCPUs:       vcpus,
		MemMiB:      mem,
		DiskBytes:   req.DiskBytes,
		Worker:      req.Worker,
		Egress:      egressMode,
		Domains:     domains,
		Credentials: []string{"*"},
		Agents:      true,
		TTL:         req.TTL,
	})
	if err != nil {
		return api.Box{}, http.StatusInternalServerError, err
	}
	res, err := s.boxBoot(ctx, raw, nil)
	if err != nil {
		return api.Box{}, 0, err
	}
	box := res.(api.Box)
	if egressMode != "" || len(domains) > 0 {
		_ = s.store.setBoxNetwork(box.ID, egressMode, domains, api.InboundProxy)
	}
	return s.enrichBox(box), http.StatusCreated, nil
}

func (s *Server) httpCreateBox(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	var req createBoxHTTPRequest
	if err := decodeJSONBody(r, &req, true); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.DryRun {
		plan, status, err := s.planBoxFromReq(r.Context(), req)
		if err != nil {
			if status != 0 {
				writeJSONError(w, status, err.Error())
				return
			}
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, plan)
		return
	}
	resp, status, replayed, err := s.createBoxIdempotent(r.Context(), tok, idempotencyKeyFromHeader(r), req)
	if err != nil {
		if errors.Is(err, errIdempotencyMismatch) {
			writeJSONErrorCode(w, status, "idempotency_mismatch", err.Error())
			return
		}
		if status != 0 {
			writeJSONError(w, status, err.Error())
			return
		}
		writeErr(w, err)
		return
	}
	if replayed {
		w.Header().Set(idempotentReplayHeader, "true")
	}
	writeJSON(w, http.StatusCreated, resp)
}

// createBoxIdempotent is createBoxWithThread run once per idempotency key.
func (s *Server) createBoxIdempotent(ctx context.Context, tok *api.APIToken, key string, req createBoxHTTPRequest) (createBoxHTTPResponse, int, bool, error) {
	return idempotent(s, tok, idemCreateBox, key, req, func() (createBoxHTTPResponse, int, error) {
		return s.createBoxWithThread(ctx, tok, req)
	})
}

// createBoxWithThread creates the box and starts the requested terminal in it,
// for POST /v1/boxes and hutch_create_box alike.
func (s *Server) createBoxWithThread(ctx context.Context, tok *api.APIToken, req createBoxHTTPRequest) (createBoxHTTPResponse, int, error) {
	if err := req.Thread.validate(); err != nil {
		return createBoxHTTPResponse{}, http.StatusBadRequest, err
	}
	box, status, err := s.createBoxFromReq(ctx, tok, req)
	if err != nil {
		return createBoxHTTPResponse{}, status, err
	}
	resp := createBoxHTTPResponse{Box: box}
	if req.Thread != nil {
		if th, err := s.startCreatedThread(ctx, box.ID, *req.Thread); err != nil {
			resp.ThreadError = err.Error()
		} else {
			resp.Thread = &th
			resp.Threads = append(resp.Threads, th)
		}
	}
	return resp, status, nil
}

func (s *Server) httpGetBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	box, err := s.getBoxByID(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.enrichBox(box))
}

func (s *Server) httpDeleteBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	force, _ := strconv.ParseBool(r.URL.Query().Get("force"))
	raw, _ := json.Marshal(api.RmParams{ID: id, Force: force})
	if _, err := s.boxRm(r.Context(), raw, nil); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (s *Server) wakeBoxByID(ctx context.Context, id string) (api.Box, error) {
	if _, err := s.awake(ctx, id); err != nil {
		return api.Box{}, err
	}
	return s.getBoxByID(ctx, id)
}

func (s *Server) httpWakeBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	box, err := s.wakeBoxByID(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, box)
}

func (s *Server) sleepBoxByID(ctx context.Context, id string) (api.Box, error) {
	raw, _ := json.Marshal(api.IDParams{ID: id})
	res, err := s.onBoxWorker(api.BoxSleep)(ctx, raw, nil)
	if err != nil {
		return api.Box{}, err
	}
	return res.(api.Box), nil
}

func (s *Server) httpSleepBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	box, err := s.sleepBoxByID(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, box)
}

type execHTTPRequest struct {
	Command string            `json:"command"`
	Argv    []string          `json:"argv"`
	Dir     string            `json:"dir"`
	User    string            `json:"user"`
	Env     map[string]string `json:"env"`
	// Stdin is the command's input. Env and Stdin are never stored or logged.
	Stdin string `json:"stdin"`
	// Timeout is seconds; see bound.
	Timeout int `json:"timeout"`
	// Detach returns a command ID at once; the command is read with GET .../commands/{id}.
	Detach bool `json:"detach"`
}

type execHTTPResponse struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	TimedOut bool   `json:"timed_out"`
}

// What /v1 and MCP give a command that sets no timeout, and the longest they
// allow. Internal callers and the CLI set none and are not bounded.
const (
	execDefaultTimeout = 300
	execMaxTimeout     = 3600
)

// bound gives a request without a timeout the default and refuses one past the maximum.
func (req *execHTTPRequest) bound() error {
	if req.Timeout == 0 {
		req.Timeout = execDefaultTimeout
	}
	if req.Timeout < 0 || req.Timeout > execMaxTimeout {
		return rpc.Errorf(rpc.Invalid, "timeout is 1 to %d seconds", execMaxTimeout)
	}
	return nil
}

// params is what to run in box id: the argv (the command through sh -lc, in
// dir) as the user, with env.
func (req execHTTPRequest) params(id string) (api.ExecParams, error) {
	argv := req.Argv
	if len(argv) == 0 && strings.TrimSpace(req.Command) != "" {
		argv = []string{"sh", "-lc", req.Command}
	}
	if len(argv) == 0 {
		return api.ExecParams{}, rpc.Errorf(rpc.Invalid, "command or argv is required")
	}
	user := strings.TrimSpace(req.User)
	if user == "" {
		user = "dev"
	}
	if dir := strings.TrimSpace(req.Dir); dir != "" {
		argv = append([]string{"sh", "-c", `cd "$1" && shift && exec "$@"`, "_", dir}, argv...)
	}
	var env []string
	for k, v := range req.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.Contains(v, "\x00") {
			return api.ExecParams{}, rpc.Errorf(rpc.Invalid, "env names are not empty and have no = or NUL, and values no NUL")
		}
		env = append(env, k+"="+v)
	}
	slices.Sort(env)
	return api.ExecParams{ID: id, Argv: argv, User: user, Env: env}, nil
}

// runExec runs p in its box with stdin as the command's input. When timeout
// (0 for none) passes it stops the command's process group and reports a
// timeout, as exit code 124 like timeout(1) does.
func (s *Server) runExec(ctx context.Context, p api.ExecParams, stdin []byte, timeout time.Duration, stdout, stderr io.Writer) (code int, timedOut bool, err error) {
	w, err := s.awake(ctx, p.ID)
	if err != nil {
		return 0, false, err
	}
	parent := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(parent, timeout)
		defer cancel()
	}
	if len(stdin) > 0 {
		code, err = execInWithStdin(ctx, w, p, stdin, stdout, stderr)
	} else {
		code, err = rpc.Exec(ctx, w.sess, api.BoxExec, p, stdout, stderr)
	}
	if err != nil && ctx.Err() == context.DeadlineExceeded && parent.Err() == nil {
		return 124, true, nil
	}
	return code, false, err
}

func (s *Server) execInBox(ctx context.Context, id string, req execHTTPRequest) (execHTTPResponse, error) {
	p, err := req.params(id)
	if err != nil {
		return execHTTPResponse{}, err
	}
	var stdout, stderr bytes.Buffer
	code, timedOut, err := s.runExec(ctx, p, []byte(req.Stdin), time.Duration(req.Timeout)*time.Second, &stdout, &stderr)
	if err != nil {
		return execHTTPResponse{}, err
	}
	return execHTTPResponse{
		ExitCode: code,
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		TimedOut: timedOut,
	}, nil
}

func (s *Server) httpExecBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	if !s.checkNoWake(w, r, r.PathValue("id")) {
		return
	}
	var req execHTTPRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := req.bound(); err != nil {
		writeErr(w, err)
		return
	}
	if req.Detach {
		cmd, err := s.startCommandHTTP(r.Context(), r.PathValue("id"), req)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, cmd)
		return
	}
	res, err := s.execInBox(r.Context(), r.PathValue("id"), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) httpGetCommand(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	cmd, err := s.getCommand(r.PathValue("id"), r.PathValue("cid"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cmd)
}

type runHTTPRequest struct {
	Prompt    string `json:"prompt"`
	Agent     string `json:"agent"`
	Model     string `json:"model"`
	Autonomy  string `json:"autonomy"`
	SessionID string `json:"session_id"`
	Dir       string `json:"dir"`
	Provider  string `json:"provider"`
	Stream    bool   `json:"stream"`
}

type runHTTPResponse struct {
	SessionID string           `json:"session_id,omitempty"`
	Text      string           `json:"text"`
	ToolsUsed []string         `json:"tools_used,omitempty"`
	ExitCode  int              `json:"exit_code"`
	IsError   bool             `json:"is_error,omitempty"`
	Stderr    string           `json:"stderr,omitempty"`
	Usage     *headless.Usage  `json:"usage,omitempty"`
	Events    []headless.Event `json:"events"`
}

func (s *Server) collectHeadlessRun(ctx context.Context, p api.RunParams) (runHTTPResponse, error) {
	var (
		resp      runHTTPResponse
		textParts []string
		resultTxt string
		stderrBuf strings.Builder
		toolSeen  = map[string]bool{}
	)
	resp.Events = []headless.Event{}

	err := s.runHeadless(ctx, p, func(ev headless.Event) error {
		resp.Events = append(resp.Events, ev)
		if ev.SessionID != "" {
			resp.SessionID = ev.SessionID
		}
		if ev.Usage != nil {
			u := *ev.Usage
			resp.Usage = &u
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
				resp.IsError = true
			}
		case headless.EventToolUse:
			if ev.ToolName != "" && !toolSeen[ev.ToolName] {
				toolSeen[ev.ToolName] = true
				resp.ToolsUsed = append(resp.ToolsUsed, ev.ToolName)
			}
		case headless.EventStderr:
			stderrBuf.WriteString(ev.Text)
		case headless.EventError:
			resp.IsError = true
			if resultTxt == "" && ev.Text != "" {
				textParts = append(textParts, ev.Text)
			}
		case headless.EventExit:
			if ev.ExitCode != nil {
				resp.ExitCode = *ev.ExitCode
			}
			if ev.IsError {
				resp.IsError = true
			}
		case headless.EventSession, headless.EventThinking, headless.EventToolResult:
			// Nothing to do for these.
		}
		return nil
	})
	if resultTxt != "" {
		resp.Text = resultTxt
	} else {
		resp.Text = strings.Join(textParts, "")
	}
	resp.Stderr = stderrBuf.String()
	if err != nil {
		if len(resp.Events) == 0 {
			return resp, err
		}
		resp.IsError = true
	}
	return resp, nil
}

func (s *Server) httpRunBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	if !s.checkNoWake(w, r, r.PathValue("id")) {
		return
	}
	var req runHTTPRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		writeJSONError(w, http.StatusBadRequest, "prompt is required")
		return
	}
	p := api.RunParams{
		ID:        r.PathValue("id"),
		Agent:     req.Agent,
		Prompt:    req.Prompt,
		Autonomy:  agents.Autonomy(req.Autonomy),
		Model:     req.Model,
		SessionID: req.SessionID,
		Dir:       req.Dir,
		Provider:  req.Provider,
	}

	wantsSSE := req.Stream || strings.Contains(r.Header.Get("Accept"), "text/event-stream")
	if !wantsSSE {
		res, err := s.collectHeadlessRun(r.Context(), p)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}

	if _, err := s.store.box(p.ID); err != nil {
		writeErr(w, err)
		return
	}

	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}

	var emittedErr bool
	writeSSE := func(ev headless.Event) error {
		if ev.Type == headless.EventError {
			emittedErr = true
		}
		b, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, b); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	if err := s.runHeadless(r.Context(), p, writeSSE); err != nil && !emittedErr && r.Context().Err() == nil {
		_ = writeSSE(headless.Event{
			Type:    headless.EventError,
			Text:    err.Error(),
			IsError: true,
		})
	}
}

func resolveBoxPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "." {
		return workspace
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(workspace, p))
}

const readFileScript = `p=$1
if [ -d "$p" ]; then
  printf 'D\n'
  ls -1A -- "$p"
elif [ -f "$p" ]; then
  printf 'F\n'
  head -c 4194304 -- "$p"
else
  exit 44
fi`

func (s *Server) readBoxFile(ctx context.Context, id, rawPath string) (mcpserver.FileContent, int, error) {
	resolved := resolveBoxPath(rawPath)
	res, err := s.execInBox(ctx, id, execHTTPRequest{
		Argv: []string{"sh", "-c", readFileScript, "_", resolved},
		User: "dev",
	})
	if err != nil {
		return mcpserver.FileContent{}, 0, err
	}
	if res.ExitCode == 44 {
		return mcpserver.FileContent{}, http.StatusNotFound, fmt.Errorf("path not found: %s", resolved)
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("read file failed with exit code %d", res.ExitCode)
		}
		return mcpserver.FileContent{}, http.StatusInternalServerError, errors.New(msg)
	}
	if strings.HasPrefix(res.Stdout, "D\n") {
		body := strings.TrimSuffix(res.Stdout[2:], "\n")
		var entries []string
		if body != "" {
			entries = strings.Split(body, "\n")
		} else {
			entries = []string{}
		}
		return mcpserver.FileContent{
			Path:    resolved,
			IsDir:   true,
			Entries: entries,
		}, http.StatusOK, nil
	}
	if strings.HasPrefix(res.Stdout, "F\n") {
		return mcpserver.FileContent{
			Path:    resolved,
			IsDir:   false,
			Content: res.Stdout[2:],
		}, http.StatusOK, nil
	}
	return mcpserver.FileContent{
		Path:    resolved,
		IsDir:   false,
		Content: res.Stdout,
	}, http.StatusOK, nil
}

func (s *Server) httpReadFile(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	if !s.checkNoWake(w, r, r.PathValue("id")) {
		return
	}
	fc, status, err := s.readBoxFile(r.Context(), r.PathValue("id"), r.URL.Query().Get("path"))
	if err != nil {
		if status != 0 {
			writeJSONError(w, status, err.Error())
			return
		}
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fc)
}

type writeFileHTTPRequest struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func (s *Server) writeBoxFile(ctx context.Context, id, rawPath, content string) (string, int, error) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return "", 0, rpc.Errorf(rpc.Invalid, "path is required")
	}
	resolved := resolveBoxPath(rawPath)
	w, err := s.awake(ctx, id)
	if err != nil {
		return "", 0, err
	}
	wc, err := rpc.OpenStream(ctx, w.sess, api.BoxExecIn, api.ExecParams{
		ID:   id,
		Argv: []string{"sh", "-c", `mkdir -p "$(dirname "$1")" && cat > "$1"`, "_", resolved},
		User: "dev",
	})
	if err != nil {
		return "", 0, err
	}
	defer wc.Close()

	stop := context.AfterFunc(ctx, func() { _ = wc.Close() })
	defer stop()

	data := []byte(content)
	for off := 0; off < len(data); off += stdinChunkBytes {
		end := off + stdinChunkBytes
		if end > len(data) {
			end = len(data)
		}
		if err := wire.Write(wc, guestproto.Input{
			Type: guestproto.InputStdin,
			Data: data[off:end],
		}); err != nil {
			return "", 0, err
		}
	}
	if err := wire.Write(wc, guestproto.Input{Type: guestproto.InputEOF}); err != nil {
		return "", 0, err
	}

	var stderrBuf strings.Builder
	for {
		var resp guestproto.Response
		if err := wire.Read(wc, &resp); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", 0, err
		}
		switch resp.Type {
		case guestproto.RespStderr:
			stderrBuf.Write(resp.Data)
		case guestproto.RespError:
			return "", 0, errors.New(resp.Error)
		case guestproto.RespExit:
			if resp.ExitCode != 0 {
				msg := strings.TrimSpace(stderrBuf.String())
				if msg == "" {
					msg = fmt.Sprintf("write file failed with exit code %d", resp.ExitCode)
				}
				return "", 0, errors.New(msg)
			}
			return resolved, len(data), nil
		}
	}
	return resolved, len(data), nil
}

func (s *Server) httpWriteFile(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	if !s.checkNoWake(w, r, r.PathValue("id")) {
		return
	}
	var req writeFileHTTPRequest
	if isRawUpload(r) {
		data, ok := readRawUpload(w, r)
		if !ok {
			return
		}
		req.Content = string(data)
	} else if err := decodeJSONBody(r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Path) == "" {
		req.Path = r.URL.Query().Get("path")
	}
	resolved, n, err := s.writeBoxFile(r.Context(), r.PathValue("id"), req.Path, req.Content)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":  resolved,
		"bytes": n,
	})
}

const (
	diffStatusMarker = "\n__HUTCH_STATUS__\n"
	diffBodyMarker   = "\n__HUTCH_DIFF__\n"
	gitDiffScript    = `cd /workspace && git rev-parse --abbrev-ref HEAD 2>/dev/null || true
printf '\n__HUTCH_STATUS__\n'
git status --porcelain 2>/dev/null || true
printf '\n__HUTCH_DIFF__\n'
git diff HEAD 2>/dev/null || git diff 2>/dev/null || true`
)

func (s *Server) gitDiffBox(ctx context.Context, id string) (mcpserver.GitDiffResult, error) {
	res, err := s.execInBox(ctx, id, execHTTPRequest{
		Argv: []string{"sh", "-c", gitDiffScript},
		User: "dev",
	})
	if err != nil {
		return mcpserver.GitDiffResult{}, err
	}
	out := res.Stdout
	var branch, status, diff string
	if idx := strings.Index(out, diffStatusMarker); idx >= 0 {
		branch = strings.TrimSpace(out[:idx])
		rest := out[idx+len(diffStatusMarker):]
		if idx2 := strings.Index(rest, diffBodyMarker); idx2 >= 0 {
			status = rest[:idx2]
			diff = rest[idx2+len(diffBodyMarker):]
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

func (s *Server) httpDiffBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	if !s.checkNoWake(w, r, r.PathValue("id")) {
		return
	}
	res, err := s.gitDiffBox(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) httpListThreads(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	box, err := s.getBoxByID(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	threads := box.Threads
	if threads == nil {
		threads = []api.Thread{}
	}
	writeJSON(w, http.StatusOK, threads)
}

func (s *Server) httpCreateThread(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	var p api.ThreadParams
	if err := decodeJSONBody(r, &p, true); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	p.Box = r.PathValue("id")
	raw, err := json.Marshal(p)
	if err != nil {
		writeErr(w, err)
		return
	}
	res, err := s.threadNew(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func eventAllowedForToken(e api.Event, tok *api.APIToken) bool {
	switch e.Type {
	case api.EventBox:
		return e.Box != nil && tok.AllowsBox(e.Box.ID)
	case api.EventBoxRemoved:
		return tok.AllowsBox(e.ID)
	case api.EventThread:
		return e.Thread != nil && tok.AllowsBox(e.Thread.Box)
	case api.EventThreadRemoved:
		return tok.AllowsBox(e.ID)
	case api.EventAlert:
		return e.Thread == nil || tok.AllowsBox(e.Thread.Box)
	default:
		return true
	}
}

func (s *Server) httpEvents(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	if s.events.isDirty() {
		_ = s.refreshEvents()
	}
	ch, start := s.events.subscribe()
	defer s.events.unsubscribe(ch)
	if s.events.isDirty() {
		s.changed()
	}

	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	writeEvent := func(e api.Event) error {
		if !eventAllowedForToken(e, tok) {
			return nil
		}
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, b); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	for _, e := range start {
		if err := writeEvent(e); err != nil {
			return
		}
	}
	if flusher != nil {
		flusher.Flush()
	}

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case e, ok := <-ch:
			if !ok {
				return
			}
			if err := writeEvent(e); err != nil {
				return
			}
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		case <-r.Context().Done():
			return
		}
	}
}

func (s *Server) httpListTokens(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	toks, err := s.store.listAPITokens()
	if err != nil {
		writeErr(w, err)
		return
	}
	if boxFilter := strings.TrimSpace(r.URL.Query().Get("box")); boxFilter != "" {
		filtered := make([]api.APIToken, 0)
		for _, t := range toks {
			for _, b := range t.Boxes {
				if b == boxFilter {
					filtered = append(filtered, t)
					break
				}
			}
		}
		toks = filtered
	}
	if toks == nil {
		toks = []api.APIToken{}
	}
	writeJSON(w, http.StatusOK, toks)
}

func (s *Server) httpCreateToken(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	var p api.TokenCreateParams
	if err := decodeJSONBody(r, &p, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.createToken(p)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) httpDeleteToken(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if err := s.store.deleteAPIToken(id); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (s *Server) httpMCP(w http.ResponseWriter, r *http.Request) {
	tok := s.requireAuth(w, r, false)
	if tok == nil {
		return
	}
	backend := &tokenMCPBackend{s: s, tok: tok}
	mcpserver.New(backend, version.String()).HTTPHandler().ServeHTTP(w, r)
}

// mcpMessage answers one MCP message from the CLI (hutch mcp), which acts
// with the machine's full authority.
func (s *Server) mcpMessage(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	srv := mcpserver.New(&tokenMCPBackend{s: s, tok: &api.APIToken{Name: "hutch mcp", Scopes: []string{"admin"}}}, version.String())
	if resp, ok := srv.HandleMessage(ctx, params); ok {
		return json.RawMessage(resp), nil
	}
	return nil, nil
}

// tokenMCPBackend adapts *Server to mcpserver.Backend while enforcing token
// scopes and box allowlists on every MCP operation.
type tokenMCPBackend struct {
	s   *Server
	tok *api.APIToken
}

func boxToMCPInfo(b api.Box) mcpserver.BoxInfo {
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
		Expires:  b.Expires,
	}
}

func (b *tokenMCPBackend) checkScope(scope string) error {
	if !b.tok.HasScope(scope) {
		return fmt.Errorf("forbidden: token lacks %s scope", scope)
	}
	return nil
}

func (b *tokenMCPBackend) checkBox(scope, id string) error {
	if err := b.checkScope(scope); err != nil {
		return err
	}
	if !b.tok.AllowsBox(id) {
		return fmt.Errorf("forbidden: token is not allowed to access box %q", id)
	}
	return nil
}

func (b *tokenMCPBackend) ListMachines(ctx context.Context) ([]mcpserver.MachineInfo, error) {
	if err := b.checkScope("boxes:read"); err != nil {
		return nil, err
	}
	res, err := b.s.workerList(ctx, nil, nil)
	if err != nil {
		return nil, err
	}
	workers := res.([]api.Worker)
	machines := make([]mcpserver.MachineInfo, 0, len(workers))
	for _, w := range workers {
		if w.Gone {
			continue
		}
		runtime := "unknown"
		used := w.ReservedMiB
		switch {
		case w.NoBoxes:
			runtime = "none"
		case api.GVisorClass(w.Class):
			runtime = "gvisor"
			if w.UsedMiB > 0 {
				used = w.UsedMiB
			}
		case api.FirecrackerClass(w.Class):
			runtime = "firecracker"
		}
		machines = append(machines, mcpserver.MachineInfo{
			ID: w.ID, Name: w.Name, Online: w.Online, Lead: w.Lead, Draining: w.Draining,
			Runtime: runtime, CPUs: w.CPUs, MemFreeMiB: max(0, w.MemMiB-used), DiskFreeBytes: w.Disk.Free,
		})
	}
	return machines, nil
}

func (b *tokenMCPBackend) SetMachineDraining(ctx context.Context, id string, draining bool) error {
	if err := b.checkScope("admin"); err != nil {
		return err
	}
	return b.s.store.setDraining(id, draining)
}

func (b *tokenMCPBackend) ListBoxes(ctx context.Context) ([]mcpserver.BoxInfo, error) {
	if err := b.checkScope("boxes:read"); err != nil {
		return nil, err
	}
	boxes, err := b.s.listBoxesForToken(ctx, b.tok)
	if err != nil {
		return nil, err
	}
	out := make([]mcpserver.BoxInfo, len(boxes))
	for i, box := range boxes {
		out[i] = boxToMCPInfo(box)
	}
	return out, nil
}

func (b *tokenMCPBackend) GetBox(ctx context.Context, id string) (mcpserver.BoxInfo, error) {
	if err := b.checkBox("boxes:read", id); err != nil {
		return mcpserver.BoxInfo{}, err
	}
	box, err := b.s.getBoxByID(ctx, id)
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	return boxToMCPInfo(box), nil
}

func (b *tokenMCPBackend) CreateBox(ctx context.Context, req mcpserver.CreateBoxRequest) (any, error) {
	if err := b.checkScope("boxes:write"); err != nil {
		return nil, err
	}
	hreq := createBoxHTTPRequest{
		ID:        req.ID,
		Project:   req.Project,
		Image:     req.Image,
		Branch:    req.Branch,
		Worker:    req.Worker,
		VCPUs:     req.VCPUs,
		MemMiB:    req.MemMiB,
		DiskBytes: req.DiskBytes,
		From:      req.From,
		Egress:    req.Egress,
		Domains:   req.Domains,
		DryRun:    req.DryRun,
		TTL:       req.TTL,
	}
	if t := req.Thread; t != nil {
		hreq.Thread = &createThreadOpts{Agent: t.Agent, Cmd: t.Cmd, Model: t.Model, Provider: t.Provider, Prompt: t.Prompt}
	}
	if hreq.DryRun {
		plan, _, err := b.s.planBoxFromReq(ctx, hreq)
		if err != nil {
			return nil, err
		}
		return plan, nil
	}
	resp, _, _, err := b.s.createBoxIdempotent(ctx, b.tok, strings.TrimSpace(req.IdempotencyKey), hreq)
	if err != nil {
		return nil, err
	}
	out := mcpserver.CreateBoxResult{BoxInfo: boxToMCPInfo(resp.Box), ThreadError: resp.ThreadError}
	if th := resp.Thread; th != nil {
		out.Thread = &mcpserver.ThreadInfo{N: th.N, Agent: th.Agent, Title: th.Title, State: string(th.State), Unread: th.Unread}
	}
	return out, nil
}

func (b *tokenMCPBackend) WakeBox(ctx context.Context, id string) (mcpserver.BoxInfo, error) {
	if err := b.checkBox("boxes:write", id); err != nil {
		return mcpserver.BoxInfo{}, err
	}
	box, err := b.s.wakeBoxByID(ctx, id)
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	return boxToMCPInfo(box), nil
}

func (b *tokenMCPBackend) SleepBox(ctx context.Context, id string) (mcpserver.BoxInfo, error) {
	if err := b.checkBox("boxes:write", id); err != nil {
		return mcpserver.BoxInfo{}, err
	}
	box, err := b.s.sleepBoxByID(ctx, id)
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	return boxToMCPInfo(box), nil
}

func (b *tokenMCPBackend) RemoveBox(ctx context.Context, id string, force bool) error {
	if err := b.checkBox("boxes:write", id); err != nil {
		return err
	}
	raw, _ := json.Marshal(api.RmParams{ID: id, Force: force})
	_, err := b.s.boxRm(ctx, raw, nil)
	return err
}

func mcpExecRequest(req mcpserver.ExecRequest) (execHTTPRequest, error) {
	r := execHTTPRequest{
		Command: req.Command,
		Argv:    req.Argv,
		Dir:     req.Dir,
		User:    req.User,
		Env:     req.Env,
		Stdin:   req.Stdin,
		Timeout: req.Timeout,
	}
	return r, r.bound()
}

func (b *tokenMCPBackend) Exec(ctx context.Context, req mcpserver.ExecRequest) (mcpserver.ExecResult, error) {
	if err := b.checkBox("exec", req.Box); err != nil {
		return mcpserver.ExecResult{}, err
	}
	r, err := mcpExecRequest(req)
	if err != nil {
		return mcpserver.ExecResult{}, err
	}
	res, err := b.s.execInBox(ctx, req.Box, r)
	if err != nil {
		return mcpserver.ExecResult{}, err
	}
	return mcpserver.ExecResult{
		ExitCode: res.ExitCode,
		Stdout:   res.Stdout,
		Stderr:   res.Stderr,
		TimedOut: res.TimedOut,
	}, nil
}

func mcpCommand(c api.Command) mcpserver.CommandInfo {
	return mcpserver.CommandInfo{ID: c.ID, Box: c.Box, Status: c.Status, ExitCode: c.ExitCode,
		Stdout: c.Stdout, Stderr: c.Stderr, Truncated: c.Truncated, Error: c.Error}
}

func (b *tokenMCPBackend) StartCommand(ctx context.Context, req mcpserver.ExecRequest) (mcpserver.CommandInfo, error) {
	if err := b.checkBox("exec", req.Box); err != nil {
		return mcpserver.CommandInfo{}, err
	}
	r, err := mcpExecRequest(req)
	if err != nil {
		return mcpserver.CommandInfo{}, err
	}
	c, err := b.s.startCommandHTTP(ctx, req.Box, r)
	return mcpCommand(c), err
}

func (b *tokenMCPBackend) GetCommand(_ context.Context, box, id string) (mcpserver.CommandInfo, error) {
	if err := b.checkBox("exec", box); err != nil {
		return mcpserver.CommandInfo{}, err
	}
	c, err := b.s.getCommand(box, id)
	return mcpCommand(c), err
}

func (b *tokenMCPBackend) RunAgent(ctx context.Context, req mcpserver.RunAgentRequest) (mcpserver.RunAgentResult, error) {
	if err := b.checkBox("run", req.Box); err != nil {
		return mcpserver.RunAgentResult{}, err
	}
	res, err := b.s.collectHeadlessRun(ctx, api.RunParams{
		ID:        req.Box,
		Agent:     req.Agent,
		Prompt:    req.Prompt,
		Autonomy:  agents.Autonomy(req.Autonomy),
		Model:     req.Model,
		SessionID: req.SessionID,
		Dir:       req.Dir,
	})
	if err != nil {
		return mcpserver.RunAgentResult{}, err
	}
	return mcpserver.RunAgentResult{
		SessionID: res.SessionID,
		Text:      res.Text,
		ToolsUsed: res.ToolsUsed,
		ExitCode:  res.ExitCode,
		IsError:   res.IsError,
		Stderr:    res.Stderr,
	}, nil
}

func (b *tokenMCPBackend) ReadFile(ctx context.Context, box, path string) (mcpserver.FileContent, error) {
	if err := b.checkBox("boxes:read", box); err != nil {
		return mcpserver.FileContent{}, err
	}
	fc, _, err := b.s.readBoxFile(ctx, box, path)
	return fc, err
}

func (b *tokenMCPBackend) WriteFile(ctx context.Context, box, path, content string) error {
	if err := b.checkBox("boxes:write", box); err != nil {
		return err
	}
	_, _, err := b.s.writeBoxFile(ctx, box, path, content)
	return err
}

func (b *tokenMCPBackend) GitDiff(ctx context.Context, box string) (mcpserver.GitDiffResult, error) {
	if err := b.checkBox("boxes:read", box); err != nil {
		return mcpserver.GitDiffResult{}, err
	}
	return b.s.gitDiffBox(ctx, box)
}

func (b *tokenMCPBackend) ForkBox(ctx context.Context, req mcpserver.ForkBoxRequest) (mcpserver.BoxInfo, error) {
	if err := b.checkBox("boxes:write", req.Box); err != nil {
		return mcpserver.BoxInfo{}, err
	}
	box, _, _, err := b.s.forkBoxIdempotent(ctx, b.tok, strings.TrimSpace(req.IdempotencyKey), req.Box, forkHTTPRequest{Name: req.Name, Branch: req.Branch, Worker: req.Worker, TTL: req.TTL})
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	return boxToMCPInfo(box), nil
}

// Watch follows the box in the events hub, the stream the web console shows.
func (b *tokenMCPBackend) Watch(ctx context.Context, id string, state func(mcpserver.BoxInfo, []mcpserver.ThreadInfo) bool) error {
	if err := b.checkBox("boxes:read", id); err != nil {
		return err
	}
	if _, err := b.s.store.box(id); err != nil {
		return err
	}
	s := b.s
	var last api.Box
	seen := false
	for {
		if s.events.isDirty() {
			_ = s.refreshEvents()
		}
		ch, _ := s.events.subscribe()
		if s.events.isDirty() {
			s.changed()
		}
		for open := true; open; {
			box, ok := s.events.box(id)
			switch {
			case !ok && seen:
				s.events.unsubscribe(ch)
				return rpc.Errorf(rpc.NotFound, "box %s was removed", id)
			case ok && (!seen || !boxEqual(last, box) || !slices.EqualFunc(last.Threads, box.Threads, threadEqual)):
				seen, last = true, box
				threads := make([]mcpserver.ThreadInfo, len(box.Threads))
				for i, t := range box.Threads {
					threads[i] = mcpserver.ThreadInfo{N: t.N, Agent: t.Agent, Title: t.Title, State: string(t.State), Unread: t.Unread}
				}
				if state(boxToMCPInfo(box), threads) {
					s.events.unsubscribe(ch)
					return nil
				}
			}
			select {
			case <-ctx.Done():
				s.events.unsubscribe(ch)
				return ctx.Err()
			case _, open = <-ch:
				// Too far behind when closed: subscribe again.
			}
		}
	}
}

func (s *Server) httpOpenAPI(w http.ResponseWriter, _ *http.Request) {
	spec := map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":   "Hutch Control Plane API",
			"version": version.String(),
		},
		"components": map[string]any{
			// Every error response, whatever the endpoint.
			"schemas": map[string]any{
				"Error": map[string]any{
					"type":     "object",
					"required": []string{"error", "code"},
					"properties": map[string]any{
						"error": map[string]any{"type": "string"},
						"code":  map[string]any{"type": "string", "description": "invalid, unauthorized, forbidden, not_found, conflict, too_large, rate_limited, unavailable, internal, or a more specific code such as box_asleep or git_failed"},
					},
				},
			},
			"securitySchemes": map[string]any{
				"bearerAuth": map[string]any{
					"type":   "http",
					"scheme": "bearer",
				},
			},
		},
		"security": []map[string]any{
			{"bearerAuth": []string{}},
		},
		"paths": map[string]any{
			"/v1/health": map[string]any{
				"get": map[string]any{
					"summary":  "Health check",
					"security": []any{},
					"responses": map[string]any{
						"200": map[string]any{"description": "Service is healthy"},
					},
				},
			},
			"/v1/openapi.json": map[string]any{
				"get": map[string]any{
					"summary":  "OpenAPI 3.1 specification",
					"security": []any{},
					"responses": map[string]any{
						"200": map[string]any{"description": "OpenAPI document"},
					},
				},
			},
			"/v1/workers": map[string]any{
				"get": map[string]any{
					"summary":   "List workers",
					"responses": map[string]any{"200": map[string]any{"description": "List of workers"}},
				},
			},
			"/v1/workers/{id}/logs": map[string]any{
				"get": map[string]any{
					"summary": "Read a machine's hutchd log (admin only): the last lines as JSON, or with follow=true new lines over SSE (event: log, one line per data)",
					"parameters": []any{
						map[string]any{"name": "lines", "in": "query", "schema": map[string]any{"type": "integer"}, "description": "How many recent lines: 200 by default, at most 1000"},
						map[string]any{"name": "since", "in": "query", "schema": map[string]any{"type": "string"}, "description": "A duration like 10m, or an RFC 3339 time"},
						map[string]any{"name": "follow", "in": "query", "schema": map[string]any{"type": "boolean"}, "description": "Stream new lines as server-sent events"},
					},
					"responses": map[string]any{"200": map[string]any{"description": "Log text, or text/event-stream"},
						"404": map[string]any{"description": "No such machine, or it is offline"}},
				},
			},
			"/v1/projects": map[string]any{
				"get": map[string]any{
					"summary":   "List projects",
					"responses": map[string]any{"200": map[string]any{"description": "List of projects"}},
				},
				"post":   map[string]any{"summary": "Register a project, or create its repository, from a repo (mode=register by default; SSE when it also builds a template)", "responses": map[string]any{"201": map[string]any{"description": "Created project"}}},
				"delete": map[string]any{"summary": "Delete a project (admin)", "responses": map[string]any{"200": map[string]any{"description": "Deleted"}}},
			},
			"/v1/boxes": map[string]any{
				"get": map[string]any{
					"summary":   "List boxes",
					"responses": map[string]any{"200": map[string]any{"description": "List of boxes"}},
				},
				"post": map[string]any{
					"summary":    "Create or fork a box, optionally starting a terminal in it (thread) or returning its plan (dry_run)",
					"parameters": []any{idempotencyKeyParam},
					"requestBody": map[string]any{"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":         map[string]any{"type": "string"},
							"project":    map[string]any{"type": "string"},
							"image":      map[string]any{"type": "string"},
							"branch":     map[string]any{"type": "string"},
							"worker":     map[string]any{"type": "string"},
							"vcpus":      map[string]any{"type": "integer"},
							"mem_mib":    map[string]any{"type": "integer"},
							"disk_bytes": map[string]any{"type": "integer"},
							"from":       map[string]any{"type": "string"},
							"egress":     map[string]any{"type": "string"},
							"domains":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"ttl":        map[string]any{"type": "string", "description": "How long the box lives, like 1h or 2d. The lead removes it, running or asleep, with its snapshots, when that passes; the box's expires field says when."},
							"thread":     map[string]any{"type": "object"},
							"dry_run":    map[string]any{"type": "boolean"},
						},
					}}}},
					"responses": map[string]any{"201": map[string]any{"description": "Created box (expires is set when ttl was)"},
						"422": map[string]any{"description": "The Idempotency-Key was used with a different body"}},
				},
			},
			"/v1/boxes/{id}": map[string]any{
				"get": map[string]any{
					"summary":   "Get a box by ID",
					"responses": map[string]any{"200": map[string]any{"description": "Box details"}},
				},
				"delete": map[string]any{
					"summary": "Delete a box",
					"parameters": []any{map[string]any{"name": "force", "in": "query", "schema": map[string]any{"type": "boolean"},
						"description": "Delete it even if it has uncommitted files or unpushed commits"}},
					"responses": map[string]any{"200": map[string]any{"description": "Deleted"},
						"409": map[string]any{"description": "The box has uncommitted files or unpushed commits and force is not set"}},
				},
			},
			"/v1/boxes/{id}/wake": map[string]any{
				"post": map[string]any{
					"summary":   "Wake a sleeping box",
					"responses": map[string]any{"200": map[string]any{"description": "Awake box"}},
				},
			},
			"/v1/boxes/{id}/sleep": map[string]any{
				"post": map[string]any{
					"summary":   "Put a box to sleep",
					"responses": map[string]any{"200": map[string]any{"description": "Sleeping box"}},
				},
			},
			"/v1/boxes/{id}/exec": map[string]any{
				"post": map[string]any{
					"summary":     "Execute a command in a box",
					"description": "Runs command (through sh -lc) or argv. The command is killed, process group and all, after timeout seconds (default 300, at most 3600) and the response has timed_out true and exit_code 124. env and stdin reach the command and are never stored or logged. With detach the call returns 202 and a command at once; read it with GET /v1/boxes/{id}/commands/{cid}.",
					"requestBody": map[string]any{"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"command": map[string]any{"type": "string", "description": "Shell command, run with sh -lc when argv is empty"},
							"argv":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"dir":     map[string]any{"type": "string"},
							"user":    map[string]any{"type": "string", "description": "Default dev"},
							"env":     map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Environment variables for this command only"},
							"stdin":   map[string]any{"type": "string", "description": "The command's input"},
							"timeout": map[string]any{"type": "integer", "minimum": 1, "maximum": execMaxTimeout, "default": execDefaultTimeout, "description": "Seconds before the command is killed"},
							"detach":  map[string]any{"type": "boolean", "description": "Return a command ID at once instead of waiting"},
						},
					}}}},
					"responses": map[string]any{
						"200": map[string]any{"description": "Command output: exit_code, stdout, stderr, timed_out"},
						"202": map[string]any{"description": "Detached command (a Command with status running)"},
					},
				},
			},
			"/v1/run": map[string]any{
				"post": map[string]any{
					"summary":     "Run a command in a new box, then remove the box",
					"description": "Creates a box (from the base image, or from or image), writes archive and then files into /workspace, runs command (through sh -lc) or argv in dir under /workspace, and removes the box when the command ends, times out or the caller disconnects, unless keep. Needs the boxes:write and exec scopes. The timeout is exec's (default 300, at most 3600 seconds). The whole request is at most 16 MiB of JSON, so the base64 archive is at most about 12 MiB.",
					"requestBody": map[string]any{"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"command":    map[string]any{"type": "string", "description": "Shell command, run with sh -lc when argv is empty"},
							"argv":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"dir":        map[string]any{"type": "string", "description": "Folder under /workspace to run in"},
							"env":        map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Environment variables for the command only; never stored or logged"},
							"timeout":    map[string]any{"type": "integer", "minimum": 1, "maximum": execMaxTimeout, "default": execDefaultTimeout},
							"files":      map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Text files to write, by path under /workspace"},
							"archive":    map[string]any{"type": "string", "contentEncoding": "base64", "description": "A tar or gzipped tar unpacked into /workspace before files"},
							"keep":       map[string]any{"type": "boolean", "description": "Leave the box when the command ends"},
							"from":       map[string]any{"type": "string", "description": "Sleeping box to fork instead of the base image"},
							"image":      map[string]any{"type": "string"},
							"vcpus":      map[string]any{"type": "integer"},
							"mem_mib":    map[string]any{"type": "integer"},
							"disk_bytes": map[string]any{"type": "integer"},
							"worker":     map[string]any{"type": "string"},
							"egress":     map[string]any{"type": "string"},
							"domains":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						},
					}}}},
					"responses": map[string]any{
						"200": map[string]any{"description": "box, kept, exit_code, stdout, stderr, timed_out"},
					},
				},
			},
			"/v1/boxes/{id}/commands/{cid}": map[string]any{
				"get": map[string]any{
					"summary":     "Read a detached command: status, exit code and output",
					"description": "status is running, exited, timed_out or failed (error says why). Each output stream keeps its first 1 MiB and truncated says when more was dropped. The command stays readable after it ends, until hutchd restarts or newer commands push it out (the newest 256 are kept).",
					"responses": map[string]any{
						"200": map[string]any{"description": "Command"},
						"404": map[string]any{"description": "No such command in this box"},
					},
				},
			},
			"/v1/boxes/{id}/run": map[string]any{
				"post": map[string]any{
					"summary":   "Run an agent headlessly (JSON or SSE)",
					"responses": map[string]any{"200": map[string]any{"description": "Run result or SSE event stream"}},
				},
			},
			"/v1/boxes/{id}/files": map[string]any{
				"get": map[string]any{
					"summary":   "Read a file or list a directory in a box",
					"responses": map[string]any{"200": map[string]any{"description": "File content or directory entries"}},
				},
				"put": map[string]any{
					"summary": "Write a file in a box: JSON {path, content} for text, or raw bytes with Content-Type application/octet-stream and the path in the path query parameter (up to 32 MiB)",
					"requestBody": map[string]any{"content": map[string]any{
						"application/json":         map[string]any{"schema": map[string]any{"type": "object"}},
						"application/octet-stream": map[string]any{"schema": map[string]any{"type": "string", "format": "binary"}},
					}},
					"responses": map[string]any{"200": map[string]any{"description": "Write summary"}, "413": map[string]any{"description": "Raw upload over 32 MiB"}},
				},
			},
			"/v1/boxes/{id}/diff": map[string]any{
				"get": map[string]any{
					"summary":   "Get git branch, status, and diff for /workspace",
					"responses": map[string]any{"200": map[string]any{"description": "Git diff result"}},
				},
			},
			"/v1/boxes/{id}/threads": map[string]any{
				"get": map[string]any{
					"summary":   "List threads in a box",
					"responses": map[string]any{"200": map[string]any{"description": "List of threads"}},
				},
				"post": map[string]any{
					"summary":   "Create a new thread in a box",
					"responses": map[string]any{"201": map[string]any{"description": "Created thread"}},
				},
			},
			"/v1/boxes/{id}/attach": map[string]any{
				"get": map[string]any{
					"summary":   "Attach to a box PTY thread or shell over WebSocket",
					"responses": map[string]any{"101": map[string]any{"description": "WebSocket stream (binary stdin/stdout, JSON resize/exit frames)"}},
				},
			},
			"/v1/boxes/{id}/ports/{port}": map[string]any{
				"get": map[string]any{
					"summary":   "Reverse-proxy HTTP and WebSocket traffic to a port inside a box (auto-wakes asleep boxes)",
					"responses": map[string]any{"200": map[string]any{"description": "Proxied response"}},
				},
			},
			"/v1/boxes/{id}/console": map[string]any{
				"get": map[string]any{
					"summary":   "Read a box's serial console log",
					"responses": map[string]any{"200": map[string]any{"description": "Serial console output"}},
				},
			},
			"/v1/boxes/{id}/status": map[string]any{
				"get": map[string]any{
					"summary":   "Read live guest status (listening ports, sessions, threads) without waking asleep boxes",
					"responses": map[string]any{"200": map[string]any{"description": "Guest status"}},
				},
			},
			"/v1/boxes/{id}/threads/{n}/send": map[string]any{
				"post": map[string]any{
					"summary":   "Type a message into a box's terminal (hutch send)",
					"responses": map[string]any{"200": map[string]any{"description": "Sent"}},
				},
			},
			"/v1/boxes/{id}/resize": map[string]any{
				"post": map[string]any{
					"summary":   "Change a box's vCPUs, memory or disk; snapshots and reboots an awake box (JSON or SSE)",
					"responses": map[string]any{"200": map[string]any{"description": "Resized box"}},
				},
			},
			"/v1/boxes/{id}/move": map[string]any{
				"post": map[string]any{
					"summary":   "Move a box to another machine, warm or cold (JSON or SSE)",
					"responses": map[string]any{"200": map[string]any{"description": "Move result and box"}},
				},
			},
			"/v1/boxes/{id}/pr": map[string]any{
				"post": map[string]any{
					"summary":   "Push the box's branch and open a pull request with gh (hutch pr)",
					"responses": map[string]any{"200": map[string]any{"description": "Pull request URL"}, "422": map[string]any{"description": "Refused or gh failed"}},
				},
			},
			"/v1/boxes/{id}/serial": map[string]any{
				"get": map[string]any{
					"summary":   "Interactive serial console over WebSocket (admin; never wakes the box)",
					"responses": map[string]any{"101": map[string]any{"description": "WebSocket stream"}},
				},
			},
			"/v1/boxes/{id}/workspace/list": map[string]any{
				"get": map[string]any{
					"summary":   "List a directory under /workspace",
					"responses": map[string]any{"200": map[string]any{"description": "Entries"}},
				},
			},
			"/v1/boxes/{id}/workspace/file": map[string]any{
				"get": map[string]any{
					"summary":   "Read a /workspace file with its revision",
					"responses": map[string]any{"200": map[string]any{"description": "File"}},
				},
				"put": map[string]any{
					"summary": "Save a /workspace file atomically if its revision is unchanged: JSON {path, content, base_revision, overwrite} for text, or raw bytes with Content-Type application/octet-stream and path, base_revision and overwrite as query parameters (up to 32 MiB)",
					"requestBody": map[string]any{"content": map[string]any{
						"application/json":         map[string]any{"schema": map[string]any{"type": "object"}},
						"application/octet-stream": map[string]any{"schema": map[string]any{"type": "string", "format": "binary"}},
					}},
					"responses": map[string]any{"200": map[string]any{"description": "New revision"}, "409": map[string]any{"description": "Changed since it was opened"}, "413": map[string]any{"description": "Raw upload over 32 MiB"}},
				},
				"delete": map[string]any{
					"summary":   "Delete a /workspace file, or a folder with recursive=1",
					"responses": map[string]any{"200": map[string]any{"description": "Deleted"}},
				},
			},
			"/v1/boxes/{id}/workspace/download": map[string]any{
				"get": map[string]any{
					"summary":   "Download a /workspace file as an attachment",
					"responses": map[string]any{"200": map[string]any{"description": "File bytes"}},
				},
			},
			"/v1/boxes/{id}/workspace/mkdir": map[string]any{
				"post": map[string]any{
					"summary":   "Create a /workspace folder",
					"responses": map[string]any{"200": map[string]any{"description": "Created"}},
				},
			},
			"/v1/boxes/{id}/workspace/rename": map[string]any{
				"post": map[string]any{
					"summary":   "Rename or move a /workspace entry",
					"responses": map[string]any{"200": map[string]any{"description": "Renamed"}},
				},
			},
			"/v1/boxes/{id}/git/status": map[string]any{
				"get": map[string]any{
					"summary":   "Branch, upstream, ahead/behind and staged, unstaged, untracked and conflicted files in /workspace",
					"responses": map[string]any{"200": map[string]any{"description": "Git status"}},
				},
			},
			"/v1/boxes/{id}/git/diff": map[string]any{
				"get": map[string]any{
					"summary":   "One file's diff (mode=staged, unstaged or untracked), or mode=all against HEAD",
					"responses": map[string]any{"200": map[string]any{"description": "Unified diff"}},
				},
			},
			"/v1/boxes/{id}/git/branches": map[string]any{
				"get": map[string]any{
					"summary":   "Local branches with their upstreams",
					"responses": map[string]any{"200": map[string]any{"description": "Branches"}},
				},
			},
			"/v1/boxes/{id}/git/{op}": map[string]any{
				"post": map[string]any{
					"summary":   "stage, unstage, discard, commit, branch, switch, fetch, pull (fast-forward only) or push (never forced)",
					"responses": map[string]any{"200": map[string]any{"description": "Git status after the action"}, "422": map[string]any{"description": "Git refused; its message"}},
				},
			},
			"/v1/config": map[string]any{
				"get": map[string]any{
					"summary":   "Read machine and user configuration documents",
					"responses": map[string]any{"200": map[string]any{"description": "Config documents"}},
				},
				"put": map[string]any{
					"summary":   "Validate and save a configuration document",
					"responses": map[string]any{"200": map[string]any{"description": "Saved config document"}},
				},
			},
			"/v1/auth/status": map[string]any{
				"get": map[string]any{
					"summary":   "Inspect Auth v2 provider health and expiration (no secrets returned)",
					"responses": map[string]any{"200": map[string]any{"description": "Auth provider status"}},
				},
			},
			"/v1/events": map[string]any{
				"get": map[string]any{
					"summary":   "Subscribe to live box/worker/thread events over SSE",
					"responses": map[string]any{"200": map[string]any{"description": "text/event-stream"}},
				},
			},
			"/v1/tokens": map[string]any{
				"get": map[string]any{
					"summary":   "List API tokens",
					"responses": map[string]any{"200": map[string]any{"description": "List of API tokens"}},
				},
				"post": map[string]any{
					"summary":   "Create a scoped API token",
					"responses": map[string]any{"201": map[string]any{"description": "Created token and secret"}},
				},
			},
			"/v1/tokens/{id}": map[string]any{
				"delete": map[string]any{
					"summary":   "Revoke an API token",
					"responses": map[string]any{"200": map[string]any{"description": "Deleted"}},
				},
			},
			"/v1/boxes/{id}/fork": map[string]any{
				"post": map[string]any{"summary": "Fork a box: copy its disk and, if it is running, its memory into a new box", "requestBody": forkRequestBody, "parameters": []any{idempotencyKeyParam}, "responses": map[string]any{"201": map[string]any{"description": "Forked box"}, "422": map[string]any{"description": "The Idempotency-Key was used with a different body"}}},
			},
			"/v1/boxes/{id}/snapshot": map[string]any{
				"post": map[string]any{"summary": "Snapshot a running box now (an asleep box is already its latest snapshot)", "responses": map[string]any{"201": map[string]any{"description": "Snapshot"}}},
			},
			"/v1/snapshots": map[string]any{
				"get": map[string]any{"summary": "List snapshots of the boxes the token can see", "responses": map[string]any{"200": map[string]any{"description": "List of snapshots"}}},
			},
			"/v1/snapshots/{sid}/fork": map[string]any{
				"post": map[string]any{"summary": "Fork a new box from a snapshot", "requestBody": forkRequestBody, "parameters": []any{idempotencyKeyParam}, "responses": map[string]any{"201": map[string]any{"description": "Forked box"}, "422": map[string]any{"description": "The Idempotency-Key was used with a different body"}}},
			},
			"/v1/snapshots/{sid}/restore": map[string]any{
				"post": map[string]any{"summary": "Restore a snapshot into a new box or, with mode=in_place, over its source box", "responses": map[string]any{"200": map[string]any{"description": "Restored box"}}},
			},
			"/v1/boxes/{id}/network": map[string]any{
				"get":   map[string]any{"summary": "Read a box's egress policy, allowed domains and inbound preview setting", "responses": map[string]any{"200": map[string]any{"description": "Network settings"}}},
				"patch": map[string]any{"summary": "Change a box's egress, domains or inbound setting", "responses": map[string]any{"200": map[string]any{"description": "Updated network settings"}}},
			},
			"/v1/boxes/{id}/ports/{port}/link": map[string]any{
				"get": map[string]any{"summary": "Get a link that opens a box port on the preview origin", "responses": map[string]any{"200": map[string]any{"description": "Preview link"}}},
			},
			"/v1/boxes/{id}/ports/{port}/{rest}": map[string]any{
				"get": map[string]any{"summary": "Reverse-proxy to a path under a port inside a box (any method, as /v1/boxes/{id}/ports/{port})", "responses": map[string]any{"200": map[string]any{"description": "Proxied response"}}},
			},
			"/v1/boxes/{id}/threads/{n}": map[string]any{
				"patch":  map[string]any{"summary": "Rename a thread", "responses": map[string]any{"200": map[string]any{"description": "Renamed"}}},
				"delete": map[string]any{"summary": "Delete a thread", "responses": map[string]any{"200": map[string]any{"description": "Deleted"}}},
			},
			"/v1/boxes/{id}/threads/{n}/resume": map[string]any{
				"post": map[string]any{"summary": "Start an exited agent thread again in its own session", "responses": map[string]any{"200": map[string]any{"description": "Resumed thread"}}},
			},
			"/v1/boxes/{id}/workspace/stat": map[string]any{
				"get": map[string]any{"summary": "Read a /workspace file's size and revision without its content", "responses": map[string]any{"200": map[string]any{"description": "Size and revision"}}},
			},
			"/v1/boxes/{id}/git/pr-draft": map[string]any{
				"get": map[string]any{"summary": "Draft a pull request title and body from the branch's commits against a base", "responses": map[string]any{"200": map[string]any{"description": "PR draft"}}},
			},
			"/v1/boxes/{id}/git/log": map[string]any{
				"get": map[string]any{"summary": "Commit log of the current branch", "responses": map[string]any{"200": map[string]any{"description": "Commits"}}},
			},
			"/v1/boxes/{id}/git/pr": map[string]any{
				"get": map[string]any{"summary": "The pull request for the current branch, or null (needs gh)", "responses": map[string]any{"200": map[string]any{"description": "Pull request or null"}}},
			},
			"/v1/boxes/{id}/git/stashes": map[string]any{
				"get": map[string]any{"summary": "List stashes", "responses": map[string]any{"200": map[string]any{"description": "Stashes"}}},
			},
			"/v1/boxes/{id}/git/stashes/{n}": map[string]any{
				"get": map[string]any{"summary": "One stash's diff", "responses": map[string]any{"200": map[string]any{"description": "Stash diff"}}},
			},
			"/v1/boxes/{id}/git/blob": map[string]any{
				"get": map[string]any{"summary": "An image file as one version of the repository has it", "responses": map[string]any{"200": map[string]any{"description": "Image bytes"}}},
			},
			"/v1/boxes/{id}/git/blame": map[string]any{
				"get": map[string]any{"summary": "Blame for a file", "responses": map[string]any{"200": map[string]any{"description": "Blame lines"}}},
			},
			"/v1/boxes/{id}/git/text": map[string]any{
				"get": map[string]any{"summary": "A text file as one version of the repository has it", "responses": map[string]any{"200": map[string]any{"description": "File text"}}},
			},
			"/v1/boxes/{id}/git/compare": map[string]any{
				"get": map[string]any{"summary": "The diff between two commits (from, to)", "responses": map[string]any{"200": map[string]any{"description": "Unified diff"}}},
			},
			"/v1/boxes/{id}/git/commits/{sha}": map[string]any{
				"get": map[string]any{"summary": "One commit's message and diff, or one file's change in it with path", "responses": map[string]any{"200": map[string]any{"description": "Commit"}}},
			},
			"/v1/boxes/{id}/git/apply": map[string]any{
				"post": map[string]any{"summary": "Stage, unstage or discard part of a file from a patch of the hunks or lines picked", "responses": map[string]any{"200": map[string]any{"description": "Git status after the action"}}},
			},
			"/v1/boxes/{id}/git/worktrees": map[string]any{
				"get":  map[string]any{"summary": "List git worktrees in /workspace", "responses": map[string]any{"200": map[string]any{"description": "Worktrees"}}},
				"post": map[string]any{"summary": "Add a git worktree", "responses": map[string]any{"200": map[string]any{"description": "Created worktree"}}},
			},
			"/v1/boxes/{id}/git/worktrees/remove": map[string]any{
				"post": map[string]any{"summary": "Remove a git worktree (force discards uncommitted changes)", "responses": map[string]any{"200": map[string]any{"description": "Removed"}}},
			},
			"/v1/projects/repos": map[string]any{
				"get": map[string]any{"summary": "List the connected GitHub account's repositories", "responses": map[string]any{"200": map[string]any{"description": "Repositories, with connected=false when no GitHub login is set"}}},
			},
			"/v1/projects/detail": map[string]any{
				"get": map[string]any{"summary": "One project with its templates and boxes (?id=)", "responses": map[string]any{"200": map[string]any{"description": "Project detail"}}},
			},
			"/v1/projects/template-box": map[string]any{
				"post": map[string]any{"summary": "Start a box to prepare a project's template (SSE)", "responses": map[string]any{"200": map[string]any{"description": "SSE progress and result"}}},
			},
			"/v1/projects/template-build": map[string]any{
				"post": map[string]any{"summary": "Build a project's template (SSE)", "responses": map[string]any{"200": map[string]any{"description": "SSE progress and result"}}},
			},
			"/v1/projects/template-snapshot": map[string]any{
				"post": map[string]any{"summary": "Snapshot a prepared template box as the project's template (SSE)", "responses": map[string]any{"200": map[string]any{"description": "SSE progress and result"}}},
			},
			"/v1/projects/doctor": map[string]any{
				"post": map[string]any{"summary": "Check a project's template (admin, SSE)", "responses": map[string]any{"200": map[string]any{"description": "SSE progress and result"}}},
			},
			"/v1/projects/secrets": map[string]any{
				"get": map[string]any{"summary": "List a project's secret files, without their values (admin; ?id=)", "responses": map[string]any{"200": map[string]any{"description": "Secret files"}}},
				"put": map[string]any{"summary": "Replace a project's secret files (admin)", "responses": map[string]any{"200": map[string]any{"description": "Saved"}}},
			},
			"/v1/projects/secrets/file": map[string]any{
				"post":   map[string]any{"summary": "Add or replace one project secret file (admin)", "responses": map[string]any{"200": map[string]any{"description": "Saved"}}},
				"delete": map[string]any{"summary": "Remove one project secret file (admin)", "responses": map[string]any{"200": map[string]any{"description": "Removed"}}},
			},
			"/v1/user": map[string]any{
				"get": map[string]any{"summary": "Read the user layer: agent adapters, skills, MCP servers and git identity (admin)", "responses": map[string]any{"200": map[string]any{"description": "User layer"}}},
			},
			"/v1/user/file": map[string]any{
				"get":    map[string]any{"summary": "Read one user-layer config file's text; sealed values are not in it (admin)", "responses": map[string]any{"200": map[string]any{"description": "File text"}}},
				"put":    map[string]any{"summary": "Save one user-layer config file (admin)", "responses": map[string]any{"200": map[string]any{"description": "Saved"}}},
				"delete": map[string]any{"summary": "Delete one user-layer config file (admin)", "responses": map[string]any{"200": map[string]any{"description": "Deleted"}}},
			},
			"/v1/user/mcp": map[string]any{
				"put":    map[string]any{"summary": "Add or replace an MCP server in the user layer (admin)", "responses": map[string]any{"200": map[string]any{"description": "Saved"}}},
				"delete": map[string]any{"summary": "Remove an MCP server from the user layer (admin)", "responses": map[string]any{"200": map[string]any{"description": "Removed"}}},
			},
			"/v1/user/identity": map[string]any{
				"put": map[string]any{"summary": "Set the git identity and user-setup.sh every box gets (admin)", "responses": map[string]any{"200": map[string]any{"description": "Saved"}}},
			},
			"/v1/agents": map[string]any{
				"get": map[string]any{"summary": "List the agent adapters boxes can run", "responses": map[string]any{"200": map[string]any{"description": "Agents"}}},
			},
			"/v1/auth": map[string]any{
				"post":   map[string]any{"summary": "Seal an API key, or a custom provider with its key, on hutchd; the key is never returned (admin)", "responses": map[string]any{"200": map[string]any{"description": "Login status"}}},
				"delete": map[string]any{"summary": "Remove a login, sealed key or provider, and revoke it on every machine (admin; ?name=&kind=)", "responses": map[string]any{"200": map[string]any{"description": "Removed"}}},
			},
			"/v1/auth/usage": map[string]any{
				"get": map[string]any{"summary": "Agent subscription usage per login (admin)", "responses": map[string]any{"200": map[string]any{"description": "Usage"}}},
			},
			"/v1/auth/oauth": map[string]any{
				"get":  map[string]any{"summary": "List adapters for the OAuth login wizard (admin)", "responses": map[string]any{"200": map[string]any{"description": "Adapters"}}},
				"post": map[string]any{"summary": "Start a host-side OAuth login, device flow or PKCE (admin)", "responses": map[string]any{"200": map[string]any{"description": "Login in progress"}}},
			},
			"/v1/auth/oauth/{id}": map[string]any{
				"get":    map[string]any{"summary": "Poll an OAuth login; a finished one is reported once (admin)", "responses": map[string]any{"200": map[string]any{"description": "Login state"}}},
				"delete": map[string]any{"summary": "Cancel an OAuth login (admin)", "responses": map[string]any{"200": map[string]any{"description": "Canceled"}}},
			},
			"/v1/auth/oauth/{id}/complete": map[string]any{
				"post": map[string]any{"summary": "Finish a PKCE login with the pasted redirect URL or code (admin)", "responses": map[string]any{"200": map[string]any{"description": "Login status"}}},
			},
			"/v1/session": map[string]any{
				"post":   map[string]any{"summary": "Exchange a console code or API token for a session cookie (unauthenticated; same-origin only)", "security": []any{}, "responses": map[string]any{"200": map[string]any{"description": "Session cookie set"}}},
				"get":    map[string]any{"summary": "Read the calling token and the preview origin", "responses": map[string]any{"200": map[string]any{"description": "Session"}}},
				"delete": map[string]any{"summary": "End the session and clear its cookie (unauthenticated)", "security": []any{}, "responses": map[string]any{"200": map[string]any{"description": "Signed out"}}},
			},
			"/v1/workers/enroll": map[string]any{
				"post": map[string]any{"summary": "Enroll a machine and get its join command (admin)", "responses": map[string]any{"201": map[string]any{"description": "Enrollment"}}},
			},
			"/v1/workers/{id}/drain": map[string]any{
				"post": map[string]any{"summary": "Stop new placements on a machine (admin)", "responses": map[string]any{"200": map[string]any{"description": "Draining machine"}}},
			},
			"/v1/workers/{id}/undrain": map[string]any{
				"post": map[string]any{"summary": "Allow placements on a machine again (admin)", "responses": map[string]any{"200": map[string]any{"description": "Machine"}}},
			},
			"/v1/workers/{id}": map[string]any{
				"delete": map[string]any{"summary": "Remove a machine (admin)", "responses": map[string]any{"200": map[string]any{"description": "Removed"}}},
			},
			"/v1/config/validate": map[string]any{
				"post": map[string]any{"summary": "Validate a configuration document without saving it (admin)", "responses": map[string]any{"200": map[string]any{"description": "ok, or errors with line and message"}}},
			},
			"/mcp": map[string]any{
				"post": map[string]any{
					"summary":   "MCP Streamable HTTP JSON-RPC 2.0 endpoint",
					"responses": map[string]any{"200": map[string]any{"description": "JSON-RPC response"}},
				},
				"get": map[string]any{
					"summary":   "MCP Streamable HTTP GET endpoint",
					"responses": map[string]any{"405": map[string]any{"description": "Method not allowed in stateless mode"}},
				},
				"delete": map[string]any{
					"summary":   "MCP Streamable HTTP session termination",
					"responses": map[string]any{"204": map[string]any{"description": "No content"}},
				},
			},
		},
	}
	writeJSON(w, http.StatusOK, spec)
}
