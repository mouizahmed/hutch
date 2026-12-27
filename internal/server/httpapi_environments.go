package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/setupprompt"
)

const templateBoxScopeError = "forbidden: removing or choosing a template version requires a token without a box allowlist"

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
	Account       string `json:"account" doc:"The GitHub account that lists it"`
	CanPush       bool   `json:"can_push" doc:"Whether that account can push to it, not only read it"`
	// UsedBy is the environments that check it out, at any path.
	UsedBy []string `json:"used_by,omitempty" doc:"Slugs of the environments that have this repository, at any path"`
}

type httpGitReposResp struct {
	Connected bool          `json:"connected"`
	Repos     []httpGitRepo `json:"repos"`
	Error     string        `json:"error,omitempty" doc:"Accounts whose repositories couldn't be listed, and why"`
}

type httpEnvironmentSummary struct {
	ID               string                `json:"id"`
	Slug             string                `json:"slug"`
	Name             string                `json:"name"`
	Repos            []api.EnvironmentRepo `json:"repos"`
	ConfigVersion    int                   `json:"config_version"`
	TemplateStale    bool                  `json:"template_stale,omitempty"`
	OutdatedBoxes    int                   `json:"outdated_boxes,omitempty" doc:"Boxes set up with older config"`
	Isolated         bool                  `json:"isolated,omitempty"`
	Peaks            *api.Peaks            `json:"peaks,omitempty"`
	VersionInUse     int                   `json:"version_in_use" doc:"The template version new boxes start from, 0 before one is published"`
	CommitInUse      string                `json:"commit_in_use,omitempty"`
	VersionsCount    int                   `json:"versions_count"`
	TemplateBox      string                `json:"template_box,omitempty"`
	TemplateBoxState api.BoxState          `json:"template_box_state,omitempty"`
	SecretsCount     int                   `json:"secrets_count"`
	ActiveBoxes      int                   `json:"active_boxes"`
	Profile          string                `json:"profile,omitempty"`
	BoxProfile       string                `json:"box_profile"`
	ProfileFrom      api.ProfileSource     `json:"profile_from"`
	GitHub           string                `json:"github,omitempty"`
}

type httpEnvironmentDetailResp struct {
	Environment   api.Environment   `json:"environment"`
	Templates     []api.Template    `json:"templates"`
	RecipeDigest  string            `json:"recipe_digest,omitempty" doc:"Of the current recipe, to compare with a template version's"`
	TemplateBox   *api.Box          `json:"template_box,omitempty"`
	SecretsFiles  []guestproto.File `json:"secrets_files"`
	SecretsDigest string            `json:"secrets_digest,omitempty"`
	ActiveBoxes   []api.Box         `json:"active_boxes"`
	TemplateStale bool              `json:"template_stale" doc:"The config changed since the template version in use was built"`
	VersionInUse  int               `json:"version_in_use" doc:"The template version new boxes start from, 0 before one is published"`
	StaleReasons  []string          `json:"stale_reasons,omitempty" doc:"What changed since: repos, recipe, secrets, settings"`
	OutdatedBoxes []string          `json:"outdated_boxes,omitempty" doc:"Boxes set up with older config"`
}

type environmentCreateHTTPRequest struct {
	Name     string                `json:"name,omitempty" doc:"Display name; the slug without one"`
	Slug     string                `json:"slug,omitempty" doc:"URL-safe handle that names its boxes; made from the name or repository without one"`
	Repos    []api.EnvironmentRepo `json:"repos,omitempty" doc:"Its repositories. A single one may leave path out, which is /workspace itself"`
	Recipe   map[string]string     `json:"recipe,omitempty" doc:"Its recipe files, path to content"`
	Refs     map[string]string     `json:"refs,omitempty" doc:"The ref to build of each repository, by path"`
	Isolated bool                  `json:"isolated,omitempty"`
	Mode     string                `json:"mode,omitempty"` // "register" (default), "template_box", "publish"
	Ref      string                `json:"ref,omitempty"`  // "", "remote", "head", or git ref/branch/SHA
	VCPUs    int                   `json:"vcpus,omitempty"`
	MemMiB   int                   `json:"mem_mib,omitempty"`
	DiskGB   int                   `json:"disk_gb,omitempty"`
	Image    string                `json:"image,omitempty"`
	// Profile is the credential profile the environment's boxes take.
	Profile string `json:"profile,omitempty" doc:"Credential profile the environment's boxes and template builds take; empty is the default profile"`
	// GitHub is the account its boxes use.
	GitHub string `json:"github,omitempty" doc:"Username of the GitHub account its boxes and template builds use; empty is the main one. One that can't see every repository is refused, and github_note says when it can't push to one"`
}

// environmentUpdateHTTPRequest changes the fields it has.
type environmentUpdateHTTPRequest struct {
	Name     *string `json:"name,omitempty"`
	Slug     *string `json:"slug,omitempty" doc:"Refused while the environment has boxes or snapshots, which are named after it"`
	Isolated *bool   `json:"isolated,omitempty"`
	Profile  *string `json:"profile,omitempty" doc:"Credential profile its boxes take; empty is the default profile"`
	GitHub   *string `json:"github,omitempty" doc:"Username of the GitHub account its boxes use, one that can see its repository; empty is none. Running boxes switch at once, sleeping ones when they wake"`
}

type environmentTemplateHTTPRequest struct {
	Ref    string            `json:"ref,omitempty" doc:"The ref of the repository at .; refs[\".\"] wins over it"`
	Refs   map[string]string `json:"refs,omitempty" doc:"The ref to use for each repository, by path; one without takes its environment ref, else its default branch"`
	VCPUs  int               `json:"vcpus,omitempty"`
	MemMiB int               `json:"mem_mib,omitempty"`
	DiskGB int               `json:"disk_gb,omitempty"`
	Image  string            `json:"image,omitempty"`
}

type environmentDoctorHTTPRequest struct {
	environmentTemplateHTTPRequest
	Twice bool `json:"twice,omitempty" doc:"Build it twice and compare the two, to find what isn't pinned"`
}

type environmentSecretFileHTTPRequest struct {
	Path       string `json:"path"`
	Mode       uint32 `json:"mode,omitempty"`
	Text       string `json:"text,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
}

type environmentSecretsPutHTTPRequest struct {
	Files []environmentSecretFileHTTPRequest `json:"files"`
}

// normalizeRepo is the host/owner/repo of a Git remote, given as a URL or already so.
func normalizeRepo(raw string) (string, error) {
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
	return op.follow(ctx, func(c opChunk) error {
		s.emitLog(c)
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
	data, _ := json.Marshal(map[string]any{"type": "operation", "id": id, "at": time.Now().UTC()})
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", data)
	_ = s.rc.Flush()
}

func (s *sseOpStream) emitLog(c opChunk) {
	if len(c.Data) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sse {
		_, _ = s.buf.Write(c.Data)
		return
	}
	if s.closed {
		return
	}
	stream := "stdout"
	if c.Stderr {
		stream = "stderr"
	}
	data, _ := json.Marshal(map[string]any{
		"type":   "log",
		"stream": stream,
		"text":   string(c.Data),
		"at":     c.At,
	})
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", data)
	_ = s.rc.Flush()
}

// opDoneHTTPResponse is what a long operation (resize, move, an environment's
// setup) ends with: the JSON response, or the data of the last server-sent
// event, with type done. Output is what it printed, in a JSON response only;
// over SSE that came as log events.
type opDoneHTTPResponse struct {
	Type        string             `json:"type,omitempty" doc:"done, over SSE"`
	Box         *api.Box           `json:"box,omitempty"`
	Environment *api.Environment   `json:"environment,omitempty"`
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

// startOnly marks a request to be answered with its operation's ID, not followed.
type startOnly struct{}

// runOp runs fn as an operation of kind and answers the request with it: its
// ID, its output and its result, as server-sent events or one JSON response.
// The request ending stops the answer, not the operation. known is what a
// startOnly answer has beside the ID.
func (s *Server) runOp(w http.ResponseWriter, r *http.Request, kind, box string, status int, fn func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error), known ...opDoneHTTPResponse) {
	op, err := s.startOp(kind, box, func(ctx context.Context, out *rpc.Out) (any, error) {
		return fn(keepLoginLimit(ctx, r.Context()), out)
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	if r.Context().Value(startOnly{}) != nil {
		var started opDoneHTTPResponse
		if len(known) > 0 {
			started = known[0]
		}
		started.Operation = op.info.ID
		writeJSON(w, http.StatusAccepted, started)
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

func (s *Server) authorizeEnvironment(w http.ResponseWriter, tok *api.APIToken, raw string) (string, bool) {
	id, err := s.resolveEnvironmentRef(raw)
	if tok.Environment != "" && (err != nil || !tok.AllowsEnvironment(id)) {
		writeJSONError(w, http.StatusForbidden, "forbidden")
		return "", false
	}
	if err != nil {
		writeErr(w, err)
		return "", false
	}
	return id, true
}

func (s *Server) httpEnvironments(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	out, err := s.environmentSummaries(r.Context(), tok)
	writeResult(w, http.StatusOK, out, err)
}

// environmentSummaries is the environments tok may reach.
func (s *Server) environmentSummaries(ctx context.Context, tok *api.APIToken) ([]httpEnvironmentSummary, error) {
	res, err := s.environmentList(ctx, nil, nil)
	if err != nil {
		return nil, err
	}
	environments := res.([]api.Environment)
	allBoxes, err := s.listBoxesForToken(ctx, tok)
	if err != nil {
		return nil, err
	}

	out := make([]httpEnvironmentSummary, 0, len(environments))
	for _, p := range environments {
		if !tok.AllowsEnvironment(p.ID) {
			continue
		}
		summary := httpEnvironmentSummary{
			ID:            p.ID,
			Slug:          p.Slug,
			Name:          p.Name,
			Repos:         p.Repos,
			ConfigVersion: p.ConfigVersion,
			Isolated:      p.Isolated,
			Peaks:         p.Peaks,
			Profile:       p.Profile,
			BoxProfile:    p.BoxProfile,
			ProfileFrom:   p.ProfileFrom,
			GitHub:        p.GitHub,
		}
		if tmpls, err := s.store.templates(p.ID); err == nil {
			summary.VersionsCount = len(tmpls)
			if v := versionInUse(tmpls); v.Version > 0 {
				summary.VersionInUse = v.Version
				summary.CommitInUse = v.RootCommit()
				summary.TemplateStale = templateStale(p, v)
			}
		}
		if files, _, err := s.environmentSecretFiles(p.ID); err == nil {
			summary.SecretsCount = len(files)
		}
		template, boxes, outdated := environmentBoxes(p, allBoxes)
		if template != nil {
			summary.TemplateBox, summary.TemplateBoxState = template.ID, template.State
		}
		summary.ActiveBoxes, summary.OutdatedBoxes = len(boxes), len(outdated)
		out = append(out, summary)
	}
	return out, nil
}

// environmentBoxes sorts out e's boxes in all: its template box, nil without
// one, those to work in, and the IDs of the ones set up with older config.
func environmentBoxes(e api.Environment, all []api.Box) (template *api.Box, work []api.Box, outdated []string) {
	work = []api.Box{}
	for _, b := range all {
		switch {
		case workBox(e, b):
			work = append(work, b)
			if outdatedBox(e, b) {
				outdated = append(outdated, b.ID)
			}
		case b.Environment == e.ID && b.Kind == api.BoxTemplate:
			template = &b
		}
	}
	return template, work, outdated
}

// templateStale says e's config changed since v, its version in use, was built.
func templateStale(e api.Environment, v api.Template) bool {
	return v.Version > 0 && e.ConfigVersion > v.ConfigVersion
}

// withoutData is files without what's in them.
func withoutData(files []guestproto.File) []guestproto.File {
	out := make([]guestproto.File, len(files))
	for i, f := range files {
		f.Data = nil
		out[i] = f
	}
	return out
}

// pathEnvironment is the environment of a /v1/environments/{id} request the
// token may reach; without one it has answered.
func (s *Server) pathEnvironment(w http.ResponseWriter, r *http.Request, tok *api.APIToken) (api.Environment, bool) {
	id, ok := s.authorizeEnvironment(w, tok, r.PathValue("id"))
	if !ok {
		return api.Environment{}, false
	}
	e, err := s.store.environment(id)
	if err != nil {
		writeErr(w, err)
		return api.Environment{}, false
	}
	return e, true
}

func (s *Server) httpEnvironmentDetail(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	id, ok := s.authorizeEnvironment(w, tok, r.PathValue("id"))
	if !ok {
		return
	}
	out, err := s.environmentDetail(r.Context(), tok, id)
	writeResult(w, http.StatusOK, out, err)
}

// environmentDetail is environment id as tok sees it.
func (s *Server) environmentDetail(ctx context.Context, tok *api.APIToken, id string) (httpEnvironmentDetailResp, error) {
	var none httpEnvironmentDetailResp
	environment, err := s.environment(id)
	if err != nil {
		return none, err
	}
	tmpls, err := s.store.templates(environment.ID)
	if err != nil {
		return none, err
	}
	if tmpls == nil {
		tmpls = []api.Template{}
	}
	files, digest, err := s.environmentSecretFiles(environment.ID)
	if err != nil {
		return none, err
	}
	allBoxes, err := s.listBoxesForToken(ctx, tok)
	if err != nil {
		return none, err
	}
	template, active, outdated := environmentBoxes(environment, allBoxes)
	var stale []string
	rec, err := s.store.recipe(environment.ID, 0)
	if err != nil {
		return none, err
	}
	current := versionInUse(tmpls)
	if templateStale(environment, current) {
		changed, err := s.store.configChangedFor(environment.ID, current)
		if err != nil {
			return none, err
		}
		stale = changedSince(changed, current.ConfigVersion)
	}
	return httpEnvironmentDetailResp{
		Environment:   environment,
		Templates:     tmpls,
		TemplateBox:   template,
		SecretsFiles:  withoutData(files),
		SecretsDigest: digest,
		ActiveBoxes:   active,
		TemplateStale: templateStale(environment, current),
		VersionInUse:  current.Version,
		RecipeDigest:  rec.digest,
		StaleReasons:  stale,
		OutdatedBoxes: outdated,
	}, nil
}

func (s *Server) httpEnvironmentCreate(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	req, err := decodeBody[environmentCreateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	create, err := s.planEnvironment(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	environment, err := create.register(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	if create.setUp == nil {
		writeJSON(w, http.StatusCreated, opDoneHTTPResponse{Environment: &environment})
		return
	}
	s.runOp(w, r, api.OpEnvironmentCreate, templateBoxID(environment), http.StatusCreated, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		stdout, _ := out.Writers()
		fmt.Fprintf(stdout, "==> Registered %s (%s)\n", environment.Slug, environment.ID)
		if environment.GitHubNote != "" {
			fmt.Fprintln(stdout, environment.Slug, environment.GitHubNote)
		}
		return create.setUp(ctx, environment, out)
	}, opDoneHTTPResponse{Environment: &environment})
}

// environmentCreation is a checked request for a new environment: register makes
// it, and setUp, unless its mode is only that, builds what it was asked to.
type environmentCreation struct {
	register func(context.Context) (api.Environment, error)
	setUp    func(context.Context, api.Environment, *rpc.Out) (opDoneHTTPResponse, error)
}

// planEnvironment checks everything req asks for before anything is made.
func (s *Server) planEnvironment(ctx context.Context, req environmentCreateHTTPRequest) (environmentCreation, error) {
	var none environmentCreation
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "register"
	}
	switch mode {
	case "register", "template_box", "publish":
	default:
		return none, rpc.Errorf(rpc.Invalid, "invalid mode %q: expected register, template_box, or publish", mode)
	}
	add := api.EnvironmentParams{Slug: req.Slug, Name: req.Name, Repos: req.Repos, Isolated: req.Isolated,
		Profile: strings.TrimSpace(req.Profile), GitHub: strings.TrimSpace(req.GitHub)}
	spec, err := s.newEnvironment(add)
	if err != nil {
		return none, err
	}
	// A second environment of a repository has to say it is one.
	if repo := spec.RootRepo(); repo != "" && add.Slug == "" && add.Name == "" {
		ids, err := s.store.environmentsWithRoot(repo)
		if err != nil {
			return none, err
		}
		if len(ids) > 0 {
			return none, rpc.Errorf(rpc.Conflict, "environment %s already has %s: give a name or slug to add another", s.environmentSlugs(ids)[0], repo)
		}
	}
	files := map[string][]byte{}
	for name, text := range req.Recipe {
		files[name] = []byte(text)
	}
	if mode == "register" && (strings.TrimSpace(req.Ref) != "" || len(req.Refs) > 0) {
		return none, rpc.Errorf(rpc.Invalid, "ref and refs choose what a build takes, and mode register builds nothing: set each repository's ref in repos")
	}
	if err := sizeRecipe(files, req); err != nil {
		return none, err
	}
	if err := checkRecipe(files); err != nil {
		return none, err
	}
	if req.Profile = strings.TrimSpace(req.Profile); req.Profile != "" {
		_, err := s.resolveProfile(req.Profile)
		if err == nil {
			err = s.allowProfile(ctx, req.Profile)
		}
		if err != nil {
			return none, err
		}
	}

	if req.GitHub = strings.TrimSpace(req.GitHub); req.GitHub != "" {
		c, err := s.githubAccounts()
		if err == nil {
			_, err = c.named(req.GitHub)
		}
		if err != nil {
			return none, err
		}
	}
	add.Profile, add.GitHub = req.Profile, req.GitHub
	register := func(ctx context.Context) (api.Environment, error) {
		environment, err := s.addEnvironment(ctx, add)
		if err != nil || len(files) == 0 {
			return environment, err
		}
		if _, err := s.store.editRecipe(environment.ID, "Added with the environment", func(have map[string][]byte) error {
			maps.Copy(have, files)
			return nil
		}); err != nil {
			return environment, err
		}
		if err := s.store.resetConfigVersion(environment.ID); err != nil {
			return environment, err
		}
		note := environment.GitHubNote
		environment, err = s.environment(environment.ID)
		environment.GitHubNote = note
		return environment, err
	}

	if mode == "register" {
		return environmentCreation{register: register}, nil
	}

	// A template box the token may not give logins is refused before the environment
	// is there. The repository's own credentials setting can only ask for fewer.
	tp, err := s.templateParamsWith(spec, environmentTemplateHTTPRequest{Refs: req.Refs}, recipe{files: files})
	if err == nil && len(tp.Credentials) > 0 {
		err = needLogins(ctx)
	}
	if err != nil {
		return none, err
	}

	return environmentCreation{register: register, setUp: func(ctx context.Context, environment api.Environment, out *rpc.Out) (opDoneHTTPResponse, error) {
		// The size and image are the recipe's by now.
		tplReq := environmentTemplateHTTPRequest{Ref: req.Ref, Refs: req.Refs}

		if mode == "template_box" {
			tp, err := s.baseWebTemplateParams(environment, tplReq)
			if err != nil {
				return opDoneHTTPResponse{}, err
			}
			tp.Ref = cmp.Or(req.Ref, rootRef(environment))
			raw, _ := json.Marshal(tp)
			res, err := s.templateBox(ctx, raw, out)
			if err != nil {
				return opDoneHTTPResponse{}, err
			}
			b := res.(api.Box)
			done := opDoneHTTPResponse{Environment: &environment, Box: &b}
			s.startSetupAgent(ctx, environment, b.ID, &done)
			return done, nil
		}

		// mode == "publish"
		tp, err := s.templateBuildParams(ctx, environment, tplReq, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		raw, _ := json.Marshal(tp)
		tmpl, err := s.templatePublish(ctx, raw, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		t := tmpl.(api.Template)
		return opDoneHTTPResponse{Environment: &environment, Template: &t}, nil
	}}, nil
}

// sizeRecipe writes the size and image asked for a new environment into its
// hutch.toml, so every build of it has them, not only the first.
func sizeRecipe(files map[string][]byte, req environmentCreateHTTPRequest) error {
	if req.VCPUs < 0 || req.MemMiB < 0 || req.DiskGB < 0 {
		return rpc.Errorf(rpc.Invalid, "vcpus, mem_mib and disk_gb can't be negative")
	}
	type setting struct {
		key   []string
		value any
		asked bool
	}
	for _, set := range []setting{
		{[]string{"size", "cpu"}, int64(req.VCPUs), req.VCPUs > 0},
		{[]string{"size", "memory"}, fmt.Sprintf("%dM", req.MemMiB), req.MemMiB > 0},
		{[]string{"disk", "size"}, fmt.Sprintf("%dG", req.DiskGB), req.DiskGB > 0},
		{[]string{"image"}, strings.TrimSpace(req.Image), strings.TrimSpace(req.Image) != ""},
	} {
		if !set.asked {
			continue
		}
		text := files["hutch.toml"]
		if text == nil {
			text = []byte("version = 1\n")
		}
		text, err := config.Set(text, set.key, set.value)
		if err != nil {
			return rpc.Errorf(rpc.Invalid, "hutch.toml: %v", err)
		}
		files["hutch.toml"] = text
	}
	return nil
}

// override is the field of req that says how to make a box, "" when none does.
func (req environmentTemplateHTTPRequest) override() string {
	switch {
	case req.VCPUs != 0:
		return "vcpus"
	case req.MemMiB != 0:
		return "mem_mib"
	case req.DiskGB != 0:
		return "disk_gb"
	case req.Image != "":
		return "image"
	}
	return ""
}

// refField is the field of req that names what to check out, "" when none does.
func (req environmentTemplateHTTPRequest) refField() string {
	switch {
	case req.Ref != "":
		return "ref"
	case len(req.Refs) > 0:
		return "refs"
	}
	return ""
}

type environmentDeletedHTTPResponse struct {
	Deleted string `json:"deleted"`
	Pending string `json:"pending,omitempty"` // as deletedHTTPResponse's
}

func (s *Server) httpEnvironmentDelete(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	environment, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	dryRun, force, ok := deleteQuery(w, r)
	if !ok {
		return
	}
	if dryRun {
		plan, _, err := s.environmentDeletePlan(r.Context(), environment, false)
		writeResult(w, http.StatusOK, plan, err)
		return
	}
	res, err := s.removeEnvironment(r.Context(), environment, force)
	if err != nil {
		writeDeleteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, environmentDeletedHTTPResponse{Deleted: environment.ID, Pending: res.(api.RmResult).Pending})
}

func (s *Server) httpEnvironmentUpdate(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[environmentUpdateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	environment, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	res, err := s.updateEnvironment(r.Context(), environment, req)
	writeResult(w, http.StatusOK, res, err)
}

// updateEnvironment checks every change before it makes any.
func (s *Server) updateEnvironment(ctx context.Context, e api.Environment, req environmentUpdateHTTPRequest) (api.Environment, error) {
	defer s.environmentEdit.lock(e.ID)()
	e, err := s.store.environment(e.ID)
	if err != nil {
		return e, err
	}
	next := e
	if req.Slug != nil && *req.Slug != e.Slug {
		next.Slug = *req.Slug
		if err := checkSlug(next.Slug); err != nil {
			return e, err
		}
		boxes, err := s.store.boxes()
		if err != nil {
			return e, err
		}
		if slices.ContainsFunc(boxes, func(b api.Box) bool { return b.Environment == e.ID }) {
			return e, rpc.Errorf(rpc.Conflict, "%s has boxes or snapshots named after it: remove them before changing its slug", e.Slug)
		}
		if _, err := s.store.environmentBySlug(next.Slug); err == nil {
			return e, rpc.Errorf(rpc.Conflict, "the slug %q is taken", next.Slug)
		}
		if err := s.checkSlugFree(next.Slug); err != nil {
			return e, err
		}
	}
	if req.Name != nil {
		next.Name = cmp.Or(strings.TrimSpace(*req.Name), next.Slug)
	}
	if req.Isolated != nil {
		next.Isolated = *req.Isolated
	}
	var profile, github string
	if req.Profile != nil {
		profile = strings.TrimSpace(*req.Profile)
	}
	if req.GitHub != nil {
		github = strings.TrimSpace(*req.GitHub)
	}
	if next.Isolated && (profile != "" || github != "") {
		return e, errIsolatedAccounts
	}
	if profile != "" {
		if _, err := s.resolveProfile(profile); err != nil {
			return e, err
		}
	}
	if github != "" {
		c, err := s.githubAccounts()
		if err == nil {
			_, err = c.named(github)
		}
		if err == nil {
			_, err = s.accountSees(ctx, e.Repos, github)
		}
		if err != nil {
			return e, err
		}
	}
	// First, so the account and profile are set on the environment as it will be.
	if err := s.store.updateEnvironment(next); err != nil {
		return e, err
	}
	if next.Isolated && e.GitHub != "" {
		// Its running boxes lose the account at once.
		s.pushKeys(context.WithoutCancel(ctx), nil)
		s.pushGitHub(ctx, func(b api.Box) bool { return b.Environment == e.ID })
	}
	if req.GitHub != nil {
		if _, err := s.useGitHub(ctx, e.ID, github); err != nil {
			return e, err
		}
	}
	if req.Profile != nil {
		if _, err := s.setEnvironmentProfile(e.ID, profile); err != nil {
			return e, err
		}
	}
	return s.environment(e.ID)
}

type environmentReposPutHTTPRequest struct {
	Repos []api.EnvironmentRepo `json:"repos" doc:"All its repositories; a single one may leave path out, which is /workspace itself"`
}

func (s *Server) httpEnvironmentReposPut(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[environmentReposPutHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Repos == nil {
		writeJSONError(w, http.StatusBadRequest, "repos is required")
		return
	}
	s.editEnvironmentRepos(w, r, tok, http.StatusOK, func(api.Environment) ([]api.EnvironmentRepo, error) {
		return req.Repos, nil
	})
}

func (s *Server) httpEnvironmentRepoAdd(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[api.EnvironmentRepo](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.editEnvironmentRepos(w, r, tok, http.StatusOK, addRepo(req))
}

func (s *Server) httpEnvironmentRepoDelete(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	p := strings.TrimSpace(r.URL.Query().Get("path"))
	if p == "" {
		writeJSONError(w, http.StatusBadRequest, "path query parameter is required")
		return
	}
	s.editEnvironmentRepos(w, r, tok, http.StatusOK, removeRepo(p))
}

// repoEdit makes an environment's new list of repositories from what it has.
type repoEdit func(api.Environment) ([]api.EnvironmentRepo, error)

// addRepo appends req, in a directory named after it unless it is the only one.
func addRepo(req api.EnvironmentRepo) repoEdit {
	return func(e api.Environment) ([]api.EnvironmentRepo, error) {
		if strings.TrimSpace(req.Path) == "" {
			req.Path = api.RootPath
			if len(e.Repos) > 0 {
				repo, err := normalizeRepo(req.Repo)
				if err != nil {
					return nil, rpc.Errorf(rpc.Invalid, "%w", err)
				}
				req.Path = path.Base(repo)
			}
		}
		return append(slices.Clone(e.Repos), req), nil
	}
}

func removeRepo(p string) repoEdit {
	return func(e api.Environment) ([]api.EnvironmentRepo, error) {
		kept := slices.DeleteFunc(slices.Clone(e.Repos), func(r api.EnvironmentRepo) bool { return r.Path == p })
		if len(kept) == len(e.Repos) {
			return nil, rpc.Errorf(rpc.NotFound, "%s has no repository at %q", e.Slug, p)
		}
		return kept, nil
	}
}

// editEnvironmentRepos replaces an environment's repositories with what edit
// makes of them, checked as a new environment's are.
func (s *Server) editEnvironmentRepos(w http.ResponseWriter, r *http.Request, tok *api.APIToken, status int, edit repoEdit) {
	found, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	res, err := s.changeRepos(r.Context(), found.ID, edit)
	writeResult(w, status, res, err)
}

func (s *Server) changeRepos(ctx context.Context, id string, edit repoEdit) (api.Environment, error) {
	defer s.environmentEdit.lock(id)()
	e, err := s.store.environment(id)
	if err != nil {
		return e, err
	}
	repos, err := edit(e)
	if err != nil {
		return e, err
	}
	if e.Repos, err = normalizeRepos(repos); err != nil {
		return e, err
	}
	if _, err := s.accountSees(ctx, e.Repos, e.GitHub); err != nil {
		return e, err
	}
	had, err := s.store.environment(e.ID)
	if err != nil {
		return e, err
	}
	if err := s.store.setEnvironmentRepos(e.ID, e.Repos); err != nil {
		return e, err
	}
	if err := s.removeMirrors(e.ID, had.Repos, e.Repos); err != nil {
		return e, err
	}
	return s.environment(e.ID)
}

func (s *Server) httpEnvironmentTemplateBox(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[environmentTemplateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	environment, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	if field := cmp.Or(req.override(), req.refField()); field != "" {
		if _, err := s.store.box(templateBoxID(environment)); err == nil {
			writeJSONError(w, http.StatusConflict, fmt.Sprintf("%s doesn't apply: %s is there already and stays as it is. Leave it out, or replace the box with template-build", field, templateBoxID(environment)))
			return
		}
	}
	s.runOp(w, r, api.OpTemplateBox, templateBoxID(environment), http.StatusOK, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		tp, err := s.baseWebTemplateParams(environment, req)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		tp.Ref = cmp.Or(req.Ref, rootRef(environment))
		_, notThere := s.store.box(templateBoxID(environment))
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
			s.startSetupAgent(ctx, environment, b.ID, &done)
		}
		return done, nil
	})
}

// startSetupAgent starts the default agent on a template box that was just booted,
// to write a recipe for an environment without one. A failure is reported in
// done, not fatal: the box is usable. An isolated environment has no logins for it.
func (s *Server) startSetupAgent(ctx context.Context, environment api.Environment, box string, done *opDoneHTTPResponse) {
	if have, err := s.store.recipe(environment.ID, 0); err != nil || have.revision > 0 || environment.Isolated {
		return
	}
	prompt, err := setupprompt.Render(environment)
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

func (s *Server) httpEnvironmentTemplateBuild(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	s.templateOp(w, r, tok, api.OpTemplateBuild, func(ctx context.Context, _ api.TemplateParams, raw json.RawMessage, out *rpc.Out) (opDoneHTTPResponse, error) {
		res, err := s.templateBuild(ctx, raw, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		b := res.(api.Box)
		m, err := s.store.meta(b.ID)
		return opDoneHTTPResponse{Box: &b, Commit: m.commits[api.RootPath]}, err
	})
}

func (s *Server) httpEnvironmentTemplatePublish(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[environmentTemplateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	environment, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	if b, err := s.store.box(templateBoxID(environment)); err == nil && b.State == api.BoxFailed {
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("template box %q is failed: build %s's template again", b.ID, environment.Slug))
		return
	}
	// A verified build in the template box is published as it is, whatever
	// size or image was asked for.
	if field := req.override(); field != "" {
		if m, err := s.store.meta(templateBoxID(environment)); err == nil && m.verified {
			writeJSONError(w, http.StatusConflict, fmt.Sprintf("%s doesn't apply: the build in %s is published as it is. Run template-build with it first, or leave it out", field, templateBoxID(environment)))
			return
		}
	}
	s.runTemplateOp(w, r, tok, api.OpTemplatePublish, req, func(ctx context.Context, _ api.TemplateParams, raw json.RawMessage, out *rpc.Out) (opDoneHTTPResponse, error) {
		res, err := s.templatePublish(ctx, raw, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		t := res.(api.Template)
		return opDoneHTTPResponse{Template: &t}, nil
	})
}

func (s *Server) httpEnvironmentDoctor(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[environmentDoctorHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.runTemplateOp(w, r, tok, api.OpTemplateDoctor, req.environmentTemplateHTTPRequest, func(ctx context.Context, tp api.TemplateParams, _ json.RawMessage, out *rpc.Out) (opDoneHTTPResponse, error) {
		tp.Twice = req.Twice
		raw, _ := json.Marshal(tp)
		res, err := s.doctorTemplate(ctx, raw, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		checks := res.(api.DoctorResult)
		return opDoneHTTPResponse{Checks: &checks, Commit: tp.RootCommit()}, nil
	})
}

// templateOp answers a request to build something from an environment's recipe,
// with an operation of kind that resolves what to build and passes it to fn.
func (s *Server) templateOp(w http.ResponseWriter, r *http.Request, tok *api.APIToken, kind string, fn func(context.Context, api.TemplateParams, json.RawMessage, *rpc.Out) (opDoneHTTPResponse, error)) {
	req, err := decodeBody[environmentTemplateHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.runTemplateOp(w, r, tok, kind, req, fn)
}

func (s *Server) runTemplateOp(w http.ResponseWriter, r *http.Request, tok *api.APIToken, kind string, req environmentTemplateHTTPRequest, fn func(context.Context, api.TemplateParams, json.RawMessage, *rpc.Out) (opDoneHTTPResponse, error)) {
	environment, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	s.runOp(w, r, kind, templateBoxID(environment), http.StatusOK, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		params := s.templateBuildParams
		// Doctor builds boxes of its own, at commits settled beforehand.
		if kind == api.OpTemplateDoctor {
			params = s.resolveWebTemplateParams
		}
		tp, err := params(ctx, environment, req, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		raw, _ := json.Marshal(tp)
		return fn(ctx, tp, raw, out)
	})
}

// pathTemplateVersion is the version of a /v1/environments/{id}/templates/{version}
// request the token may change; without one it has answered.
func (s *Server) pathTemplateVersion(w http.ResponseWriter, r *http.Request, tok *api.APIToken) (environment string, version int, ok bool) {
	if len(tok.Boxes) > 0 {
		writeJSONError(w, http.StatusForbidden, templateBoxScopeError)
		return "", 0, false
	}
	environment, ok = s.authorizeEnvironment(w, tok, r.PathValue("id"))
	if !ok {
		return "", 0, false
	}
	version, err := strconv.Atoi(strings.TrimPrefix(r.PathValue("version"), "v"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "version must be a positive number, like v2")
		return "", 0, false
	}
	return environment, version, true
}

type useTemplateHTTPRequest struct {
	RestoreRecipe bool `json:"restore_recipe,omitempty" doc:"Also restore the recipe revision the version was built from; requires an admin token not limited to one environment"`
}

func (s *Server) httpUseTemplateVersion(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[useTemplateHTTPRequest](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	environment, version, ok := s.pathTemplateVersion(w, r, tok)
	if !ok {
		return
	}
	// As POST /v1/environments/{id}/recipe/restore.
	if req.RestoreRecipe && (!tok.HasScope("admin") || tok.Environment != "") {
		writeJSONError(w, http.StatusForbidden, "forbidden: restoring a recipe requires an admin token not limited to one environment")
		return
	}
	out, err := s.useTemplateVersion(api.TemplateUseParams{Environment: environment, Version: version, RestoreRecipe: req.RestoreRecipe})
	writeResult(w, http.StatusOK, out, err)
}

func (s *Server) httpRemoveTemplateVersion(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	environment, version, ok := s.pathTemplateVersion(w, r, tok)
	if !ok {
		return
	}
	dryRun, force, ok := deleteQuery(w, r)
	if !ok {
		return
	}
	if dryRun {
		v, err := s.templateForRemoval(environment, version)
		if err != nil {
			writeErr(w, err)
			return
		}
		plan, err := s.templateVersionDeletePlan(v)
		writeResult(w, http.StatusOK, plan, err)
		return
	}
	pending, err := s.removeTemplateVersion(r.Context(), api.TemplateRmParams{Environment: environment, Version: version, Force: force})
	if err != nil {
		writeDeleteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deletedHTTPResponse{Deleted: true, Pending: pending})
}

func (s *Server) httpEnvironmentSecretsGet(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	raw, _ := json.Marshal(api.EnvironmentParams{Environment: e.ID})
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

func decodeSecretFilePayload(req environmentSecretFileHTTPRequest) (guestproto.File, error) {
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

func (s *Server) httpEnvironmentSecretsPut(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[environmentSecretsPutHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	e, ok := s.pathEnvironment(w, r, tok)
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
	raw, _ := json.Marshal(api.Secrets{Environment: e.ID, Files: files})
	res, err := s.secretsPut(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) httpEnvironmentSecretUpsert(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	req, err := decodeBody[environmentSecretFileHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	gf, err := decodeSecretFilePayload(req)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.changeSecretFiles(w, r, e, func(files []guestproto.File) ([]guestproto.File, error) {
		i := slices.IndexFunc(files, func(f guestproto.File) bool { return f.Path == gf.Path })
		if i < 0 {
			return append(files, gf), nil
		}
		files[i] = gf
		return files, nil
	})
}

// changeSecretFiles replaces e's secrets with what edit makes of them and
// answers with the files there now, without their contents.
func (s *Server) changeSecretFiles(w http.ResponseWriter, r *http.Request, e api.Environment, edit func([]guestproto.File) ([]guestproto.File, error)) {
	defer s.environmentEdit.lock(e.ID)()
	files, _, err := s.environmentSecretFiles(e.ID)
	if err == nil {
		files, err = edit(files)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	raw, _ := json.Marshal(api.Secrets{Environment: e.ID, Files: files})
	res, err := s.secretsPut(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	sec := res.(api.Secrets)
	sec.Files = withoutData(files)
	writeJSON(w, http.StatusOK, sec)
}

func (s *Server) httpEnvironmentSecretDelete(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
	rawPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if rawPath == "" {
		writeJSONError(w, http.StatusBadRequest, "path query parameter is required")
		return
	}
	e, ok := s.pathEnvironment(w, r, tok)
	if !ok {
		return
	}
	cleanPath, err := validateSecretPath(rawPath)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.changeSecretFiles(w, r, e, func(files []guestproto.File) ([]guestproto.File, error) {
		kept := slices.DeleteFunc(slices.Clone(files), func(f guestproto.File) bool { return f.Path == cleanPath })
		if len(kept) == len(files) {
			return nil, rpc.Errorf(rpc.NotFound, "no secret %q in environment %s", cleanPath, e.Slug)
		}
		return kept, nil
	})
}

// baseWebTemplateParams constructs TemplateParams from server settings, the
// environment's recipe and its hutch.toml, and explicit request overrides.
func (s *Server) baseWebTemplateParams(environment api.Environment, req environmentTemplateHTTPRequest) (api.TemplateParams, error) {
	r, err := s.store.recipe(environment.ID, 0)
	if err != nil {
		return api.TemplateParams{}, err
	}
	return s.templateParamsWith(environment, req, r)
}

func (s *Server) templateParamsWith(environment api.Environment, req environmentTemplateHTTPRequest, r recipe) (api.TemplateParams, error) {
	cfg, err := s.settingsWith(environment, r.files["hutch.toml"])
	if err != nil {
		return api.TemplateParams{}, err
	}
	if err := cfg.Unsupported(); err != nil {
		return api.TemplateParams{}, err
	}

	for at := range req.Refs {
		if !slices.ContainsFunc(environment.Repos, func(r api.EnvironmentRepo) bool { return r.Path == at }) {
			return api.TemplateParams{}, rpc.Errorf(rpc.Invalid, "refs: %s has no repository at %q", environment.Slug, at)
		}
	}
	if strings.TrimSpace(req.Ref) != "" && environment.RootRepo() == "" {
		return api.TemplateParams{}, rpc.Errorf(rpc.Invalid, "ref names the repository at %q, which %s has none of: use refs", api.RootPath, environment.Slug)
	}
	cloneURL := ""
	if root := environment.RootRepo(); root != "" {
		cloneURL = "https://" + root + ".git"
	}
	p := api.TemplateParams{
		Refs:         req.Refs,
		Environment:  environment.ID,
		Repos:        environment.Repos,
		Recipe:       r.files,
		RecipeDigest: r.digest,
		CloneURL:     cloneURL,
		Image:        cfg.String("image"),
		VCPUs:        int(cfg.Int("size.cpu")),
		MemMiB:       int(cfg.Size("size.memory") >> 20),
		DiskBytes:    cfg.Size("disk.size"),
		Idle:         api.Idle{Timeout: cfg.Duration("idle_timeout"), CPUThreshold: cfg.Percent("idle.cpu_threshold")},
		Credentials:  cfg.List("credentials"),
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
	return p, s.setTemplateNetwork(environment, &p)
}

// templateBuildParams is what a build into the environment's template box takes.
// A usable template box has the commits fetched in it, for a publish to compare
// with what it holds. With no usable box, the build resolves refs from its own clone.
func (s *Server) templateBuildParams(ctx context.Context, environment api.Environment, req environmentTemplateHTTPRequest, out *rpc.Out) (api.TemplateParams, error) {
	id := templateBoxID(environment)
	if b, err := s.store.box(id); err == nil && b.State != api.BoxFailed {
		p, err := s.resolveWebTemplateParams(ctx, environment, req, out)
		// Nor is one usable that its machine can't wake: what no box could start
		// from (tryBuild) would be in the way for ever.
		if !rpc.Answered(err) {
			return p, err
		}
		m, merr := s.store.meta(id)
		if b, berr := s.store.box(id); merr != nil || m.verified || berr != nil || !b.State.Sleeping() {
			return p, err
		}
	}
	p, err := s.baseWebTemplateParams(environment, req)
	p.Refs = req.targetRefs()
	return p, err
}

// targetRefs is refs, with ref as the root repository's unless refs names one.
func (req environmentTemplateHTTPRequest) targetRefs() map[string]string {
	refs := maps.Clone(req.Refs)
	if ref := strings.TrimSpace(req.Ref); ref != "" && refs[api.RootPath] == "" {
		if refs == nil {
			refs = map[string]string{}
		}
		refs[api.RootPath] = ref
	}
	return refs
}

// resolveWebTemplateParams fetches each repository in the environment's template
// box and resolves the target pushed commits. With no template box, or an
// isolated one, which has no network to fetch with, they are read in a box of
// their own, cloned fresh and removed again.
func (s *Server) resolveWebTemplateParams(ctx context.Context, environment api.Environment, req environmentTemplateHTTPRequest, out *rpc.Out) (api.TemplateParams, error) {
	stdout, stderr := out.Writers()
	base, err := s.baseWebTemplateParams(environment, req)
	if err != nil || len(environment.Repos) == 0 {
		return base, err
	}

	id := templateBoxID(environment)
	var w *workerConn
	_, noBox := s.store.box(id)
	fresh := environment.Isolated || noBox != nil
	if fresh {
		id = environment.Slug + "-resolve"
		remove := func() error {
			if _, err := s.store.box(id); err != nil {
				return nil
			}
			return s.removeBox(context.WithoutCancel(ctx), id)
		}
		if err := remove(); err != nil {
			return api.TemplateParams{}, err
		}
		defer func() {
			if err := remove(); err != nil {
				fmt.Fprintf(stderr, "warning: remove %s: %v\n", id, err)
			}
		}()
		// Without the recipe, so nothing of the environment's runs while it is open.
		probe := base
		probe.Recipe = nil
		if _, w, err = s.bootTemplateBuild(ctx, environment, probe, id, stdout, stderr, false); err != nil {
			return api.TemplateParams{}, err
		}
	} else if w, err = s.awake(ctx, id); err != nil {
		return api.TemplateParams{}, err
	}
	// A template box from before a repository was added doesn't have it yet.
	for _, r := range cloneOrder(environment.Repos) {
		if err := s.cloneRepo(ctx, w, id, r, base.CloneURL, "", stdout, stderr); err != nil {
			return api.TemplateParams{}, err
		}
	}

	commits, err := s.resolveCommits(ctx, w, id, environment.Repos, req.targetRefs(), nil, !fresh, stdout)
	if err != nil {
		return api.TemplateParams{}, err
	}

	base.Commits = commits
	return base, nil
}

// resolveCommits is have plus a commit for each of repos it lacks: the one its
// ref in refs names, else its environment ref, else its default branch. With
// fetch, origin is fetched first.
func (s *Server) resolveCommits(ctx context.Context, w *workerConn, id string, repos []api.EnvironmentRepo, refs, have map[string]string, fetch bool, stdout io.Writer) (map[string]string, error) {
	commits := map[string]string{}
	for _, r := range cloneOrder(repos) {
		if c := have[r.Path]; c != "" {
			commits[r.Path] = c
			continue
		}
		dir := repoDir(r.Path)
		if fetch {
			step(stdout, "fetch origin (%s)", r.Path)
			if err := s.fetchOrigin(ctx, w, id, r); err != nil {
				return nil, err
			}
		}
		commit, err := s.resolveRemoteCommitInBox(ctx, w, id, dir, cmp.Or(strings.TrimSpace(refs[r.Path]), r.Ref))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Repo, err)
		}
		fmt.Fprintf(stdout, "Resolved commit %.12s (%s)\n", commit, r.Path)
		commits[r.Path] = commit
	}
	return commits, nil
}

func (s *Server) execCaptureInBox(ctx context.Context, w *workerConn, id, dir string, argv []string) (string, string, int, error) {
	var stdout, stderr bytes.Buffer
	code, err := s.exec(ctx, w, api.ExecParams{Dir: dir, ID: id, Argv: argv}, nil, &stdout, &stderr)
	return stdout.String(), stderr.String(), code, err
}

func (s *Server) resolveRemoteCommitInBox(ctx context.Context, w *workerConn, id, dir, ref string) (string, error) {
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
		script = gitShell + notBranchShell + `
ref=$1
if c=$(git rev-parse --verify -q "refs/remotes/origin/${ref}^{commit}" 2>/dev/null); then
  echo "$c"
elif not_branch "$ref" && c=$(git rev-parse --verify -q "${ref}^{commit}" 2>/dev/null); then
  if [ -z "$(git branch -r --contains "$c")" ]; then
    echo "ref $ref ($c) is not on origin; push it first" >&2
    exit 3
  fi
  echo "$c"
else
  echo "could not resolve ref $ref: origin has no such branch" >&2
  exit 2
fi`
		args = []string{"sh", "-c", script, "_", ref}
	}

	out, errOut, code, err := s.execCaptureInBox(ctx, w, id, dir, args)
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
