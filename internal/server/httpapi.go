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
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/boxgit"
	"github.com/mouizahmed/hutch/internal/headless"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
	"github.com/mouizahmed/hutch/internal/webui"
)

const (
	maxHTTPJSONBodyBytes = 16 << 20 // 16 MiB
	maxReadFileBytes     = 4 << 20  // 4 MiB
	stdinChunkBytes      = 64 << 10 // 64 KiB
)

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

// apiRoutes is /v1 without what guards the network and without the Console.
func (s *Server) apiRoutes() *http.ServeMux {
	mux := http.NewServeMux()

	// Unauthenticated health, OpenAPI spec, and browser session endpoints.
	mux.HandleFunc("GET /v1/health", s.httpHealth)
	mux.HandleFunc("GET /v1/openapi.json", s.httpOpenAPI)
	mux.HandleFunc("POST /v1/session", s.httpSessionCreate)
	mux.HandleFunc("GET /v1/session", s.withAuth("", s.httpSessionGet))
	mux.HandleFunc("DELETE /v1/session", s.httpSessionDelete)

	// Workers, environments, agents.
	mux.HandleFunc("GET /v1/sizes", s.withMachineAuth("boxes:read", s.httpSizes))
	mux.HandleFunc("GET /v1/workers", s.withMachineAuth("boxes:read", s.httpWorkers))
	mux.HandleFunc("POST /v1/workers/enroll", s.withMachineAuth("admin", s.httpWorkerEnroll))
	mux.HandleFunc("POST /v1/workers/{id}/drain", s.withMachineAuth("admin", s.httpWorkerDrain(true)))
	mux.HandleFunc("POST /v1/workers/{id}/undrain", s.withMachineAuth("admin", s.httpWorkerDrain(false)))
	mux.HandleFunc("DELETE /v1/workers/{id}", s.withMachineAuth("admin", s.httpWorkerRemove))
	mux.HandleFunc("GET /v1/workers/{id}/logs", s.withMachineAuth("admin", s.httpWorkerLogs))
	mux.HandleFunc("GET /v1/workers/{id}/metrics", s.withMachineAuth("boxes:read", s.httpWorkerMetrics))
	mux.HandleFunc("GET /v1/upgrade", s.withMachineAuth("admin", s.httpUpgradeCommands))
	mux.HandleFunc("POST /v1/upgrade", s.withMachineAuth("admin", s.httpUpgrade))
	mux.HandleFunc("GET /v1/doctor", s.withMachineAuth("admin", s.httpDoctor))
	mux.HandleFunc("GET /v1/tailnet", s.withMachineAuth("admin", s.httpTailnetGet))
	mux.HandleFunc("POST /v1/tailnet", s.withMachineAuth("admin", s.httpTailnetUp))
	mux.HandleFunc("DELETE /v1/tailnet", s.withMachineAuth("admin", s.httpTailnetDown))
	mux.HandleFunc("GET /v1/environments", s.withAuth("boxes:read", s.httpEnvironments))
	mux.HandleFunc("POST /v1/environments", s.withMachineAuth("boxes:write", s.httpEnvironmentCreate))
	mux.HandleFunc("GET /v1/environments/{id}", s.withAuth("boxes:read", s.httpEnvironmentDetail))
	mux.HandleFunc("PATCH /v1/environments/{id}", s.withMachineAuth("admin", s.httpEnvironmentUpdate))
	mux.HandleFunc("DELETE /v1/environments/{id}", s.withMachineAuth("admin", s.httpEnvironmentDelete))
	mux.HandleFunc("PUT /v1/environments/{id}/repos", s.withMachineAuth("admin", s.httpEnvironmentReposPut))
	mux.HandleFunc("POST /v1/environments/{id}/repos", s.withMachineAuth("admin", s.httpEnvironmentRepoAdd))
	mux.HandleFunc("DELETE /v1/environments/{id}/repos", s.withMachineAuth("admin", s.httpEnvironmentRepoDelete))
	mux.HandleFunc("POST /v1/environments/{id}/template-box", s.withAuth("boxes:write", s.httpEnvironmentTemplateBox))
	mux.HandleFunc("POST /v1/environments/{id}/template-build", s.withAuth("boxes:write", s.httpEnvironmentTemplateBuild))
	mux.HandleFunc("POST /v1/environments/{id}/template-publish", s.withAuth("boxes:write", s.httpEnvironmentTemplatePublish))
	mux.HandleFunc("DELETE /v1/environments/{id}/templates/{version}", s.withAuth("boxes:write", s.httpRemoveTemplateVersion))
	mux.HandleFunc("POST /v1/environments/{id}/templates/{version}/use", s.withAuth("boxes:write", s.httpUseTemplateVersion))
	mux.HandleFunc("POST /v1/environments/{id}/doctor", s.withAuth("admin", s.httpEnvironmentDoctor))
	mux.HandleFunc("POST /v1/environments/{id}/apply-config", s.withAuth("admin", s.httpEnvironmentApplyConfig))
	mux.HandleFunc("GET /v1/environments/{id}/secrets", s.withAuth("admin", s.httpEnvironmentSecretsGet))
	mux.HandleFunc("PUT /v1/environments/{id}/secrets", s.withAuth("admin", s.httpEnvironmentSecretsPut))
	mux.HandleFunc("POST /v1/environments/{id}/secrets/file", s.withAuth("admin", s.httpEnvironmentSecretUpsert))
	mux.HandleFunc("DELETE /v1/environments/{id}/secrets/file", s.withAuth("admin", s.httpEnvironmentSecretDelete))
	mux.HandleFunc("GET /v1/environments/{id}/recipe", s.withMachineAuth("admin", s.httpRecipe))
	mux.HandleFunc("GET /v1/environments/{id}/recipe/file", s.withMachineAuth("admin", s.httpRecipeFile))
	mux.HandleFunc("DELETE /v1/environments/{id}/recipe/file", s.withMachineAuth("admin", s.httpRecipeFileDelete))
	mux.HandleFunc("GET /v1/environments/{id}/recipe/revisions", s.withMachineAuth("admin", s.httpRecipeRevisions))
	mux.HandleFunc("POST /v1/environments/{id}/recipe/restore", s.withMachineAuth("admin", s.httpRecipeRestore))
	mux.HandleFunc("POST /v1/environments/{id}/recipe/import", s.withMachineAuth("admin", s.httpRecipeImport))
	mux.HandleFunc("PUT /v1/environments/{id}/recipe/file", s.withMachineAuth("admin", s.httpRecipeFileSave))
	mux.HandleFunc("GET /v1/environments/{id}/github", s.withMachineAuth("admin", s.httpEnvironmentGitHubList))
	mux.HandleFunc("GET /v1/agents", s.withMachineAuth("boxes:read", s.httpListAgents))
	mux.HandleFunc("GET /v1/models", s.withMachineAuth("boxes:read", s.httpListModels))

	// Boxes CRUD & lifecycle.
	mux.HandleFunc("GET /v1/boxes", s.withAuth("boxes:read", s.httpListBoxes))
	mux.HandleFunc("POST /v1/boxes", s.withAuth("boxes:write", s.httpCreateBox))
	mux.HandleFunc("POST /v1/boxes/batch", s.withAuth("boxes:write", s.httpCreateBoxes))
	mux.HandleFunc("POST /v1/run", s.withAuth("boxes:write", s.httpRunOnce))
	mux.HandleFunc("GET /v1/boxes/{id}", s.withBoxAuth("boxes:read", s.httpGetBox))
	mux.HandleFunc("DELETE /v1/boxes/{id}", s.withBoxAuth("boxes:write", s.httpDeleteBox))
	mux.HandleFunc("POST /v1/boxes/{id}/wake", s.withBoxAuth("boxes:write", s.httpWakeBox))
	mux.HandleFunc("POST /v1/boxes/{id}/sleep", s.withBoxAuth("boxes:write", s.httpSleepBox))
	mux.HandleFunc("POST /v1/boxes/{id}/fork", s.withBoxAuth("boxes:write", s.httpForkBox))
	mux.HandleFunc("GET /v1/snapshots", s.withAuth("boxes:read", s.httpListSnapshots))
	mux.HandleFunc("POST /v1/snapshots", s.withAuth("boxes:write", s.httpSaveSnapshot))
	mux.HandleFunc("GET /v1/snapshots/{name}", s.withBoxAuth("boxes:read", s.httpGetSnapshot))
	mux.HandleFunc("DELETE /v1/snapshots/{name}", s.withBoxAuth("boxes:write", s.httpDeleteSnapshot))
	mux.HandleFunc("GET /v1/boxes/{id}/network", s.withBoxAuth("boxes:read", s.httpBoxNetworkGet))
	mux.HandleFunc("PATCH /v1/boxes/{id}/network", s.withBoxAuth("boxes:write", s.httpBoxNetworkPatch))

	// Execution, headless agent runs, files, git diff, threads.
	mux.HandleFunc("POST /v1/boxes/{id}/exec", s.withBoxAuth("exec", s.withRunningBox(s.httpExecBox)))
	mux.HandleFunc("GET /v1/boxes/{id}/commands/{cid}", s.withBoxAuth("exec", s.httpGetCommand))
	mux.HandleFunc("POST /v1/boxes/{id}/run", s.withBoxAuth("run", s.withRunningBox(s.httpRunBox)))
	mux.HandleFunc("GET /v1/boxes/{id}/files", s.withBoxAuth("boxes:read", s.withRunningBox(s.httpReadFile)))
	mux.HandleFunc("PUT /v1/boxes/{id}/files", s.withBoxAuth("boxes:write", s.withRunningBox(s.httpWriteFile)))
	mux.HandleFunc("GET /v1/boxes/{id}/threads", s.withBoxAuth("boxes:read", s.httpListThreads))
	mux.HandleFunc("POST /v1/boxes/{id}/threads", s.withBoxAuth("boxes:write", s.httpCreateThread))
	mux.HandleFunc("PATCH /v1/boxes/{id}/threads/{n}", s.withBoxAuth("boxes:write", s.httpRenameThread))
	mux.HandleFunc("DELETE /v1/boxes/{id}/threads/{n}", s.withBoxAuth("boxes:write", s.httpDeleteThread))
	mux.HandleFunc("GET /v1/boxes/{id}/console", s.withBoxAuth("boxes:read", s.httpBoxConsole))
	mux.HandleFunc("GET /v1/boxes/{id}/status", s.withBoxAuth("boxes:read", s.httpBoxStatus))
	mux.HandleFunc("GET /v1/boxes/{id}/ports/{port}/link", s.withBoxAuth("boxes:read", s.httpPortPreviewLink))

	s.registerBoxOpRoutes(mux)
	s.registerOperationRoutes(mux)
	s.registerWorkspaceRoutes(mux)
	s.registerGitRoutes(mux)

	// WebSocket PTY attach and HTTP port preview proxy (supports ?token= for browsers).
	mux.HandleFunc("GET /v1/boxes/{id}/attach", s.withBoxAuthQuery("exec", s.httpAttachBox))
	mux.HandleFunc("/v1/boxes/{id}/ports/{port}", s.withBoxAuthQuery("boxes:read", s.httpProxyPort))
	mux.HandleFunc("/v1/boxes/{id}/ports/{port}/{rest...}", s.withBoxAuthQuery("boxes:read", s.httpProxyPort))

	// Live SSE event stream.
	mux.HandleFunc("GET /v1/events", s.withAuth("events", s.httpEvents))

	// Config, bucket, garbage collection, auth health, and token management (admin only, never environment-scoped).
	mux.HandleFunc("GET /v1/bucket", s.withMachineAuth("admin", s.httpBucketGet))
	mux.HandleFunc("POST /v1/gc", s.withMachineAuth("admin", s.httpGC))
	mux.HandleFunc("GET /v1/config", s.withMachineAuth("admin", s.httpConfigGet))
	mux.HandleFunc("PUT /v1/config", s.withMachineAuth("admin", s.httpConfigPut))
	mux.HandleFunc("GET /v1/config/explain", s.withMachineAuth("admin", s.httpConfigExplain))
	mux.HandleFunc("POST /v1/config/validate", s.withMachineAuth("admin", s.httpConfigValidate))
	mux.HandleFunc("PUT /v1/config/user/{key}", s.withMachineAuth("admin", s.httpConfigSetUser))
	mux.HandleFunc("DELETE /v1/config/user/{key}", s.withMachineAuth("admin", s.httpConfigUnsetUser))
	s.registerProfileRoutes(mux)
	s.registerProviderRoutes(mux)
	s.registerMCPOAuthRoutes(mux)
	s.registerMCPRoutes(mux)
	s.registerGitHubRoutes(mux)
	mux.HandleFunc("GET /v1/auth/usage", s.withMachineAuth("admin", s.httpAuthUsage))
	mux.HandleFunc("GET /v1/keys/identity", s.withMachineAuth("admin", s.httpKeysIdentity))
	mux.HandleFunc("GET /v1/auth/oauth/{id}", s.withMachineAuth("admin", s.httpOAuthStatus))
	mux.HandleFunc("POST /v1/auth/oauth/{id}/complete", s.withMachineAuth("admin", s.httpOAuthComplete))
	mux.HandleFunc("DELETE /v1/auth/oauth/{id}", s.withMachineAuth("admin", s.httpOAuthCancel))
	mux.HandleFunc("GET /v1/user", s.withMachineAuth("admin", s.httpUserGet))
	mux.HandleFunc("GET /v1/user/file", s.withMachineAuth("admin", s.httpUserFile))
	mux.HandleFunc("GET /v1/tokens", s.withMachineAuth("admin", s.httpListTokens))
	mux.HandleFunc("POST /v1/tokens", s.withMachineAuth("admin", s.httpCreateToken))
	mux.HandleFunc("DELETE /v1/tokens/{id}", s.withMachineAuth("admin", s.httpDeleteToken))
	mux.HandleFunc("POST /v1/notify/test", s.withMachineAuth("admin", s.httpNotifyTest))
	mux.HandleFunc("GET /v1/push", s.withMachineAuth("admin", s.httpPushGet))
	mux.HandleFunc("POST /v1/push/devices", s.withMachineAuth("admin", s.httpPushSubscribe))
	mux.HandleFunc("DELETE /v1/push/devices/{id}", s.withMachineAuth("admin", s.httpPushUnsubscribe))
	s.registerWebhookRoutes(mux)
	s.registerShareRoutes(mux)

	return mux
}

// HTTPHandler returns the HTTP/JSON + SSE + MCP control plane handler.
func (s *Server) HTTPHandler() http.Handler {
	mux := s.apiRoutes()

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

	// A handover pauses writes itself: inside the gate it would wait on its own
	// request.
	top := http.NewServeMux()
	top.Handle("/", s.handoverGate(mux))
	top.HandleFunc("POST /v1/workers/{id}/lead", s.withMachineAuth("admin", s.httpWorkerLead))
	return s.hostCheck(s.tailscaleGate(top))
}

// hostCheck refuses a request whose Host header doesn't name this machine: an
// IP address, localhost, the tailnet node's name, or a name in api.hosts. A name nobody configured is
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
	if net.ParseIP(host) != nil || host == "localhost" || strings.HasSuffix(host, ".localhost") || s.isTailnetHost(host) {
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
	case rpc.Conflict, rpc.ThreadExited, rpc.NotAnAgent, rpc.Unreachable:
		status = http.StatusConflict
	case rpc.Invalid:
		status = http.StatusBadRequest
	case rpc.Forbidden:
		status = http.StatusForbidden
	case rpc.Unavailable:
		status = http.StatusServiceUnavailable
	case "":
	}
	writeJSONErrorCode(w, status, string(kind), rpc.Plain(err))
}

// decodeBody reads a request's JSON body into a T. An empty body is the zero T
// when allowEmpty, else an error.
func decodeBody[T any](r *http.Request, allowEmpty bool) (T, error) {
	var v T
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxHTTPJSONBodyBytes+1))
	if err != nil {
		return v, fmt.Errorf("read body: %w", err)
	}
	if len(body) > maxHTTPJSONBodyBytes {
		return v, fmt.Errorf("request body exceeds limit")
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		if allowEmpty {
			return v, nil
		}
		return v, fmt.Errorf("empty request body")
	}
	err = api.DecodeStrict(trimmed, &v)
	return v, err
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
// WebSockets and previews, which can't set headers. A caller api.tailscale_allow
// let in with none of those (or a stale cookie) is the operator, from this
// origin only. It answers the request itself and returns nil when there's none.
func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request, query bool) *api.APIToken {
	if tok, ok := r.Context().Value(cliCaller{}).(*api.APIToken); ok {
		return tok
	}
	secret, fromCookie := bearerSecret(r), false
	if c, err := sessionCookie(r); secret == "" && err == nil {
		secret, fromCookie = strings.TrimSpace(c.Value), true
	}
	if secret == "" && query {
		secret, fromCookie = strings.TrimSpace(r.URL.Query().Get("token")), false
	}
	ts := tailscaleCaller(r)
	if secret == "" && ts == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return nil
	}
	if fromCookie && r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOriginAllowed(r) {
		writeJSONErrorCode(w, http.StatusForbidden, "origin_forbidden", "cross-origin cookie request rejected")
		return nil
	}
	if secret != "" {
		tok, err := s.authenticateToken(secret)
		if err == nil {
			return tok
		}
		if !fromCookie || ts == nil {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return nil
		}
	}
	// Nothing but the network says who this is, and a browser on the tailnet
	// would say it for any site's request too.
	if !sameSiteBrowserRequest(r) {
		writeJSONErrorCode(w, http.StatusForbidden, "origin_forbidden", "cross-site request signed in by Tailscale identity rejected")
		return nil
	}
	return ts.token()
}

type authedHandler func(w http.ResponseWriter, r *http.Request, tok *api.APIToken)

// auth wraps fn with requireAuth and a scope check; with box, the token must
// also allow the {id} box or {name} snapshot (and its environment when
// environment-scoped). A snapshot is no {id}, but to copy it.
func (s *Server) auth(scope string, box, query bool, fn authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := s.requireAuth(w, r, query)
		if tok == nil {
			return
		}
		if scope != "" && !tok.HasScope(scope) {
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		if box {
			id := cmp.Or(r.PathValue("id"), r.PathValue("name"))
			if id == "" || !tok.AllowsBox(id) {
				writeJSONError(w, http.StatusForbidden, "forbidden")
				return
			}
			b, err := s.store.box(id)
			if tok.Environment != "" && (err != nil || !tok.AllowsEnvironment(b.Environment)) {
				writeJSONError(w, http.StatusForbidden, "forbidden")
				return
			}
			if b.Kind == api.BoxSnapshot && r.PathValue("id") != "" && !strings.HasSuffix(r.Pattern, "/fork") {
				writeErr(w, notVersion(b))
				return
			}
		}
		fn(w, r.WithContext(limitLogins(r.Context(), tok)), tok)
	}
}

func (s *Server) withAuth(scope string, fn authedHandler) http.HandlerFunc {
	return s.auth(scope, false, false, fn)
}

func (s *Server) withMachineAuth(scope string, fn authedHandler) http.HandlerFunc {
	return s.auth(scope, false, false, func(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
		if tok.Environment != "" {
			writeJSONError(w, http.StatusForbidden, "forbidden: environment-scoped tokens cannot access machine endpoints")
			return
		}
		fn(w, r, tok)
	})
}

func (s *Server) withBoxAuth(scope string, fn authedHandler) http.HandlerFunc {
	return s.auth(scope, true, false, fn)
}

// withBoxAuthQuery is withBoxAuth that also takes ?token=.
func (s *Server) withBoxAuthQuery(scope string, fn authedHandler) http.HandlerFunc {
	return s.auth(scope, true, true, fn)
}

type healthHTTPResponse struct {
	Status    string `json:"status"`
	Version   string `json:"version"`
	APIListen string `json:"api_listen"`
}

func (s *Server) httpHealth(w http.ResponseWriter, _ *http.Request) {
	listen, _ := s.httpAPIStatus()
	writeJSON(w, http.StatusOK, healthHTTPResponse{Status: "ok", Version: version.String(), APIListen: listen})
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

func (s *Server) httpDoctor(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	res, err := s.doctor(r.Context(), nil, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	dr := res.(api.DoctorResult)
	if dr.Checks == nil {
		dr.Checks = []api.Check{}
	}
	writeJSON(w, http.StatusOK, dr)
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
		if tok.AllowsBox(b.ID) && tok.AllowsEnvironment(b.Environment) {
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
	ID           string   `json:"id" doc:"The new box's name: up to 63 lowercase letters, digits and hyphens, not one an environment keeps for its templates; generated when empty"`
	Environment  string   `json:"environment"`
	Image        string   `json:"image" doc:"Image to boot, for a box outside an environment"`
	Branch       string   `json:"branch" doc:"The base branch of an environment's box, or a copy's own branch; not for a box booted from an image"`
	Worker       string   `json:"worker"`
	VCPUs        int      `json:"vcpus" doc:"With image or from: a box of an environment is the size its template was built with, and is refused one"`
	MemMiB       int      `json:"mem_mib" doc:"As vcpus"`
	DiskBytes    int64    `json:"disk_bytes" doc:"With image only"`
	From         string   `json:"from" doc:"A box to copy, as POST /v1/boxes/{id}/fork does: what it holds now. Or a snapshot to start from: what its box held when it was saved"`
	WorkFrom     string   `json:"work_from,omitempty" doc:"Start from a running environment box's branch, commits, and uncommitted Git work. Selects the environment template and branch."`
	FromWorktree string   `json:"from_worktree,omitempty" doc:"With work_from, take the work from the box's worktree that has this branch checked out, instead of from /workspace"`
	Egress       string   `json:"egress"`
	Domains      []string `json:"domains"`
	// Credentials are the logins the box is granted; defaults depend on the token.
	Credentials []string `json:"credentials" doc:"Logins the box is granted, like [\"gh\"]. Unset grants none for non-admin tokens; explicit grants (including *) require logins scope. Admins and console sessions default to all (a fork keeps its source's); [] grants none, so egress deny then reaches nothing. A fork can't be granted a login its source lacks."`
	// Profile is the credential profile the logins come from.
	Profile string `json:"profile,omitempty" doc:"Credential profile the box's logins, API keys, providers, default agent and model come from. Empty keeps a fork's source's, else takes the environment's, else the default profile. A box takes one profile's logins, never a mix."`
	// TTL, like "1h", is how long the box lives before the lead removes it.
	TTL string `json:"ttl" doc:"How long the box lives, like 1h or 2d. The lead removes it, running or asleep, with its backups, when that passes; the box's expires field says when."`
	// Thread starts a terminal (an agent or a command) once the box exists.
	Thread *createThreadOpts `json:"thread,omitempty"`
	// DryRun returns the placement plan for an environment box and starts nothing.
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

var errFromWorktree = rpc.Errorf(rpc.Invalid, "from_worktree is a worktree of work_from, which is missing")

var errBoxLimited = errors.New("forbidden: a token limited to some boxes can't start environment boxes, which hold the environment's secrets")

// authorizeWorkFrom runs before looking up the source, including for dry runs.
func (s *Server) authorizeWorkFrom(tok *api.APIToken, req createBoxHTTPRequest) (int, error) {
	if !tok.HasScope("boxes:read") || !tok.AllowsBox(req.WorkFrom) {
		return http.StatusForbidden, fmt.Errorf("forbidden: this token can't reach %s", req.WorkFrom)
	}
	if tok.Environment != "" {
		if src, err := s.liveBoxSource(req.WorkFrom); err != nil || !tok.AllowsEnvironment(src.Environment) {
			return http.StatusForbidden, fmt.Errorf("forbidden: %s belongs to another environment", req.WorkFrom)
		}
	}
	if len(tok.Boxes) > 0 {
		return http.StatusForbidden, errBoxLimited
	}
	if req.Environment != "" || req.Branch != "" || req.Image != "" || req.From != "" {
		return http.StatusBadRequest, errors.New("work_from selects the environment and branch and can't be combined with environment, branch, image, or from")
	}
	return 0, nil
}

// forkSource is the box whose grants a fork starts from: the named source, or
// the environment's template version in use. Empty when there is none to check.
func (req createBoxHTTPRequest) forkSource(s *Server) string {
	environment := req.Environment
	if req.WorkFrom != "" {
		if b, err := s.liveBoxSource(req.WorkFrom); err == nil {
			environment = b.Environment
		}
	}
	if environment == "" {
		return ""
	}
	v, err := s.store.templateInUse(environment)
	if err != nil {
		return ""
	}
	return v.Box
}

// createLogins is requestLogins for a box of an environment. Unasked, an
// admin's is left to settle: the credentials setting, or the logins of the box
// whose Git work it takes.
func (s *Server) createLogins(tok *api.APIToken, req createBoxHTTPRequest) ([]string, int, error) {
	if req.Credentials == nil && tok.HasScope("admin") {
		return nil, 0, nil
	}
	return s.requestLogins(tok, req.Credentials, req.forkSource(s))
}

// checkFields refuses a field that doesn't apply to what's being made, which
// would otherwise be ignored.
func (req createBoxHTTPRequest) checkFields() error {
	switch {
	case req.From != "" && (req.Environment != "" || req.Image != "" || req.DiskBytes != 0):
		return errors.New("from copies a box as it is: it can't be combined with environment, image or disk_bytes")
	case req.WorkFrom == "" && req.FromWorktree != "":
		return errFromWorktree
	case req.Environment == "" && req.WorkFrom == "":
		if req.From == "" && req.Branch != "" {
			return errors.New("branch doesn't apply to a box booted from an image, which has no repository: name an environment, or leave branch out")
		}
		return nil
	}
	const resize = ", or resize the box once it's made (hutch resize, or POST /v1/boxes/{id}/resize)"
	const built = " doesn't apply to a box of an environment, which starts as its template was built: set "
	switch {
	case req.Image != "":
		return errors.New("image" + built + "image in the environment's hutch.toml and rebuild its template, or leave out environment to boot an image")
	case req.VCPUs != 0:
		return errors.New("vcpus" + built + "size.cpu in the environment's hutch.toml and rebuild its template" + resize)
	case req.MemMiB != 0:
		return errors.New("mem_mib" + built + "size.memory in the environment's hutch.toml and rebuild its template" + resize)
	case req.DiskBytes != 0:
		return errors.New("disk_bytes" + built + "disk.size in the environment's hutch.toml and rebuild its template, or grow the box's disk once it's made (hutch resize, or POST /v1/boxes/{id}/resize)")
	}
	return nil
}

// checkThreadFields refuses what a terminal running a command would ignore.
// Its prompt isn't: it titles the terminal.
func checkThreadFields(at, agent, cmd, model, provider string) error {
	if strings.TrimSpace(cmd) != "" && strings.TrimSpace(agent+model+provider) != "" {
		return fmt.Errorf("%scmd runs a command, not an agent: it can't be combined with %sagent, %smodel or %sprovider", at, at, at, at)
	}
	return nil
}

// requestLogins defaults non-admin tokens to no logins, and requires logins
// scope for explicit grants. Unasked, an admin's fork keeps its source's
// logins, and without a source the server's settle chooses.
// A fork cannot widen or narrow its source's grants.
func (s *Server) requestLogins(tok *api.APIToken, requested []string, source string) ([]string, int, error) {
	omitted := !tok.HasScope("admin") && requested == nil
	if omitted {
		requested = []string{}
	}
	if len(requested) > 0 && !tok.HasScope("logins") {
		return nil, http.StatusForbidden, errNoLoginsScope
	}
	if source == "" {
		return requested, 0, nil
	}
	// An isolated environment's boxes take none; grantsFor refuses any named.
	if s.isolatedBox(source) {
		return append([]string{}, requested...), 0, nil
	}
	had, err := s.store.boxCredentials(source)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	if requested == nil {
		if had == nil {
			return []string{"*"}, 0, nil // its history is unknown, so all
		}
		// Without its profile: the box takes the one asked for, its source
		// box's or its environment's (grantsFor), not the one a template was built in.
		return unqualifiedGrants(had), 0, nil
	}
	if had != nil {
		for _, c := range requested {
			if !granted(unqualifiedGrants(had), unqualified(c)) {
				return nil, http.StatusBadRequest, fmt.Errorf("credentials: a fork of %s can't be granted %q, which its source lacks", source, c)
			}
		}
	}
	if err := s.forkLogins(source, requested); err != nil {
		if omitted && had != nil {
			return nil, http.StatusForbidden, fmt.Errorf("forbidden: %s holds logins (%s); a token without admin needs the logins scope and credentials naming them", source, strings.Join(unqualifiedGrants(had), ", "))
		}
		return nil, http.StatusBadRequest, fmt.Errorf("credentials: %w", err)
	}
	return requested, 0, nil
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
	// source too. An environment box carries the environment's secret files, which only
	// a token for every box (as admin's are) may read.
	if req.From != "" {
		if !tok.AllowsBox(req.From) {
			return api.Box{}, http.StatusForbidden, fmt.Errorf("forbidden: this token can't reach %s", req.From)
		}
		if tok.Environment != "" {
			if src, err := s.store.box(req.From); err != nil || !tok.AllowsEnvironment(src.Environment) {
				return api.Box{}, http.StatusForbidden, fmt.Errorf("forbidden: %s belongs to another environment", req.From)
			}
		}
	}
	if req.WorkFrom != "" {
		if status, err := s.authorizeWorkFrom(tok, req); err != nil {
			return api.Box{}, status, err
		}
	}
	environment, refErr := s.resolveEnvironmentRef(req.Environment)
	if tok.Environment != "" {
		if req.Environment != "" {
			if !tok.AllowsEnvironment(environment) {
				return api.Box{}, http.StatusForbidden, fmt.Errorf("forbidden: token is scoped to environment %s", tok.Environment)
			}
		} else if req.WorkFrom == "" && req.From == "" {
			return api.Box{}, http.StatusForbidden, fmt.Errorf("forbidden: token is scoped to environment %s", tok.Environment)
		}
	}
	if refErr != nil {
		return api.Box{}, 0, refErr
	}
	req.Environment = environment
	if req.Environment != "" && len(tok.Boxes) > 0 {
		return api.Box{}, http.StatusForbidden, errBoxLimited
	}
	if err := req.checkFields(); err != nil {
		return api.Box{}, http.StatusBadRequest, err
	}
	// A copy is fork's, with its options.
	if req.From != "" {
		b, status, err := s.forkBoxFromReq(ctx, tok, req.From, forkHTTPRequest{Name: id, Branch: req.Branch, Worker: req.Worker,
			VCPUs: req.VCPUs, MemMiB: req.MemMiB, Egress: req.Egress, Domains: req.Domains, Credentials: req.Credentials, Profile: req.Profile, TTL: req.TTL})
		if err != nil {
			return api.Box{}, status, err
		}
		return s.enrichBox(b), http.StatusCreated, nil
	}
	egressMode, domains, err := validateEgressRequest(req.Egress, req.Domains)
	if err != nil {
		return api.Box{}, http.StatusBadRequest, err
	}
	if req.Environment != "" || req.WorkFrom != "" {
		logins, status, err := s.createLogins(tok, req)
		if err != nil {
			return api.Box{}, status, err
		}
		raw, err := json.Marshal(api.ForkParams{
			ID:           id,
			Environment:  req.Environment,
			WorkFrom:     req.WorkFrom,
			FromWorktree: req.FromWorktree,
			Base:         req.Branch,
			Worker:       req.Worker,
			Credentials:  logins,
			Profile:      req.Profile,
			Egress:       egressMode,
			Domains:      domains,
			TTL:          req.TTL,
		})
		if err != nil {
			return api.Box{}, http.StatusInternalServerError, err
		}
		res, err := s.boxFork(ctx, raw, nil)
		if err != nil {
			return api.Box{}, 0, err
		}
		return s.enrichBox(res.(api.Box)), http.StatusCreated, nil
	}

	image := strings.TrimSpace(req.Image)
	if image == "" {
		image = api.DefaultImage
	}
	logins, status, err := s.requestLogins(tok, req.Credentials, "")
	if err != nil {
		return api.Box{}, status, err
	}
	raw, err := json.Marshal(api.BootParams{
		ID:          id,
		Image:       image,
		VCPUs:       req.VCPUs,
		MemMiB:      req.MemMiB,
		DiskBytes:   req.DiskBytes,
		Worker:      req.Worker,
		Egress:      egressMode,
		Domains:     domains,
		Credentials: logins,
		Profile:     req.Profile,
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
	return s.enrichBox(res.(api.Box)), http.StatusCreated, nil
}

func (s *Server) httpCreateBox(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[createBoxHTTPRequest](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.DryRun {
		plan, status, err := s.planBoxFromReq(r.Context(), tok, req)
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

// createBoxIdempotent is createBoxWithThread run once per idempotency key, as
// an operation: a caller that goes away leaves it running, and a retry with the
// key gets its result.
func (s *Server) createBoxIdempotent(ctx context.Context, tok *api.APIToken, key string, req createBoxHTTPRequest) (createBoxHTTPResponse, int, bool, error) {
	kind := api.OpBoot
	if req.Environment != "" || req.From != "" || req.WorkFrom != "" {
		kind = api.OpFork
	}
	return idempotentOp(ctx, s, kind, strings.TrimSpace(req.ID), func(ctx context.Context) (createBoxHTTPResponse, int, bool, error) {
		return idempotent(s, tok, idemCreateBox, key, req, func() (createBoxHTTPResponse, int, error) {
			return s.createBoxWithThread(ctx, tok, req)
		})
	})
}

// createBoxWithThread creates the box and starts the requested terminal in it,
// for POST /v1/boxes and hutch_create_box alike.
func (s *Server) createBoxWithThread(ctx context.Context, tok *api.APIToken, req createBoxHTTPRequest) (createBoxHTTPResponse, int, error) {
	if status, err := s.validateCreateThread(ctx, req.Thread, s.requestProfile(req), req.Environment); err != nil {
		return createBoxHTTPResponse{}, status, err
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

// deletedHTTPResponse answers a delete; ID is the box's or token's.
type deletedHTTPResponse struct {
	Deleted bool   `json:"deleted"`
	ID      string `json:"id,omitempty"`
	// Pending says what of a box or template version is still to be freed, and when.
	Pending string `json:"pending,omitempty"`
}

func (s *Server) httpDeleteBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	dryRun, force, ok := deleteQuery(w, r)
	if !ok {
		return
	}
	if dryRun {
		plan, err := s.boxDeletePlan(r.Context(), id)
		writeResult(w, http.StatusOK, plan, err)
		return
	}
	raw, _ := json.Marshal(api.RmParams{ID: id, Force: force})
	res, err := s.boxRm(r.Context(), raw, nil)
	if err != nil {
		writeDeleteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deletedHTTPResponse{Deleted: true, ID: id, Pending: res.(api.RmResult).Pending})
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
	res, err := s.boxSleep(ctx, raw, nil)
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
	Command string            `json:"command" doc:"Shell command, run with sh -lc when argv is empty"`
	Argv    []string          `json:"argv"`
	Dir     string            `json:"dir"`
	User    string            `json:"user" doc:"Default dev"`
	Env     map[string]string `json:"env" doc:"Environment variables for this command only"`
	// Stdin is the command's input. Env and Stdin are never stored or logged.
	Stdin string `json:"stdin" doc:"The command's input"`
	// Timeout is seconds; see bound.
	Timeout int `json:"timeout" doc:"Seconds before the command is killed: 300 by default, at most 3600"`
	// Detach returns a command ID at once; the command is read with GET .../commands/{id}.
	Detach bool `json:"detach" doc:"Return a command ID at once instead of waiting"`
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
	if len(argv) > 0 && strings.TrimSpace(req.Command) != "" {
		return api.ExecParams{}, rpc.Errorf(rpc.Invalid, "command doesn't apply with argv, which is what runs: give one of the two")
	}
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
	var input io.Reader
	if len(stdin) > 0 {
		input = bytes.NewReader(stdin)
	}
	p.Timeout = int(timeout / time.Second)
	code, err = s.exec(ctx, w, p, input, stdout, stderr)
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
	defer s.trackCommand(p, "")()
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
	req, err := decodeBody[execHTTPRequest](r, false)
	if err != nil {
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
	req, err := decodeBody[runHTTPRequest](r, false)
	if err != nil {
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

	flush := startSSE(w)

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
		flush()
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

type writeFileHTTPResponse struct {
	Path  string `json:"path"`
	Bytes int    `json:"bytes"`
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
	var stderr strings.Builder
	code, err := s.exec(ctx, w, api.ExecParams{
		ID:   id,
		Argv: []string{"sh", "-c", `mkdir -p "$(dirname "$1")" && cat > "$1"`, "_", resolved},
		User: "dev",
	}, strings.NewReader(content), io.Discard, &stderr)
	if err != nil {
		return "", 0, err
	}
	if code != 0 {
		return "", 0, errors.New(cmp.Or(strings.TrimSpace(stderr.String()), fmt.Sprintf("write file failed with exit code %d", code)))
	}
	return resolved, len(content), nil
}

func (s *Server) httpWriteFile(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	var req writeFileHTTPRequest
	if isRawUpload(r) {
		data, ok := readRawUpload(w, r)
		if !ok {
			return
		}
		req.Content = string(data)
	} else {
		var err error
		if req, err = decodeBody[writeFileHTTPRequest](r, false); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if strings.TrimSpace(req.Path) == "" {
		req.Path = r.URL.Query().Get("path")
	}
	resolved, n, err := s.writeBoxFile(r.Context(), r.PathValue("id"), req.Path, req.Content)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, writeFileHTTPResponse{Path: resolved, Bytes: n})
}

const (
	diffStatusMarker = "\n__HUTCH_STATUS__\n"
	diffBodyMarker   = "\n__HUTCH_DIFF__\n"
	gitDiffScript    = boxgit.ReadOnlyShell + `cd /workspace && git rev-parse --abbrev-ref HEAD 2>/dev/null || true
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
	p, err := decodeBody[api.ThreadParams](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	p.Box = r.PathValue("id")
	if err := checkThreadFields("", p.Agent, p.Cmd, p.Model, p.Provider); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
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

func (s *Server) boxEnvironmentAllowed(tok *api.APIToken, boxID string) bool {
	if tok.Environment == "" {
		return true
	}
	if b, err := s.store.box(boxID); err == nil {
		return tok.AllowsEnvironment(b.Environment)
	}
	if environment, ok := s.events.boxEnvironment(boxID); ok {
		return tok.AllowsEnvironment(environment)
	}
	return false
}

func (s *Server) eventAllowed(e api.Event, tok *api.APIToken) bool {
	if !eventAllowedForToken(e, tok) {
		return false
	}
	if tok.Environment == "" {
		return true
	}
	switch e.Type {
	case api.EventBox:
		return e.Box != nil && tok.AllowsEnvironment(e.Box.Environment)
	case api.EventBoxRemoved:
		return s.boxEnvironmentAllowed(tok, e.ID)
	case api.EventThread:
		return e.Thread != nil && s.boxEnvironmentAllowed(tok, e.Thread.Box)
	case api.EventThreadRemoved:
		return s.boxEnvironmentAllowed(tok, e.ID)
	case api.EventAlert:
		return e.Thread != nil && s.boxEnvironmentAllowed(tok, e.Thread.Box)
	case api.EventFinished:
		return e.Thread != nil && s.boxEnvironmentAllowed(tok, e.Thread.Box)
	case api.EventUsage:
		return s.boxEnvironmentAllowed(tok, e.ID)
	case api.EventOperation:
		return e.Operation != nil && s.opVisibleForToken(tok, *e.Operation)
	case api.EventMachineThreshold:
		return false
	default:
		return false
	}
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
	case api.EventFinished:
		return e.Thread != nil && tok.AllowsBox(e.Thread.Box)
	case api.EventOperation:
		return e.Operation != nil && opVisible(tok, *e.Operation)
	case api.EventUpgrade:
		return tok.HasScope("admin")
	case api.EventMachineThreshold:
		return true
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
	start = append(s.runningOpEvents(), start...)
	if s.events.isDirty() {
		s.changed()
	}

	flush := startSSE(w)

	writeEvent := func(e api.Event) error {
		if !s.eventAllowed(e, tok) {
			return nil
		}
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, b); err != nil {
			return err
		}
		flush()
		return nil
	}

	for _, e := range start {
		if err := writeEvent(e); err != nil {
			return
		}
	}
	flush()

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
			flush()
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
	p, err := decodeBody[api.TokenCreateParams](r, false)
	if err != nil {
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
	writeJSON(w, http.StatusOK, deletedHTTPResponse{Deleted: true, ID: id})
}

func (s *Server) httpMCP(w http.ResponseWriter, r *http.Request) {
	tok := s.requireAuth(w, r, false)
	if tok == nil {
		return
	}
	backend := &tokenMCPBackend{s: s, tok: tok}
	mcpserver.New(backend, version.String()).HTTPHandler().ServeHTTP(w, r.WithContext(limitLogins(r.Context(), tok)))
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
		ID:          b.ID,
		State:       string(b.State),
		Creating:    b.Creating,
		Machine:     b.Machine,
		Worker:      b.Worker,
		Image:       b.Image,
		Environment: b.Environment,
		Profile:     b.Profile,
		GitHub:      b.GitHub,
		Branch:      b.Branch,
		VCPUs:       b.VCPUs,
		MemMiB:      b.MemMiB,
		Changes:     b.Changes,
		Unpushed:    b.Unpushed,
		Expires:     b.Expires,
		Warnings:    b.Warnings,
	}
}

// Route serves a tool with the route itself, so it is refused what the route refuses.
func (b *tokenMCPBackend) Route(ctx context.Context, method, target string, body []byte) (int, []byte, error) {
	ctx = context.WithValue(context.WithValue(ctx, cliCaller{}, b.tok), startOnly{}, true)
	r, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	// Tools wake a sleeping box, as a token's request does.
	r.Header.Set("X-Hutch-Wake", "1")
	w := httptest.NewRecorder()
	b.s.handoverGate(b.s.apiRoutes()).ServeHTTP(w, r)
	return w.Code, w.Body.Bytes(), nil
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
	if b.tok.Environment != "" {
		if box, err := b.s.store.box(id); err != nil || !b.tok.AllowsEnvironment(box.Environment) {
			return fmt.Errorf("forbidden: token is not allowed to access box %q", id)
		}
	}
	return nil
}

func (b *tokenMCPBackend) checkMachine() error {
	if b.tok.Environment != "" {
		return errors.New("forbidden: environment-scoped tokens cannot access machine endpoints")
	}
	return nil
}

func (b *tokenMCPBackend) ListModels(ctx context.Context, profile string) (any, error) {
	if err := b.checkScope("boxes:read"); err != nil {
		return nil, err
	}
	if err := b.checkMachine(); err != nil {
		return nil, err
	}
	return b.s.modelLists(ctx, profile)
}

func (b *tokenMCPBackend) ListProviders(ctx context.Context, profile string) (any, error) {
	if err := b.checkScope("admin"); err != nil {
		return nil, err
	}
	if err := b.checkMachine(); err != nil {
		return nil, err
	}
	prof, err := b.s.resolveProfile(profile)
	if err != nil {
		return nil, err
	}
	if err := b.s.allowProfile(ctx, prof); err != nil {
		return nil, err
	}
	return b.s.providerStatus(prof)
}

func (b *tokenMCPBackend) ListMCPServers(ctx context.Context, profile, environment string) (any, error) {
	if err := b.checkScope("admin"); err != nil {
		return nil, err
	}
	if err := b.checkMachine(); err != nil {
		return nil, err
	}
	prof, err := b.s.resolveProfile(profile)
	if err != nil {
		return nil, err
	}
	if err := b.s.allowProfile(ctx, prof); err != nil {
		return nil, err
	}
	return b.s.mcpSharedList(prof, environment)
}

func (b *tokenMCPBackend) ListProfiles(ctx context.Context) ([]mcpserver.ProfileInfo, error) {
	if err := b.checkScope("boxes:read"); err != nil {
		return nil, err
	}
	if err := b.checkMachine(); err != nil {
		return nil, err
	}
	res, err := b.s.credentialProfiles()
	if err != nil {
		return nil, err
	}
	out := make([]mcpserver.ProfileInfo, 0, len(res.Profiles))
	for _, p := range res.Profiles {
		if b.s.allowProfile(ctx, p.Name) != nil {
			continue
		}
		out = append(out, mcpserver.ProfileInfo{Name: p.Name, Default: p.Default, DefaultAgent: b.s.profileDefaultAgent(p.Name), Models: p.Models})
	}
	return out, nil
}

func (b *tokenMCPBackend) ListMachines(ctx context.Context) ([]mcpserver.MachineInfo, error) {
	if err := b.checkScope("boxes:read"); err != nil {
		return nil, err
	}
	if err := b.checkMachine(); err != nil {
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
		mi := mcpserver.MachineInfo{
			ID: w.ID, Name: w.Name, Online: w.Online, Lead: w.Lead, Draining: w.Draining,
			Runtime: runtime, CPUs: w.CPUs, MemFreeMiB: max(0, w.MemMiB-used), DiskFreeBytes: w.Disk.Free,
		}
		if w.Load != nil {
			v := w.Load.Load1
			mi.Load1 = &v
		}
		if w.MemPressure != nil {
			v := w.MemPressure.SomeAvg10
			mi.MemPressureSome10 = &v
		}
		machines = append(machines, mi)
	}
	return machines, nil
}

func (b *tokenMCPBackend) SetMachineDraining(ctx context.Context, id string, draining bool) error {
	if err := b.checkScope("admin"); err != nil {
		return err
	}
	if err := b.checkMachine(); err != nil {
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

func opToMCPInfo(o api.Operation) mcpserver.OperationInfo {
	return mcpserver.OperationInfo{ID: o.ID, Kind: o.Kind, Box: o.Box, Environment: o.Environment, State: string(o.State), Started: o.Started, Ended: o.Ended, Waiting: o.Waiting, Progress: o.Progress, Error: o.Error, Result: o.Result}
}

func (b *tokenMCPBackend) ListOperations(_ context.Context, all bool, environment string) ([]mcpserver.OperationInfo, error) {
	if err := b.checkScope("boxes:read"); err != nil {
		return nil, err
	}
	ops, err := b.s.listOps(all, environment)
	if err != nil {
		return nil, err
	}
	out := make([]mcpserver.OperationInfo, 0, len(ops))
	for _, o := range ops {
		if b.s.opVisibleForToken(b.tok, o) {
			out = append(out, opToMCPInfo(o))
		}
	}
	return out, nil
}

func (b *tokenMCPBackend) GetOperation(_ context.Context, id string) (mcpserver.OperationInfo, error) {
	if err := b.checkScope("boxes:read"); err != nil {
		return mcpserver.OperationInfo{}, err
	}
	_, o, err := b.s.visibleOp(b.tok, id)
	return opToMCPInfo(o), err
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

// mcpCreateRequest is hutch_create_box's arguments as POST /v1/boxes's body.
func mcpCreateRequest(req mcpserver.CreateBoxRequest) createBoxHTTPRequest {
	hreq := createBoxHTTPRequest{
		ID:           req.ID,
		Environment:  req.Environment,
		Image:        req.Image,
		Branch:       req.Branch,
		Worker:       req.Worker,
		VCPUs:        req.VCPUs,
		MemMiB:       req.MemMiB,
		DiskBytes:    req.DiskBytes,
		From:         req.From,
		WorkFrom:     req.WorkFrom,
		FromWorktree: req.FromWorktree,
		Egress:       req.Egress,
		Domains:      req.Domains,
		Credentials:  req.Credentials,
		Profile:      req.Profile,
		DryRun:       req.DryRun,
		TTL:          req.TTL,
	}
	if t := req.Thread; t != nil {
		hreq.Thread = &createThreadOpts{Agent: t.Agent, Cmd: t.Cmd, Model: t.Model, Provider: t.Provider, Prompt: t.Prompt}
	}
	return hreq
}

func (b *tokenMCPBackend) CreateBox(ctx context.Context, req mcpserver.CreateBoxRequest) (any, error) {
	if err := b.checkScope("boxes:write"); err != nil {
		return nil, err
	}
	hreq := mcpCreateRequest(req)
	if hreq.DryRun {
		plan, _, err := b.s.planBoxFromReq(ctx, b.tok, hreq)
		if err != nil {
			return nil, err
		}
		return plan, nil
	}
	resp, _, _, err := b.s.createBoxIdempotent(ctx, b.tok, strings.TrimSpace(req.IdempotencyKey), hreq)
	if err != nil {
		return nil, err
	}
	return mcpCreatedBox(resp), nil
}

func (b *tokenMCPBackend) CreateBoxes(ctx context.Context, req mcpserver.CreateBoxesRequest) (any, error) {
	if err := b.checkScope("boxes:write"); err != nil {
		return nil, err
	}
	hreq := createBoxesHTTPRequest{createBoxHTTPRequest: mcpCreateRequest(req.CreateBoxRequest), Count: req.Count}
	res, _, _, err := b.s.createBoxes(ctx, b.tok, strings.TrimSpace(req.IdempotencyKey), hreq)
	if err != nil {
		return nil, err
	}
	out := mcpserver.CreateBoxesResult{Boxes: []mcpserver.CreatedBoxResult{}}
	for _, one := range res.Boxes {
		made := mcpserver.CreatedBoxResult{Name: one.Name, Error: one.Error}
		if one.Box != nil {
			box := mcpCreatedBox(createBoxHTTPResponse{Box: *one.Box, Thread: one.Thread, ThreadError: one.ThreadError})
			made.Box = &box
		}
		out.Boxes = append(out.Boxes, made)
	}
	return out, nil
}

func mcpCreatedBox(resp createBoxHTTPResponse) mcpserver.CreateBoxResult {
	out := mcpserver.CreateBoxResult{BoxInfo: boxToMCPInfo(resp.Box), ThreadError: resp.ThreadError, Withheld: resp.Withheld}
	if th := resp.Thread; th != nil {
		out.Thread = &mcpserver.ThreadInfo{N: th.N, Agent: th.Agent, Title: th.Title, State: string(th.State), Unread: th.Unread}
	}
	return out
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

func (b *tokenMCPBackend) RemoveBox(ctx context.Context, id string, force bool) (pending string, err error) {
	if err := b.checkBox("boxes:write", id); err != nil {
		return "", err
	}
	raw, _ := json.Marshal(api.RmParams{ID: id, Force: force})
	res, err := b.s.boxRm(ctx, raw, nil)
	if err != nil {
		return "", err
	}
	return res.(api.RmResult).Pending, nil
}

func (b *tokenMCPBackend) SaveSnapshot(ctx context.Context, req mcpserver.SaveSnapshotRequest) (any, error) {
	if err := b.checkScope("boxes:write"); err != nil {
		return nil, err
	}
	sn, _, _, err := b.s.saveSnapshotIdempotent(ctx, b.tok, strings.TrimSpace(req.IdempotencyKey), api.SnapshotParams{Box: req.Box, Name: req.Name})
	return sn, err
}

func (b *tokenMCPBackend) ListSnapshots(_ context.Context, box, environment string) (any, error) {
	if err := b.checkScope("boxes:read"); err != nil {
		return nil, err
	}
	return b.s.listSnapshots(b.tok, box, environment)
}

func (b *tokenMCPBackend) RemoveSnapshot(ctx context.Context, name string) (pending string, err error) {
	if err := b.checkBox("boxes:write", name); err != nil {
		return "", err
	}
	return b.s.removeSnapshot(ctx, name)
}

func (b *tokenMCPBackend) RemoveTemplateVersion(ctx context.Context, environment string, version int, force bool) (pending string, err error) {
	if err := b.checkScope("boxes:write"); err != nil {
		return "", err
	}
	environment, err = b.templateEnvironment(environment)
	if err != nil {
		return "", err
	}
	return b.s.removeTemplateVersion(ctx, api.TemplateRmParams{Environment: environment, Version: version, Force: force})
}

func (b *tokenMCPBackend) PreviewDelete(ctx context.Context, kind, id string, version int) (api.DeletePlan, error) {
	switch kind {
	case "box":
		if err := b.checkBox("boxes:write", id); err != nil {
			return api.DeletePlan{}, err
		}
		return b.s.boxDeletePlan(ctx, id)
	case "snapshot":
		if err := b.checkBox("boxes:write", id); err != nil {
			return api.DeletePlan{}, err
		}
		return b.s.snapshotDeletePlan(id)
	case "template version":
		if err := b.checkScope("boxes:write"); err != nil {
			return api.DeletePlan{}, err
		}
		ref, err := b.templateEnvironment(id)
		if err != nil {
			return api.DeletePlan{}, err
		}
		environment, err := b.s.resolveEnvironmentRef(ref)
		if err != nil {
			return api.DeletePlan{}, err
		}
		v, err := b.s.templateForRemoval(environment, version)
		if err != nil {
			return api.DeletePlan{}, err
		}
		return b.s.templateVersionDeletePlan(v)
	default:
		return api.DeletePlan{}, fmt.Errorf("unknown deletion kind %q", kind)
	}
}

// templateEnvironment is ref for a token that may change its template versions.
func (b *tokenMCPBackend) templateEnvironment(ref string) (string, error) {
	if len(b.tok.Boxes) > 0 {
		return "", errors.New(templateBoxScopeError)
	}
	if b.tok.Environment != "" {
		id, err := b.s.resolveEnvironmentRef(ref)
		if err != nil || !b.tok.AllowsEnvironment(id) {
			return "", fmt.Errorf("forbidden: token is not allowed to access environment %q", ref)
		}
		return id, nil
	}
	return ref, nil
}

func (b *tokenMCPBackend) UseTemplateVersion(_ context.Context, environment string, version int, restoreRecipe bool) (any, error) {
	if err := b.checkScope("boxes:write"); err != nil {
		return nil, err
	}
	environment, err := b.templateEnvironment(environment)
	if err != nil {
		return nil, err
	}
	// Restoring is work on the recipe, with the same token.
	if restoreRecipe {
		if _, err := b.recipeEnvironment(environment); err != nil {
			return nil, err
		}
	}
	return b.s.useTemplateVersion(api.TemplateUseParams{Environment: environment, Version: version, RestoreRecipe: restoreRecipe})
}

// environment is the one ref names, for a token with scope that may reach it.
func (b *tokenMCPBackend) environment(scope, ref string) (api.Environment, error) {
	var none api.Environment
	if err := b.checkScope(scope); err != nil {
		return none, err
	}
	id, err := b.s.resolveEnvironmentRef(ref)
	if b.tok.Environment != "" && (err != nil || !b.tok.AllowsEnvironment(id)) {
		return none, fmt.Errorf("forbidden: token is not allowed to access environment %q", ref)
	}
	if err != nil {
		return none, err
	}
	return b.s.store.environment(id)
}

func (b *tokenMCPBackend) ListEnvironments(ctx context.Context) (any, error) {
	if err := b.checkScope("boxes:read"); err != nil {
		return nil, err
	}
	return b.s.environmentSummaries(ctx, b.tok)
}

func (b *tokenMCPBackend) GetEnvironment(ctx context.Context, ref string) (any, error) {
	e, err := b.environment("boxes:read", ref)
	if err != nil {
		return nil, err
	}
	return b.s.environmentDetail(ctx, b.tok, e.ID)
}

// CreateEnvironment registers the environment before it answers; a build it was
// asked for goes on as an operation.
func (b *tokenMCPBackend) CreateEnvironment(ctx context.Context, req mcpserver.CreateEnvironmentRequest) (any, error) {
	if err := b.checkScope("boxes:write"); err != nil {
		return nil, err
	}
	if err := b.checkMachine(); err != nil {
		return nil, err
	}
	create, err := b.s.planEnvironment(ctx, environmentCreateHTTPRequest{Name: req.Name, Slug: req.Slug, Repos: apiRepos(req.Repos),
		Recipe: req.Recipe, Isolated: req.Isolated, Profile: req.Profile, GitHub: req.GitHub, Mode: req.Mode})
	if err != nil {
		return nil, err
	}
	environment, err := create.register(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"environment": environment}
	if create.setUp == nil {
		return out, nil
	}
	op, err := b.s.startOp(api.OpEnvironmentCreate, templateBoxID(environment), func(opCtx context.Context, o *rpc.Out) (any, error) {
		return create.setUp(keepLoginLimit(opCtx, ctx), environment, o)
	})
	if err != nil {
		return nil, err
	}
	out["operation"] = op.info.ID
	return out, nil
}

func apiRepos(in []mcpserver.EnvironmentRepo) []api.EnvironmentRepo {
	if in == nil {
		return nil
	}
	out := make([]api.EnvironmentRepo, len(in))
	for i, r := range in {
		out[i] = api.EnvironmentRepo(r)
	}
	return out
}

func (b *tokenMCPBackend) UpdateEnvironmentRepos(ctx context.Context, req mcpserver.UpdateEnvironmentReposRequest) (any, error) {
	if err := b.checkAdmin(); err != nil {
		return nil, err
	}
	e, err := b.environment("admin", req.Environment)
	if err != nil {
		return nil, err
	}
	edit := removeRepo(req.Remove)
	switch {
	case req.Add != nil:
		edit = addRepo(api.EnvironmentRepo(*req.Add))
	case req.Repos != nil:
		edit = func(api.Environment) ([]api.EnvironmentRepo, error) { return apiRepos(req.Repos), nil }
	}
	return b.s.changeRepos(ctx, e.ID, edit)
}

func (b *tokenMCPBackend) ApplyEnvironmentConfig(ctx context.Context, ref string, boxes []string) (any, error) {
	e, err := b.environment("admin", ref)
	if err != nil {
		return nil, err
	}
	return b.s.applyEnvironmentConfig(ctx, b.tok, e.ID, boxes)
}

// recipeEnvironment is the environment ref names, for work on its recipe.
func (b *tokenMCPBackend) recipeEnvironment(ref string) (api.Environment, error) {
	if err := b.checkAdmin(); err != nil {
		return api.Environment{}, err
	}
	return b.environment("admin", ref)
}

func (b *tokenMCPBackend) ReadRecipeFile(_ context.Context, environment, path string, revision int) (any, error) {
	e, err := b.recipeEnvironment(environment)
	if err != nil {
		return nil, err
	}
	return b.s.recipeFile(e.ID, path, revision)
}

func (b *tokenMCPBackend) RecipeHistory(_ context.Context, environment string) (any, error) {
	e, err := b.recipeEnvironment(environment)
	if err != nil {
		return nil, err
	}
	return b.s.store.recipeRevisions(e.ID)
}

func (b *tokenMCPBackend) RestoreRecipe(_ context.Context, environment string, revision int) (any, error) {
	e, err := b.recipeEnvironment(environment)
	if err != nil {
		return nil, err
	}
	return b.s.restoreRecipe(e.ID, revision)
}

func (b *tokenMCPBackend) ImportRecipe(ctx context.Context, req mcpserver.ImportRecipeRequest) (any, error) {
	e, err := b.recipeEnvironment(req.Environment)
	if err != nil {
		return nil, err
	}
	return b.s.importRecipe(ctx, e, recipeImportHTTPRequest{Repo: req.Repo, Ref: req.Ref, TemplateBox: req.TemplateBox, Paths: req.Paths, Preview: req.Preview})
}

func (b *tokenMCPBackend) WriteRecipeFile(_ context.Context, req mcpserver.WriteRecipeFileRequest) (any, error) {
	e, err := b.recipeEnvironment(req.Environment)
	if err != nil {
		return nil, err
	}
	return b.s.saveRecipeFile(e.ID, recipeFileHTTPRequest{Path: req.Path, Text: req.Text, SHA: req.SHA})
}

// checkAdmin allows what /v1's machine-wide admin routes do.
func (b *tokenMCPBackend) checkAdmin() error {
	if err := b.checkScope("admin"); err != nil {
		return err
	}
	return b.checkMachine()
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
		Provider:  req.Provider,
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
	box, _, _, err := b.s.forkBoxIdempotent(ctx, b.tok, strings.TrimSpace(req.IdempotencyKey), req.Box, forkHTTPRequest{Name: req.Name, Branch: req.Branch, Worker: req.Worker, TTL: req.TTL, VCPUs: req.VCPUs, MemMiB: req.MemMiB, Egress: req.Egress, Domains: req.Domains, Credentials: req.Credentials, Profile: req.Profile})
	if err != nil {
		return mcpserver.BoxInfo{}, err
	}
	return boxToMCPInfo(box), nil
}

func threadInfoEqual(a, b mcpserver.ThreadInfo) bool {
	af, bf := a.Finished, b.Finished
	a.Finished, b.Finished = nil, nil
	return a == b && (af == nil) == (bf == nil) && (af == nil || *af == *bf)
}

// Watch follows the box in the events hub, the stream the web console shows,
// with each thread's last finish: a finished event wakes it too.
func (b *tokenMCPBackend) Watch(ctx context.Context, id string, state func(mcpserver.BoxInfo, []mcpserver.ThreadInfo) bool) error {
	if err := b.checkBox("boxes:read", id); err != nil {
		return err
	}
	if _, err := b.s.store.box(id); err != nil {
		return err
	}
	s := b.s
	var last api.Box
	var lastThreads []mcpserver.ThreadInfo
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
			var threads []mcpserver.ThreadInfo
			if ok {
				threads = make([]mcpserver.ThreadInfo, len(box.Threads))
				for i, t := range box.Threads {
					threads[i] = mcpserver.ThreadInfo{N: t.N, Agent: t.Agent, Title: t.Title, State: string(t.State), Unread: t.Unread}
					if f, ok := s.lastFinish(id, t.N); ok {
						threads[i].Finished = &mcpserver.FinishedInfo{Verify: f.Verify, Attempts: f.Attempts}
					}
				}
			}
			switch {
			case !ok && seen:
				s.events.unsubscribe(ch)
				return rpc.Errorf(rpc.NotFound, "box %s was removed", id)
			case ok && (!seen || !boxEqual(last, box) || !slices.EqualFunc(lastThreads, threads, threadInfoEqual)):
				seen, last, lastThreads = true, box, threads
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
