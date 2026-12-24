package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
	"github.com/mouizahmed/hutch/internal/ws"
)

// Box operations the CLI has and the browser console needs: typing into a
// terminal, resize, move, a dry-run plan, opening a pull request, and the
// interactive serial console.
func (s *Server) registerBoxOpRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/boxes/{id}/threads/{n}/send", s.withBoxAuth("exec", s.httpThreadSend))
	mux.HandleFunc("POST /v1/boxes/{id}/threads/{n}/resume", s.withBoxAuth("exec", s.httpThreadResume))
	mux.HandleFunc("POST /v1/boxes/{id}/resize", s.withBoxAuth("boxes:write", s.httpResizeBox))
	mux.HandleFunc("POST /v1/boxes/{id}/move", s.withBoxAuth("boxes:write", s.httpMoveBox))
	mux.HandleFunc("POST /v1/boxes/{id}/pr", s.gitAuth("exec", s.withRunningBox(s.httpBoxPR)))
	// The serial console is a root shell beside the guest agent, so it needs admin.
	mux.HandleFunc("GET /v1/boxes/{id}/serial", s.withBoxAuthQuery("admin", s.httpSerialBox))
}

type threadSendHTTPRequest struct {
	Message string `json:"message"`
}

type threadSendHTTPResponse struct {
	Sent bool   `json:"sent"`
	Box  string `json:"box"`
	N    int    `json:"n"`
}

func (s *Server) httpThreadSend(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid terminal number")
		return
	}
	if !s.checkNoWake(w, r, id) {
		return
	}
	req, err := decodeBody[threadSendHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Message) == "" {
		writeJSONError(w, http.StatusBadRequest, "message is required")
		return
	}
	raw, _ := json.Marshal(api.SendParams{Box: id, N: n, Message: req.Message})
	if _, err := s.threadSend(r.Context(), raw, nil); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, threadSendHTTPResponse{Sent: true, Box: id, N: n})
}

type threadResumeHTTPResponse struct {
	Resumed bool   `json:"resumed"`
	Box     string `json:"box"`
	N       int    `json:"n"`
}

// httpThreadResume starts an exited agent thread again in its own session, as
// hutch attach does before attaching to one, or with ?restart=1 one still running.
func (s *Server) httpThreadResume(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid terminal number")
		return
	}
	if !s.checkNoWake(w, r, id) {
		return
	}
	raw, _ := json.Marshal(api.ThreadTarget{Box: id, N: n, Restart: r.URL.Query().Get("restart") == "1"})
	t, err := s.threadResume(r.Context(), raw, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, threadResumeHTTPResponse{Resumed: true, Box: id, N: t.(api.Thread).N})
}

type resizeHTTPRequest struct {
	VCPUs     int   `json:"vcpus"`
	MemMiB    int   `json:"mem_mib"`
	DiskBytes int64 `json:"disk_bytes"`
}

// No checkNoWake: resizing a sleeping box leaves it asleep (boxResize wakes only a box that was awake).
func (s *Server) httpResizeBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	req, err := decodeBody[resizeHTTPRequest](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.VCPUs < 0 || req.MemMiB < 0 || req.DiskBytes < 0 {
		writeJSONError(w, http.StatusBadRequest, "sizes must be positive")
		return
	}
	if req.VCPUs == 0 && req.MemMiB == 0 && req.DiskBytes == 0 {
		writeJSONError(w, http.StatusBadRequest, "vcpus, mem_mib or disk_bytes is required")
		return
	}
	if _, err := s.store.box(id); err != nil {
		writeErr(w, err)
		return
	}
	raw, _ := json.Marshal(api.ResizeParams{ID: id, VCPUs: req.VCPUs, MemMiB: req.MemMiB, DiskBytes: req.DiskBytes})
	s.runOp(w, r, api.OpResize, id, http.StatusOK, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		res, err := s.boxResize(ctx, raw, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		b := s.enrichBox(res.(api.Box))
		return opDoneHTTPResponse{Box: &b}, nil
	})
}

type moveHTTPRequest struct {
	To string `json:"to"`
}

// No checkNoWake: moving a sleeping box leaves it asleep (move wakes only a box that was awake).
func (s *Server) httpMoveBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	req, err := decodeBody[moveHTTPRequest](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.store.box(id); err != nil {
		writeErr(w, err)
		return
	}
	raw, _ := json.Marshal(api.MoveParams{ID: id, To: strings.TrimSpace(req.To)})
	s.runOp(w, r, api.OpMove, id, http.StatusOK, func(ctx context.Context, out *rpc.Out) (opDoneHTTPResponse, error) {
		res, err := s.boxMove(ctx, raw, out)
		if err != nil {
			return opDoneHTTPResponse{}, err
		}
		mr := res.(api.MoveResult)
		payload := opDoneHTTPResponse{Result: &mr}
		if b, err := s.getBoxByID(ctx, id); err == nil {
			b = s.enrichBox(b)
			payload.Box = &b
		}
		return payload, nil
	})
}

// prScript is hutch pr's: it refuses a detached HEAD, the default branch and
// uncommitted work, then pushes the branch (never forced) and runs gh pr create.
// $1 is the base branch; the rest are gh pr create flags.
const prScript = `branch=$(git symbolic-ref --short -q HEAD) || { echo "HEAD is detached in the box; check out a branch first" >&2; exit 3; }
if [ "$branch" = "$1" ]; then echo "the box is on $1, the default branch; a pull request needs a branch of its own (git switch -c <name> in the box)" >&2; exit 3; fi
if [ -n "$(git status --porcelain)" ]; then
  echo "the box has uncommitted changes; commit them first (or ask the agent to):" >&2
  git status --short >&2
  exit 3
fi
git push -q -u origin "refs/heads/$branch:refs/heads/$branch" && gh pr create --head "$branch" --base "$1" "${@:2}"`

type prHTTPRequest struct {
	Repo  string `json:"repo,omitempty"`
	Base  string `json:"base"`
	Title string `json:"title"`
	Body  string `json:"body"`
	Draft bool   `json:"draft"`
}

type prHTTPResponse struct {
	URL      string `json:"url,omitempty"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

// prArgs builds gh pr create flags: an explicit title (and body) or --fill.
func prArgs(req prHTTPRequest) []string {
	var args []string
	if title := strings.TrimSpace(req.Title); title != "" {
		args = append(args, "--title", title, "--body", req.Body)
	} else {
		args = append(args, "--fill")
	}
	if req.Draft {
		args = append(args, "--draft")
	}
	return args
}

// prURL is the last line of gh's output that looks like a URL.
func prURL(stdout string) string {
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "http://") {
			return l
		}
	}
	return ""
}

func (s *Server) httpBoxPR(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	req, err := decodeBody[prHTTPRequest](r, true)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.store.box(id); err != nil {
		writeErr(w, err)
		return
	}
	base := strings.TrimSpace(req.Base)
	if base == "" {
		base = s.gitBase(r.Context(), id)
	}
	if base == "" {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("%s has no repository: only boxes created in an environment have one", id))
		return
	}
	if strings.HasPrefix(base, "-") {
		writeJSONError(w, http.StatusBadRequest, "invalid base branch")
		return
	}
	if strings.TrimSpace(req.Title) == "" && strings.TrimSpace(req.Body) != "" {
		writeJSONError(w, http.StatusBadRequest, "a description needs a title; leave both empty to use the commits")
		return
	}
	argv := worktreeArgv(r.Context(), append([]string{"bash", "-c", gitCd + prScript, "bash", base}, prArgs(req)...))
	res, err := s.execInBox(r.Context(), id, execHTTPRequest{Argv: argv, Dir: workspace, User: "dev"})
	if err != nil {
		writeErr(w, err)
		return
	}
	out := prHTTPResponse{URL: prURL(res.Stdout), ExitCode: res.ExitCode, Stdout: res.Stdout, Stderr: res.Stderr}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("gh pr create exited %d", res.ExitCode)
		}
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": msg, "code": "pr_failed", "exit_code": res.ExitCode, "stdout": res.Stdout, "stderr": res.Stderr,
		})
		return
	}
	s.forgetPR(id)
	s.store.event(id, "pr", out.URL)
	writeJSON(w, http.StatusOK, out)
}

// httpSerialBox bridges a WebSocket to a running box's serial console: its
// output live, and keystrokes typed into it (a root login on the console). It
// never wakes a box; the console is for boxes whose guest is broken.
func (s *Server) httpSerialBox(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	if !sameOriginAllowed(r) {
		writeJSONErrorCode(w, http.StatusForbidden, "origin_forbidden", "cross-origin websocket rejected")
		return
	}
	id := r.PathValue("id")
	b, err := s.store.box(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if b.State != api.BoxRunning {
		writeJSONErrorCode(w, http.StatusConflict, "box_asleep", fmt.Sprintf("box %q is %s; the serial console needs a running VM", id, b.State))
		return
	}
	q := r.URL.Query()
	rows := parseClampedInt(q.Get("rows"), 24, 1, 500)
	cols := parseClampedInt(q.Get("cols"), 80, 1, 500)

	wsc, err := ws.Upgrade(w, r)
	if err != nil {
		return
	}
	defer wsc.Close()
	sendWSError := func(err error) {
		msg, _ := json.Marshal(map[string]any{"type": "error", "error": err.Error()})
		_ = wsc.WriteText(msg)
	}

	worker, err := s.workerFor(id)
	if err != nil {
		sendWSError(err)
		return
	}
	wc, err := rpc.OpenStream(r.Context(), worker.sess, api.BoxSerial, api.ConsoleParams{ID: id})
	if err != nil {
		sendWSError(err)
		return
	}
	defer wc.Close()

	_ = wc.SetReadDeadline(time.Now().Add(8 * time.Second))
	var first guestproto.Response
	readErr := wire.Read(wc, &first)
	_ = wc.SetReadDeadline(time.Time{})
	if readErr != nil {
		sendWSError(fmt.Errorf("open serial console: %w", readErr))
		return
	}
	if first.Type == guestproto.RespError {
		sendWSError(errors.New(first.Error))
		return
	}
	s.store.event(id, api.BoxSerial, "web console")
	readyMsg, _ := json.Marshal(map[string]any{"type": "ready", "box": id, "serial": true, "rows": rows, "cols": cols})
	if err := wsc.WriteText(readyMsg); err != nil {
		return
	}
	bridgeTerminalWS(wsc, wc, rows, cols)
}

// createThreadOpts starts a terminal in a box right after creating it, like
// hutch new's --agent, --cmd, --model and --provider flags and its prompt.
type createThreadOpts struct {
	Agent    string `json:"agent"`
	Cmd      string `json:"cmd"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Prompt   string `json:"prompt"`
	Rows     int    `json:"rows"`
	Cols     int    `json:"cols"`
}

// validateCreateThread checks a thread for a box about to be made in profile;
// an error comes with its HTTP status.
func (s *Server) validateCreateThread(ctx context.Context, o *createThreadOpts, profile string) (int, error) {
	if o == nil {
		return 0, nil
	}
	o.Agent, o.Cmd = strings.TrimSpace(o.Agent), strings.TrimSpace(o.Cmd)
	o.Model, o.Provider = strings.TrimSpace(o.Model), strings.TrimSpace(o.Provider)
	if o.Cmd != "" && (o.Agent != "" || o.Model != "" || o.Provider != "") {
		return http.StatusBadRequest, errors.New("thread.cmd cannot be combined with thread.agent, thread.model or thread.provider")
	}
	if o.Provider == "" {
		return 0, nil
	}
	// The box is granted the provider, from this profile.
	if err := s.allowGrant(ctx, profile); err != nil {
		return http.StatusForbidden, err
	}
	p := s.createThreadParams("", *o)
	p.Profile = profile
	return http.StatusBadRequest, s.validateThreadProvider(p)
}

// createThreadParams fills in the configured autonomy, as the CLI does; the
// box's credential profile gives the default agent and model.
func (s *Server) createThreadParams(box string, o createThreadOpts) api.ThreadParams {
	p := api.ThreadParams{Box: box, Agent: o.Agent, Cmd: o.Cmd, Model: o.Model, Provider: o.Provider, Prompt: o.Prompt, Rows: o.Rows, Cols: o.Cols}
	if cfg, err := s.settings(); err == nil {
		p.Autonomy = agents.Autonomy(strings.TrimSpace(cfg.String("autonomy")))
	}
	return p
}

func (s *Server) startCreatedThread(ctx context.Context, box string, o createThreadOpts) (api.Thread, error) {
	raw, err := json.Marshal(s.createThreadParams(box, o))
	if err != nil {
		return api.Thread{}, err
	}
	res, err := s.threadNew(ctx, raw, nil)
	if err != nil {
		return api.Thread{}, err
	}
	return res.(api.Thread), nil
}

// boxPlanHTTPResponse is hutch new --dry-run: where an environment box would start
// and with what, without starting anything.
type boxPlanHTTPResponse struct {
	api.Plan
	Environment string          `json:"environment"`
	Branch      string          `json:"branch,omitempty"`
	Agent       string          `json:"agent,omitempty"`
	Cmd         string          `json:"cmd,omitempty"`
	Model       string          `json:"model,omitempty"`
	Provider    string          `json:"provider,omitempty"`
	Autonomy    agents.Autonomy `json:"autonomy,omitempty"`
	Logins      []string        `json:"logins"`
	Egress      keys.EgressMode `json:"egress"`
	Domains     []string        `json:"domains,omitempty"`
}

func (s *Server) planBoxFromReq(ctx context.Context, tok *api.APIToken, req createBoxHTTPRequest) (boxPlanHTTPResponse, int, error) {
	if req.FromBox != "" {
		if status, err := s.authorizeFromBox(tok, req); err != nil {
			return boxPlanHTTPResponse{}, status, err
		}
		source, err := s.liveBoxSource(req.FromBox)
		if err != nil {
			return boxPlanHTTPResponse{}, 0, err
		}
		req.Environment = source.Environment
	}
	if strings.TrimSpace(req.Environment) == "" {
		if tok.Environment != "" {
			return boxPlanHTTPResponse{}, http.StatusForbidden, fmt.Errorf("forbidden: token is scoped to environment %s", tok.Environment)
		}
		return boxPlanHTTPResponse{}, http.StatusBadRequest, errors.New("a dry run needs an environment: forks and image boots start where the source box or image is")
	}
	environment, refErr := s.resolveEnvironmentRef(req.Environment)
	if tok.Environment != "" {
		if !tok.AllowsEnvironment(environment) {
			return boxPlanHTTPResponse{}, http.StatusForbidden, fmt.Errorf("forbidden: token is scoped to environment %s", tok.Environment)
		}
	}
	if refErr != nil {
		return boxPlanHTTPResponse{}, 0, refErr
	}
	req.Environment = environment
	egressMode, domains, err := validateEgressRequest(req.Egress, req.Domains)
	if err != nil {
		return boxPlanHTTPResponse{}, http.StatusBadRequest, err
	}
	if status, err := s.validateCreateThread(ctx, req.Thread, s.requestProfile(req)); err != nil {
		return boxPlanHTTPResponse{}, status, err
	}
	logins, status, err := s.requestLogins(tok, req.Credentials, req.forkSource(s))
	if err != nil {
		return boxPlanHTTPResponse{}, status, err
	}
	if logins, err = s.grantsFor(ctx, logins, req.Profile, cmp.Or(req.FromBox, req.From), req.Environment); err != nil {
		return boxPlanHTTPResponse{}, 0, err
	}
	raw, _ := json.Marshal(api.ForkParams{Environment: req.Environment, Base: req.Branch, Worker: req.Worker, Credentials: logins, Profile: keys.GrantProfile(logins), Egress: egressMode, Domains: domains})
	res, err := s.boxPlan(ctx, raw, nil)
	if err != nil {
		if errors.Is(err, errNoTemplate) {
			return boxPlanHTTPResponse{}, http.StatusConflict, err
		}
		return boxPlanHTTPResponse{}, 0, err
	}
	out := boxPlanHTTPResponse{Environment: req.Environment, Branch: req.Branch, Logins: unqualifiedGrants(logins), Egress: egressMode, Domains: domains}
	out.Plan = res.(api.Plan)
	if out.Egress == "" && s.isolatedEnvironment(req.Environment) {
		out.Egress = keys.EgressDeny
		if e, err := s.store.environment(req.Environment); err == nil {
			versions, _ := s.store.templates(e.ID)
			if len(versions) > 0 {
				out.Egress, out.Domains, err = s.isolatedNetwork(e, versions[0].Version)
				if err != nil {
					return boxPlanHTTPResponse{}, 0, err
				}
			}
		}
	}
	if out.Egress == "" {
		out.Egress = keys.EgressOpen
		if cfg, err := s.settings(); err == nil && cfg.String("network.egress") != "" {
			out.Egress = keys.EgressMode(cfg.String("network.egress"))
		}
	}
	if req.Thread != nil {
		tp := s.createThreadParams("", *req.Thread)
		if tp.Agent == "" && tp.Cmd == "" {
			tp.Agent = s.profileDefaultAgent(out.Profile)
		}
		if tp.Cmd == "" && tp.Model == "" && tp.Provider == "" {
			tp.Model = s.profileModel(out.Profile, tp.Agent)
		}
		out.Agent, out.Cmd, out.Model, out.Provider, out.Autonomy = tp.Agent, tp.Cmd, tp.Model, tp.Provider, tp.Autonomy
		if out.Autonomy == "" {
			out.Autonomy = agents.AutonomyFull
		}
	}
	return out, http.StatusOK, nil
}
