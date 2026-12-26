package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// need is what a box needs from a worker.
type need struct {
	memMiB, vcpus int
	// class is the snapshot class its memory was taken on; with strict (a fork) only
	// that class will do, otherwise another class means a cold boot.
	class  string
	strict bool
	// version is the template version box it forks from: a worker that has it
	// starts the box without downloading it.
	version string
	// avoid is a worker it mustn't go to: the one it moves off.
	avoid string
	// spread prefers the emptiest worker to the fullest (placement.order).
	spread bool
	// asleep: it moves and stays asleep, so it needs a machine big enough for it,
	// not room among the awake boxes there.
	asleep bool
	// admitted: a wake already counted against limits.awake_boxes.
	admitted bool
	// yield: a background task that gives way whenever a user box is queued.
	yield bool
}

func (n need) String() string { return fmt.Sprintf("%d vCPU, %s", n.vcpus, mib(n.memMiB)) }

func mib(m int) string {
	if m%1024 == 0 {
		return fmt.Sprintf("%d GB", m/1024)
	}
	return fmt.Sprintf("%d MB", m)
}

type candidate struct {
	id      string
	freeMiB int // memory not reserved by awake boxes, after the host's margin
	// admitMiB is what the box takes there as it starts: its size, or on a gVisor
	// machine (where a box takes memory as it uses it) machine.sandbox_start.
	admitMiB   int
	cpus       int
	full       int      // machine.max_boxes, when its awake boxes reach it
	diskOK     bool     // free disk above machine.disk_reserve
	classes    []string // snapshot classes it restores warm
	hasVersion bool
}

// diskAboveReserve: a machine whose disk is below machine.disk_reserve (a
// fraction of its size) takes no more boxes, so snapshots never fill it. One that
// reports no disk is let through.
func diskAboveReserve(d api.Disk, reserve float64) bool {
	return d.Total == 0 || float64(d.Free) >= reserve*float64(d.Total)
}

// why says why a box doesn't fit a worker, or "" when it does.
func (c candidate) why(n need) string {
	switch {
	case c.full > 0:
		return fmt.Sprintf("machine.max_boxes (%d) reached", c.full)
	case c.freeMiB < c.admitMiB:
		return fmt.Sprintf("%s free", mib(max(c.freeMiB, 0)))
	case c.cpus < n.vcpus:
		return fmt.Sprintf("%d vCPUs", c.cpus)
	case !c.diskOK:
		return "disk below machine.disk_reserve"
	case n.strict && n.class != "" && !slices.Contains(c.classes, n.class):
		return "snapshot class " + strings.Join(c.classes, ", ")
	}
	return ""
}

// choose picks a worker for a box: of those it fits, its snapshot class over
// another, one that has its template, then the fullest, so lightly used workers
// empty out (or with spread, the emptiest). It returns -1 if none fits.
func choose(cs []candidate, n need) int {
	best := -1
	for i, c := range cs {
		if c.why(n) == "" && (best < 0 || better(c, cs[best], n)) {
			best = i
		}
	}
	return best
}

func better(a, b candidate, n need) bool {
	if am, bm := slices.Contains(a.classes, n.class), slices.Contains(b.classes, n.class); am != bm {
		return am
	}
	if a.hasVersion != b.hasVersion {
		return a.hasVersion
	}
	if a.freeMiB != b.freeMiB {
		return a.freeMiB < b.freeMiB != n.spread
	}
	return a.id < b.id
}

// place picks a worker for a box (requested, if set) and holds the box's memory
// there until release, so boxes placed at the same time don't all land on the one
// worker that had room for one of them.
func (s *Server) place(n need, requested string) (*workerConn, func(), error) {
	if r := s.superseded.Load(); r != nil {
		return nil, nil, notLead(r)
	}
	if closed, _ := s.gate.state(); closed {
		return nil, nil, errors.New("this machine is handing the lead to another")
	}
	if n.yield && s.queued.Load() > 0 {
		return nil, nil, fmt.Errorf("%w: a box is queued", errNoRoom)
	}
	ws, err := s.store.workers()
	if err != nil {
		return nil, nil, err
	}
	draining := map[string]bool{}
	cfgs := map[string]*config.Config{}
	machine := requested
	for _, w := range ws {
		if w.Gone {
			continue // a removed machine may share a name with a newer one
		}
		draining[w.ID] = w.Draining
		if requested == w.Name {
			requested = w.ID
		} else if requested == w.ID {
			machine = w.Name
		}
		if cfgs[w.ID], err = s.settingsOn(w.ID); err != nil {
			return nil, nil, err
		}
	}
	shared, err := s.settings()
	if err != nil {
		return nil, nil, err
	}
	n.spread = shared.String("placement.order") == "spread"
	on := func(id string) *config.Config {
		if c := cfgs[id]; c != nil {
			return c
		}
		return shared
	}
	boxes, err := s.store.boxes()
	if err != nil {
		return nil, nil, err
	}
	// reserved is what awake boxes take: their full sizes, or with overcommit their
	// measured peaks (full size until measured); promised is always full sizes.
	reserved, promised, awake := map[string]int{}, map[string]int{}, map[string]int{}
	s.mu.Lock()
	for _, b := range boxes {
		if b.State != api.BoxRunning {
			continue
		}
		awake[b.Worker]++
		promised[b.Worker] += b.MemMiB
		if p := s.peaks[b.ID]; on(b.Worker).Float("machine.overcommit") > 1 && p > 0 {
			reserved[b.Worker] += min(p, b.MemMiB)
		} else {
			reserved[b.Worker] += b.MemMiB
		}
	}
	s.mu.Unlock()
	copies := map[string]bool{}
	if n.version != "" {
		ws, err := s.store.versionWorkers(n.version)
		if err != nil {
			return nil, nil, err
		}
		for _, w := range ws {
			copies[w] = true
		}
	}

	running := 0
	for _, b := range boxes {
		if b.State == api.BoxRunning {
			running++
		}
	}
	awakeLimit, err := s.limitInt("limits.awake_boxes")
	if err != nil {
		return nil, nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if n.yield && s.queued.Load() > 0 {
		return nil, nil, fmt.Errorf("%w: a box is queued", errNoRoom)
	}
	if !n.asleep && !n.admitted && int64(running+s.starting) >= awakeLimit {
		return nil, nil, &limitError{"limits.awake_boxes", awakeLimit}
	}
	var cs []candidate
	var conns []*workerConn
	for id, w := range s.workers {
		if (requested != "" && id != requested) || id == n.avoid || draining[id] {
			continue
		}
		cfg := on(id)
		if !cfg.Bool("machine.run_boxes") {
			continue
		}
		margin, reserve := cfg.Percent("machine.memory_margin")/100, cfg.Percent("machine.disk_reserve")/100
		overcommit, high := cfg.Float("machine.overcommit"), cfg.Percent("machine.memory_high")
		sandboxStart := int(cfg.Size("machine.sandbox_start") >> 20)
		full := 0
		if m := int(cfg.Int("machine.max_boxes")); !n.asleep && m > 0 && awake[id]+s.placing[id] >= m {
			full = m
		}
		d := w.info.Disk
		free := int(float64(w.info.MemMiB)*(1-margin)) - reserved[id]
		admit := n.memMiB
		switch {
		case n.asleep:
			free = int(float64(w.info.MemMiB) * (1 - margin))
			if api.GVisorClass(w.info.Class) {
				free = (w.info.MemMiB + 1023) / 1024 * 1024
			}
			free += s.pending[id]
		case api.GVisorClass(w.info.Class):
			// Admitted by what the machine has free, not by boxes' sizes.
			admit = min(n.memMiB, sandboxStart)
			if w.memTotal > 0 {
				free = w.memAvailable - int(float64(w.memTotal)*margin)
				if 100*float64(w.memTotal-w.memAvailable)/float64(w.memTotal) >= high {
					free = 0
				}
			}
		case overcommit > 1:
			free = min(free, int(float64(w.info.MemMiB)*overcommit)-promised[id])
			// A worker under memory pressure takes nothing new.
			if w.memTotal > 0 && 100*float64(w.memTotal-w.memAvailable)/float64(w.memTotal) >= high {
				free = 0
			}
		}
		cs = append(cs, candidate{
			id:         id,
			freeMiB:    free - s.pending[id],
			admitMiB:   admit,
			cpus:       w.info.CPUs,
			full:       full,
			diskOK:     diskAboveReserve(d, reserve),
			classes:    workerClasses(w.info),
			hasVersion: copies[id],
		})
		conns = append(conns, w)
	}
	if requested != "" && len(cs) == 0 {
		if draining[requested] {
			return nil, nil, fmt.Errorf("machine %s is being removed", machine)
		}
		if s.workers[requested] != nil {
			return nil, nil, fmt.Errorf("machine %s doesn't run boxes (machine.run_boxes = false)", machine)
		}
		return nil, nil, fmt.Errorf("machine %s is offline", machine)
	}
	i := choose(cs, n)
	if i < 0 {
		if len(cs) == 0 {
			return nil, nil, fmt.Errorf("%w: no machine is connected", errNoRoom)
		}
		var reasons []string
		for i, c := range cs {
			reasons = append(reasons, fmt.Sprintf("%s: %s", conns[i].info.Name, c.why(n)))
		}
		sort.Strings(reasons)
		return nil, nil, fmt.Errorf("%w for a %s box (%s)", errNoRoom, n, strings.Join(reasons, "; "))
	}
	w, admit := conns[i], cs[i].admitMiB
	if n.asleep {
		return w, func() {}, nil
	}
	starting := 1
	if n.admitted {
		starting = 0
	}
	s.pending[w.id] += admit
	s.placing[w.id]++
	s.starting += starting
	return w, func() {
		s.mu.Lock()
		s.pending[w.id] -= admit
		s.placing[w.id]--
		s.starting -= starting
		s.mu.Unlock()
	}, nil
}

// checkFits refuses a box size no worker could ever hold, so it fails at once
// instead of waiting for room that never comes. With requested, only that
// machine counts; current reservations and disk pressure do not reduce capacity.
func (s *Server) checkFits(n need, requested string) error {
	ws, err := s.store.workers()
	if err != nil {
		return err
	}
	var candidates []string
	known := false
	fits := func(id, name, class string, cpus, memMiB int) bool {
		known = true
		cfg, err := s.settingsOn(id)
		if err != nil || !cfg.Bool("machine.run_boxes") {
			return false
		}
		margin := cfg.Percent("machine.memory_margin") / 100
		usable := int(float64(memMiB) * (1 - margin))
		if api.GVisorClass(class) {
			// A gVisor box's size is a cap: up to the machine's memory, in whole GB.
			usable = (memMiB + 1023) / 1024 * 1024
		}
		candidates = append(candidates, fmt.Sprintf("%s: %d vCPUs, %s for boxes", name, cpus, mib(usable)))
		return usable >= n.memMiB && cpus >= n.vcpus
	}
	for _, w := range ws {
		if !w.Gone && w.MemMiB > 0 && (requested == "" || requested == w.ID || requested == w.Name) && fits(w.ID, w.Name, w.Class, w.CPUs, w.MemMiB) {
			return nil
		}
	}
	if !known {
		return nil // nothing to judge by until a worker connects
	}
	if len(candidates) == 0 {
		if requested != "" {
			return nil // place reports why the requested machine cannot run boxes
		}
		return errors.New("no machine runs boxes (machine.run_boxes = false on every one): add one with hutch machine add <ssh-host>")
	}
	if requested != "" {
		return rpc.Errorf(rpc.Invalid, "a %s box doesn't fit the requested machine (%s); choose a smaller size or another machine", n, strings.Join(candidates, "; "))
	}
	return rpc.Errorf(rpc.Invalid, "a %s box doesn't fit any machine (%s); choose a smaller size, or add a bigger machine",
		n, strings.Join(candidates, "; "))
}

// placeVersionWorker returns a worker that can take a fork of template version v, and
// the build to fork from. It prefers a worker of a snapshot class the version has
// a build for, copying that build there from the bucket if the worker doesn't have
// it. When no worker runs any of those classes, it builds the version again for
// the class of a worker with room: the same recipe commit,
// since snapshots don't cross classes. With requested, only that worker will do.
// release frees the fork's reservation.
func (s *Server) placeVersionWorker(ctx context.Context, v api.Template, requested, box string, out io.Writer, yield bool) (*workerConn, func(), string, error) {
	n := need{memMiB: v.MemMiB, vcpus: v.VCPUs, yield: yield}
	if err := s.checkFits(n, requested); err != nil {
		return nil, nil, "", err
	}
	for attempt := 0; attempt < 2; attempt++ {
		builds, err := s.store.templateBuilds(v.Environment, v.Version)
		if err != nil {
			return nil, nil, "", err
		}
		for _, b := range builds {
			bn := n
			bn.class, bn.strict, bn.version = b.class, true, b.box
			if w, release, err := s.place(bn, requested); err == nil {
				if err := s.copyVersion(ctx, w, v, b.box, out); err != nil {
					release()
					return nil, nil, "", err
				}
				return w, release, b.box, nil
			}
		}
		var (
			w       *workerConn
			release func()
		)
		if yield {
			w, release, err = s.place(n, requested)
		} else {
			w, release, err = s.placeWait(ctx, n, requested, box, out)
		}
		if err != nil {
			return nil, nil, "", err
		}
		release()
		// Room may have freed on a worker that runs one of the version's classes.
		have := false
		for _, b := range builds {
			have = have || slices.Contains(workerClasses(w.info), b.class)
		}
		if have {
			continue
		}
		if _, err := s.buildForClass(ctx, v, w, out); err != nil {
			return nil, nil, "", err
		}
	}
	return nil, nil, "", fmt.Errorf("no worker can run template v%d", v.Version)
}

// copyVersion makes sure a worker has a template build, copying it from the bucket.
func (s *Server) copyVersion(ctx context.Context, w *workerConn, v api.Template, buildBox string, out io.Writer) error {
	there := func() (bool, error) {
		have, err := s.store.versionWorkers(buildBox)
		return slices.Contains(have, w.id), err
	}
	if have, err := there(); err != nil || have {
		return err
	}
	fmt.Fprintf(out, "Copying template v%d to %s from the bucket.\n", v.Version, w.info.Name)
	// Boxes forked at once onto a new worker copy the build there once.
	unlock, err := s.copying.lockContext(ctx, buildBox+"@"+w.id)
	if err != nil {
		return err
	}
	defer unlock()
	if have, err := there(); err != nil || have {
		return err
	}
	src, err := s.store.box(buildBox)
	if err != nil {
		return err
	}
	store, err := s.storeOf(src)
	copying := intent{id: "copy " + buildBox + "@" + w.id, kind: intentCopy, target: buildBox, worker: w.id}
	if err == nil {
		var gen int
		if store.Owner, gen, err = s.latestSnapshot(ctx, store); err == nil {
			s.hostEnvironment(ctx, w, v.Environment)
			// Recorded first: a delete meanwhile has to know of this machine.
			if err := errors.Join(s.clearName(ctx, w, buildBox), s.store.putCopy(copying)); err != nil {
				return err
			}
			// No limit on the whole: the machine's bucket client ends a request, one
			// chunk, that takes five minutes, and a slow copy goes on.
			err = rpc.Call(ctx, w.sess, api.BoxRestore, api.RestoreParams{ID: buildBox, Store: *store, Generation: gen}, nil)
			if rpc.KindOf(err) == rpc.Conflict {
				err = nil // the worker has it; the server hadn't recorded it
			}
		}
	}
	if err != nil {
		return fmt.Errorf("copy template v%d to %s: %w", v.Version, w.info.Name, err)
	}
	if err := s.store.copied(copying); err != nil {
		return fmt.Errorf("copy template v%d to %s: %w", v.Version, w.info.Name, err)
	}
	s.store.event(buildBox, "copied", "to "+w.id)
	return nil
}

// buildForClass builds template version v again on worker w, for its snapshot
// class, from the recipe and settings v was built with.
func (s *Server) buildForClass(ctx context.Context, v api.Template, w *workerConn, out io.Writer) (string, error) {
	environment, err := s.store.environment(v.Environment)
	if err != nil {
		return "", err
	}
	raw, err := s.store.templateParams(v.Environment, v.Version)
	if err != nil || raw == "" {
		return "", fmt.Errorf("template v%d can't be built for snapshot class %s: it predates per-class builds; run hutch template snapshot", v.Version, w.info.Class)
	}
	var p api.TemplateParams
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return "", err
	}
	p.Worker = w.id
	// The same base images as the version was built from, not what their tags are now.
	if v.Image != "" {
		p.Pins = strings.Split(v.Image, ", ")
	}
	class := w.info.Class
	tag := fmt.Sprintf("%x", sha256.Sum256([]byte(class)))[:6]
	id, buildID := fmt.Sprintf("%s-v%d-%s", environment.Slug, v.Version, tag), fmt.Sprintf("%s-v%d-%s-build", environment.Slug, v.Version, tag)
	fmt.Fprintf(out, "Template v%d has no snapshot for %s yet; building one there (a few minutes, once).\n", v.Version, class)
	if _, err := s.store.box(buildID); err == nil {
		s.removeBox(ctx, buildID)
	}
	if _, err := s.buildBox(ctx, environment, p, buildID, out, out, false); err != nil {
		return "", err
	}
	if err := s.waitQuiet(ctx, w, buildID, p.QuietTimeout); err != nil {
		return "", err
	}
	s.run(ctx, w, buildID, api.ExecParams{User: "root", Argv: []string{"sh", "-c", "sync; echo 3 > /proc/sys/vm/drop_caches"}}, io.Discard, io.Discard)
	if err := bounded(ctx, saveLimit(v.MemMiB), out, out, func(ctx context.Context, _, _ io.Writer) error {
		_, err := s.callForBox(ctx, w, api.BoxSleep, api.IDParams{ID: buildID})
		return err
	}); err != nil {
		return "", fmt.Errorf("save %s: %w", buildID, err)
	}
	s.hostEnvironment(ctx, w, environment.ID)
	if err := s.clearName(ctx, w, id); err != nil {
		return "", err
	}
	if _, err := s.callForBox(ctx, w, api.BoxRename, api.RenameParams{ID: buildID, NewID: id, Store: s.versionStore(environment.ID, class, v.Version)}); err != nil {
		return "", err
	}
	built, _ := s.store.meta(buildID)
	if err := s.store.copyWarnings(buildID, id); err != nil {
		return "", err
	}
	m := boxMeta{environment: environment.ID, kind: api.BoxVersion, commits: v.Commits, recipeDigest: v.RecipeDigest, configVersion: v.ConfigVersion, secrets: built.secrets, isolated: built.isolated}
	if err := s.store.putVersion(buildID, "built as "+id, id, m, func(x execer) error {
		return addTemplateBuildIn(x, environment.ID, v.Version, class, id)
	}); err != nil {
		return "", err
	}
	s.store.event(id, "built", fmt.Sprintf("template v%d for %s", v.Version, class))
	return id, nil
}

// boxPlan says what forking the environment's newest template would do: which worker
// and why, without starting anything.
func (s *Server) boxPlan(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.PlanParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	b := &newBox{}
	var err error
	if p.FromBox != "" {
		if b.source, err = s.liveBoxSource(p.FromBox); err != nil {
			return nil, err
		}
		p.Environment = b.source.Environment
	}
	if p.Environment, err = s.resolveEnvironmentRef(p.Environment); err != nil {
		return nil, err
	}
	if p.ID != "" {
		if err := s.checkBoxName(p.ID); err != nil {
			return nil, err
		}
	}
	b.ForkParams = p.ForkParams
	unpin, err := s.newFromTemplate(b)
	if err != nil {
		return nil, err
	}
	defer unpin()
	// As its create would, so that it's refused what that would be.
	if err := s.settle(ctx, b); err != nil {
		return nil, err
	}
	v, e := b.version, b.env
	src, err := s.store.box(v.Box)
	if err != nil {
		return nil, err
	}
	n := need{memMiB: v.MemMiB, vcpus: v.VCPUs, class: src.Class, strict: true, version: v.Box}
	plan := api.Plan{Profile: keys.GrantProfile(b.Credentials), Logins: append([]string{}, unqualifiedGrants(b.Credentials)...),
		Template: fmt.Sprintf("v%d (recipe @ %s)", v.Version, commitsLabel(v.Commits)), Size: n.String(), Class: src.Class,
		Isolated: e.Isolated, Egress: b.Egress, Domains: b.Domains, Allow: b.Allow, Inbound: b.Inbound,
		Autonomy: agents.Autonomy(b.settings.String("autonomy")), Withheld: withheld(b.settings, e)}
	plan.DefaultAgent = cmp.Or(b.settings.String("default_agent"), s.profileDefaultAgent(plan.Profile))
	if plan.GitHub, err = s.environmentLogin(e.ID, b.Credentials); err != nil {
		return nil, err
	}
	if err := s.checkFits(n, p.Worker); err != nil {
		return nil, err
	}
	// What the box would be made without, and the terminal that wouldn't start.
	plan.Warnings = append(s.fitWarnings(n), src.Warnings...)
	if p.Terminal {
		if warning := s.lacksAgent(v, cmp.Or(p.Agent, plan.DefaultAgent)); warning != "" {
			plan.Warnings = append(plan.Warnings, warning)
		}
	}
	w, release, err := s.place(n, p.Worker)
	if err == nil {
		release()
		plan.Worker = w.info.Name
		have, _ := s.store.versionWorkers(v.Box)
		var why string
		if slices.Contains(have, w.id) {
			why = "has the template and room"
		} else {
			why = "has room; the template is copied there from the bucket first"
		}
		plan.Why = why
		return plan, nil
	}
	var lim *limitError
	switch {
	case errors.As(err, &lim):
		plan.Why = "queued: " + lim.Error()
	case errors.Is(err, errNoRoom):
		plan.Why = "queued until there is room: " + err.Error()
	default:
		return nil, err
	}
	return plan, nil
}

// lacksAgent says that template version v wasn't built with agent, which a
// terminal of a box made from it would want. Empty when it was, when agent isn't
// one Hutch installs, or when v doesn't say.
func (s *Server) lacksAgent(v api.Template, agent string) string {
	var p api.TemplateParams
	raw, err := s.store.templateParams(v.Environment, v.Version)
	if err != nil || json.Unmarshal([]byte(raw), &p) != nil || p.Agents == nil || slices.Contains(p.Agents, agent) {
		return ""
	}
	if a, ok := agents.Builtin()[agent]; !ok || a.Install == "" || !a.Agent() {
		return ""
	}
	return fmt.Sprintf("template v%d wasn't built with %s (the agents setting left it %s): its terminal fails unless the image has it. Add it to agents and rebuild the template", v.Version, agent, cmp.Or(strings.Join(p.Agents, ", "), "with none"))
}

// agentNames are the agents a build of a recipe with this hutch.toml installs.
func (s *Server) agentNames(toml []byte) []string {
	install, _ := s.agentsToInstall(agents.Builtin(), toml)
	names := []string{}
	for _, a := range install {
		names = append(names, a.Name)
	}
	return names
}

// fitWarnings warns when a box size fits only one box per worker.
func (s *Server) fitWarnings(n need) []string {
	var out []string
	check := func(id, name string, memMiB int) {
		cfg, err := s.settingsOn(id)
		if err != nil {
			return
		}
		margin := cfg.Percent("machine.memory_margin") / 100
		if per := int(float64(memMiB)*(1-margin)) / n.memMiB; per == 1 {
			out = append(out, fmt.Sprintf("only one %s box fits on %s", n, name))
		}
	}
	ws, _ := s.store.workers()
	for _, w := range ws {
		if !w.Gone && w.MemMiB > 0 {
			check(w.ID, w.Name, w.MemMiB)
		}
	}
	return out
}

// workerClasses are the snapshot classes a worker restores warm (just its one
// class, for a hutchd from before side-by-side Firecracker versions).
func workerClasses(w api.Worker) []string {
	if len(w.Classes) > 0 {
		return w.Classes
	}
	return []string{w.Class}
}
