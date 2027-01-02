package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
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
	"github.com/mouizahmed/hutch/internal/wire"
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
		// Canceling an operation, which the pause waits for, lets it go on. A
		// bucket change pauses writes itself: inside the gate it would wait on
		// its own request.
		if strings.HasPrefix(r.URL.Path, "/v1/operations/") || r.URL.Path == "/v1/bucket" {
			next.ServeHTTP(w, r)
			return
		}
		if !s.gate.enter() {
			writeJSONErrorCode(w, http.StatusServiceUnavailable, "handover", "this machine is handing the lead to another or changing its bucket: try again in a minute")
			return
		}
		defer s.gate.leave()
		next.ServeHTTP(w, r)
	})
}

// apiRoutes is /v1 without what guards the network and without the Console.
func (s *Server) apiRoutes() *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /v1/health", s.httpHealth)
	mux.HandleFunc("GET /v1/openapi.json", s.httpOpenAPI)
	mux.HandleFunc("POST /v1/session", s.httpSessionCreate)
	mux.HandleFunc("GET /v1/session", s.withAuth("", s.httpSessionGet))
	mux.HandleFunc("DELETE /v1/session", s.httpSessionDelete)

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
	mux.HandleFunc("POST /v1/environments", s.withTemplateAuth(s.withMachineAuth, s.httpEnvironmentCreate))
	mux.HandleFunc("GET /v1/environments/{id}", s.withAuth("boxes:read", s.httpEnvironmentDetail))
	mux.HandleFunc("PATCH /v1/environments/{id}", s.withMachineAuth("admin", s.httpEnvironmentUpdate))
	mux.HandleFunc("DELETE /v1/environments/{id}", s.withMachineAuth("admin", s.httpEnvironmentDelete))
	mux.HandleFunc("PUT /v1/environments/{id}/repos", s.withMachineAuth("admin", s.httpEnvironmentReposPut))
	mux.HandleFunc("POST /v1/environments/{id}/repos", s.withMachineAuth("admin", s.httpEnvironmentRepoAdd))
	mux.HandleFunc("DELETE /v1/environments/{id}/repos", s.withMachineAuth("admin", s.httpEnvironmentRepoDelete))
	mux.HandleFunc("POST /v1/environments/{id}/template-box", s.withTemplateAuth(s.withAuth, s.httpEnvironmentTemplateBox))
	mux.HandleFunc("POST /v1/environments/{id}/template-build", s.withTemplateAuth(s.withAuth, s.httpEnvironmentTemplateBuild))
	mux.HandleFunc("POST /v1/environments/{id}/template-publish", s.withTemplateAuth(s.withAuth, s.httpEnvironmentTemplatePublish))
	mux.HandleFunc("DELETE /v1/environments/{id}/templates/{version}", s.withTemplateAuth(s.withAuth, s.httpRemoveTemplateVersion))
	mux.HandleFunc("POST /v1/environments/{id}/templates/{version}/use", s.withTemplateAuth(s.withAuth, s.httpUseTemplateVersion))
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

	mux.HandleFunc("GET /v1/boxes", s.withAuth("boxes:read", s.httpListBoxes))
	mux.HandleFunc("POST /v1/boxes", s.withAuth("boxes:write", s.httpCreateBox))
	mux.HandleFunc("POST /v1/boxes/batch", s.withAuth("boxes:write", s.httpCreateBoxes))
	mux.HandleFunc("POST /v1/run", s.withAuth("boxes:write", s.httpRunOnce))
	mux.HandleFunc("GET /v1/boxes/{id}", s.withBoxAuth("boxes:read", s.httpGetBox))
	mux.HandleFunc("PATCH /v1/boxes/{id}", s.withBoxAuth("boxes:write", s.httpPatchBox))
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

	mux.HandleFunc("POST /v1/boxes/{id}/exec", s.withBoxAuth("exec", s.withRunningBox(s.httpExecBox)))
	mux.HandleFunc("GET /v1/boxes/{id}/commands/{cid}", s.withBoxAuth("exec", s.httpGetCommand))
	mux.HandleFunc("POST /v1/boxes/{id}/run", s.withBoxAuth("run", s.withRunningBox(s.httpRunBox)))
	mux.HandleFunc("GET /v1/boxes/{id}/runs", s.withBoxAuth("run", s.httpListRuns))
	mux.HandleFunc("GET /v1/boxes/{id}/runs/{run}", s.withBoxAuth("run", s.httpGetRun))
	mux.HandleFunc("POST /v1/boxes/{id}/runs/{run}/stop", s.withBoxAuth("run", s.httpStopRun))
	mux.HandleFunc("GET /v1/boxes/{id}/files", s.withBoxAuth("boxes:read", s.withRunningBox(s.httpReadFile)))
	mux.HandleFunc("PUT /v1/boxes/{id}/files", s.withBoxAuth("boxes:write", s.withRunningBox(s.httpWriteFile)))
	mux.HandleFunc("GET /v1/boxes/{id}/threads", s.withBoxAuth("boxes:read", s.httpListThreads))
	mux.HandleFunc("POST /v1/boxes/{id}/threads", s.withBoxAuth("boxes:write", s.httpCreateThread))
	mux.HandleFunc("PATCH /v1/boxes/{id}/threads/{n}", s.withBoxAuth("boxes:write", s.httpRenameThread))
	mux.HandleFunc("DELETE /v1/boxes/{id}/threads/{n}", s.withBoxAuth("boxes:write", s.httpDeleteThread))
	mux.HandleFunc("GET /v1/boxes/{id}/console", s.withBoxAuth("boxes:read", s.httpBoxConsole))
	mux.HandleFunc("GET /v1/boxes/{id}/status", s.withBoxAuth("boxes:read", s.httpBoxStatus))
	mux.HandleFunc("GET /v1/boxes/{id}/ports/{port}/link", s.withBoxAuth("boxes:write", s.httpPortPreviewLink))
	mux.HandleFunc("GET /v1/boxes/{id}/desktop/link", s.withBoxAuth("boxes:write", s.httpDesktopLink))

	s.registerBoxOpRoutes(mux)
	s.registerOperationRoutes(mux)
	s.registerWorkspaceRoutes(mux)
	s.registerGitRoutes(mux)

	// Browsers can't set headers, so this route takes ?token=.
	mux.HandleFunc("GET /v1/boxes/{id}/attach", s.withBoxAuthQuery("exec", s.httpAttachBox))
	mux.HandleFunc("/v1/boxes/{id}/ports/{port}", s.withBoxAuthQuery("boxes:write", s.httpProxyPort))
	mux.HandleFunc("/v1/boxes/{id}/ports/{port}/{rest...}", s.withBoxAuthQuery("boxes:write", s.httpProxyPort))

	mux.HandleFunc("GET /v1/events", s.withAuth("events", s.httpEvents))

	// Admin only, never environment-scoped.
	mux.HandleFunc("GET /v1/bucket", s.withMachineAuth("admin", s.httpBucketGet))
	mux.HandleFunc("PUT /v1/bucket", s.withMachineAuth("admin", httpBucketChange(s, s.setBucket)))
	mux.HandleFunc("DELETE /v1/bucket", s.withMachineAuth("admin", s.httpBucketDisconnect))
	mux.HandleFunc("PUT /v1/bucket/key", s.withMachineAuth("admin", httpBucketChange(s, s.bucketKey)))
	mux.HandleFunc("PUT /v1/bucket/passphrase", s.withMachineAuth("admin", httpBucketChange(s, s.setPassphrase)))
	mux.HandleFunc("POST /v1/bucket/passphrase/check", s.withMachineAuth("admin", s.httpPassphraseCheck))
	mux.HandleFunc("POST /v1/gc", s.withMachineAuth("admin", s.httpGC))
	mux.HandleFunc("GET /v1/config", s.withMachineAuth("admin", s.httpConfigGet))
	mux.HandleFunc("PUT /v1/config", s.withMachineAuth("admin", s.httpConfigPut))
	mux.HandleFunc("GET /v1/config/explain", s.withMachineAuth("admin", s.httpConfigExplain))
	mux.HandleFunc("POST /v1/config/validate", s.withMachineAuth("admin", s.httpConfigValidate))
	mux.HandleFunc("PUT /v1/config/user/{key}", s.withMachineAuth("admin", s.httpConfigSet("user")))
	mux.HandleFunc("DELETE /v1/config/user/{key}", s.withMachineAuth("admin", s.httpConfigUnset("user")))
	mux.HandleFunc("PUT /v1/config/machine/{key}", s.withMachineAuth("admin", s.httpConfigSet("machine")))
	mux.HandleFunc("DELETE /v1/config/machine/{key}", s.withMachineAuth("admin", s.httpConfigUnset("machine")))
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
	mux.HandleFunc("GET /v1/sessions", s.withMachineAuth("admin", s.httpListSessions))
	mux.HandleFunc("DELETE /v1/sessions", s.withMachineAuth("admin", s.httpEndSessions))
	mux.HandleFunc("DELETE /v1/sessions/{id}", s.withMachineAuth("admin", s.httpEndSessions))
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
	gated := s.hostCheck(s.tailscaleGate(top))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			for h, v := range apiHeaders {
				w.Header().Set(h, v)
			}
		}
		gated.ServeHTTP(w, r)
	})
}

// Another site's page can't add it: hutchd allows no CORS preflight.
const scriptHeader = "X-Hutch-Request"

var apiHeaders = map[string]string{
	"Cross-Origin-Resource-Policy": "same-origin",
	"X-Content-Type-Options":       "nosniff",
	"Content-Security-Policy":      "frame-ancestors 'none'",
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
	var blocked blockedError
	if errors.As(err, &blocked) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": blocked.Error(), "code": rpc.Conflict, "blockers": blocked})
		return
	}
	kind := rpc.KindOf(err)
	status := http.StatusInternalServerError
	switch kind {
	case rpc.NotFound:
		status = http.StatusNotFound
	case rpc.Conflict, rpc.ThreadExited, rpc.NotAnAgent, rpc.Unreachable, rpc.NoDesktop, rpc.NeedsHTTPS:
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
	limit := maxHTTPJSONBodyBytes
	if r.Context().Value(cliCaller{}) != nil {
		limit = wire.MaxRPCFrame // hutch cloud sends an agent's session files
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if err != nil {
		return v, fmt.Errorf("read body: %w", err)
	}
	if len(body) > limit {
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

// requireAuth is the request's token. A caller api.tailscale_allow let in with
// none, or a stale cookie, is the operator. It answers the request itself and
// returns nil when it's refused.
func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request, query bool) *api.APIToken {
	if tok, ok := r.Context().Value(cliCaller{}).(*api.APIToken); ok {
		return tok
	}
	secret, fromCookie := s.requestSecret(r, query)
	ts := tailscaleCaller(r)
	if secret == "" && ts == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return nil
	}
	if (fromCookie || secret == "") && !ownOrigin(r) {
		writeJSONErrorCode(w, http.StatusForbidden, "origin_forbidden", "refused as a request from another website. A script with no token reading over plain http must send the header "+scriptHeader+": 1")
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
	return ts.token()
}

// requestSecret is the token r brings, and whether it came as the cookie. query
// allows ?token=, for browser WebSockets and previews, which can't set headers.
func (s *Server) requestSecret(r *http.Request, query bool) (secret string, fromCookie bool) {
	secret = bearerSecret(r)
	if c, err := s.sessionCookie(r); secret == "" && err == nil {
		secret, fromCookie = strings.TrimSpace(c.Value), true
	}
	if secret == "" && query {
		secret, fromCookie = strings.TrimSpace(r.URL.Query().Get("token")), false
	}
	return secret, fromCookie
}

type authedHandler func(w http.ResponseWriter, r *http.Request, tok *api.APIToken)

// auth wraps fn with requireAuth and a scope check; with box, the token must
// also allow the {id} box or {name} snapshot (and its environment when
// environment-scoped). A snapshot is no {id}, but to copy it.
func (s *Server) auth(scope string, box, query bool, fn authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, r, done := s.signIn(w, r, query)
		if tok == nil {
			return
		}
		defer done()
		if scope != "" && !tok.HasScope(scope) {
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		// Admin outside a box reaches everything, a new token without the list too.
		if scope == "admin" && !box && len(tok.Boxes) > 0 {
			writeJSONError(w, http.StatusForbidden, "forbidden: a token limited to some boxes can't do this")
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

func (s *Server) withTemplateAuth(with func(string, authedHandler) http.HandlerFunc, fn authedHandler) http.HandlerFunc {
	return with("boxes:write", func(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
		if len(tok.Boxes) > 0 {
			writeJSONError(w, http.StatusForbidden, "forbidden: making an environment and changing its templates require a token without a box allowlist")
			return
		}
		fn(w, r, tok)
	})
}

func (s *Server) withBoxAuth(scope string, fn authedHandler) http.HandlerFunc {
	return s.auth(scope, true, false, fn)
}

func (s *Server) withBoxAuthQuery(scope string, fn authedHandler) http.HandlerFunc {
	return s.auth(scope, true, true, fn)
}

type healthHTTPResponse struct {
	Status    string `json:"status"`
	Version   string `json:"version"`
	APIListen string `json:"api_listen"`
}

func (s *Server) httpHealth(w http.ResponseWriter, _ *http.Request) {
	// The console asks the next lead, another origin, whether it's up yet.
	w.Header().Del("Cross-Origin-Resource-Policy")
	listen, _ := s.httpAPIStatus()
	writeJSON(w, http.StatusOK, healthHTTPResponse{Status: "ok", Version: version.String(), APIListen: listen})
}

func (s *Server) httpWorkers(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	workers, err := s.workerList()
	if err != nil {
		writeErr(w, err)
		return
	}
	if workers == nil {
		workers = []api.Worker{}
	}
	writeJSON(w, http.StatusOK, workers)
}

func (s *Server) httpDoctor(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	dr, err := s.doctor(r.Context(), r.URL.Query().Get("default_agent"))
	if err != nil {
		writeErr(w, err)
		return
	}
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
	ID           string   `json:"id" doc:"The new box's name: up to 63 lowercase letters, digits and hyphens, not one an environment keeps for its templates; when empty, one like quiet-fox, or for a copy <source>-fork-xxxx"`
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
	Credentials []string          `json:"credentials" doc:"Logins the box is granted, like [\"gh\"]. Unset grants none for non-admin tokens; explicit grants (including *) require logins scope. Admins and console sessions default to all (a fork keeps its source's); [] grants none, so egress deny then reaches nothing. A fork can't be granted a login its source lacks."`
	Profile     string            `json:"profile,omitempty" doc:"Credential profile the box's logins, API keys, providers, default agent and model come from. Empty keeps a fork's source's, else takes the environment's, else the default profile. A box takes one profile's logins, never a mix."`
	GitHub      string            `json:"github,omitempty" doc:"GitHub account of a box without an environment, by username, or none; the main account without it, also when another becomes the main one. An account needs the logins scope, and credentials that include gh. Refused with environment and work_from, whose boxes use the environment's account, and with from, which keeps its source's."`
	TTL         string            `json:"ttl" doc:"How long the box lives, like 1h or 2d. The lead removes it, running or asleep, with its backups, when that passes; the box's expires field says when."`
	Thread      *createThreadOpts `json:"thread,omitempty"`
	DryRun      bool              `json:"dry_run,omitempty"`
}

// A failed terminal leaves the box in place.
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

var errBoxLimitedLogins = rpc.Errorf(rpc.Forbidden, "forbidden: a token limited to some boxes can't give a box logins")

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
	if err := refuseGitHub(req.GitHub, cmp.Or(req.Environment, req.WorkFrom), req.From); err != nil {
		return err
	}
	switch {
	case req.VCPUs < 0 || req.MemMiB < 0 || req.DiskBytes < 0:
		return errors.New("vcpus, mem_mib and disk_bytes can't be negative")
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
	const resize = ", or resize the box once it's made"
	const built = " doesn't apply to a box of an environment, which starts as its template was built: set "
	switch {
	case req.Image != "":
		return errors.New("image" + built + "image in the environment's hutch.toml and rebuild its template, or leave out environment to boot an image")
	case req.VCPUs != 0:
		return errors.New("vcpus" + built + "size.cpu in the environment's hutch.toml and rebuild its template" + resize)
	case req.MemMiB != 0:
		return errors.New("mem_mib" + built + "size.memory in the environment's hutch.toml and rebuild its template" + resize)
	case req.DiskBytes != 0:
		return errors.New("disk_bytes" + built + "disk.size in the environment's hutch.toml and rebuild its template, or grow the box's disk once it's made")
	}
	return nil
}

// checkThreadFields refuses what a terminal running a command would ignore.
// Its prompt isn't: it titles the terminal.
func checkThreadFields(at, agent, cmd, model, provider, effort string) error {
	if strings.TrimSpace(cmd) != "" && strings.TrimSpace(agent+model+provider+effort) != "" {
		return fmt.Errorf("%scmd runs a command, not an agent: it can't be combined with %sagent, %smodel, %sprovider or %sreasoning_effort", at, at, at, at, at)
	}
	return nil
}

// requestLogins defaults non-admin tokens to no logins, and requires logins
// scope for explicit grants; a token limited to some boxes gets none. Unasked,
// an admin's fork keeps its source's logins, and without a source the server's
// settle chooses. A fork cannot widen or narrow its source's grants.
func (s *Server) requestLogins(tok *api.APIToken, requested []string, source string) ([]string, int, error) {
	limited := tok != nil && len(tok.Boxes) > 0
	omitted := (limited || !tok.HasScope("admin")) && requested == nil
	if omitted {
		requested = []string{}
	}
	if len(requested) > 0 && limited {
		return nil, http.StatusForbidden, errBoxLimitedLogins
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
		if omitted && had != nil && limited {
			return nil, http.StatusForbidden, fmt.Errorf("%w, and %s holds some (%s)", errBoxLimitedLogins, source, strings.Join(unqualifiedGrants(had), ", "))
		}
		if omitted && had != nil {
			return nil, http.StatusForbidden, fmt.Errorf("forbidden: %s holds logins (%s); a token without admin needs the logins scope and credentials naming them", source, strings.Join(unqualifiedGrants(had), ", "))
		}
		return nil, http.StatusBadRequest, fmt.Errorf("credentials: %w", err)
	}
	return requested, 0, nil
}

func (s *Server) createBoxFromReq(ctx context.Context, tok *api.APIToken, req createBoxHTTPRequest) (api.Box, int, error) {
	id := strings.TrimSpace(req.ID)
	// A token limited to some boxes allows no name it wasn't given.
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
		GitHub:      req.GitHub,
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
	resp, status, replayed, err := s.createBoxIdempotent(detachable(r), tok, idempotencyKeyFromHeader(r), req)
	if err != nil {
		if writeStarted(w, err) {
			return
		}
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
	return idempotentOp(ctx, s, kind, strings.TrimSpace(req.ID), idemRequest{tok, idemCreateBox, key, req}, func(ctx context.Context) (createBoxHTTPResponse, int, error) {
		return s.createBoxWithThread(ctx, tok, req)
	})
}

// createBoxWithThread creates the box and starts the requested terminal in it,
// for POST /v1/boxes and hutch_create_box alike.
func (s *Server) createBoxWithThread(ctx context.Context, tok *api.APIToken, req createBoxHTTPRequest) (createBoxHTTPResponse, int, error) {
	if tok != nil && len(tok.Boxes) > 0 {
		ctx = context.WithValue(ctx, noLoginsKey{}, errBoxLimitedLogins)
	}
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

type boxPatchHTTPRequest struct {
	TTL       *string `json:"ttl,omitempty" doc:"How long from now until the box is deleted, like 1h or 2d, as at creation; empty removes the time, so that it stays."`
	KeepAwake *string `json:"keep_awake,omitempty" doc:"How long from now to keep the box awake, like 4h, or on for until it's turned off; empty turns it off. Setting it wakes a sleeping box under the usual wake rule."`
	GitHub    *string `json:"github,omitempty" doc:"The GitHub account of a box without an environment, by username, or none; empty goes back to the main account, whichever that is. A running box switches at once, and a sleeping one when it wakes. Needs the logins scope. Refused for a box of an environment, which uses the environment's account, and for an account that can't see a repository in the running box."`
}

func (s *Server) httpPatchBox(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[boxPatchHTTPRequest](r, false)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	id := r.PathValue("id")
	// Before anything is changed, so that a refusal changes nothing.
	if req.TTL != nil {
		if _, err := parseTokenTTL(*req.TTL); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.KeepAwake != nil {
		if _, err := keepAwakeUntil(*req.KeepAwake); err != nil {
			writeErr(w, err)
			return
		}
		if _, err := s.settable(id, "keep-awake setting"); err != nil {
			writeErr(w, err)
			return
		}
		if *req.KeepAwake != "" {
			if !s.checkNoWake(w, r, id) {
				return
			}
			if _, err := s.awake(r.Context(), id); err != nil {
				writeErr(w, err)
				return
			}
		}
	}
	if req.GitHub != nil {
		if err := s.checkBoxGitHub(r.Context(), tok, id, *req.GitHub); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.TTL != nil {
		if err := s.setBoxTTL(id, *req.TTL); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.KeepAwake != nil {
		if err := s.setKeepAwake(r.Context(), id, *req.KeepAwake); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.GitHub != nil {
		if err := s.useBoxGitHub(r.Context(), id, *req.GitHub); err != nil {
			writeErr(w, err)
			return
		}
	}
	s.httpGetBox(w, r, tok)
}

func (s *Server) settable(id, setting string) (api.Box, error) {
	b, err := s.store.box(id)
	if err != nil {
		return b, err
	}
	if b.Kind != api.BoxWork {
		return b, rpc.Errorf(rpc.Conflict, "%s is a %s box, which has no %s", id, b.Kind, setting)
	}
	// Its create still sets the expiry it was asked for (createWithExpiry).
	if _, making := s.creatingNames.Load(id); making || b.Creating != "" {
		return b, stillCreating(id)
	}
	return b, nil
}

func keepAwakeUntil(value string) (time.Time, error) {
	now := time.Now().UTC().Truncate(time.Second)
	switch value {
	case "on":
		return api.KeptUntilOff, nil
	case "":
		return now, nil
	}
	d, err := parseTokenTTL(value)
	if err != nil {
		return now, rpc.Errorf(rpc.Invalid, "keep_awake is a time like 4h, on, or empty, not %q", value)
	}
	return now.Add(max(d, time.Second)), nil
}

func (s *Server) setKeepAwake(ctx context.Context, id, value string) error {
	until, err := keepAwakeUntil(value)
	if err != nil {
		return err
	}
	b, err := s.settable(id, "keep-awake setting")
	if err != nil || value == "" && b.KeepAwake == "" {
		return err
	}
	if err := s.store.setBoxAwake(id, until); err != nil {
		return err
	}
	s.tellAwake(ctx, id, until)
	return nil
}

// tellAwake gives a box's machine its keep-awake time. One that misses it says
// so in its next report.
func (s *Server) tellAwake(ctx context.Context, id string, until time.Time) {
	w, err := s.workerFor(id)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := rpc.Call(ctx, w.sess, api.BoxKeepAwake, api.KeepAwakeParams{ID: id, Until: until}, nil); err != nil {
		log.Printf("%s: tell its machine to keep it awake: %v", id, err)
	}
}

func (s *Server) setBoxTTL(id, ttl string) error {
	d, err := parseTokenTTL(ttl)
	if err != nil {
		return err
	}
	if _, err := s.settable(id, "deletion time"); err != nil {
		return err
	}
	var expires time.Time
	if d > 0 {
		expires = time.Now().Add(d)
	}
	return s.store.changeBoxExpiry(id, expires)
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
	res, err := s.boxRm(r.Context(), api.RmParams{ID: id, Force: force})
	if err != nil {
		writeDeleteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deletedHTTPResponse{Deleted: true, ID: id, Pending: res.Pending})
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
	Timeout int  `json:"timeout" doc:"Seconds before the command is killed: 300 by default, at most 3600"`
	Detach  bool `json:"detach" doc:"Return a command ID at once instead of waiting"`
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

func (req *execHTTPRequest) bound() error {
	if req.Timeout == 0 {
		req.Timeout = execDefaultTimeout
	}
	if req.Timeout < 0 || req.Timeout > execMaxTimeout {
		return rpc.Errorf(rpc.Invalid, "timeout is 1 to %d seconds", execMaxTimeout)
	}
	return nil
}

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
	Effort    string `json:"reasoning_effort"`
	Autonomy  string `json:"autonomy"`
	SessionID string `json:"session_id"`
	Dir       string `json:"dir"`
	Provider  string `json:"provider"`
	Stream    bool   `json:"stream"`
	Detach    bool   `json:"detach" doc:"Return the run at once instead of waiting; it goes on when you go away"`

	Attachments []string `json:"attachments" doc:"Paths of up to 10 files in the box, which the agent is told to read with the prompt"`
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
	events := []headless.Event{}
	err := s.runKept(ctx, p, func(ev headless.Event) error {
		events = append(events, ev)
		return nil
	})
	resp := headlessResult(events)
	if err != nil {
		if len(events) == 0 {
			return resp, err
		}
		resp.IsError = true
	}
	return resp, nil
}

func headlessResult(events []headless.Event) runHTTPResponse {
	var (
		resp      = runHTTPResponse{Events: events}
		textParts []string
		resultTxt string
		stderrBuf strings.Builder
		toolSeen  = map[string]bool{}
	)
	for _, ev := range events {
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
		}
	}
	if resultTxt != "" {
		resp.Text = resultTxt
	} else {
		resp.Text = strings.Join(textParts, "")
	}
	resp.Stderr = stderrBuf.String()
	return resp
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

		ReasoningEffort: req.Effort,
		Dir:             req.Dir,
		Provider:        req.Provider,
		Attachments:     req.Attachments,
	}

	if req.Detach {
		run, err := s.startRun(r.Context(), p)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, run)
		return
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

	// Refusals are answered before the stream starts, with their status.
	if _, err := s.prepareRun(r.Context(), p); err != nil {
		writeErr(w, err)
		return
	}

	var emittedErr bool
	write := headlessSSE(w)
	if err := s.runKept(r.Context(), p, func(ev headless.Event) error {
		emittedErr = emittedErr || ev.Type == headless.EventError
		return write(ev)
	}); err != nil && !emittedErr && r.Context().Err() == nil {
		_ = write(headless.Event{Type: headless.EventError, Text: err.Error(), IsError: true})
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
	if err := checkThreadFields("", p.Agent, p.Cmd, p.Model, p.Provider, p.ReasoningEffort); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.startThread(r.Context(), p, false)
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
	case api.EventSynced:
		return true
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
	case api.EventUsage:
		return tok.AllowsBox(e.ID)
	case api.EventOperation:
		return e.Operation != nil && opVisible(tok, *e.Operation)
	case api.EventUpgrade:
		// A skipped machine's reason may name any box on it.
		return tok.HasScope("admin") && len(tok.Boxes) == 0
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
	tok, r, done := s.signIn(w, r, false)
	if tok == nil {
		return
	}
	defer done()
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

// tokenMCPBackend is mcpserver.Backend for a caller's token: its tools are
// /v1's routes, which check what the token may do.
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
		Desktop:     b.Desktop,
	}
}

// Route serves a tool with the route itself, so it is refused what the route refuses.
func (b *tokenMCPBackend) Route(ctx context.Context, method, target string, header http.Header, body []byte) (int, []byte, error) {
	ctx = context.WithValue(context.WithValue(ctx, cliCaller{}, b.tok), startOnly{}, true)
	r, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if header != nil {
		r.Header = header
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

func (b *tokenMCPBackend) checkMachine() error {
	if b.tok.Environment != "" {
		return errors.New("forbidden: environment-scoped tokens cannot access machine endpoints")
	}
	return nil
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
		out = append(out, mcpserver.ProfileInfo{Name: p.Name, Default: p.Default, DefaultAgent: b.s.profileDefaultAgent(p.Name), Models: p.Models, ReasoningEfforts: p.ReasoningEfforts})
	}
	return out, nil
}

func (b *tokenMCPBackend) GitDiff(ctx context.Context, box string) (mcpserver.GitDiffResult, error) {
	return b.s.gitDiffBox(ctx, box)
}

func threadInfoEqual(a, b mcpserver.ThreadInfo) bool {
	af, bf := a.Finished, b.Finished
	a.Finished, b.Finished = nil, nil
	return a == b && (af == nil) == (bf == nil) && (af == nil || *af == *bf)
}

// Watch follows the box in the events hub, the stream the web console shows,
// with each thread's last finish: a finished event wakes it too.
func (b *tokenMCPBackend) Watch(ctx context.Context, id string, state func(mcpserver.BoxInfo, []mcpserver.ThreadInfo) bool) error {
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
