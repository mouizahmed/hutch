package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/setupprompt"
)

const maxWebRecipeBytes = 8 << 20

const templateRemovalBoxScopeError = "forbidden: removing a template version requires a token without a box allowlist"

var githubAPIBase = "https://api.github.com"

type httpGitRepo struct {
	ID            string `json:"id"`
	FullName      string `json:"full_name"`
	Name          string `json:"name"`
	Owner         string `json:"owner"`
	Private       bool   `json:"private"`
	Description   string `json:"description,omitempty"`
	DefaultBranch string `json:"default_branch,omitempty"`
	Language      string `json:"language,omitempty"`
	PushedAt      string `json:"pushed_at,omitempty"`
	Registered    bool   `json:"registered"`
}

type httpGitReposResp struct {
	Connected bool          `json:"connected"`
	Repos     []httpGitRepo `json:"repos"`
	Error     string        `json:"error,omitempty"`
}

type httpProjectSummary struct {
	ID               string       `json:"id"`
	Slug             string       `json:"slug"`
	Peaks            *api.Peaks   `json:"peaks,omitempty"`
	LatestVersion    int          `json:"latest_version"`
	LatestCommit     string       `json:"latest_commit,omitempty"`
	VersionsCount    int          `json:"versions_count"`
	TemplateBox      string       `json:"template_box,omitempty"`
	TemplateBoxState api.BoxState `json:"template_box_state,omitempty"`
	SecretsCount     int          `json:"secrets_count"`
	ActiveBoxes      int          `json:"active_boxes"`
	Profile          string       `json:"profile,omitempty"`
}

type httpProjectDetailResp struct {
	Project       api.Project       `json:"project"`
	Templates     []api.Template    `json:"templates"`
	TemplateBox   *api.Box          `json:"template_box,omitempty"`
	SecretsFiles  []guestproto.File `json:"secrets_files"`
	SecretsDigest string            `json:"secrets_digest,omitempty"`
	ActiveBoxes   []api.Box         `json:"active_boxes"`
}

type projectCreateHTTPRequest struct {
	Repo   string `json:"repo"`
	Mode   string `json:"mode,omitempty"` // "register" (default), "template_box", "build_snapshot"
	Ref    string `json:"ref,omitempty"`  // "", "remote", "head", or git ref/branch/SHA
	VCPUs  int    `json:"vcpus,omitempty"`
	MemMiB int    `json:"mem_mib,omitempty"`
	DiskGB int    `json:"disk_gb,omitempty"`
	Image  string `json:"image,omitempty"`
	// Profile is the credential profile the project's boxes take.
	Profile string `json:"profile,omitempty" doc:"Credential profile the project's boxes and template builds take; empty is the default profile"`
}

type projectTemplateHTTPRequest struct {
	ID     string `json:"id"`
	Ref    string `json:"ref,omitempty"`
	VCPUs  int    `json:"vcpus,omitempty"`
	MemMiB int    `json:"mem_mib,omitempty"`
	DiskGB int    `json:"disk_gb,omitempty"`
	Image  string `json:"image,omitempty"`
}

type projectSecretFileHTTPRequest struct {
	Project    string `json:"project"`
	Path       string `json:"path"`
	Mode       uint32 `json:"mode,omitempty"`
	Text       string `json:"text,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
}

type projectSecretsPutHTTPRequest struct {
	Project string                         `json:"project"`
	Files   []projectSecretFileHTTPRequest `json:"files"`
}

// normalizeProjectRepo normalizes any Git remote URL or host/owner/repo form
// into a canonical project ID (host/owner/repo).
func normalizeProjectRepo(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", rpc.Errorf(rpc.Invalid, "repo is required")
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return "", errors.New("invalid repo URL: contains whitespace")
	}
	if strings.HasPrefix(s, "-") {
		return "", errors.New("invalid repo URL")
	}
	norm := config.NormalizeRemote(s)
	if norm == "" || strings.HasPrefix(norm, "local:") {
		return "", errors.New("invalid repo URL: must be a remote repository like github.com/owner/repo")
	}
	parts := strings.Split(norm, "/")
	if len(parts) < 3 {
		return "", errors.New("invalid repo URL: expected host/owner/repo (e.g. github.com/owner/repo)")
	}
	host := parts[0]
	if host == "" || !strings.Contains(host, ".") || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return "", fmt.Errorf("invalid repo host %q: expected a hostname like github.com", host)
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("invalid repo path")
		}
		for _, r := range seg {
			if r < 0x20 || r == 0x7f || r == '\\' || r == ';' || r == '&' || r == '|' || r == '$' || r == '`' {
				return "", errors.New("invalid characters in repo URL")
			}
		}
	}
	return norm, nil
}

func validateSecretPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", rpc.Errorf(rpc.Invalid, "secret path is required")
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsRune(p, 0) {
		return "", errors.New("secret path must be relative to /workspace")
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errors.New("secret path must stay inside /workspace")
	}
	return clean, nil
}

func wantsSSE(r *http.Request) bool {
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		return true
	}
	q := strings.TrimSpace(r.URL.Query().Get("stream"))
	return q == "1" || strings.EqualFold(q, "true")
}

// startSSE starts a Server-Sent Events response: its headers, a 200 and a
// flush. It returns the flush for each event after.
func startSSE(w http.ResponseWriter) (flush func()) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	flush = func() { _ = rc.Flush() }
	flush()
	return flush
}

// sseOpStream bridges an rpc.Out writer to Server-Sent Events when the caller
// requests text/event-stream, or buffers output for standard JSON responses.
type sseOpStream struct {
	w      http.ResponseWriter
	rc     *http.ResponseController
	sse    bool
	mu     sync.Mutex
	buf    bytes.Buffer
	closed bool
}

func newSSEOpStream(w http.ResponseWriter, r *http.Request) *sseOpStream {
	s := &sseOpStream{
		w:   w,
		rc:  http.NewResponseController(w),
		sse: wantsSSE(r),
	}
	if s.sse {
		startSSE(w)
	}
	return s
}

// follow sends the operation's output until it ends; it reports false if the
// request ended first.
func (s *sseOpStream) follow(ctx context.Context, op *operation) bool {
	return op.follow(ctx, func(stderr bool, b []byte) error {
		name := "stdout"
		if stderr {
			name = "stderr"
		}
		s.emitLog(name, b)
		return nil
	}) == nil
}

// Operation sends the ID of the operation the stream follows, first of its
// events; a JSON response carries it in its operation field instead.
func (s *sseOpStream) Operation(id string) {
	if !s.sse {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	data, _ := json.Marshal(map[string]any{"type": "operation", "id": id})
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", data)
	_ = s.rc.Flush()
}

func (s *sseOpStream) emitLog(stream string, b []byte) {
	if len(b) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sse {
		_, _ = s.buf.Write(b)
		return
	}
	if s.closed {
		return
	}
	data, _ := json.Marshal(map[string]any{
		"type":   "log",
		"stream": stream,
		"text":   string(b),
	})
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", data)
	_ = s.rc.Flush()
}

// opDoneHTTPResponse is what a long operation (resize, move, a project's
// setup) ends with: the JSON response, or the data of the last server-sent
// event, with type done. Output is what it printed, in a JSON response only;
// over SSE that came as log events.
type opDoneHTTPResponse struct {
	Type        string             `json:"type,omitempty" doc:"done, over SSE"`
	Box         *api.Box           `json:"box,omitempty"`
	Project     *api.Project       `json:"project,omitempty"`
	Template    *api.Template      `json:"template,omitempty"`
	Thread      *api.Thread        `json:"thread,omitempty" doc:"The agent started in a new template box"`
	ThreadError string             `json:"thread_error,omitempty" doc:"Why that agent didn't start; the box is usable"`
	Commit      string             `json:"commit,omitempty"`
	Checks      *api.DoctorResult  `json:"checks,omitempty"`
	Result      *api.MoveResult    `json:"result,omitempty"`
	Upgrade     *api.UpgradeResult `json:"upgrade,omitempty"`
	Output      string             `json:"output,omitempty"`
	Operation   string             `json:"operation,omitempty" doc:"The operation that ran it, which GET /v1/operations/{id} reads"`
}

func (s *sseOpStream) Done(status int, payload opDoneHTTPResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if !s.sse {
		payload.Output = s.buf.String()
		writeJSON(s.w, status, payload)
		return
	}
	payload.Type = "done"
	data, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", data)
	_ = s.rc.Flush()
}

// DoneRaw ends an SSE stream with result, an operation's recorded result, as
// the data of its done event.
func (s *sseOpStream) DoneRaw(result json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	fields := map[string]json.RawMessage{}
	_ = json.Unmarshal(result, &fields)
	fields["type"] = json.RawMessage(`"done"`)
	data, _ := json.Marshal(fields)
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", data)
	_ = s.rc.Flush()
}

func (s *sseOpStream) Error(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if !s.sse {
		writeErr(s.w, err)
		return
	}
	data, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": err.Error(),
	})
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", data)
	_ = s.rc.Flush()
}

// runOp runs fn as an operation of kind and answers the request with it: its
// ID, its output and its result, as server-sent events or one JSON response.
// The request ending stops the answer, not the operation.
func (s *Server) runOp(w http.ResponseWriter, r *http.Request, kind, box string, status int, fn func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error)) {
	op, err := s.startOp(kind, box, func(ctx context.Context, out *rpc.Out) (any, error) { return fn(ctx, out) })
	if err != nil {
		writeErr(w, err)
		return
	}
	stream := newSSEOpStream(w, r)
	stream.Operation(op.info.ID)
	if !stream.follow(r.Context(), op) {
		return
	}
	res, err := op.outcome()
	if err != nil {
		stream.Error(err)
		return
	}
	done := res.(opDoneHTTPResponse)
	done.Operation = op.info.ID
	stream.Done(status, done)
}

func (s *Server) authorizeProject(w http.ResponseWriter, tok *api.APIToken, raw string) (string, bool) {
	id := strings.TrimSpace(raw)
	if tok.Project == "" {
		return id, true
	}
	resolved := s.resolveProjectRef(id)
	if !tok.AllowsProject(resolved) {
		writeJSONError(w, http.StatusForbidden, "forbidden")
		return "", false
	}
	return resolved, true
}

func (s *Server) httpProjects(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	res, err := s.projectList(r.Context(), nil, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	projects := res.([]api.Project)
	allBoxes, err := s.listBoxesForToken(r.Context(), tok)
	if err != nil {
		writeErr(w, err)
		return
	}

	out := make([]httpProjectSummary, 0, len(projects))
	for _, p := range projects {
		if !tok.AllowsProject(p.ID) {
			continue
		}
		summary := httpProjectSummary{
			ID:      p.ID,
			Slug:    p.Slug,
			Peaks:   p.Peaks,
			Profile: p.Profile,
		}
		if tmpls, err := s.store.templates(p.ID); err == nil {
			summary.VersionsCount = len(tmpls)
			if len(tmpls) > 0 {
				summary.LatestVersion = tmpls[0].Version
				summary.LatestCommit = tmpls[0].Commit
			}
		}
		if files, _, err := s.projectSecretFiles(p.ID); err == nil {
			summary.SecretsCount = len(files)
		}
		tboxID := templateBoxID(p)
		for _, b := range allBoxes {
			if b.Project != p.ID {
				continue
			}
			if b.ID == tboxID || b.Kind == api.BoxTemplate {
				summary.TemplateBox = b.ID
				summary.TemplateBoxState = b.State
			} else if b.Kind != api.BoxVersion {
				summary.ActiveBoxes++
			}
		}
		out = append(out, summary)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) httpProjectDetail(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "id query parameter is required")
		return
	}
	id, ok := s.authorizeProject(w, tok, id)
	if !ok {
		return
	}
	proj, err := s.store.project(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	tmpls, err := s.store.templates(proj.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if tmpls == nil {
		tmpls = []api.Template{}
	}
	files, digest, err := s.projectSecretFiles(proj.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	stripped := make([]guestproto.File, len(files))
	for i, f := range files {
		f.Data = nil
		stripped[i] = f
	}
	allBoxes, err := s.listBoxesForToken(r.Context(), tok)
	if err != nil {
		writeErr(w, err)
		return
	}
	tboxID := templateBoxID(proj)
	var tbox *api.Box
	active := []api.Box{}
	for i := range allBoxes {
		b := allBoxes[i]
		if b.Project != proj.ID {
			continue
		}
		if b.ID == tboxID || b.Kind == api.BoxTemplate {
			cp := b
			tbox = &cp
		} else if b.Kind != api.BoxVersion {
			active = append(active, b)
		}
	}
	writeJSON(w, http.StatusOK, httpProjectDetailResp{
		Project:       proj,
		Templates:     tmpls,
		TemplateBox:   tbox,
		SecretsFiles:  stripped,
		SecretsDigest: digest,
		ActiveBoxes:   active,
	})
}

func (s *Server) httpProjectCreate(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	req, err := decodeBody[projectCreateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	repoID, err := normalizeProjectRepo(req.Repo)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "register"
	}
	switch mode {
	case "register", "template_box", "build_snapshot":
	default:
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid mode %q: expected register, template_box, or build_snapshot", mode))
		return
	}
	if _, err := s.store.project(repoID); err == nil {
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("project %s already exists", repoID))
		return
	}
	if req.Profile = strings.TrimSpace(req.Profile); req.Profile != "" {
		if _, err := s.resolveProfile(req.Profile); err != nil {
			writeErr(w, err)
			return
		}
	}

	if mode == "register" {
		proj, err := s.addProjectWithProfile(repoID, req.Profile)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, opDoneHTTPResponse{Project: &proj})
		return
	}

	s.runOp(w, r, api.OpProjectCreate, "", http.StatusCreated, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		stdout, _ := out.Writers()
		proj, err := s.addProjectWithProfile(repoID, req.Profile)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		fmt.Fprintf(stdout, "==> Registered %s (slug %s)\n", proj.ID, proj.Slug)

		tplReq := projectTemplateHTTPRequest{
			ID:     proj.ID,
			Ref:    req.Ref,
			VCPUs:  req.VCPUs,
			MemMiB: req.MemMiB,
			DiskGB: req.DiskGB,
			Image:  req.Image,
		}

		if mode == "template_box" {
			tp, err := s.baseWebTemplateParams(proj, tplReq, nil)
			if err != nil {
				return opDoneHTTPResponse{}, err
			}
			raw, _ := json.Marshal(tp)
			res, err := s.templateBox(ctx, raw, out)
			if err != nil {
				return opDoneHTTPResponse{}, err
			}
			b := res.(api.Box)
			done := opDoneHTTPResponse{Project: &proj, Box: &b}
			s.startSetupAgent(ctx, proj, b.ID, &done)
			return done, nil
		}

		// mode == "build_snapshot": clone via template box, inspect .hutch/ recipe at remote HEAD, build & snapshot v1.
		tp, err := s.resolveWebTemplateParams(ctx, proj, tplReq, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		raw, _ := json.Marshal(tp)
		tmpl, err := s.templateSnapshot(ctx, raw, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		t := tmpl.(api.Template)
		return opDoneHTTPResponse{Project: &proj, Template: &t}, nil
	})
}

type projectDeleteHTTPRequest struct {
	ID string `json:"id"`
}

type projectDeletedHTTPResponse struct {
	Deleted string `json:"deleted"`
}

func (s *Server) httpProjectDelete(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		body, err := decodeBody[projectDeleteHTTPRequest](r, true)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		id = strings.TrimSpace(body.ID)
	}
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "project id is required")
		return
	}
	raw, _ := json.Marshal(api.ProjectParams{Project: id})
	if _, err := s.projectRm(r.Context(), raw, nil); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, projectDeletedHTTPResponse{Deleted: id})
}

func (s *Server) httpProjectTemplateBox(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[projectTemplateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	id, ok := s.authorizeProject(w, tok, req.ID)
	if !ok {
		return
	}
	proj, err := s.store.project(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.runOp(w, r, api.OpTemplateBox, templateBoxID(proj), http.StatusOK, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		tp, err := s.baseWebTemplateParams(proj, req, nil)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		_, notThere := s.store.box(templateBoxID(proj))
		raw, _ := json.Marshal(tp)
		res, err := s.templateBox(ctx, raw, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		b := res.(api.Box)
		if b.State != api.BoxRunning {
			if _, err := s.awake(ctx, b.ID); err != nil {
				return opDoneHTTPResponse{}, err
			}
			if refreshed, err := s.store.box(b.ID); err == nil {
				b = refreshed
			}
		}
		done := opDoneHTTPResponse{Box: &b}
		if notThere != nil { // a box that was already there keeps its work: no new agent
			s.startSetupAgent(ctx, proj, b.ID, &done)
		}
		return done, nil
	})
}

// startSetupAgent writes the setup prompt into a template box that was just
// booted and starts the default agent on it, as hutch init leaves it to the user
// to do in their checkout. A failure is reported in done, not fatal: the box is usable.
func (s *Server) startSetupAgent(ctx context.Context, proj api.Project, box string, done *opDoneHTTPResponse) {
	prompt, err := setupprompt.Render(proj.Slug, true)
	if err == nil {
		_, _, err = s.writeBoxFile(ctx, box, setupprompt.Path, prompt)
	}
	if err == nil {
		var th api.Thread
		if th, err = s.startCreatedThread(ctx, box, createThreadOpts{Prompt: prompt}); err == nil {
			done.Thread = &th
		}
	}
	if err != nil {
		done.ThreadError = err.Error()
	}
}

func (s *Server) httpProjectTemplateBuild(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[projectTemplateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	id, ok := s.authorizeProject(w, tok, req.ID)
	if !ok {
		return
	}
	proj, err := s.store.project(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.runOp(w, r, api.OpTemplateBuild, templateBoxID(proj), http.StatusOK, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		tp, err := s.resolveWebTemplateParams(ctx, proj, req, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		raw, _ := json.Marshal(tp)
		res, err := s.templateBuild(ctx, raw, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		b := res.(api.Box)
		return opDoneHTTPResponse{Box: &b, Commit: tp.Commit}, nil
	})
}

func (s *Server) httpProjectTemplateSnapshot(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[projectTemplateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	id, ok := s.authorizeProject(w, tok, req.ID)
	if !ok {
		return
	}
	proj, err := s.store.project(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.runOp(w, r, api.OpTemplateSnapshot, templateBoxID(proj), http.StatusOK, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		tp, err := s.resolveWebTemplateParams(ctx, proj, req, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		raw, _ := json.Marshal(tp)
		res, err := s.templateSnapshot(ctx, raw, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		t := res.(api.Template)
		return opDoneHTTPResponse{Template: &t}, nil
	})
}

func (s *Server) httpRemoveTemplateVersion(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	if len(tok.Boxes) > 0 {
		writeJSONError(w, http.StatusForbidden, templateRemovalBoxScopeError)
		return
	}
	query := r.URL.Query()
	project := strings.TrimSpace(query.Get("project"))
	if project == "" {
		writeJSONError(w, http.StatusBadRequest, "project query parameter is required")
		return
	}
	project, ok := s.authorizeProject(w, tok, project)
	if !ok {
		return
	}
	version, err := strconv.Atoi(strings.TrimPrefix(r.PathValue("version"), "v"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "version must be a positive number, like v2")
		return
	}
	var force bool
	if query.Has("force") {
		force, err = strconv.ParseBool(query.Get("force"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "force must be a boolean")
			return
		}
	}
	if err := s.removeTemplateVersion(r.Context(), api.TemplateRmParams{Project: project, Version: version, Force: force}); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deletedHTTPResponse{Deleted: true})
}

func (s *Server) httpProjectDoctor(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[projectTemplateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	id, ok := s.authorizeProject(w, tok, req.ID)
	if !ok {
		return
	}
	proj, err := s.store.project(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.runOp(w, r, api.OpTemplateDoctor, templateBoxID(proj), http.StatusOK, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		tp, err := s.resolveWebTemplateParams(ctx, proj, req, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		raw, _ := json.Marshal(tp)
		res, err := s.doctorTemplate(ctx, raw, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		checks := res.(api.DoctorResult)
		return opDoneHTTPResponse{Checks: &checks, Commit: tp.Commit}, nil
	})
}

func (s *Server) httpProjectSecretsGet(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "id query parameter is required")
		return
	}
	id, ok := s.authorizeProject(w, tok, id)
	if !ok {
		return
	}
	if _, err := s.store.project(id); err != nil {
		writeErr(w, err)
		return
	}
	raw, _ := json.Marshal(api.ProjectParams{Project: id})
	res, err := s.secretsGet(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	sec := res.(api.Secrets)
	if sec.Files == nil {
		sec.Files = []guestproto.File{}
	}
	writeJSON(w, http.StatusOK, sec)
}

func decodeSecretFilePayload(req projectSecretFileHTTPRequest) (guestproto.File, error) {
	cleanPath, err := validateSecretPath(req.Path)
	if err != nil {
		return guestproto.File{}, err
	}
	var data []byte
	if req.DataBase64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(req.DataBase64)
		if err != nil {
			return guestproto.File{}, fmt.Errorf("invalid data_base64: %w", err)
		}
		data = decoded
	} else {
		data = []byte(req.Text)
	}
	mode := req.Mode
	if mode == 0 {
		mode = 0o600
	}
	return guestproto.File{
		Path: cleanPath,
		Mode: mode,
		Data: data,
	}, nil
}

func (s *Server) httpProjectSecretsPut(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[projectSecretsPutHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	id := strings.TrimSpace(req.Project)
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "project is required")
		return
	}
	id, ok := s.authorizeProject(w, tok, id)
	if !ok {
		return
	}
	files := make([]guestproto.File, 0, len(req.Files))
	for _, f := range req.Files {
		gf, err := decodeSecretFilePayload(f)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		files = append(files, gf)
	}
	raw, _ := json.Marshal(api.Secrets{Project: id, Files: files})
	res, err := s.secretsPut(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) httpProjectSecretUpsert(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[projectSecretFileHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	id := strings.TrimSpace(req.Project)
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "project is required")
		return
	}
	id, ok := s.authorizeProject(w, tok, id)
	if !ok {
		return
	}
	if _, err := s.store.project(id); err != nil {
		writeErr(w, err)
		return
	}
	gf, err := decodeSecretFilePayload(req)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	existing, _, err := s.projectSecretFiles(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	updated := make([]guestproto.File, 0, len(existing)+1)
	replaced := false
	for _, f := range existing {
		if f.Path == gf.Path {
			updated = append(updated, gf)
			replaced = true
		} else {
			updated = append(updated, f)
		}
	}
	if !replaced {
		updated = append(updated, gf)
	}
	raw, _ := json.Marshal(api.Secrets{Project: id, Files: updated})
	res, err := s.secretsPut(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	sec := res.(api.Secrets)
	stripped := make([]guestproto.File, len(updated))
	for i, f := range updated {
		f.Data = nil
		stripped[i] = f
	}
	sec.Files = stripped
	writeJSON(w, http.StatusOK, sec)
}

func (s *Server) httpProjectSecretDelete(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	rawPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if id == "" || rawPath == "" {
		writeJSONError(w, http.StatusBadRequest, "id and path query parameters are required")
		return
	}
	id, ok := s.authorizeProject(w, tok, id)
	if !ok {
		return
	}
	if _, err := s.store.project(id); err != nil {
		writeErr(w, err)
		return
	}
	cleanPath, err := validateSecretPath(rawPath)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	existing, _, err := s.projectSecretFiles(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	kept := make([]guestproto.File, 0, len(existing))
	found := false
	for _, f := range existing {
		if f.Path == cleanPath {
			found = true
			continue
		}
		kept = append(kept, f)
	}
	if !found {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("no secret %q in project %s", cleanPath, id))
		return
	}
	raw, _ := json.Marshal(api.Secrets{Project: id, Files: kept})
	res, err := s.secretsPut(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	sec := res.(api.Secrets)
	stripped := make([]guestproto.File, len(kept))
	for i, f := range kept {
		f.Data = nil
		stripped[i] = f
	}
	sec.Files = stripped
	writeJSON(w, http.StatusOK, sec)
}

// baseWebTemplateParams constructs TemplateParams from server settings, an
// optional project .hutch/hutch.toml file, and explicit request overrides.
func (s *Server) baseWebTemplateParams(proj api.Project, req projectTemplateHTTPRequest, projectTOML []byte) (api.TemplateParams, error) {
	s.mu.Lock()
	local := s.local
	s.mu.Unlock()

	var docs []*config.Doc
	for name, layer := range configLayers {
		d, err := s.store.config(name)
		if err != nil {
			return api.TemplateParams{}, err
		}
		doc, err := config.Parse(layer, name+" config", []byte(d.Content))
		if err != nil {
			return api.TemplateParams{}, err
		}
		if name == "machine" && local != "" {
			if d, err = s.store.config(machineDoc(local)); err != nil {
				return api.TemplateParams{}, err
			}
			own, err := config.Parse(layer, "its own machine config", []byte(d.Content))
			if err != nil {
				return api.TemplateParams{}, err
			}
			doc = config.Overlay(doc, own)
		}
		docs = append(docs, doc)
	}
	if len(projectTOML) > 0 {
		pdoc, err := config.Parse(config.Project, ".hutch/hutch.toml", projectTOML)
		if err != nil {
			return api.TemplateParams{}, err
		}
		docs = append(docs, pdoc)
	}
	cfg := config.New(docs...)
	if err := cfg.Unsupported(); err != nil {
		return api.TemplateParams{}, err
	}

	p := api.TemplateParams{
		Project:      proj.ID,
		CloneURL:     "https://" + proj.ID + ".git",
		Image:        cfg.String("image"),
		VCPUs:        int(cfg.Int("size.cpu")),
		MemMiB:       int(cfg.Size("size.memory") >> 20),
		DiskBytes:    cfg.Size("disk.size"),
		Idle:         api.Idle{Timeout: cfg.Duration("idle_timeout"), CPUThreshold: cfg.Percent("idle.cpu_threshold")},
		Credentials:  cfg.List("credentials"),
		Allow:        cfg.List("network.allow"),
		Egress:       keys.EgressMode(cfg.String("network.egress")),
		Domains:      cfg.List("network.domains"),
		BuildTimeout: cfg.Duration("template.build_timeout"),
		QuietTimeout: cfg.Duration("template.quiet_timeout"),
	}
	if req.VCPUs > 0 {
		p.VCPUs = req.VCPUs
	}
	if req.MemMiB > 0 {
		p.MemMiB = req.MemMiB
	}
	if req.DiskGB > 0 {
		p.DiskBytes = int64(req.DiskGB) << 30
	}
	if strings.TrimSpace(req.Image) != "" {
		p.Image = strings.TrimSpace(req.Image)
	}
	return p, nil
}

// resolveWebTemplateParams ensures the project's template box has the remote
// repo cloned, fetches origin, resolves the target pushed commit, extracts any
// .hutch/ recipe files at that commit, and merges .hutch/hutch.toml.
func (s *Server) resolveWebTemplateParams(ctx context.Context, proj api.Project, req projectTemplateHTTPRequest, out *rpc.Out) (api.TemplateParams, error) {
	stdout, stderr := out.Writers()
	base, err := s.baseWebTemplateParams(proj, req, nil)
	if err != nil {
		return api.TemplateParams{}, err
	}

	id := templateBoxID(proj)
	if _, err := s.store.box(id); err != nil {
		raw, _ := json.Marshal(base)
		if _, err := s.templateBox(ctx, raw, out); err != nil {
			return api.TemplateParams{}, err
		}
	}
	w, err := s.awake(ctx, id)
	if err != nil {
		return api.TemplateParams{}, err
	}

	step(stdout, "fetch origin")
	if err := s.run(ctx, w, id, api.ExecParams{Dir: workspace, Argv: []string{"git", "fetch", "-q", "origin"}}, stdout, stderr); err != nil {
		return api.TemplateParams{}, fmt.Errorf("git fetch origin: %w", err)
	}

	ref := strings.TrimSpace(req.Ref)
	commit, err := s.resolveRemoteCommitInBox(ctx, w, id, ref)
	if err != nil {
		return api.TemplateParams{}, err
	}
	fmt.Fprintf(stdout, "Resolved commit %.12s\n", commit)

	recipe, err := s.readRecipeInBox(ctx, w, id, commit)
	if err != nil {
		return api.TemplateParams{}, err
	}
	tp, err := s.baseWebTemplateParams(proj, req, recipe["hutch.toml"])
	if err != nil {
		return api.TemplateParams{}, err
	}
	tp.Commit = commit
	tp.Recipe = recipe
	return tp, nil
}

func (s *Server) execCaptureInBox(ctx context.Context, w *workerConn, id string, argv []string) (string, string, int, error) {
	var stdout, stderr bytes.Buffer
	code, err := rpc.Exec(ctx, w.sess, api.BoxExec, api.ExecParams{Dir: workspace, ID: id, Argv: argv}, &stdout, &stderr)
	return stdout.String(), stderr.String(), code, err
}

func (s *Server) resolveRemoteCommitInBox(ctx context.Context, w *workerConn, id, ref string) (string, error) {
	var script string
	var args []string
	switch strings.ToLower(ref) {
	case "", "remote":
		script = `
if c=$(git rev-parse --verify -q refs/remotes/origin/HEAD^{commit} 2>/dev/null); then
  echo "$c"
elif c=$(git rev-parse --verify -q refs/remotes/origin/main^{commit} 2>/dev/null); then
  echo "$c"
elif c=$(git rev-parse --verify -q refs/remotes/origin/master^{commit} 2>/dev/null); then
  echo "$c"
else
  git rev-parse --verify HEAD^{commit}
fi`
		args = []string{"sh", "-c", script}
	case "head":
		script = `
c=$(git rev-parse --verify HEAD^{commit}) || exit 1
if [ -z "$(git branch -r --contains "$c")" ]; then
  echo "HEAD ($c) is not pushed to origin; push it first from the template box" >&2
  exit 3
fi
echo "$c"`
		args = []string{"sh", "-c", script}
	default:
		script = `
ref=$1
if c=$(git rev-parse --verify -q "refs/remotes/origin/${ref}^{commit}" 2>/dev/null); then
  echo "$c"
elif c=$(git rev-parse --verify -q "${ref}^{commit}" 2>/dev/null); then
  if [ -z "$(git branch -r --contains "$c")" ]; then
    echo "ref $ref ($c) is not on origin; push it first" >&2
    exit 3
  fi
  echo "$c"
else
  echo "could not resolve ref $ref" >&2
  exit 2
fi`
		args = []string{"sh", "-c", script, "_", ref}
	}

	out, errOut, code, err := s.execCaptureInBox(ctx, w, id, args)
	if err != nil {
		return "", err
	}
	if code != 0 {
		msg := strings.TrimSpace(errOut)
		if msg == "" {
			msg = fmt.Sprintf("resolve commit exited %d", code)
		}
		return "", errors.New(msg)
	}
	commit := strings.TrimSpace(out)
	if commit == "" {
		return "", errors.New("could not resolve a commit to build")
	}
	return commit, nil
}

func (s *Server) readRecipeInBox(ctx context.Context, w *workerConn, id, commit string) (map[string][]byte, error) {
	listOut, errOut, code, err := s.execCaptureInBox(ctx, w, id, []string{"git", "ls-tree", "-r", "--name-only", commit, "--", ".hutch"})
	if err != nil {
		return nil, err
	}
	if code != 0 {
		msg := strings.TrimSpace(errOut)
		if msg == "" {
			msg = fmt.Sprintf("git ls-tree exited %d", code)
		}
		return nil, errors.New(msg)
	}
	recipe := map[string][]byte{}
	total := 0
	for _, p := range strings.Split(strings.TrimSpace(listOut), "\n") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		var fileBuf, errBuf bytes.Buffer
		c, err := rpc.Exec(ctx, w.sess, api.BoxExec, api.ExecParams{
			ID:   id,
			Dir:  workspace,
			Argv: []string{"git", "show", commit + ":" + p},
		}, &fileBuf, &errBuf)
		if err != nil {
			return nil, fmt.Errorf("git show %s: %w", p, err)
		}
		if c != 0 {
			return nil, fmt.Errorf("git show %s: %s", p, strings.TrimSpace(errBuf.String()))
		}
		total += fileBuf.Len()
		if total > maxWebRecipeBytes {
			return nil, fmt.Errorf(".hutch/ is over %d MB; keep large files out of it", maxWebRecipeBytes>>20)
		}
		recipe[strings.TrimPrefix(p, ".hutch/")] = fileBuf.Bytes()
	}
	return recipe, nil
}

// githubToken is the GitHub token of a credential profile's gh login (its
// OAuth login or API key), or "" when it has none. There's no falling back to
// another profile's: hutchd acts on GitHub as the profile it acts for.
func (s *Server) githubToken(profile string) string {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	for _, read := range []func(string, string) ([]keys.Secret, error){s.authSecrets, s.loginSecrets} {
		if secs, err := read(profile, "gh"); err == nil {
			for _, sec := range secs {
				if tok := strings.TrimSpace(sec.Real); tok != "" {
					return tok
				}
			}
		}
	}
	return ""
}

func (s *Server) httpProjectRepos(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	prof, err := s.resolveProfile(r.URL.Query().Get("profile"))
	if err != nil {
		writeErr(w, err)
		return
	}
	token := s.githubToken(prof)
	if token == "" {
		writeJSON(w, http.StatusOK, httpGitReposResp{
			Connected: false,
			Repos:     []httpGitRepo{},
		})
		return
	}

	existing := map[string]bool{}
	if ids, err := s.store.projects(); err == nil {
		for _, id := range ids {
			existing[strings.ToLower(id)] = true
		}
	}

	qFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()

	client := &http.Client{Timeout: 10 * time.Second}
	var rawRepos []struct {
		FullName      string `json:"full_name"`
		Name          string `json:"name"`
		Private       bool   `json:"private"`
		Description   string `json:"description"`
		DefaultBranch string `json:"default_branch"`
		Language      string `json:"language"`
		PushedAt      string `json:"pushed_at"`
		Owner         struct {
			Login string `json:"login"`
		} `json:"owner"`
	}

	base := strings.TrimRight(githubAPIBase, "/")
	for page := 1; page <= 2; page++ {
		u := fmt.Sprintf("%s/user/repos?sort=pushed&direction=desc&per_page=100&affiliation=owner,collaborator,organization_member&page=%d", base, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			writeJSON(w, http.StatusOK, httpGitReposResp{Connected: true, Repos: []httpGitRepo{}, Error: err.Error()})
			return
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "hutchd")

		resp, err := client.Do(req)
		if err != nil {
			writeJSON(w, http.StatusOK, httpGitReposResp{Connected: true, Repos: []httpGitRepo{}, Error: fmt.Sprintf("GitHub API unreachable: %v", err)})
			return
		}
		if resp.StatusCode != http.StatusOK {
			var errBody struct {
				Message string `json:"message"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&errBody)
			resp.Body.Close()
			msg := errBody.Message
			if msg == "" {
				msg = resp.Status
			}
			writeJSON(w, http.StatusOK, httpGitReposResp{
				Connected: resp.StatusCode != http.StatusUnauthorized,
				Repos:     []httpGitRepo{},
				Error:     fmt.Sprintf("GitHub API: %s", msg),
			})
			return
		}
		var pageRepos []struct {
			FullName      string `json:"full_name"`
			Name          string `json:"name"`
			Private       bool   `json:"private"`
			Description   string `json:"description"`
			DefaultBranch string `json:"default_branch"`
			Language      string `json:"language"`
			PushedAt      string `json:"pushed_at"`
			Owner         struct {
				Login string `json:"login"`
			} `json:"owner"`
		}
		err = json.NewDecoder(resp.Body).Decode(&pageRepos)
		resp.Body.Close()
		if err != nil {
			writeJSON(w, http.StatusOK, httpGitReposResp{Connected: true, Repos: []httpGitRepo{}, Error: fmt.Sprintf("decode GitHub repos: %v", err)})
			return
		}
		rawRepos = append(rawRepos, pageRepos...)
		if len(pageRepos) < 100 {
			break
		}
	}

	out := make([]httpGitRepo, 0, len(rawRepos))
	for _, rr := range rawRepos {
		if rr.FullName == "" {
			continue
		}
		if qFilter != "" && !strings.Contains(strings.ToLower(rr.FullName), qFilter) && !strings.Contains(strings.ToLower(rr.Description), qFilter) {
			continue
		}
		id := "github.com/" + rr.FullName
		out = append(out, httpGitRepo{
			ID:            id,
			FullName:      rr.FullName,
			Name:          rr.Name,
			Owner:         rr.Owner.Login,
			Private:       rr.Private,
			Description:   rr.Description,
			DefaultBranch: rr.DefaultBranch,
			Language:      rr.Language,
			PushedAt:      rr.PushedAt,
			Registered:    existing[strings.ToLower(id)],
		})
	}
	writeJSON(w, http.StatusOK, httpGitReposResp{
		Connected: true,
		Repos:     out,
	})
}
