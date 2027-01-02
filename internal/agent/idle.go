//go:build linux

package agent

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
	"golang.org/x/sync/errgroup"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/worker"
)

type boxActivity struct {
	lastActive time.Time
	cpu        time.Duration
	desktopCPU time.Duration
	sampled    time.Time
	// For memory pressure: recent memory samples and the latest, whether a
	// thread is working or a terminal attached, and whether its balloon is inflated.
	samples   []memSample
	memMiB    int
	working   bool
	attached  bool
	reclaimed bool
	// Each thread's last output that wasn't a redraw.
	output map[int]time.Time
	// When this worker started watching the box; earlier output, like a wake's
	// redraw, isn't work.
	since time.Time
	// The activity last saved, and until when a box a restart found running
	// stays awake: whether it's busy takes a few checks to tell.
	saved, sleepAfter time.Time
	reported          []api.ThreadState
	// Terminals attached at the last check, and until when output is a redraw:
	// attaching resizes a window and its app repaints.
	clients     int
	redrawUntil time.Time
}

// monitor checks running boxes, puts idle ones to sleep, and reports to the server
// when connected. It decides locally, so boxes still sleep while the server is down.
type monitor struct {
	w        *worker.Worker
	uploads  *uploader
	settings atomic.Pointer[api.WorkerSettingsParams] // from the server
	defaults worker.Idle                              // for boxes created without a policy
	kicks    chan struct{}
	dying    sync.Map // boxes whose death is being recorded, by id
	mu       sync.Mutex
	seen     map[string]*boxActivity
	reported map[string]int64

	// dials counts each box's open forwarded connections; dialed is when its last
	// one opened or closed. A box serving them is in use.
	dialMu sync.Mutex
	dials  map[string]int
	dialed map[string]time.Time

	// diskFrozen: the worker's boxes are frozen for a nearly full disk;
	// diskPaused and diskResumed are the changes the next report carries.
	diskMu                  sync.Mutex
	diskFrozen              bool
	diskPaused, diskResumed []string
}

const desktopDials = "/desktop"

// An open desktop's viewer isn't someone using it, so its connections count apart.
func dialKey(box string, port int) string {
	if port == guestproto.DesktopPort {
		return box + desktopDials
	}
	return box
}

func (m *monitor) dial(box string, delta int) {
	m.dialMu.Lock()
	defer m.dialMu.Unlock()
	m.dials[box] += delta
	if m.dials[box] <= 0 {
		delete(m.dials, box)
	}
	m.dialed[box] = time.Now()
}

func (m *monitor) dialing(box string) (int, time.Time) {
	m.dialMu.Lock()
	defer m.dialMu.Unlock()
	return m.dials[box], m.dialed[box]
}

func newMonitor(w *worker.Worker, u *uploader) *monitor {
	d := config.New()
	m := &monitor{w: w, uploads: u, kicks: make(chan struct{}, 1), seen: map[string]*boxActivity{}, reported: map[string]int64{}, dials: map[string]int{}, dialed: map[string]time.Time{},
		defaults: worker.Idle{Timeout: d.Duration("idle_timeout"), CPUThreshold: d.Percent("idle.cpu_threshold")}}
	// Defaults until the server sends its settings, which may never come if the
	// server can't resolve its config.
	p := api.NewWorkerSettings(d)
	m.settings.Store(&p)
	return m
}

func (m *monitor) kick() {
	select {
	case m.kicks <- struct{}{}:
	default:
	}
}

// run checks boxes fully every idle.check_interval, and reports host metrics
// every metricsInterval and thread states every threads.check_interval in between.
func (m *monitor) run(ctx context.Context, server *atomic.Pointer[yamux.Session]) {
	var full, metricsAt, threadsAt time.Time
	for {
		st := m.settings.Load()
		every := st.ThreadInterval
		if every <= 0 || every > st.IdleInterval {
			every = st.IdleInterval
		}
		if every <= 0 || every > metricsInterval {
			every = metricsInterval
		}
		t := time.NewTimer(every)
		kicked := false
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-m.kicks:
			t.Stop()
			kicked = true
		}
		now := time.Now()
		if kicked || now.Sub(full) >= st.IdleInterval {
			m.check(ctx, server)
			now = time.Now()
			full, metricsAt, threadsAt = now, now, now
			continue
		}
		if now.Sub(metricsAt) >= metricsInterval {
			m.reportMetrics(ctx, server)
			metricsAt = time.Now()
		}
		if st.ThreadInterval <= 0 || now.Sub(threadsAt) >= st.ThreadInterval {
			m.checkThreads(ctx, server)
			threadsAt = time.Now()
		}
	}
}

// activityStep is how far behind a box's saved activity may be.
const activityStep = time.Minute

func (m *monitor) activityPath(id string) string {
	return filepath.Join(m.w.Root, "boxes", id, "activity")
}

// saveActivity keeps when b was last active as a file's time, for a hutchd that
// starts while b runs.
func (m *monitor) saveActivity(b *worker.Box, a *boxActivity) {
	if a.lastActive.Sub(a.saved) <= activityStep {
		return
	}
	path := m.activityPath(b.ID)
	err := os.Chtimes(path, a.lastActive, a.lastActive)
	if errors.Is(err, os.ErrNotExist) {
		if err = os.WriteFile(path, nil, 0o600); err == nil {
			err = os.Chtimes(path, a.lastActive, a.lastActive)
		}
	}
	if err == nil {
		a.saved = a.lastActive
	}
}

func (m *monitor) activity(b *worker.Box, now time.Time) *boxActivity {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.seen[b.ID]
	if a == nil {
		a = &boxActivity{lastActive: now, since: now}
		// One from before b's last start, or from a clock since set back, says nothing.
		if fi, err := os.Stat(m.activityPath(b.ID)); err == nil && fi.ModTime().UnixNano() >= b.Started && !fi.ModTime().After(now) {
			a.saved = fi.ModTime()
			if last := a.saved.Add(activityStep); last.Before(now) {
				a.lastActive = last
			}
			a.sleepAfter = now.Add(3 * m.settings.Load().IdleInterval)
		}
		m.seen[b.ID] = a
	}
	return a
}

// recordDeath is apart from the checks: a large or damaged disk can take minutes.
func (m *monitor) recordDeath(id string) {
	b, death, err := m.w.RecordDeath(id)
	m.dying.Delete(id)
	if err != nil {
		log.Printf("%s's VM died: %v", id, err)
		return
	}
	log.Printf("%s's VM died (%s); it has save %d (%s), its disk as it was left: %v%s", id, death.How, b.Generation, b.State, death.Kept, death.Last)
	m.kick()
}

func (m *monitor) check(ctx context.Context, server *atomic.Pointer[yamux.Session]) {
	// Before the boxes are listed, so that their records say it too.
	report := api.Report{Crashed: m.w.Crashes()}
	boxes, err := m.w.List()
	if err != nil {
		log.Printf("idle: list boxes: %v", err)
		return
	}
	var reportMu sync.Mutex
	running := map[string]bool{}
	var g errgroup.Group
	g.SetLimit(8)
	for _, b := range boxes {
		if b.State == worker.Running && !m.w.Alive(b) {
			if _, already := m.dying.LoadOrStore(b.ID, true); !already {
				go m.recordDeath(b.ID)
			}
			continue
		}
		if !m.w.Alive(b) {
			// Said once for each change: an upload, or a hutchd box command.
			m.mu.Lock()
			already := m.reported[b.ID] == b.Rev
			m.mu.Unlock()
			if !already {
				reportMu.Lock()
				report.Boxes = append(report.Boxes, api.BoxReport{Box: toAPI(m.w, b)})
				reportMu.Unlock()
			}
			continue
		}
		running[b.ID] = true
		if m.w.DiskPaused(b.ID) {
			// Frozen for a full disk: it can't answer, and a sleep or checkpoint
			// would write to the disk that has no room.
			continue
		}
		b := b
		g.Go(func() error {
			r, idle := m.checkBox(ctx, b)
			if idle {
				log.Printf("idle: %s inactive for %s, sleeping", b.ID, m.policy(b).Timeout)
				slept, err := m.w.Sleep(ctx, b.ID)
				if err != nil {
					// Try again after another idle timeout, not at every check.
					log.Printf("idle: sleep %s: %v", b.ID, err)
					m.mu.Lock()
					if a := m.seen[b.ID]; a != nil {
						a.lastActive = time.Now()
					}
					m.mu.Unlock()
				} else {
					r.Box = toAPI(m.w, slept)
					r.Threads = nil
					m.mu.Lock()
					delete(m.seen, b.ID)
					m.mu.Unlock()
					m.uploads.kick()
				}
			} else if m.dueCheckpoint(b) {
				if cp, err := m.w.TryCheckpoint(ctx, b.ID); err != nil {
					log.Printf("checkpoint %s: %v", b.ID, err)
				} else if cp != nil {
					r.Box = toAPI(m.w, cp)
					m.uploads.kick()
				}
			}
			reportMu.Lock()
			report.Boxes = append(report.Boxes, r)
			reportMu.Unlock()
			return nil
		})
	}
	_ = g.Wait()
	for id := range m.seen {
		if !running[id] {
			delete(m.seen, id)
		}
	}
	m.relieve(ctx, boxes, &report)
	report.Disk = diskUsage(m.w.Root)
	report.Load = sampleLoadAvg()
	report.MemPressure = sampleMemoryPressure()
	m.takeDisk(&report)
	if kp, ok := m.w.Keys.(interface{ Usage() []keys.Usage }); ok {
		report.Usage = kp.Usage()
	}
	report.Uploading = len(due(boxes, m.w.Pending, nil, time.Now()))
	if sess := server.Load(); sess != nil {
		report.WokeCold = m.w.TakeColdWakes()
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := rpc.Call(rctx, sess, api.WorkerReport, report, nil); err != nil {
			log.Printf("idle: report: %v", err)
		} else {
			m.w.CrashesTold(len(report.Crashed))
			live := map[string]bool{}
			for _, b := range boxes {
				live[b.ID] = true
			}
			m.mu.Lock()
			for id := range m.reported {
				if !live[id] {
					delete(m.reported, id)
				}
			}
			for _, br := range report.Boxes {
				m.reported[br.Box.ID] = br.Box.Rev
			}
			m.mu.Unlock()
		}
		cancel()
	}
}

// threadStates reads each thread's state from its terminal. Agents print while
// they work (spinners, timers) and stop when they hand back; a bell hands back at
// once, and neither a redraw after a resize nor the echo of your typing is work.
func (m *monitor) threadStates(a *boxActivity, st guestproto.Status, now time.Time) []api.ThreadState {
	a.working = false
	window, echo := m.settings.Load().WorkingWindow, m.settings.Load().EchoWindow
	if st.Clients > a.clients {
		a.redrawUntil = now.Add(m.settings.Load().RedrawWindow)
	}
	a.clients = st.Clients
	if a.output == nil {
		a.output = map[int]time.Time{}
	}
	var out []api.ThreadState
	for _, th := range st.Threads {
		last := time.Unix(th.LastOutput, 0)
		// Output from before the redraw window ended is the repaint, even once the
		// window has passed.
		th.Redraw = th.Redraw || !a.redrawUntil.IsZero() && !last.After(a.redrawUntil)
		if prev, ok := a.output[th.N]; th.Redraw && ok {
			last = prev
		}
		a.output[th.N] = last
		state := api.ThreadWaiting
		switch {
		case th.Dead:
			state = api.ThreadExited
		case !th.Bell && !th.Redraw && now.Sub(last) < window && last.After(a.since.Add(time.Second)) && last.After(time.Unix(th.LastInput, 0).Add(echo)):
			state = api.ThreadWorking
			a.working = true
		}
		if last.After(a.lastActive) {
			a.lastActive = last
		}
		out = append(out, api.ThreadState{N: th.N, State: state, LastOutput: last, Bell: unixTime(th.BellAt), Viewed: th.Viewed, Agent: th.Agent,
			Autonomy: th.Autonomy, Prompt: th.Prompt, Name: th.Name, Created: unixTime(th.Created), Title: th.Title, Dir: th.Dir})
	}
	return out
}

// unixTime is a time a guest reported, or zero when it didn't report one.
func unixTime(sec int64) time.Time {
	if sec <= 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

func (m *monitor) checkThreads(ctx context.Context, server *atomic.Pointer[yamux.Session]) {
	boxes, err := m.w.List()
	if err != nil {
		return
	}
	now := time.Now()
	var g errgroup.Group
	g.SetLimit(8)
	for _, b := range boxes {
		if err := m.w.TrimConsole(b.ID); err != nil {
			log.Printf("%s: trim its console log: %v", b.ID, err)
		}
		if !m.w.Alive(b) || m.w.DiskPaused(b.ID) {
			continue
		}
		b := b
		g.Go(func() error {
			a := m.activity(b, now)
			sctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			st, err := m.w.GuestThreads(sctx, b.ID)
			cancel()
			if err != nil {
				return nil
			}
			m.mu.Lock()
			states := m.threadStates(a, st, now)
			same := sameThreads(a.reported, states)
			m.mu.Unlock()
			if same {
				return nil
			}
			if sess := server.Load(); sess != nil {
				rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
				err := rpc.Call(rctx, sess, api.WorkerThreads, api.WorkerThreadsParams{Box: b.ID, Threads: states}, nil)
				cancel()
				if err != nil {
					log.Printf("threads: report %s: %v", b.ID, err)
					return nil
				}
				m.mu.Lock()
				a.reported = states
				m.mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait()
}

// sameThreads reports whether two readings show the same states; output times
// alone don't count as a change.
func sameThreads(a, b []api.ThreadState) bool {
	return slices.EqualFunc(a, b, func(x, y api.ThreadState) bool {
		return x.N == y.N && x.State == y.State && x.Bell.Equal(y.Bell) && x.Viewed == y.Viewed && x.Title == y.Title && x.Name == y.Name
	})
}

// dueCheckpoint reports whether a stored box has been active since its last
// checkpoint, at least checkpoint.interval ago; for a box never saved,
// checkpoint.first_after, so it soon has a save to recover from.
func (m *monitor) dueCheckpoint(b *worker.Box) bool {
	every := m.settings.Load().Checkpoint
	if first := m.settings.Load().FirstCheckpoint; b.Generation == 0 && first > 0 {
		every = first
	}
	m.mu.Lock()
	a := m.seen[b.ID]
	m.mu.Unlock()
	return b.Store != nil && !b.Creating && every > 0 && a != nil && time.Since(b.Checkpointed) >= every && a.lastActive.After(b.Checkpointed)
}

func (m *monitor) policy(b *worker.Box) worker.Idle {
	p := b.Idle
	if p.Timeout == 0 {
		p.Timeout = m.defaults.Timeout
	}
	if p.CPUThreshold == 0 {
		p.CPUThreshold = m.defaults.CPUThreshold
	}
	return p
}

func (m *monitor) checkBox(ctx context.Context, b *worker.Box) (api.BoxReport, bool) {
	now := time.Now()
	policy := m.policy(b)
	a := m.activity(b, now)
	r := api.BoxReport{Box: toAPI(m.w, b)}
	a.memMiB, r.PeakMiB = m.measure(b, a)
	r.MemMiB = a.memMiB

	sctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	st, err := m.w.GuestStatus(sctx, b.ID)
	cancel()
	if err != nil {
		// A box we can't inspect is never put to sleep.
		a.lastActive = now
		r.LastActive, r.NoAnswer = now, true
		return r, false
	}
	r.Git = st.Git
	if cpu, err := m.w.CPUTime(b); err == nil {
		at := time.Now()
		if !a.sampled.IsZero() {
			capacity := at.Sub(a.sampled) * time.Duration(max(b.VCPUs, 1))
			// A restarted desktop starts counting again.
			used := cpu - a.cpu - max(st.DesktopCPU-a.desktopCPU, 0)
			if 100*float64(used)/float64(capacity) >= policy.CPUThreshold {
				a.lastActive = now
			}
		}
		a.cpu, a.desktopCPU, a.sampled = cpu, st.DesktopCPU, at
	}
	open, dialed := m.dialing(b.ID)
	viewers, viewed := m.dialing(b.ID + desktopDials)
	if st.InputIdle == nil {
		open += viewers
		if viewed.After(dialed) {
			dialed = viewed
		}
	}
	a.attached = st.Clients > 0 || st.Sessions > 0 || open > 0
	if a.attached {
		a.lastActive = now
	}
	if dialed.After(a.lastActive) {
		a.lastActive = dialed
	}
	if st.InputIdle != nil {
		idle := max(*st.InputIdle, 0)
		if used := now.Add(-idle); used.After(a.lastActive) {
			a.lastActive = used
		}
		a.attached = a.attached || viewers > 0 && idle < policy.Timeout
		r.DesktopInUse = viewers > 0 || idle < m.settings.Load().IdleInterval
	}
	r.Threads = m.threadStates(a, st, now)
	a.reported = r.Threads
	r.LastActive = a.lastActive
	m.saveActivity(b, a)
	// The idle time of a box that was kept awake counts from the end of that.
	from := a.lastActive
	if b.AwakeUntil.After(from) {
		from = b.AwakeUntil
	}
	return r, !b.Creating && !now.Before(a.sleepAfter) && now.Sub(from) >= policy.Timeout
}
