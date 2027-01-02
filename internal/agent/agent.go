//go:build linux

package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/disk"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/image"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/link"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
	"github.com/mouizahmed/hutch/internal/wire"
	"github.com/mouizahmed/hutch/internal/worker"
)

type Agent struct {
	w       *worker.Worker
	m       *monitor
	mux     rpc.Mux
	streams rpc.Streams
	server  atomic.Pointer[yamux.Session]
	keys    *keys.Proxy
	// fenced says why this machine was fenced: its boxes stay asleep and its CLI
	// refuses until it joins a lead again.
	fenced  atomic.Pointer[string]
	dir     link.Dir
	Restart func()
}

// Start recovers this machine's boxes and starts watching them. dir is the
// worker's enrollment when another machine leads, else empty.
func Start(ctx context.Context, w *worker.Worker, name string, dir link.Dir) *Agent {
	// A host out-of-memory kill of hutchd would leave boxes unmanaged; kill VMs first.
	os.WriteFile("/proc/self/oom_score_adj", []byte("-900"), 0)
	kp := keys.NewProxy()
	w.Keys = kp
	w.Recover(ctx)
	if err := (&image.Builder{Root: w.Root}).Clean(); err != nil {
		log.Printf("clear cut builds: %v", err)
	}
	u := newUploader(w)
	m := newMonitor(w, u)
	u.onUpload = m.kick
	a := &Agent{w: w, m: m, dir: dir, keys: kp}
	kp.Lead = leadKeys{a}
	kp.RefreshInjected = leadKeys{a}.RefreshInjected
	u.lead = leadKeys{a}.call
	w.OpenKeys()
	go m.run(ctx, &a.server)
	go m.watchPressure(ctx)
	go m.watchDisk(ctx)
	go m.syncDisks(ctx)
	go u.run(ctx)
	a.mux, a.streams = handlers(w, name, m, u, kp, &image.Builder{Root: w.Root}, dir), streamHandlers(w, m)
	if dir != "" {
		a.mux[api.WorkerTakeLead] = a.takeLead
		a.mux[api.WorkerLead] = func(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.LeadParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			log.Printf("link: the lead moved to %s (term %d)", p.Address, p.Term)
			if err := link.CheckTerm(dir, p.Term); err != nil {
				return nil, err
			}
			return nil, dir.SetLead(p.Address)
		}
	}
	return a
}

// Drain waits for the login refreshes under way to be stored, for a stop: their
// providers have ended the old tokens. As the machine stops, it also waits for
// saves to reach the disk.
func (a *Agent) Drain() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := a.keys.Drain(ctx); err != nil {
		log.Printf("stopping: refreshed logins may be lost: %v", err)
	}
	// Going down with the machine: the next start can't tell this from a power cut.
	if state, _ := exec.Command("systemctl", "is-system-running").Output(); strings.TrimSpace(string(state)) == "stopping" {
		a.w.Settle()
	}
}

// Serve serves the lead's calls over conn until it closes. Boxes keep running.
func (a *Agent) Serve(ctx context.Context, conn net.Conn) error {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = nil
	cfg.Logger = log.New(log.Writer(), "yamux: ", log.LstdFlags)
	sess, err := yamux.Server(conn, cfg)
	if err != nil {
		conn.Close()
		return err
	}
	defer sess.Close()
	stop := context.AfterFunc(ctx, func() { sess.Close() })
	defer stop()
	a.server.Store(sess)
	defer a.server.CompareAndSwap(sess, nil)
	if err := rpc.Serve(ctx, sess, a.mux, a.streams); err != nil {
		return err
	}
	return errors.New("connection closed")
}

// Link keeps a connection to another machine's lead, reconnecting with backoff
// up to machines.reconnect_max.
func (a *Agent) Link(ctx context.Context, dir link.Dir) {
	go a.heartbeat(ctx)
	backoff := time.Second
	var followed time.Time
	for ctx.Err() == nil {
		start := time.Now()
		conn, err := link.Dial(ctx, dir)
		if err == nil {
			log.Printf("link: connected to the lead at %s", conn.RemoteAddr())
			err = a.Serve(ctx, conn)
		}
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		log.Printf("link: %v; retrying in %s", err, backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		limit, every := 30*time.Second, 30*time.Second
		if p := a.m.settings.Load(); p != nil && p.ReconnectMax > 0 {
			limit, every = p.ReconnectMax, cmp.Or(p.LeadCheck, every)
		}
		// Without its lead, a worker follows the lead record to a newer one.
		if time.Since(followed) >= every {
			followed = time.Now()
			if moved, err := dir.Follow(ctx); err != nil {
				log.Printf("link: reading the lead record: %v", err)
			} else if moved {
				log.Printf("link: the lead record names a newer lead at %s; dialing it", dir.Lead())
				backoff = time.Second
				continue
			}
		}
		backoff = min(backoff*2, limit)
	}
}

func toAPI(w *worker.Worker, b *worker.Box) api.Box {
	state := b.State
	if state == worker.Running && !w.Alive(b) {
		state = api.BoxCrashed
	}
	ab := api.Box{ID: b.ID, State: state, Image: b.Image, VCPUs: b.VCPUs, MemMiB: b.MemMiB,
		Generation: b.Generation, Uploaded: b.Uploaded, Bucket: b.Bucket, Rev: b.Rev, Class: b.Class, ReachIP: b.ReachIP(), Created: b.Created, StaleGuest: b.StaleGuest,
		Egress: b.Egress, Domains: b.Domains, Allow: b.Allow,
		AwakeUntil: b.AwakeUntil, KeepAwake: api.KeepAwake(b.AwakeUntil)}
	if b.Creating {
		ab.Creating = api.CreatingSetup
	}
	if b.Snapshot {
		ab.Kind, ab.Size = api.BoxSnapshot, b.Size
	}
	if b.Problem != "" {
		ab.Warnings = []string{b.Problem}
	}
	if b.Store != nil {
		ab.Owner, ab.Environment, ab.UID = b.Store.Owner, b.Store.Environment, path.Base(b.Store.Prefix)
	}
	return ab
}

func toStore(s *api.Store) *worker.Store {
	if s == nil {
		return nil
	}
	return &worker.Store{Environment: s.Environment, Prefix: s.Prefix, Owner: s.Owner, Shared: s.Shared}
}

func boxHandler[P any](w *worker.Worker, m *monitor, u *uploader, op func(context.Context, P) (*worker.Box, error)) rpc.Handler {
	return rpc.Typed(func(ctx context.Context, p P, _ *rpc.Out) (any, error) {
		b, err := op(ctx, p)
		if err != nil {
			m.kick() // a box that died during the call is rolled back and reported now
			return nil, err
		}
		// Report now, so a started box shows its threads' states without
		// waiting for the next check.
		if b.State == worker.Running {
			m.kick()
		}
		if w.Pending(b) {
			u.kick()
		}
		return toAPI(w, b), nil
	})
}

func handlers(w *worker.Worker, name string, m *monitor, u *uploader, kp *keys.Proxy, images *image.Builder, dir link.Dir) rpc.Mux {
	byID := func(op func(context.Context, string) (*worker.Box, error)) rpc.Handler {
		return boxHandler(w, m, u, func(ctx context.Context, p api.IDParams) (*worker.Box, error) {
			return op(ctx, p.ID)
		})
	}
	return rpc.Mux{
		api.ImageBuild: rpc.Typed(func(ctx context.Context, p api.ImageBuildParams, out *rpc.Out) (any, error) {
			info, err := images.Get(p.Name)
			if err != nil || !p.Reuse || p.NoCache || info.Layer != images.LayerID() {
				stdout, _ := out.Writers()
				// Each build keeps its own settings while other environments build concurrently.
				builder := &image.Builder{Root: images.Root, CacheBytes: p.CacheBytes, Managed: true}
				opts := image.Options{Pins: p.Pins, NoCache: p.NoCache}
				switch {
				case p.Ref != "":
					info, err = builder.FromRef(ctx, p.Name, p.Ref, opts, stdout)
				case p.Files != nil:
					info, err = builder.Build(ctx, p.Name, p.Files, opts, stdout)
				case p.NoCache:
					info, err = builder.BuildDefaultDiagnostic(ctx, p.Name, stdout)
				default:
					info, err = builder.BuildDefault(ctx, stdout)
				}
				if err != nil {
					return nil, err
				}
			}
			res := api.Image{Name: info.Name, Built: info.Built}
			for _, s := range info.Sources {
				res.Sources = append(res.Sources, s.String())
			}
			return res, nil
		}),
		api.ImageSweep: rpc.Typed(func(ctx context.Context, keep []string, _ *rpc.Out) (any, error) {
			return images.Sweep(ctx, keep)
		}),
		api.WorkerHello: rpc.Typed(func(ctx context.Context, p api.LinkHello, _ *rpc.Out) (any, error) {
			if dir != "" {
				if err := link.CheckTerm(dir, p.Term); err != nil {
					return nil, err
				}
			}
			boxes, err := w.List()
			if err != nil {
				return nil, err
			}
			info := api.Worker{Name: name, Class: w.Class(), Classes: w.Classes(), Version: version.String(), CPUs: runtime.NumCPU(), MemMiB: hostMemMiB(),
				Arch: runtime.GOARCH, Disk: diskUsage(w.Root), Link: api.LinkProtocol, NoBoxes: worker.NoBoxes(w.Root),
				Load: sampleLoadAvg(), MemPressure: sampleMemoryPressure()}
			for _, b := range boxes {
				info.Boxes = append(info.Boxes, toAPI(w, b))
			}
			return info, nil
		}),
		api.BoxBoot: boxHandler(w, m, u, func(ctx context.Context, p api.BootParams) (*worker.Box, error) {
			b, err := w.Boot(ctx, p.ID, p.Image, p.VCPUs, p.MemMiB, p.DiskBytes, worker.Idle(p.Idle), p.Allow, toStore(p.Store), p.Creating, keys.EgressPolicy{Mode: p.Egress, Domains: p.Domains})
			if err != nil {
				log.Printf("boot %s (image %s): kind=%q: %v", p.ID, p.Image, rpc.KindOf(err), err)
			}
			return b, err
		}),
		api.BoxFork: boxHandler(w, m, u, func(ctx context.Context, p api.ForkParams) (*worker.Box, error) {
			if p.Snapshot {
				return w.Snapshot(ctx, p.Source, p.ID, p.Allow, toStore(p.Store), p.Creating, keys.EgressPolicy{Mode: p.Egress, Domains: p.Domains})
			}
			b, err := w.Fork(ctx, p.Source, p.ID, worker.Idle(p.Idle), p.Allow, toStore(p.Store), p.FreshGuest, p.Creating, keys.EgressPolicy{Mode: p.Egress, Domains: p.Domains})
			if err != nil {
				log.Printf("fork %s from %s: kind=%q: %v", p.ID, p.Source, rpc.KindOf(err), err)
			}
			return b, err
		}),
		api.WorkerSettings: rpc.Typed(func(ctx context.Context, p api.WorkerSettingsParams, _ *rpc.Out) (any, error) {
			if err := images.SetRegistryMirrors(p.RegistryMirrors); err != nil {
				return nil, err
			}
			m.settings.Store(&p)
			if dir != "" && p.BucketURLs != nil {
				if err := dir.SaveBucketURLs(p.BucketURLs); err != nil {
					log.Printf("link: keeping the bucket's URLs: %v", err)
				}
			} else if dir != "" && p.Bucket != nil {
				if err := dir.SaveBucket(*p.Bucket); err != nil {
					log.Printf("link: keeping the bucket's settings: %v", err)
				}
			}
			u.configure(&p)
			m.kick()
			return nil, nil
		}),
		api.WorkerKeys: rpc.Typed(func(_ context.Context, t keys.Table, _ *rpc.Out) (any, error) {
			return nil, kp.Set(t)
		}),
		api.WorkerDoctor: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
			return append(doctor(w), placeChecks(w, m.settings.Load())...), nil
		},
		api.BoxRename: boxHandler(w, m, u, func(_ context.Context, p api.RenameParams) (*worker.Box, error) {
			return w.Rename(p.ID, p.NewID, toStore(p.Store), p.Archived, func(b *worker.Box) bool { return p.Means(b.Created, b.Generation) })
		}),
		api.BoxSetStore: boxHandler(w, m, u, func(_ context.Context, p api.SetStoreParams) (*worker.Box, error) {
			return w.SetStore(p.ID, toStore(&p.Store))
		}),
		api.BoxRestore: boxHandler(w, m, u, func(ctx context.Context, p api.RestoreParams) (*worker.Box, error) {
			s, k, ok := u.store(p.ID, toStore(&p.Store))
			if !ok {
				return nil, fmt.Errorf("no key for environment %s on this worker", p.Store.Environment)
			}
			return w.Restore(ctx, p.ID, toStore(&p.Store), p.Generation, s, k)
		}),
		api.BoxArchive: byID(func(_ context.Context, id string) (*worker.Box, error) { return w.Archive(id) }),
		api.BoxResize: boxHandler(w, m, u, func(_ context.Context, p api.ResizeParams) (*worker.Box, error) {
			return w.Resize(p.ID, p.VCPUs, p.MemMiB, p.DiskBytes)
		}),
		api.BoxFiles: rpc.Typed(func(ctx context.Context, p api.FilesParams, _ *rpc.Out) (any, error) {
			return nil, w.WriteFiles(ctx, p.ID, p.Files, p.Generation)
		}),
		api.BoxThreadOp: rpc.Typed(func(ctx context.Context, p api.ThreadOpParams, _ *rpc.Out) (any, error) {
			return w.ThreadOp(ctx, p.ID, p.Op)
		}),
		api.BoxGuestVersion: rpc.Typed(func(ctx context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			return w.GuestVersion(ctx, p.ID)
		}),
		api.BoxStatus: rpc.Typed(func(ctx context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			return w.GuestStatus(ctx, p.ID)
		}),
		api.BoxCreated: rpc.Typed(func(_ context.Context, p api.IDParams, _ *rpc.Out) (any, error) {
			b, err := w.SetCreating(p.ID, false)
			if err == nil && w.Pending(b) {
				u.kick()
			}
			return nil, err
		}),
		api.BoxKeepAwake: rpc.Typed(func(_ context.Context, p api.KeepAwakeParams, _ *rpc.Out) (any, error) {
			err := w.SetAwakeUntil(p.ID, p.Until)
			if err == nil {
				m.kick()
			}
			return nil, err
		}),
		api.BoxSleep: byID(w.Sleep),
		api.BoxWake:  byID(w.Wake),
		api.BoxSave:  byID(w.Checkpoint),
		api.BoxNetwork: rpc.Typed(func(_ context.Context, p api.NetworkParams, _ *rpc.Out) (any, error) {
			b, err := w.SetNetwork(p.ID, p.Egress, p.Domains, p.Allow)
			if err != nil {
				return nil, err
			}
			return toAPI(w, b), nil
		}),
		api.BoxRm: rpc.Typed(func(_ context.Context, p api.RemoveParams, _ *rpc.Out) (any, error) {
			return nil, w.RemoveIf(p.ID, func(b *worker.Box) bool { return p.Means(toAPI(w, b)) })
		}),
		api.BoxConsole: rpc.Typed(func(ctx context.Context, p api.ConsoleParams, out *rpc.Out) (any, error) {
			return rpc.ExitCode(0), followFile(ctx, w.ConsolePath(p.ID), 0, p.Follow, nil, nil, out.Stdout)
		}),
		api.MachineLogs: rpc.Typed(func(ctx context.Context, p api.MachineLogsParams, out *rpc.Out) (any, error) {
			return rpc.ExitCode(0), serveLogs(ctx, p, out.Stdout)
		}),
		// The lead runs commands over box.guest; this and box.exec_in serve the
		// CLI on a worker whose lead is down (ServeCLI).
		api.BoxExec: rpc.Typed(func(ctx context.Context, p api.ExecParams, out *rpc.Out) (any, error) {
			stdout, stderr := out.Writers()
			m.dial(p.ID, 1)
			defer m.dial(p.ID, -1)
			code, err := w.Exec(ctx, p.ID, guestproto.Exec{Argv: p.Argv, User: p.User, Dir: p.Dir, Env: p.Env}, stdout, stderr)
			if err != nil {
				return nil, err
			}
			return rpc.ExitCode(code), nil
		}),
	}
}

func diskUsage(root string) api.Disk {
	var st syscall.Statfs_t
	if syscall.Statfs(root, &st) != nil {
		return api.Disk{}
	}
	total := int64(st.Blocks) * st.Bsize
	free := int64(st.Bavail) * st.Bsize
	used := max(int64(0), total-free)
	var usedPct float64
	if total > 0 {
		usedPct = 100 * float64(used) / float64(total)
	}
	return api.Disk{Total: total, Free: free, Used: used, UsedPct: usedPct}
}

func hostMemMiB() int {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	var kb int
	fmt.Sscanf(strings.TrimPrefix(string(data), "MemTotal:"), "%d", &kb)
	return kb / 1024
}

func streamHandlers(w *worker.Worker, m *monitor) rpc.Streams {
	return rpc.Streams{
		// The terminal stream passes straight through to hutch-guest, which speaks
		// the PTY frames with the CLI end to end.
		api.BoxPTY: func(ctx context.Context, params json.RawMessage, conn net.Conn) error {
			var p api.PTYParams
			if err := rpc.Decode(params, &p); err != nil {
				return err
			}
			req := guestproto.Request{Type: guestproto.TypePTY, Version: guestproto.Version,
				PTY: &guestproto.PTY{Argv: p.Argv, User: p.User, Term: p.Term, Rows: p.Rows, Cols: p.Cols}}
			return relayTerminal(ctx, conn, w.DialGuest(p.ID), req, false)
		},
		api.BoxAttach: func(ctx context.Context, params json.RawMessage, conn net.Conn) error {
			var p api.AttachParams
			if err := rpc.Decode(params, &p); err != nil {
				return err
			}
			req := guestproto.Request{Type: guestproto.TypeAttach, Version: guestproto.Version,
				Attach: &guestproto.Attach{N: p.N, Rows: p.Rows, Cols: p.Cols}}
			return relayTerminal(ctx, conn, w.DialGuest(p.ID), req, true)
		},
		// The lead speaks hutch-guest's protocol end to end, to take a command up
		// again when the connection drops; the machine only carries the bytes. A
		// command run in the box is use of it, as a forwarded connection is:
		// polling it (the verification loop's wait for CI) keeps it awake.
		api.BoxGuest: func(ctx context.Context, params json.RawMessage, conn net.Conn) error {
			var p api.GuestParams
			if err := rpc.Decode(params, &p); err != nil {
				return err
			}
			g, err := dialFor(ctx, conn, w.DialGuest(p.ID))
			if err != nil {
				return err
			}
			if !p.Quiet {
				m.dial(p.ID, 1)
				defer m.dial(p.ID, -1)
			}
			rpc.Splice(conn, g)
			return nil
		},
		api.BoxExecIn: func(ctx context.Context, params json.RawMessage, conn net.Conn) error {
			var p api.ExecParams
			if err := rpc.Decode(params, &p); err != nil {
				return err
			}
			m.dial(p.ID, 1)
			defer m.dial(p.ID, -1)
			dial := w.DialGuest(p.ID)
			return guestproto.ServeExec(ctx, conn, func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
				return guestproto.RunCommand(ctx, dial, guestproto.Exec{Argv: p.Argv, User: p.User, Dir: p.Dir, Env: p.Env}, stdin, stdout, stderr)
			})
		},
		api.BoxDial: func(ctx context.Context, params json.RawMessage, conn net.Conn) error {
			var p api.DialParams
			if err := rpc.Decode(params, &p); err != nil {
				return err
			}
			g, err := w.DialPort(ctx, p.ID, p.Port)
			if err != nil {
				return err
			}
			if err := wire.Write(conn, guestproto.Response{Type: guestproto.RespOK}); err != nil {
				g.Close()
				return err
			}
			key := dialKey(p.ID, p.Port)
			m.dial(key, 1)
			defer m.dial(key, -1)
			rpc.Splice(conn, g)
			return nil
		},
		// The serial console speaks the same frames as a terminal: Input in, Response out.
		api.BoxSerial: func(ctx context.Context, params json.RawMessage, conn net.Conn) error {
			var p api.ConsoleParams
			if err := rpc.Decode(params, &p); err != nil {
				return err
			}
			in, err := w.ConsoleInput(p.ID)
			if err != nil {
				return err
			}
			defer in.Close()
			info, err := os.Stat(w.ConsolePath(p.ID))
			if err != nil {
				return err
			}
			if err := wire.Write(conn, guestproto.Response{Type: guestproto.RespOK}); err != nil {
				return err
			}
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			// A keystroke wakes the reader so its echo shows at once.
			typed := make(chan struct{}, 1)
			go func() {
				defer cancel()
				for {
					var i guestproto.Input
					if wire.Read(conn, &i) != nil {
						return
					}
					if i.Type != guestproto.InputStdin {
						continue
					}
					if _, err := in.Write(i.Data); err != nil {
						return
					}
					select {
					case typed <- struct{}{}:
					default:
					}
				}
			}()
			running := func() error {
				if b, err := w.Get(p.ID); err != nil || !w.Alive(b) {
					return fmt.Errorf("box %s stopped", p.ID)
				}
				return nil
			}
			return followFile(ctx, w.ConsolePath(p.ID), info.Size(), true, running, typed, func(b []byte) error {
				return wire.Write(conn, guestproto.Response{Type: guestproto.RespStdout, Data: b})
			})
		},
		api.WorkerUpgrade: func(ctx context.Context, params json.RawMessage, conn net.Conn) error {
			return handleWorkerUpgrade(ctx, w, params, conn, nil)
		},
	}
}

// How a followed file is polled: often while there's activity (output, or
// input on wake), rarely once it's been quiet; the liveness check runs at most
// once per checkEvery. Variables so tests can stretch them.
var (
	followFast       = 10 * time.Millisecond
	followSlow       = 200 * time.Millisecond
	followFastWindow = 2 * time.Second
	followCheckEvery = time.Second
)

// followFile sends a file's contents from offset, then with follow keeps sending what
// is appended until ctx ends or check fails. A receive on wake (input was just
// sent) makes it read again at once and poll quickly for a while.
func followFile(ctx context.Context, path string, offset int64, follow bool, check func() error, wake <-chan struct{}, emit func([]byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	buf := make([]byte, 32<<10)
	active := time.Now()
	var checked time.Time
	timer := time.NewTimer(0)
	defer timer.Stop()
	<-timer.C
	for {
		n, err := f.Read(buf)
		if n > 0 {
			active = time.Now()
			if err := emit(append([]byte(nil), buf[:n]...)); err != nil {
				return err
			}
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, io.EOF) {
			return err
		}
		if !follow {
			return nil
		}
		if at, err := f.Seek(0, io.SeekCurrent); err == nil {
			if fi, err := f.Stat(); err == nil && fi.Size() < at {
				if _, err := f.Seek(0, io.SeekStart); err != nil {
					return err
				}
				continue
			}
		}
		if check != nil && time.Since(checked) >= followCheckEvery {
			if err := check(); err != nil {
				return err
			}
			checked = time.Now()
		}
		wait := followSlow
		if time.Since(active) < followFastWindow {
			wait = followFast
		}
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
			active = time.Now()
			if !timer.Stop() {
				<-timer.C
			}
		case <-timer.C:
		}
	}
}

type leadKeys struct{ a *Agent }

func (l leadKeys) call(ctx context.Context, method string, params, out any) error {
	sess := l.a.server.Load()
	if sess == nil {
		return errors.New("the lead is unreachable")
	}
	return rpc.Call(ctx, sess, method, params, out)
}

func (l leadKeys) Cert(ctx context.Context, host string, pub []byte) ([]byte, error) {
	var der []byte
	err := l.call(ctx, api.WorkerKeysCert, api.KeysCertParams{Host: host, Public: pub}, &der)
	return der, err
}

func (l leadKeys) Identity(ctx context.Context, box, host string) (keys.Token, error) {
	var t keys.Token
	err := l.call(ctx, api.WorkerKeysIdentity, api.KeysIdentityParams{Box: box, Host: host}, &t)
	return t, err
}

func (l leadKeys) Refresh(ctx context.Context, c keys.RefreshCall) (keys.RefreshAnswer, error) {
	var a keys.RefreshAnswer
	err := l.call(ctx, api.WorkerKeysRefresh, c, &a)
	return a, err
}

func (l leadKeys) RefreshInjected(ctx context.Context, login string) (string, error) {
	var tok string
	err := l.call(ctx, api.WorkerKeysRefreshInjected, api.IDParams{ID: login}, &tok)
	return tok, err
}

// Fence puts every running box to sleep and keeps this machine from acting on
// its own: another machine has its boxes now, or leads in its place.
func (a *Agent) Fence(ctx context.Context, why string) error {
	a.fenced.Store(&why)
	return a.w.Fence(ctx)
}

// takeLead makes this worker the lead: it keeps the database and master key the
// lead handed over, puts its enrollment aside, and restarts, leading.
func (a *Agent) takeLead(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.TakeLeadParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	state := filepath.Join(a.w.Root, "state")
	if _, err := os.Stat(filepath.Join(state, "hutch.db")); err == nil {
		return nil, fmt.Errorf("%s already holds lead state", state)
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	bucket, _ := json.MarshalIndent(p.Bucket, "", "  ")
	for name, data := range map[string][]byte{"hutch.db": p.DB, "master.key": p.Master, "bucket.json": bucket} {
		if err := disk.Write(filepath.Join(state, name), data, 0o600); err != nil {
			return nil, err
		}
	}
	aside := filepath.Join(state, "worker-link")
	os.RemoveAll(aside)
	if err := disk.Rename(string(a.dir), aside); err != nil {
		return nil, err
	}
	os.Remove(filepath.Join(a.w.Root, "fenced"))
	log.Printf("link: taking the lead; restarting to lead")
	if a.Restart != nil {
		time.AfterFunc(time.Second, a.Restart)
	}
	return nil, nil
}

// heartbeat writes this worker's heartbeat to the bucket every
// machines.lead_check, lead or no lead: a machine said to be down that still
// writes it isn't.
func (a *Agent) heartbeat(ctx context.Context) {
	b, _ := os.ReadFile(filepath.Join(a.w.Root, "worker-id"))
	id := strings.TrimSpace(string(b))
	var client bucket.Bucket
	var clientFor bucket.Config
	for {
		cfg, urls, every := heartbeatBucket(a.m.settings.Load(), a.dir)
		var b bucket.Bucket
		switch {
		case urls != nil:
			b = urls
		case cfg != nil:
			if client == nil || *cfg != clientFor {
				if c, err := bucket.New(*cfg); err == nil {
					client, clientFor = c, *cfg
				}
			}
			b = client
		}
		if b != nil && id != "" {
			if err := link.PutAlive(ctx, b, id, every); err != nil {
				log.Printf("heartbeat: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// heartbeatBucket is where and how often a worker writes its heartbeat: the
// bucket (on the lead's machine) or the URL the lead gave it, or while it's
// away (a restart cut off from it) what the lead last sent. Neither is set
// before the lead sends either.
func heartbeatBucket(p *api.WorkerSettingsParams, dir link.Dir) (*bucket.Config, bucket.Bucket, time.Duration) {
	every := 30 * time.Second
	if p != nil {
		every = cmp.Or(p.LeadCheck, every)
		if p.Bucket != nil {
			return p.Bucket, nil, every
		}
		if p.BucketURLs != nil {
			return nil, p.BucketURLs, every
		}
	}
	if dir == "" {
		return nil, nil, every
	}
	if b, err := dir.SavedBucket(); err == nil && b != nil {
		return nil, b, every
	}
	return nil, nil, every
}
