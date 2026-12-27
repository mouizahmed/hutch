package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/names"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func (s *Server) apiMux() rpc.Mux {
	mux := rpc.Mux{
		api.MachineLead:        s.machineLead,
		api.BoxList:            s.boxList,
		api.BoxBoot:            s.asOp(api.OpBoot, boxIDParam, s.boxBoot),
		api.BoxFork:            s.nameCopy(s.asOp(api.OpFork, boxIDParam, s.boxFork)),
		api.EnvironmentList:    s.environmentList,
		api.BoxSleep:           s.boxSleep,
		api.BoxWake:            s.boxWake,
		api.BoxRm:              s.boxRm,
		api.BoxExec:            s.boxExec,
		api.BoxExecDetach:      s.boxExecDetach,
		api.BoxCommand:         s.boxCommand,
		api.BoxConsole:         s.boxConsole,
		api.BoxStatus:          s.boxStatus,
		api.ThreadNew:          s.threadNew,
		api.ThreadRm:           s.threadRm,
		api.ThreadRename:       s.threadRename,
		api.ThreadResume:       s.threadResume,
		api.ThreadSend:         s.threadSend,
		api.ConfigGet:          s.configGet,
		api.TokenCreate:        s.tokenCreate,
		api.TokenList:          s.tokenList,
		api.TokenRm:            s.tokenRm,
		api.WebhookAdd:         s.webhookAdd,
		api.WebhookList:        s.webhookList,
		api.WebhookRm:          s.webhookRm,
		api.WebhookTest:        s.webhookTest,
		api.ShareCreate:        s.shareCreate,
		api.ShareList:          s.shareList,
		api.ShareRm:            s.shareRm,
		api.APIInfo:            s.apiInfo,
		api.WebLogin:           s.webLogin,
		api.UserGet:            s.userGet,
		api.UserPutConfig:      s.userPutConfig,
		api.ProviderList:       s.providerRPC(s.httpProviderList, "provider", providerBody[struct{}]),
		api.ProviderAdd:        s.providerRPC(s.httpProviderAdd, "provider", providerBody[api.ProviderAddParams]),
		api.ProviderRm:         s.providerRPC(s.httpProviderRm, "provider", providerBody[struct{}]),
		api.ProviderKeyPut:     s.providerRPC(s.httpProviderKeyPut, "provider", providerBody[api.ProviderKeyParams]),
		api.ProviderKeyRm:      s.providerRPC(s.httpProviderKeyRm, "provider", providerBody[struct{}]),
		api.ProviderKeyUse:     s.providerRPC(s.httpProviderKeyUse, "provider", providerBody[api.ProviderKeyUseParams]),
		api.ProviderOAuth:      s.providerRPC(s.httpProviderOAuth, "provider", providerBody[api.ProviderOAuthParams]),
		api.ProviderSignInRm:   s.providerRPC(s.httpProviderSignInRemove, "provider", providerBody[struct{}]),
		api.ProviderSignInUse:  s.providerRPC(s.httpProviderSignInUse, "provider", providerBody[api.ProviderSignInParams]),
		api.AgentProvider:      s.providerRPC(s.httpAgentProvider, "agent", providerBody[api.AgentProviderParams]),
		api.AuthOAuthStart:     s.githubOAuthStartRPC,
		api.AuthOAuthComplete:  s.authOAuthComplete,
		api.AuthUsage:          s.authUsage,
		api.MCPOAuthList:       s.mcpOAuthListRPC,
		api.MCPOAuthStart:      s.mcpOAuthStartRPC,
		api.MCPOAuthComplete:   s.mcpOAuthCompleteRPC,
		api.MCPOAuthLogout:     s.mcpOAuthLogoutRPC,
		api.MCPList:            s.mcpListRPC,
		api.MCPPut:             s.mcpPutRPC,
		api.MCPRm:              s.mcpRmRPC,
		api.MCPFound:           s.mcpFoundRPC,
		api.MCPPromote:         s.mcpPromoteRPC,
		api.ProfileList:        s.profileList,
		api.ProfileCreate:      s.profileCreate,
		api.ProfileUpdate:      s.profileUpdate,
		api.ProfileRm:          s.profileRm,
		api.ProfileDefault:     s.profileDefault,
		api.CheckProvider:      rpc.Typed(s.checkThreadProvider),
		api.ModelsList:         s.modelsList,
		api.TemplateList:       s.templateList,
		api.TemplateRm:         s.templateRm,
		api.TemplateUse:        s.templateUse,
		api.MCPMessage:         s.mcpMessage,
		api.EnvironmentRm:      s.environmentRm,
		api.EnvironmentProfile: rpc.Typed(s.environmentProfile),
		api.EnvironmentGitHub:  rpc.Typed(s.environmentGitHub),
		api.GitHubList:         rpc.Typed(s.githubList),
		api.GitHubAdd:          rpc.Typed(s.githubAdd),
		api.GitHubUpdate:       rpc.Typed(s.githubUpdate),
		api.GitHubRm:           rpc.Typed(s.githubRm),
		api.GitHubMain:         rpc.Typed(s.githubMain),
		api.ConfigPut:          s.configPut,
		api.ServerInit:         s.serverInit,
		api.ServerGC:           s.asOp(api.OpGC, nil, s.serverGC),
		api.BoxMove:            s.asOp(api.OpMove, boxIDParam, s.boxMove),
		api.BoxProfile:         rpc.Typed(s.setBoxProfile),
		api.BoxResize:          s.asOp(api.OpResize, boxIDParam, s.boxResize),
		api.BoxPlan:            s.boxPlan,
		api.WorkerRm:           s.workerRm,
		api.WorkerDrain:        rpc.Typed(s.workerDrain),
		api.BucketGet:          s.bucketGet,
		api.BucketKey:          rpc.Typed(s.bucketKey),
		api.Hello:              s.hello,
		api.NotifyTest:         s.notifyTest,
		api.Doctor:             s.doctor,
		api.TailnetGet:         rpc.Typed(s.tailnetStatus),
		api.TailnetUp:          rpc.Typed(s.tailnetUp),
		api.TailnetDown:        rpc.Typed(s.tailnetDown),
		api.DoctorTemplate:     s.asOp(api.OpTemplateDoctor, s.templateBoxParam, s.doctorTemplate),
		api.KeysIdentity:       s.keysIdentity,
		api.SizesList:          rpc.Typed(s.sizesList),
		api.WorkerList:         s.workerList,
		api.MachineToken:       s.machineToken,
		api.MachineLogs:        s.machineLogs,
		api.MachineMetrics:     s.machineMetricsRPC,
		api.OperationList:      s.operationList,
		api.OperationGet:       s.operationGet,
		api.OperationCancel:    s.operationCancel,
		api.OperationGiveUp:    s.operationGiveUp,
	}
	s.gated(mux)
	return mux
}

func (s *Server) boxList(ctx context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	all, err := s.store.boxes()
	if err != nil {
		return nil, err
	}
	// A machine's default template isn't anyone's box, and a snapshot isn't one.
	boxes := all[:0]
	grants, err := s.store.allBoxCredentials()
	if err != nil {
		return nil, err
	}
	accounts, err := s.githubAccounts()
	if err != nil {
		return nil, err
	}
	links, err := s.store.environmentAccounts()
	if err != nil {
		return nil, err
	}
	for _, b := range all {
		if b.Kind != api.BoxDefault && b.Kind != api.BoxSnapshot {
			b.Profile = keys.GrantProfile(grants[b.ID])
			if a := accounts.forBox(b.Environment, links); a != nil && grantsGitHub(grants[b.ID]) {
				b.GitHub = a.Login
			}
			boxes = append(boxes, b)
		}
	}
	ws, err := s.store.workers()
	if err != nil {
		return nil, err
	}
	names, lost := map[string]string{}, map[string]string{}
	for _, w := range ws {
		if !w.Gone {
			names[w.ID] = w.Name
		} else {
			// Its boxes restore on another machine when used.
			lost[w.ID] = w.Name + " (lost)"
		}
	}
	usage := map[string][]api.BoxUsage{}
	for _, u := range s.usage() {
		usage[u.Box] = append(usage[u.Box], api.BoxUsage{Login: u.Login, Requests: u.Requests, Errors: u.Errors,
			InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, LastUsed: u.LastUsed})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range boxes {
		boxes[i].Usage = usage[boxes[i].ID]
		if len(names) > 1 {
			boxes[i].Machine = cmp.Or(names[boxes[i].Worker], lost[boxes[i].Worker])
		}
		// A sleeping box's threads keep their last titles, without live states.
		if boxes[i].State != api.BoxRunning {
			for j := range boxes[i].Threads {
				boxes[i].Threads[j].State = ""
			}
		}
		s.showVerifying(&boxes[i])
		g := s.gitStates[boxes[i].ID]
		boxes[i].Changes, boxes[i].Unpushed, boxes[i].Added, boxes[i].Removed = g.Changes, g.Unpushed, g.Added, g.Removed
	}
	return boxes, nil
}

func (s *Server) workerList(ctx context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	ws, err := s.store.listedWorkers()
	if err != nil {
		return nil, err
	}
	boxes, err := s.store.boxes()
	if err != nil {
		return nil, err
	}
	reserved := map[string]int{}
	for _, b := range boxes {
		if b.State == api.BoxRunning {
			reserved[b.Worker] += b.MemMiB
		}
	}
	s.mu.Lock()
	for i := range ws {
		ws[i].ReservedMiB = reserved[ws[i].ID]
		ws[i].Lead = ws[i].ID == s.local
		if w := s.workers[ws[i].ID]; w != nil {
			ws[i].Online, ws[i].Disk, ws[i].NoBoxes = true, w.info.Disk, w.info.NoBoxes
			if w.memTotal > 0 {
				ws[i].UsedMiB = w.memTotal - w.memAvailable
			}
			ws[i].Load = cloneLoad(w.load)
			ws[i].MemPressure = clonePressure(w.memPressure)
		}
	}
	s.mu.Unlock()
	return ws, nil
}

// callForBox sends a box call to a worker and records the box it returns.
func (s *Server) callForBox(ctx context.Context, w *workerConn, method string, params any) (api.Box, error) {
	var b api.Box
	if p, ok := params.(api.IDParams); ok {
		var done func()
		ctx, done = s.overtakable(ctx, p.ID)
		defer done()
	}
	if err := rpc.Call(ctx, w.sess, method, params, &b); err != nil {
		if cause := context.Cause(ctx); errors.Is(cause, errForced) {
			err = rpc.Errorf(rpc.Conflict, "called off, as %w", cause)
		}
		return b, err
	}
	b.Worker, b.Environment = w.id, userEnvironment(b.Environment)
	// Whether it's being created is the lead's to say.
	b.Creating = ""
	// A box made with a ttl has its expiry from the moment it exists, not
	// after its setup: a caller that listed or lost it meanwhile finds it with
	// one, and a lead that stops mid-setup leaves none without.
	var err error
	if pe, ok := ctx.Value(pendingExpiryKey{}).(pendingExpiry); ok && pe.id == b.ID {
		err = s.store.putBoxExpiring(b, time.Now().UTC().Add(pe.ttl))
	} else {
		err = s.store.putBox(b)
	}
	if err != nil {
		return b, err
	}
	s.store.event(b.ID, method, string(b.State))
	b.Rev = 0
	return b, s.recordNewNetwork(ctx, b, params)
}

// recordNewNetwork records the network policy of a box just booted or forked
// (params; other calls make no box): the one its worker says it has, else the
// one asked for. A box whose policy can't be recorded is removed.
func (s *Server) recordNewNetwork(ctx context.Context, b api.Box, params any) error {
	var egress keys.EgressMode
	var domains, allow []string
	var inbound api.InboundMode
	switch p := params.(type) {
	case api.BootParams:
		egress, domains, allow = p.Egress, p.Domains, p.Allow
	case api.ForkParams:
		egress, domains, allow, inbound = p.Egress, p.Domains, p.Allow, p.Inbound
	default:
		return nil
	}
	if b.Egress != "" {
		egress, domains, allow = b.Egress, b.Domains, b.Allow
	}
	err := s.store.recordBoxNetwork(b.ID, cmp.Or(egress, keys.EgressOpen), domains, allow, inbound)
	if err == nil {
		return nil
	}
	rm, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if rerr := s.removeBox(rm, b.ID); rerr != nil {
		log.Printf("removing %s, which failed: %v", b.ID, rerr)
	}
	return fmt.Errorf("record the network policy of %s: %w", b.ID, err)
}

// bootFailed records a boot the worker took on and couldn't finish: it keeps
// the VM's disk and console to read, so the box stays, failed. A request the
// worker refused (a bad name, one taken) leaves nothing.
func (s *Server) bootFailed(w *workerConn, p api.BootParams, err error) error {
	if rpc.KindOf(err) == "" {
		s.store.putBox(api.Box{ID: p.ID, Worker: w.id, State: api.BoxFailed, Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()})
		s.store.event(p.ID, api.BoxBoot, "failed: "+err.Error())
	}
	return err
}

// finish runs a new box's setup. A box exists only when making it worked: if
// setup fails, or its caller gives up, the box is removed, and the failure kept
// in its events.
func (s *Server) finish(ctx context.Context, id, method string, setup func() error) error {
	err := setup()
	// A delete that called the create off removes the box itself.
	if deleted := deletedWhileCreating(ctx, id); deleted != nil {
		s.store.event(id, method, "failed: "+deleted.Error())
		return deleted
	}
	if err == nil {
		return nil
	}
	s.store.event(id, method, "failed: "+err.Error())
	log.Printf("setup %s (%s): kind=%q: %v", id, method, rpc.KindOf(err), err)
	rm, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if rerr := s.removeBox(rm, id); rerr != nil {
		log.Printf("removing %s, which failed: %v", id, rerr)
	}
	return err
}

// deletedWhileCreating is the answer of a create, whose context ctx is, that a
// delete called off.
func deletedWhileCreating(ctx context.Context, id string) error {
	if !errors.Is(context.Cause(ctx), errRemoved) {
		return nil
	}
	return rpc.Errorf(rpc.Conflict, "%s was deleted while it was being created", id)
}

// pendingExpiry is the ttl a create asked for, carried in its context to
// callForBox, which starts it when the box named id first exists, not when the
// create began (it may wait for room).
type pendingExpiry struct {
	id  string
	ttl time.Duration
}

type pendingExpiryKey struct{}

// createWithExpiry reserves the name while create runs. If ttl is set, the
// expiry is recorded as the box appears, or after create returns.
func (s *Server) createWithExpiry(ctx context.Context, id, ttl string, create func(context.Context) (any, error)) (any, error) {
	d, err := parseTokenTTL(ttl)
	if err != nil {
		return nil, err
	}
	if _, taken := s.creatingNames.LoadOrStore(id, struct{}{}); taken {
		return nil, rpc.Errorf(rpc.Conflict, "box %q is already being created", id)
	}
	defer s.creatingNames.Delete(id)
	cctx := ctx
	if d > 0 && id != "" {
		cctx = context.WithValue(ctx, pendingExpiryKey{}, pendingExpiry{id, d})
	}
	res, err := create(cctx)
	if err != nil || d == 0 {
		return res, err
	}
	b := res.(api.Box)
	if cctx != ctx && b.ID == id {
		if stored, err := s.store.box(b.ID); err == nil && stored.Expires != nil {
			b.Expires = stored.Expires
			return b, nil
		}
	}
	exp := time.Now().UTC().Add(d)
	if err := s.store.setBoxExpiry(b.ID, exp); err != nil {
		rm, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = s.removeBox(rm, b.ID)
		return nil, err
	}
	b.Expires = &exp
	return b, nil
}

func (s *Server) boxBoot(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.BootParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.createWithExpiry(ctx, p.ID, p.TTL, func(ctx context.Context) (any, error) { return s.bootBox(ctx, params, out) })
}

func (s *Server) bootBox(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.BootParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	if err := s.checkNewName(p.ID); err != nil {
		return nil, err
	}
	n := &newBox{
		row:        fromImage,
		ForkParams: api.ForkParams{ID: p.ID, Idle: p.Idle, Egress: p.Egress, Domains: p.Domains, Credentials: p.Credentials, Profile: p.Profile, Worker: p.Worker, VCPUs: p.VCPUs, MemMiB: p.MemMiB},
		image:      cmp.Or(p.Image, api.DefaultImage), diskBytes: p.DiskBytes,
	}
	switch {
	case p.Agents && n.image == api.DefaultImage:
		n.row = fromDefaultImage
	case !p.Agents:
		n.row.agents = agentsInDisk
	}
	stdout, stderr := out.Writers()
	b, _, err := s.makeBox(ctx, n, stdout, stderr)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func (s *Server) boxFork(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.ForkParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.createWithExpiry(ctx, p.ID, p.TTL, func(ctx context.Context) (any, error) { return s.forkBox(ctx, params, out) })
}

func (s *Server) forkBox(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.ForkParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	if err := s.checkNewName(p.ID); err != nil {
		return nil, err
	}
	if p.FromWorktree != "" && p.WorkFrom == "" {
		return nil, errFromWorktree
	}
	n := &newBox{}
	stdout, stderr := out.Writers()
	if from := cmp.Or(p.WorkFrom, p.Source); from != "" {
		// Refused, not waited for: an on-create.sh may run for an hour.
		if err := s.refuseCreating(ctx, from); err != nil {
			return nil, err
		}
		if err := s.bringBack(ctx, from, stderr); err != nil {
			return nil, err
		}
		// A copy is made from the box as it is once whatever changes it has ended,
		// and holds it until it has what it needs.
		var release func()
		var err error
		if ctx, release, err = s.share(ctx, from, stderr); err != nil {
			return nil, err
		}
		n.taken = release
		defer release()
	}
	if p.WorkFrom != "" {
		if p.Environment != "" || p.Source != "" || p.Base != "" || p.Branch != "" || p.Commit != "" || p.Delta != nil {
			return nil, rpc.Errorf(rpc.Invalid, "work_from selects the environment and branch")
		}
		live, err := s.liveBoxSource(p.WorkFrom)
		if err != nil {
			return nil, err
		}
		n.source, p.Environment = live, live.Environment
	}
	var err error
	if p.Environment, err = s.resolveEnvironmentRef(p.Environment); err != nil {
		return nil, err
	}
	n.ForkParams = p
	if p.Environment != "" {
		unpin, err := s.newFromTemplate(n)
		if err != nil {
			return nil, err
		}
		defer unpin()
	} else if err := s.newCopy(n); err != nil {
		return nil, err
	}
	b, _, err := s.makeBox(ctx, n, stdout, stderr)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// newFromTemplate makes n a box of its environment's template version in use,
// which stays pinned until n records it or the caller unpins.
func (s *Server) newFromTemplate(n *newBox) (unpin func(), err error) {
	v, unpin, err := s.selectTemplate(n.Environment)
	if err != nil {
		return nil, err
	}
	n.row, n.version, n.unpin = fromTemplate, v, unpin
	if n.WorkFrom != "" {
		n.row = fromWork
	}
	if n.env, err = s.store.environment(n.Environment); err == nil {
		n.meta, err = s.store.meta(v.Box)
	}
	if err != nil {
		unpin()
		return nil, err
	}
	n.netEnv = n.env
	n.meta.environment, n.meta.kind, n.meta.version, n.meta.isolated = n.env.ID, api.BoxWork, v.Version, n.env.Isolated
	return unpin, nil
}

// newCopy makes n a copy of box n.Source. A copy of a box someone works in is
// in its environment too.
func (s *Server) newCopy(n *newBox) error {
	src, err := s.store.box(n.Source)
	if err != nil {
		return err
	}
	n.row, n.source = fromBoxCopy, src
	if src.Kind == api.BoxSnapshot {
		n.row = fromSnapshot
	}
	// A version holds its environment's secret files: a copy of the disk would
	// be a box in no environment with them.
	if src.Kind == api.BoxVersion || !src.Kind.Yours() && s.isolatedEnvironment(src.Environment) {
		return rpc.Errorf(rpc.Invalid, "%s is a template: make boxes of it by naming the environment", src.ID)
	}
	if src.Environment != "" {
		n.netEnv, err = s.store.environment(src.Environment)
		if err != nil && rpc.KindOf(err) != rpc.NotFound {
			return err
		}
	}
	if !src.Kind.Yours() || src.Environment == "" {
		n.row.code = codeNone
		if n.Branch != "" && n.Delta == nil {
			return rpc.Errorf(rpc.Invalid, "%s is in no environment, so its copy has no branch to name", src.ID)
		}
		return nil
	}
	if n.Branch != "" && len(n.netEnv.Repos) == 0 {
		return rpc.Errorf(rpc.Invalid, "branch doesn't apply: the environment of %s has no repository, so its copy has no branch to name", src.ID)
	}
	if strings.HasPrefix(n.Branch, "-") {
		return rpc.Errorf(rpc.Invalid, "invalid branch name %q", n.Branch)
	}
	n.env, n.Path = n.netEnv, cmp.Or(n.Path, src.Path)
	n.env.ID = src.Environment
	if n.meta, err = s.store.meta(src.ID); err != nil {
		return err
	}
	n.meta.kind, n.meta.isolated = api.BoxWork, n.env.Isolated
	return nil
}

// nameCopy names a copy after its source when it is given no name, before the
// operation is recorded on it.
func (s *Server) nameCopy(next rpc.Handler) rpc.Handler {
	return func(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
		var p api.ForkParams
		if err := rpc.Decode(params, &p); err != nil {
			return nil, err
		}
		if p.ID = strings.TrimSpace(p.ID); p.ID == "" && p.Source != "" {
			p.ID = copyName(p.Source)
		}
		raw, err := json.Marshal(p)
		if err != nil {
			return nil, err
		}
		return next(ctx, raw, out)
	}
}

// bringBack restores box id from the bucket when the machine it was on is lost, for
// a copy of it, which doesn't wake it.
func (s *Server) bringBack(ctx context.Context, id string, out io.Writer) error {
	b, err := s.store.box(id)
	if err != nil || !b.Kind.Yours() {
		return err
	}
	if _, err := s.worker(b.Worker); err == nil {
		return nil
	}
	ctx, release, err := s.hold(ctx, id, holdOpen, "being restored", out)
	if err != nil {
		return err
	}
	defer release()
	_, _, err = s.boxWorker(ctx, b)
	return err
}

func copyName(source string) string {
	return names.Fit(source, "-fork-"+randomHex(2), names.Max)
}

func (s *Server) workerFor(id string) (*workerConn, error) {
	b, err := s.store.box(id)
	if err != nil {
		return nil, err
	}
	return s.worker(b.Worker)
}

func (s *Server) boxSleep(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.IDParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	_, stderr := out.Writers()
	if err := s.refuseCreating(ctx, p.ID); err != nil {
		return nil, err
	}
	ctx, release, err := s.holdBox(ctx, p.ID, errSlept, holdSleep, "being put to sleep", stderr)
	if err != nil {
		return nil, err
	}
	defer release()
	b, err := s.store.box(p.ID)
	if err != nil {
		return nil, err
	}
	if err := notVersion(b); err != nil {
		return nil, err
	}
	// Asleep already, as after another sleep or the move it interrupted.
	if b.State.Sleeping() {
		return b, nil
	}
	w, err := s.worker(b.Worker)
	if err != nil {
		return nil, err
	}
	return s.callForBox(ctx, w, api.BoxSleep, p)
}

func (s *Server) boxWake(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.IDParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	_, stderr := out.Writers()
	if err := s.settled(ctx, p.ID, stderr); err != nil {
		return nil, err
	}
	b, err := s.store.box(p.ID)
	if err != nil {
		return nil, err
	}
	if !b.State.Sleeping() {
		if _, err := s.worker(b.Worker); err == nil {
			return nil, rpc.Errorf(rpc.Conflict, "box %q is %s", p.ID, b.State)
		}
	}
	if _, err := s.awake(ctx, p.ID); err != nil {
		return nil, err
	}
	return s.store.box(p.ID)
}

// notVersion refuses to touch a template version: boxes fork from it as it is.
func notVersion(b api.Box) error {
	switch b.Kind {
	case api.BoxVersion:
		return fmt.Errorf("%s is a frozen template version; use hutch template shell", b.ID)
	case api.BoxSnapshot:
		return rpc.Errorf(rpc.Conflict, "%s is a snapshot, which never runs: start a box from it with hutch new --from %s, or delete it with hutch snapshot rm %s", b.ID, b.ID, b.ID)
	case api.BoxDefault:
		return fmt.Errorf("%s is this machine's default template, which hutchd manages", b.ID)
	case api.BoxWork, api.BoxTemplate:
	}
	return nil
}

func (s *Server) boxRm(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.RmParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	b, err := s.store.box(p.ID)
	if err != nil {
		return nil, err
	}
	if err := notVersion(b); err != nil {
		return nil, err
	}
	// A box still being set up holds no work of yours.
	if !p.Force && b.Creating != api.CreatingSetup {
		if err := s.unsavedWork(p.ID); err != nil {
			return nil, err
		}
	}
	_, stderr := out.Writers()
	why := errRemoved
	if p.Force {
		why = errForced
	}
	ctx, release, err := s.holdBox(ctx, p.ID, why, holdRemove, "being deleted", stderr)
	if err != nil {
		return nil, err
	}
	defer release()
	still, err := s.removeBoxes(ctx, []string{p.ID}, nil)
	return api.RmResult{Pending: still}, err
}

// unsavedWork refuses to remove a box whose latest git report has work that is
// only in the box: uncommitted files or commits on no remote.
func (s *Server) unsavedWork(id string) error {
	s.mu.Lock()
	g := s.gitStates[id]
	s.mu.Unlock()
	if g.Changes == 0 && g.Unpushed == 0 {
		return nil
	}
	return rpc.Errorf(rpc.Conflict, "%s has %s and %s that are only in the box; remove it with force to lose them",
		id, countOf(g.Unpushed, "unpushed commit"), countOf(g.Changes, "uncommitted file"))
}

func countOf(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

type wakeCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	w       *workerConn
	err     error
}

// awake returns the worker of a box, waking the box first if it is asleep. Callers
// that find it waking wait for that wake, which continues while any caller waits
// and cancels once the last waiter gives up.
func (s *Server) awake(ctx context.Context, id string) (*workerConn, error) {
	b, err := s.store.box(id)
	if err != nil {
		return nil, err
	}
	if err := notVersion(b); err != nil {
		return nil, err
	}
	if err := s.usable(ctx, b); err != nil {
		return nil, err
	}
	// A box being slept, resized or removed is used as that leaves it.
	if err := s.settled(ctx, id, nil); err != nil {
		return nil, err
	}
	created := b.Created
	if b, err = s.store.box(id); err != nil {
		return nil, err
	}
	w, err := s.wakeShared(ctx, b)
	if err != nil {
		return nil, err
	}
	// What waited is forwarded by name, and a wait is long enough for the box to
	// be removed and its name used again.
	if now, err := s.store.box(id); err != nil || !now.Created.Equal(created) {
		return nil, rpc.Errorf(rpc.NotFound, "no box %q: it was removed", id)
	}
	return w, nil
}

// wakeShared wakes b once for all who ask while it sleeps.
func (s *Server) wakeShared(ctx context.Context, b api.Box) (*workerConn, error) {
	id := b.ID
	// A holder wakes it itself: a wake shared with others would wait for it.
	if !b.State.Sleeping() || s.held(ctx, id) != nil {
		return s.wake(ctx, b)
	}
	s.mu.Lock()
	c := s.wakes[id]
	if c == nil {
		wctx, cancel := context.WithCancel(context.Background())
		c = &wakeCall{done: make(chan struct{}), cancel: cancel}
		s.wakes[id] = c
		go func() {
			defer cancel()
			c.w, c.err = s.wake(wctx, b)
			s.mu.Lock()
			if s.wakes[id] == c {
				delete(s.wakes, id)
			}
			s.mu.Unlock()
			close(c.done)
		}()
	}
	c.waiters++
	s.mu.Unlock()
	select {
	case <-c.done:
		return c.w, c.err
	case <-ctx.Done():
		s.mu.Lock()
		c.waiters--
		if c.waiters == 0 {
			if s.wakes[id] == c {
				delete(s.wakes, id)
			}
			c.cancel()
		}
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *Server) wake(ctx context.Context, b api.Box) (*workerConn, error) {
	id := b.ID
	cur, err := s.store.box(id)
	if err != nil {
		return nil, err
	}
	b = cur
	if b.State == api.BoxRunning {
		if w, err := s.worker(b.Worker); err == nil {
			return w, nil
		}
	}
	if b.State.Sleeping() {
		var release func()
		var err error
		_, release, err = s.admitWake(ctx, b)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	// Past the queue a holder waited in, it can't be called off.
	if err := s.commit(ctx, id); err != nil {
		return nil, err
	}
	// Taken after the queue, which may itself move the box.
	ctx, release, err := s.holdBox(ctx, id, errWoken, holdOpen, "being woken", nil)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, done := s.overtakable(ctx, id)
	defer done()
	if b, err = s.store.box(id); err != nil {
		return nil, err
	}
	w, b, err := s.boxWorker(ctx, b)
	if err != nil {
		return nil, err
	}
	if b.State.Sleeping() {
		// The worker's own record may be older than the lead's: it was offline
		// for a change, or restored the box from a backup.
		if err := s.syncNetwork(ctx, w, id); err != nil {
			return nil, fmt.Errorf("wake %s: %w", id, err)
		}
		if _, err := s.callForBox(ctx, w, api.BoxWake, api.IDParams{ID: id}); err != nil {
			return nil, fmt.Errorf("wake %s: %w", id, err)
		}
		s.refreshCredentials(ctx, w, id)
	}
	return w, nil
}

func (s *Server) boxExec(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.ExecParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	stdout, stderr := out.Writers()
	if err := s.settled(ctx, p.ID, stderr); err != nil {
		return nil, err
	}
	w, err := s.awake(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	defer s.trackCommand(p, "")()
	code, err := s.exec(ctx, w, p, nil, stdout, stderr)
	if err != nil {
		return nil, err
	}
	return rpc.ExitCode(code), nil
}

func (s *Server) boxConsole(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.ConsoleParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	w, err := s.workerFor(p.ID)
	if err != nil {
		return nil, err
	}
	return rpc.Relay(ctx, w.sess, api.BoxConsole, params, out)
}

// machineLogs relays a machine's hutchd log from the machine itself, which
// reads only its own unit.
func (s *Server) machineLogs(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.MachineLogsParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	w, err := s.worker(p.ID)
	if err != nil {
		return nil, rpc.Errorf(rpc.NotFound, "%v", err)
	}
	return rpc.Relay(ctx, w.sess, api.MachineLogs, params, out)
}

func (s *Server) apiStreams() rpc.Streams {
	return rpc.Streams{
		api.BoxPTY:    s.boxPTY,
		api.BoxAttach: s.boxAttach,
		api.BoxSerial: s.boxSerial,
		api.BoxDial:   s.boxDial,
		api.BoxExecIn: s.boxExecIn,
		api.BoxRun:    s.boxRunStream,
		api.Events:    s.eventStream,
		api.V1:        s.v1Stream,
	}
}

// dialBoxPort opens a TCP stream to port inside boxID, waking the box if asleep
// up to ports.wake_wait (bounded by ports.parked_max).
func (s *Server) dialBoxPort(ctx context.Context, boxID string, port int) (net.Conn, error) {
	b, err := s.store.box(boxID)
	if err != nil {
		return nil, err
	}
	if err := s.usable(ctx, b); err != nil {
		return nil, err
	}
	// One being slept or resized is waited for as a sleeping one is.
	if kind, _ := s.kindOf(boxID); b.State != api.BoxRunning || kind != holdOpen {
		c, err := s.settings()
		if err != nil {
			return nil, err
		}
		max := c.Int("ports.parked_max")
		s.mu.Lock()
		full := int64(s.parked) >= max
		if !full {
			s.parked++
		}
		s.mu.Unlock()
		if full {
			return nil, fmt.Errorf("%s is asleep and %d connections are already waiting for boxes to wake (ports.parked_max)", boxID, max)
		}
		defer func() {
			s.mu.Lock()
			s.parked--
			s.mu.Unlock()
		}()
		wctx, cancel := context.WithTimeout(ctx, c.Duration("ports.wake_wait"))
		_, err = s.awake(wctx, boxID)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("wake %s for port %d: %w", boxID, port, err)
		}
	}
	w, err := s.workerFor(boxID)
	if err != nil {
		return nil, err
	}
	return rpc.OpenStream(ctx, w.sess, api.BoxDial, api.DialParams{ID: boxID, Port: port})
}

// boxDial connects to a port in a box, waking it if it sleeps: the connection
// waits up to ports.wake_wait, with at most ports.parked_max waiting on the machine.
func (s *Server) boxDial(ctx context.Context, params json.RawMessage, conn net.Conn) error {
	var p api.DialParams
	if err := rpc.Decode(params, &p); err != nil {
		return err
	}
	wc, err := s.dialBoxPort(ctx, p.ID, p.Port)
	if err != nil {
		return err
	}
	rpc.Splice(conn, wc)
	return nil
}

func (s *Server) boxStatus(ctx context.Context, params json.RawMessage, out *rpc.Out) (any, error) {
	var p api.IDParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	w, err := s.workerFor(p.ID)
	if err != nil {
		return nil, err
	}
	return rpc.Relay(ctx, w.sess, api.BoxStatus, params, out)
}

func (s *Server) relayBoxStream(ctx context.Context, boxID, method string, params any, conn net.Conn, wakeFirst bool, eventKind, eventMsg string) error {
	var (
		w   *workerConn
		err error
	)
	if wakeFirst {
		w, err = s.awake(ctx, boxID)
	} else {
		w, err = s.workerFor(boxID)
	}
	if err != nil {
		return err
	}
	wc, err := rpc.OpenStream(ctx, w.sess, method, params)
	if err != nil {
		return err
	}
	go s.store.event(boxID, eventKind, eventMsg)
	rpc.Splice(conn, wc)
	return nil
}

// boxSerial does not wake the box: the serial console is for boxes whose guest is broken.
func (s *Server) boxSerial(ctx context.Context, params json.RawMessage, conn net.Conn) error {
	var p api.ConsoleParams
	if err := rpc.Decode(params, &p); err != nil {
		return err
	}
	return s.relayBoxStream(ctx, p.ID, api.BoxSerial, p, conn, false, api.BoxSerial, "")
}

// boxExecIn is exec with the caller's input: Input frames in, Response out.
func (s *Server) boxExecIn(ctx context.Context, params json.RawMessage, conn net.Conn) error {
	var p api.ExecParams
	if err := rpc.Decode(params, &p); err != nil {
		return err
	}
	w, err := s.awake(ctx, p.ID)
	if err != nil {
		return err
	}
	s.store.event(p.ID, api.BoxExec, strings.Join(p.Argv, " "))
	return guestproto.ServeExec(ctx, conn, func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		defer s.trackCommand(p, "")()
		return s.exec(ctx, w, p, stdin, stdout, stderr)
	})
}

func (s *Server) boxPTY(ctx context.Context, params json.RawMessage, conn net.Conn) error {
	var p api.PTYParams
	if err := rpc.Decode(params, &p); err != nil {
		return err
	}
	return s.relayBoxStream(ctx, p.ID, api.BoxPTY, p, conn, true, api.BoxPTY, strings.Join(p.Argv, " "))
}

func (s *Server) boxAttach(ctx context.Context, params json.RawMessage, conn net.Conn) error {
	var p api.AttachParams
	if err := rpc.Decode(params, &p); err != nil {
		return err
	}
	return s.relayBoxStream(ctx, p.ID, api.BoxAttach, p, conn, true, api.BoxAttach, strconv.Itoa(p.N))
}
