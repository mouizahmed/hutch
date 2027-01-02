package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/agent"
	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/link"
	"github.com/mouizahmed/hutch/internal/release"
	"github.com/mouizahmed/hutch/internal/rpc"
)

type Config struct {
	Dir           string // data directory: hutch.db, master.key, bucket.json
	Socket        string // the API's Unix socket; group members of its directory may use it
	HTTPListen    string // optional HTTP/JSON API + Web Console + MCP listen address (overrides api.listen)
	PreviewListen string // optional isolated HTTP preview proxy listen address (overrides api.preview_listen)
	// Local is this machine's worker ID, so its own config (hutch config set
	// --on) applies from the start, before its worker attaches.
	Local string
	// Restart restarts hutchd, after a handover; Fence restarts it fenced, when
	// another machine leads. Nil in tests.
	Restart func()
	Fence   func(why string)
}

type Server struct {
	cfg Config
	// running is set once Run starts: background work like building a
	// machine's default template only happens in a running hutchd.
	running atomic.Bool
	store   *store
	// master derives every key ([durable.Key]); vault is the bucket, once initialized.
	master durable.Key
	vault  atomic.Pointer[vault]
	// Held by the calls that change the bucket or its key.
	bucketMu sync.Mutex
	// switched is what bucket.json names once it was changed, empty for none, until
	// the restart.
	switched atomic.Pointer[bucket.Config]
	checkMu  sync.Mutex // one passphrase check at a time
	recorded sync.Map   // environments whose ID record is in the bucket
	chunks   chunkGuard
	writes   writeGate // of boxes' manifests, which a purge waits for
	prCache  sync.Map  // box + branch → cachedPR: the last pull request lookup
	cmds     commandTable
	runs     runTable
	idem     idemLocks // held while a create or fork with an idempotency key runs
	backupMu sync.Mutex
	// The last backup's time, last upload time, and the changes covered; guarded by backupMu.
	lastBackup time.Time
	lastUpload time.Time
	backedUp   int64
	lastWrite  time.Time // when the bucket last took the heartbeat; leadTick's alone
	started    time.Time // when this hutchd started, which no backup can predate
	imageMu    sync.Mutex
	imagePins  map[string]int
	gcMu       sync.Mutex
	startWait  time.Duration // the longest a loop's first run waits (recur)
	waits      waitLimits
	holdsMu    sync.Mutex
	holds      map[string]*boxHold // boxes held or waited for, by ID (hold.go)
	defaultMu  sync.Mutex          // guards defaultBuilds
	// defaultBuilds are the last default template builds started, by worker ID.
	defaultBuilds map[string]*operation
	movesMu       sync.Mutex
	moves         map[string]*movingBox // boxes moving, by ID (moving.go)
	// networks is held while a box's network policy is changed, or read to be
	// sent to its worker, so an older one never follows a newer one.
	networks  keyedMutex   // box ID
	mirrors   keyedMutex   // mirror directory, held while one is fetched and read
	live      underWay     // what this process is doing (intents.go)
	asking    sync.Mutex   // held while settleLost asks the bucket
	taking    sync.RWMutex // shared while a machine's boxes are taken in, held as a missing one is dropped
	finishing keyedMutex   // "<box>@<worker>", held while a removal is carried out
	copying   keyedMutex   // "<version>@<worker>", held while a template copies there
	desktops  sync.Map     // box ID → the *desktopDriver its callers share
	driving   keyedMutex   // box ID, held while one of them uses it
	building  keyedMutex   // box ID of a template build, held while it's made and published (lockBuild)

	templateRemoval keyedMutex     // environment ID, held while template versions are selected or removed
	templateNumber  keyedMutex     // environment ID, held while a new template version is numbered
	environmentEdit keyedMutex     // environment ID, held while its settings or repositories are changed
	templateForks   map[string]int // version box ID → in-flight forks; guarded by mu

	// pending is memory held on each worker for boxes being placed, and starting
	// the boxes being placed or woken; guarded by mu.
	pending  map[string]int
	placing  map[string]int // boxes being placed on each worker
	starting int

	creatingNames sync.Map // names reserved before a create has room to start
	idemStart     sync.Mutex
	// queued counts boxes waiting in placeWait for room.
	queued atomic.Int32
	// wakes holds each box's wake in progress, which every caller waits on; parked
	// counts forwarded connections waiting for one. Guarded by mu.
	wakes  map[string]*wakeCall
	parked int
	// peaks holds each awake box's peak memory use as last reported, and relieving
	// the workers a box is being moved off for memory; guarded by mu.
	peaks     map[string]int
	relieving map[string]bool

	// keysMu orders changes to the keys proxy's state and the pushes of its table.
	keysMu sync.Mutex
	// githubWrites is held while a box's GitHub account is written into it;
	// githubMissed are the running boxes that couldn't be reached for one.
	githubWrites keyedMutex // box ID
	// loginWrites is held while a box's login files are written, and envWrites
	// its environment: whoever writes last has read its latest profile.
	loginWrites, envWrites keyedMutex // box ID
	mcpRefreshLocks        keyedMutex // by mcpOAuthRecord.grantKey
	// mcpUnsaved are refreshes the database couldn't take, by the grantKey of what
	// each replaces. keysMu guards it.
	mcpUnsaved   map[string]*mcpRefresh
	githubMissed sync.Map // box ID -> true
	// superseded is the lead record of a higher term, once one replaced this
	// machine's; leadMu orders reading and writing the record.
	superseded atomic.Pointer[link.Record]
	leadMu     sync.Mutex
	// gate stops the changing calls, and new placements, during a handover.
	gate gate
	// settingsCache holds each machine's parsed settings (cachedSettings).
	settingsCache sync.Map

	// keyProxy holds the whole keys table, to sign and refresh for workers' proxies.
	keyProxy *keys.Proxy
	// revoked are the logins you were told need hutch login; guarded by mu.
	revoked            map[string]bool
	oauthSessions      map[string]*oauthSession
	renamedProfiles    map[string]string // old name to new, since hutchd started; guarded by mu
	authHTTPClient     *http.Client
	releaseClient      *release.Client
	upgradeHooks       *agent.UpgradeHooks
	upgradeWaitTimeout time.Duration
	// models caches the providers' model lists (models.go).
	models modelsCache

	// linkWake re-checks whether the link port should listen; backupNow backs up
	// without waiting for backup.interval.
	linkWake, backupNow chan struct{}

	mu      sync.Mutex
	workers map[string]*workerConn
	// workerMetrics keeps a bounded ~1h ring buffer of host telemetry per worker.
	workerMetrics map[string]*metricHistory
	// local is the worker on this machine; enrolledAt, the last enrollment
	// attempt, which limits them to one a second.
	local      string
	localSSH   string
	enrolledAt time.Time
	// threadStates holds the latest reported state of each thread, by box and number.
	threadStates map[string]map[int]api.ThreadState
	// verifies holds each thread's verification loop (verify.go), by box/n.
	verifies map[string]*verifyRun
	// finishes caches the stored last finish of each thread, by box and number, until
	// a message is sent to the thread or someone works in its terminal: a wait
	// that starts after the finished event sees it. Working alone doesn't clear
	// it: an agent can go busy for a moment after its turn, like Codex does.
	finishes map[string]map[int]api.Finished
	// ciPoll is how often a round re-reads a pull request's checks; 0 means ciPollEvery.
	ciPoll time.Duration
	// gitStates holds each box's latest git status.
	gitStates     map[string]guestproto.GitStatus
	httpListen    string
	httpActive    bool
	previewListen string
	// listenNotes say why the HTTP API or previews aren't where config asks.
	listenNotes  []listenNote
	webCodes     map[string]webCodeEntry
	previewCodes map[string]previewCodeEntry
	// previewMu guards boxPorts and the tailnet node's.
	previewMu    sync.Mutex
	boxPorts     map[int]*http.Server
	previewWatch sync.Once
	events       *hub
	// ops is the long operations (ops.go), which run on hutchd's own lifetime.
	ops *opRegistry
	// webhooksChanged tells webhookLoop to read the endpoints again;
	// webhookBackoff is the wait before a delivery's second try, 0 for the default.
	webhooksChanged chan struct{}
	webhookBackoff  time.Duration

	// life is Run's context, which the tailnet node runs on.
	life atomic.Pointer[context.Context]
	// tailnetNode is the lead's embedded Tailscale node while it runs, and
	// tailnetErr why it failed to start; guarded by tailnetMu (tailnet.go).
	tailnetMu   sync.Mutex
	tailnetNode *tailnetNode
	tailnetErr  string
	// pushClient sends Web Push; nil is pushHTTPClient. Tests set their own.
	pushClient *http.Client
	// whoIsFn, ownAddrsFn and certFn are a test's to replace.
	whoIsFn    whoIsFunc
	ownAddrsFn func(ctx context.Context, viaNode bool) ([]netip.Addr, error)
	certFn     func(ctx context.Context, n *tailnetNode, domain string) error
	// accessEvery and accessGrace pace watchAccess; a test shortens them.
	accessEvery, accessGrace time.Duration
	// whoIsCache keeps callers' Tailscale identities for whoIsTTL.
	whoIsMu    sync.Mutex
	whoIsCache map[string]whoIsEntry
	// selectionPushes tracks running boxes' updates after a credential switch or refresh.
	selectionPushes sync.WaitGroup
	// keyOps serialises changes to a provider's set of keys.
	keyOps sync.Mutex
}

type workerConn struct {
	reported []api.Box // its boxes as it said when it connected
	// unsettled are the cut-off creates whose box it didn't have as it connected.
	unsettled []intent
	id        string
	sess      *yamux.Session
	info      api.Worker
	// keys is its part of the keys table; guarded by Server.mu.
	keys keys.Table
	// environments whose keys the worker was given, and boxes it has yet to upload;
	// guarded by Server.mu.
	environments map[string]bool
	uploading    int
	// usage is the latest of what this worker's keys proxy counted.
	usage []keys.Usage
	// desktops is the boxes whose desktop was in use at the latest report.
	desktops map[string]bool
	// Its memory and how much is available, in MiB, as last reported, plus live CPU load and PSI.
	memTotal, memAvailable int
	load                   *api.LoadAvg
	memPressure            *api.MemoryPressure
}

func New(cfg Config) (*Server, error) {
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	master, err := loadMaster(cfg.Dir)
	if err != nil {
		return nil, err
	}
	st, err := openStore(filepath.Join(cfg.Dir, "hutch.db"), master.Derive("user-layer"))
	if err != nil {
		return nil, err
	}
	gitStates, err := st.gitStatuses()
	if err != nil {
		return nil, err
	}
	finishes, err := st.threadFinishes()
	if err != nil {
		return nil, err
	}
	// Operations and runs still running belong to a hutchd that stopped.
	if err := errors.Join(st.interruptOps(time.Now().UTC()), st.interruptRuns(time.Now().UTC())); err != nil {
		return nil, err
	}
	s := &Server{authHTTPClient: publicHTTPClient(), started: time.Now(), cfg: cfg, store: st, master: master, workers: map[string]*workerConn{}, linkWake: make(chan struct{}, 1), backupNow: make(chan struct{}, 1), webhooksChanged: make(chan struct{}, 1), pending: map[string]int{}, placing: map[string]int{}, wakes: map[string]*wakeCall{}, peaks: map[string]int{}, relieving: map[string]bool{}, moves: map[string]*movingBox{}, holds: map[string]*boxHold{}, live: underWay{work: map[string]*work{}, deleting: map[string]bool{}}, defaultBuilds: map[string]*operation{}, threadStates: map[string]map[int]api.ThreadState{},
		finishes: finishes, boxPorts: map[int]*http.Server{}, gitStates: gitStates, events: newHub(), ops: newOpRegistry(), local: cfg.Local, startWait: 5 * time.Minute, waits: defaultWaits}
	s.whoIsFn, s.ownAddrsFn, s.certFn = s.lookupWhoIs, s.ownAddrs, nodeCert
	s.accessEvery, s.accessGrace = accessEvery, accessGrace
	s.keyProxy = keys.NewProxy()
	s.keyProxy.Refreshed = func(ctx context.Context, login string, changes []keys.Change, expiresAt time.Time) error {
		return s.keysRefreshed(ctx, api.KeysRefreshedParams{Adapter: login, Changes: changes, ExpiresAt: expiresAt})
	}
	s.keyProxy.Revoked = s.loginRevoked
	s.keyProxy.RefreshInjected = s.refreshMCPOAuth
	st.onChange = s.changed
	st.onLogin = func() {
		select {
		case s.backupNow <- struct{}{}:
		default:
		}
	}
	b, bcfg, err := loadBucket(cfg.Dir)
	if err != nil {
		return nil, err
	}
	id := ""
	if bcfg != nil {
		id = bcfg.ID
	}
	if err := s.forBucket(st, id); err != nil {
		return nil, fmt.Errorf("forgetting what was recorded of another bucket: %w", err)
	}
	go s.publish()
	s.changed()
	if b != nil {
		fctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		err := (&durable.Store{Bucket: b}).CheckFormat(fctx)
		cancel()
		if err != nil {
			if errors.Is(err, durable.ErrUnsupportedFormat) {
				return nil, err
			}
			log.Printf("warning: bucket format check failed (%v); continuing and will retry when bucket is reachable", err)
		}
		s.vault.Store(&vault{bucket: b, cfg: *bcfg})
	}
	return s, nil
}

// publicHTTPClient is hutchd's client for sign-in endpoints, which a request can
// name: it reaches only public addresses, so it can't probe the machine or its
// network.
func publicHTTPClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext: keys.PublicDial, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second,
	}}
}

func (s *Server) Run(ctx context.Context) error {
	s.running.Store(true)
	s.life.Store(&ctx)
	// Before the API answers, so that nothing sees them as still being created.
	s.warnCutOff()
	errc := make(chan error, 3)
	go func() { errc <- s.listenAPI(ctx) }()
	// The HTTP API and previews are optional: failing to listen is logged and
	// shown by doctor, never fatal, so a lead whose config names another
	// machine's address (it moved with the lead) still leads.
	if addr := s.resolveHTTPListen(); addr != "" {
		go func() {
			if err := s.listenHTTP(ctx, addr); err != nil {
				s.listenNote(listenNote{err.Error(), "api.listen"})
			}
		}()
	}
	// Previews get their own origin: api.preview_listen, else the port after
	// the API's. Without one, links fall back to the console origin, sandboxed.
	paddr := s.resolvePreviewListen()
	if paddr == "" {
		paddr = nextPort(s.resolveHTTPListen())
	}
	if paddr != "" {
		go func() {
			if err := s.listenPreview(ctx, paddr); err != nil {
				s.listenNote(listenNote{err.Error(), "api.preview_listen"})
			}
		}()
	}
	if err := s.startTailnet(ctx); err != nil {
		log.Printf("tailnet: %v", err)
		s.tailnetMu.Lock()
		s.tailnetErr = err.Error()
		s.tailnetMu.Unlock()
	}
	go func() {
		<-ctx.Done()
		s.stopTailnet()
	}()
	if s.vault.Load() == nil {
		log.Printf("no bucket: nothing is backed up until hutch machine bucket")
	}
	go s.settleLost(ctx)
	go s.backupLoop(ctx)
	go s.gcLoop(ctx)
	go s.recur(ctx, nil, time.Minute, func() time.Duration {
		s.store.trimWAL(16 << 20)
		return time.Minute
	})
	go s.recur(ctx, nil, time.Minute, func() time.Duration {
		if s.gate.enter() {
			s.settleLost(ctx)
			s.gate.leave()
		}
		return time.Minute
	})
	go s.renewBucketURLs(ctx)
	go s.archiveLoop(ctx)
	go s.recur(ctx, nil, time.Minute, func() time.Duration {
		s.sleepOverdue(ctx)
		return time.Minute
	})
	go s.recur(ctx, nil, 30*time.Second, func() time.Duration {
		s.removeExpired(ctx)
		return 30 * time.Second
	})
	go s.lostLoop(ctx)
	go s.scheduleLoop(ctx)
	go s.webhookLoop(ctx)
	go s.linkLoop(ctx)
	go s.recur(ctx, nil, 0, func() time.Duration { return s.leadTick(ctx) })
	go s.recur(ctx, nil, proactiveRefreshCadence, func() time.Duration {
		s.checkProactiveRefreshes(ctx)
		return proactiveRefreshCadence
	})
	select {
	case <-ctx.Done():
		return nil
	case err := <-errc:
		return err
	}
}

func (s *Server) runCtx() context.Context {
	if c := s.life.Load(); c != nil {
		return *c
	}
	return context.Background()
}

func (s *Server) resolveHTTPListen() string {
	if addr := strings.TrimSpace(s.cfg.HTTPListen); addr != "" {
		return addr
	}
	if cfg, err := s.settings(); err == nil {
		return strings.TrimSpace(cfg.String("api.listen"))
	}
	return ""
}

type listenNote struct{ detail, key string }

func (s *Server) listenNote(n listenNote) {
	log.Print(n.detail)
	s.mu.Lock()
	s.listenNotes = append(s.listenNotes, n)
	s.mu.Unlock()
}

// listenHere listens on addr, which key set. An address this machine doesn't
// have, such as another machine's in config that moved with the lead, falls
// back to 127.0.0.1 at the same port, noted.
func (s *Server) listenHere(what, key, addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err == nil || !errors.Is(err, syscall.EADDRNOTAVAIL) {
		if err != nil {
			return nil, fmt.Errorf("%s: listen on %s: %w", what, addr, err)
		}
		return ln, nil
	}
	_, port, _ := net.SplitHostPort(addr)
	ln, ferr := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if ferr != nil {
		return nil, fmt.Errorf("%s: listen on %s: %w", what, addr, err)
	}
	s.listenNote(listenNote{fmt.Sprintf("%s listens on %s: %s (%s) isn't an address of this machine", what, ln.Addr(), addr, key), key})
	return ln, nil
}

func (s *Server) listenHTTP(ctx context.Context, addr string) error {
	ln, err := s.listenHere("the HTTP API", "api.listen", addr)
	if err != nil {
		return err
	}
	actual := ln.Addr().String()
	s.mu.Lock()
	s.httpListen = actual
	s.httpActive = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.httpActive = false
		s.mu.Unlock()
	}()
	log.Printf("http api listening on %s", actual)

	srv := &http.Server{
		Handler:           s.HTTPHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("http api serve: %w", err)
	}
	return nil
}

// listenAPI serves the CLI on a Unix socket; CLIs reach it through
// `ssh <machine> hutchd api`.
func (s *Server) listenAPI(ctx context.Context) error {
	return rpc.ServeSocket(ctx, s.cfg.Socket, s.apiMux(), s.apiStreams())
}

func yamuxConfig() *yamux.Config {
	c := yamux.DefaultConfig()
	c.LogOutput = nil
	c.Logger = log.New(log.Writer(), "yamux: ", log.LstdFlags)
	return c
}

func (s *Server) AttachWorker(ctx context.Context, id, name string, conn net.Conn) {
	s.mu.Lock()
	s.local = id
	s.mu.Unlock()

	s.attach(ctx, id, name, conn, false)
}

func (s *Server) attach(ctx context.Context, id, name string, conn net.Conn, linked bool) {
	if !linked {
		if err := s.store.ensureWorker(id, name); err != nil {
			log.Printf("worker %s: %v", id, err)
			conn.Close()
			return
		}
		s.mu.Lock()
		ssh := s.localSSH
		s.mu.Unlock()
		if ssh != "" {
			if err := s.store.setWorkerSSHIfEmpty(id, ssh); err != nil {
				log.Printf("worker %s: record ssh %q: %v", id, ssh, err)
			}
		}
	}
	cfg := yamuxConfig()
	if linked {
		cfg = s.linkYamux()
	}
	sess, err := yamux.Client(conn, cfg)
	if err != nil {
		conn.Close()
		return
	}
	defer sess.Close()

	var term int64
	if l, err := s.store.link(); err == nil && l != nil {
		term = l.term
	}
	var info api.Worker
	helloCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = rpc.Call(helloCtx, sess, api.WorkerHello, api.LinkHello{Protocol: api.LinkProtocol, Term: term, WorkerID: id}, &info)
	cancel()
	if err != nil {
		log.Printf("worker %s: hello: %v", id, err)
		return
	}
	if linked && info.Link < api.LinkProtocol {
		log.Printf("worker %s: hutchd %s is too old for this lead's %d link protocol: upgrade it", id, info.Version, api.LinkProtocol)
		return
	}
	info.ID, info.Online = id, true
	for i := range info.Boxes {
		s.fromWorker(&info.Boxes[i])
	}
	if info.NoBoxes {
		if err := s.runNoBoxes(id); err != nil {
			log.Printf("worker %s: machine.run_boxes: %v", id, err)
		}
	}
	if err := s.store.workerSeen(id, info); err != nil {
		log.Printf("worker %s: %v", id, err)
		return
	}
	go rpc.Serve(ctx, sess, s.workerMux(id), nil)
	// Busy until its first report says what it has left to upload.
	w := &workerConn{id: id, sess: sess, info: info, environments: map[string]bool{}, uploading: 1,
		load: cloneLoad(info.Load), memPressure: clonePressure(info.MemPressure)}
	var copies []string
	w.reported = info.Boxes
	s.taking.RLock()
	info.Boxes, copies = s.reconcile(ctx, w, info.Boxes)
	if err := s.loseMissing(w, info.Boxes); err != nil {
		log.Printf("worker %s: boxes it doesn't have any more: %v", id, err)
	} else if err := s.store.syncWorkerBoxes(id, info.Boxes, copies); err != nil {
		log.Printf("worker %s: sync boxes: %v", id, err)
	} else if err := s.store.diskOnlyCopies(id, w.reported); err != nil {
		log.Printf("worker %s: record its copies: %v", id, err)
	}
	s.taking.RUnlock()
	s.adoptVersions(ctx)
	for _, b := range info.Boxes {
		for _, problem := range b.Warnings {
			if err := s.store.addWarning(b.ID, problem); err != nil {
				log.Printf("worker %s: record a warning of %s: %v", id, b.ID, err)
			}
		}
		m, err := s.store.meta(b.ID)
		if err != nil {
			continue
		}
		for _, ns := range []string{boxNamespace(m.kind, m.environment, m.uid), m.shared} {
			if ns != "" {
				w.environments[ns] = true
			}
		}
	}
	s.sendWorkerSettings(ctx, w)
	s.mu.Lock()
	if old := s.workers[id]; old != nil {
		old.sess.Close()
	}
	s.workers[id] = w
	s.mu.Unlock()
	s.pushKeys(ctx, w)
	s.changed()
	log.Printf("worker %s (%s) connected: %s, %d boxes", id, info.Name, info.Class, len(info.Boxes))
	// After w is registered: a change made from now on reaches it itself.
	go s.syncNetworks(ctx, w, info.Boxes)
	go s.sweepImages(w)
	go s.pruneAll(ctx)
	go s.settleLater(ctx, w)
	go s.pushMissedGitHub(ctx, id)
	if s.running.Load() && !info.Draining {
		go s.warmDefaultTemplate(w)
	}

	<-sess.CloseChan()
	s.store.workerSeen(id, info)
	s.mu.Lock()
	if s.workers[id] == w {
		delete(s.workers, id)
	}
	s.mu.Unlock()
	s.changed()
	log.Printf("worker %s disconnected", id)
}

// recordLocalSSH saves the SSH target a CLI reached this lead at if its
// workers.ssh is still empty, caching it in case hello races with AttachWorker.
func (s *Server) recordLocalSSH(ssh string) {
	ssh = strings.TrimSpace(ssh)
	local := s.localID()
	if ssh == "" || local == "" {
		return
	}
	s.mu.Lock()
	first := s.localSSH == ""
	if first {
		s.localSSH = ssh
	}
	s.mu.Unlock()
	if !first {
		return
	}
	if err := s.store.setWorkerSSHIfEmpty(local, ssh); err != nil {
		log.Printf("worker %s: record ssh %q: %v", local, ssh, err)
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func rpcCall(ctx context.Context, w *workerConn, method string, params any) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := rpc.Call(ctx, w.sess, method, params, nil)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s took more than a minute to answer: %w", w.info.Name, err)
	}
	return err
}

func (s *Server) workerKeys(id string) keys.Table {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.workers[id]; w != nil {
		return w.keys
	}
	return keys.Table{}
}

func (s *Server) worker(id string) (*workerConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.workers[id]
	if w == nil {
		return nil, fmt.Errorf("worker %s is offline", id)
	}
	return w, nil
}

func (s *Server) workerMux(workerID string) rpc.Mux {
	return rpc.Mux{
		api.WorkerKeysCert: func(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.KeysCertParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			if !s.workerKeys(workerID).Intercepts(p.Host) {
				return nil, fmt.Errorf("%s isn't a host of this machine's logins", p.Host)
			}
			return s.keyProxy.SignCert(p.Host, p.Public)
		},
		api.WorkerKeysIdentity: func(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.KeysIdentityParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			if !s.workerKeys(workerID).Identifies(p.Box, p.Host) {
				return nil, fmt.Errorf("%s doesn't get an identity for %s on this machine", p.Box, p.Host)
			}
			return s.keyProxy.SignIdentity(p.Box, p.Host)
		},
		api.WorkerKeysRefresh: func(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var c keys.RefreshCall
			if err := rpc.Decode(params, &c); err != nil {
				return nil, err
			}
			if _, ok := s.workerKeys(workerID).Environments[c.Box]; !ok {
				return nil, fmt.Errorf("%s isn't on this machine", c.Box)
			}
			return s.keyProxy.Refresh(ctx, c)
		},
		api.WorkerKeysRefreshInjected: func(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			if !isMCPGrantLogin(p.ID) {
				return nil, fmt.Errorf("%s is not an MCP OAuth login", p.ID)
			}
			wt := s.workerKeys(workerID)
			if !slices.ContainsFunc(wt.Logins, func(l keys.Login) bool { return l.Name == p.ID }) {
				return nil, fmt.Errorf("%s isn't granted to any box on this machine", p.ID)
			}
			return s.refreshMCPOAuth(ctx, p.ID)
		},
		api.WorkerBucketSign: rpc.Typed(func(ctx context.Context, p api.BucketSignParams, _ *rpc.Out) (any, error) {
			return s.bucketSign(ctx, workerID, p)
		}),
		api.WorkerBucketPut: rpc.Typed(func(ctx context.Context, p api.BucketPutParams, _ *rpc.Out) (any, error) {
			return nil, s.bucketPut(ctx, workerID, p)
		}),
		api.WorkerReport: func(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var r api.Report
			if err := rpc.Decode(params, &r); err != nil {
				return nil, err
			}
			sameGit := map[string]bool{}
			s.mu.Lock()
			for _, br := range r.Boxes {
				if g := br.Git; g != nil && s.gitStates[br.Box.ID] == *g {
					sameGit[br.Box.ID] = true
				}
			}
			s.mu.Unlock()
			for _, c := range r.Crashed {
				if c.Slept && !c.Kept && c.State != api.BoxFailed {
					if _, err := s.store.execOnDisk(invalidateSecrets+` WHERE box_id = ? AND secrets != ''
						AND EXISTS (SELECT 1 FROM boxes WHERE id = box_id AND worker_id = ?)`, c.Box, workerID); err != nil {
						return nil, err
					}
				}
			}
			for i := range r.Boxes {
				s.fromWorker(&r.Boxes[i].Box)
			}
			stored, err := s.store.putReport(workerID, r.Boxes, sameGit)
			if err != nil {
				return nil, err
			}
			s.mu.Lock()
			w := s.workers[workerID]
			if w != nil {
				w.uploading = r.Uploading
				w.usage = r.Usage
				w.desktops = map[string]bool{}
			}
			for _, br := range r.Boxes {
				if w != nil && br.DesktopInUse {
					w.desktops[br.Box.ID] = true
				}
				if br.PeakMiB > 0 && br.Box.State == api.BoxRunning {
					s.peaks[br.Box.ID] = br.PeakMiB
				} else {
					delete(s.peaks, br.Box.ID)
				}
			}
			s.mu.Unlock()
			s.recordWorkerMetrics(workerID, time.Now().UTC(), r.Disk, r.MemTotal, r.MemAvailable, r.Load, r.MemPressure)
			if w != nil {
				if r.Pressure == "high" {
					go s.relieve(w)
				}
			}
			awake, err := s.store.awake()
			if err != nil {
				return nil, err
			}
			for _, id := range r.ForceSlept {
				machine := workerID
				if w != nil {
					machine = w.info.Name
				}
				msg := fmt.Sprintf("%s was put to sleep: %s's memory passed machine.memory_critical; it wakes when you use it", id, machine)
				if api.KeepAwake(awake[id]) != "" {
					msg = fmt.Sprintf("%s was put to sleep although it's kept awake: %s's memory passed machine.memory_critical; it stays kept awake when it wakes", id, machine)
				}
				s.store.event(id, "force-slept", msg)
				s.notify("force-slept", id, "Box put to sleep", msg)
			}
			s.diskEvents(w, workerID, r)
			s.coldWakeEvents(w, workerID, r)
			for i, br := range r.Boxes {
				prev, known := stored[i].prev, stored[i].known
				br.Box.Worker = workerID
				if !stored[i].applied {
					continue
				}
				// What the worker uploaded, the bucket has: restores never go below it.
				if known && br.Box.Uploaded > 0 {
					if st, serr := s.storeOf(prev); serr == nil && prev.Kind.Yours() {
						go s.recordBackup(context.WithoutCancel(ctx), st, prev.Owner, br.Box.Uploaded)
					}
				}
				// Its create ended while the machine couldn't be told.
				if w != nil && known && br.Box.Creating != "" && prev.Creating == "" {
					go s.tellCreated(context.WithoutCancel(ctx), br.Box.ID)
				}
				// A machine it moved to, or one that missed the change, is told.
				if !br.Box.AwakeUntil.Equal(awake[br.Box.ID]) {
					go s.tellAwake(context.WithoutCancel(ctx), br.Box.ID, awake[br.Box.ID])
				}
				if br.NoAnswer {
					continue
				}
				s.mu.Lock()
				alerts, verify, finished := s.applyThreads(br.Box.ID, br.Box.State == api.BoxRunning, br.Threads)
				if g := br.Git; g != nil {
					s.gitStates[br.Box.ID] = *g
				}
				s.mu.Unlock()
				s.afterThreads(alerts, verify, finished)
			}
			for _, c := range r.Crashed {
				go s.recoverCrash(workerID, c)
			}
			s.changed()
			return nil, nil
		},
		api.WorkerMetrics: func(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.WorkerMetricsParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			s.recordWorkerMetrics(workerID, p.At, p.Disk, p.MemTotal, p.MemAvailable, p.Load, p.MemPressure)
			s.changed()
			return nil, nil
		},
		api.WorkerThreads: func(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.WorkerThreadsParams
			if err := rpc.Decode(params, &p); err != nil {
				return nil, err
			}
			if b, err := s.store.box(p.Box); err != nil || b.Worker != workerID || b.State != api.BoxRunning {
				return nil, nil
			}
			s.mu.Lock()
			alerts, verify, finished := s.applyThreads(p.Box, true, p.Threads)
			s.mu.Unlock()
			s.afterThreads(alerts, verify, finished)
			s.changed()
			return nil, nil
		},
	}
}

// Called with s.mu released.
func (s *Server) afterThreads(alerts, verify, finished []api.Thread) {
	for _, t := range alerts {
		s.alert(t)
	}
	if len(finished) > 0 {
		_ = s.refreshEvents() // the threads' states as they ended go out first
	}
	for _, t := range finished {
		f := api.Finished{Verify: api.VerifyNone}
		s.events.send(api.Event{Type: api.EventFinished, Thread: &t, Finished: &f})
	}
	for _, t := range verify {
		go s.runVerify(t)
	}
}

// applyThreads takes a box's reported threads, with s.mu held: their states, and
// whether each is unread, cached with the box. A box that stops keeps its threads
// listed, and forgets their states, so the first report after a wake, whose redraw
// is output, is only a baseline. It returns the agents that want you: a new bell,
// or an exit, while no one looked. Output alone never alerts: an idle app redraws.
// And it returns the agents whose task ended with nothing to check: they exited,
// or ended a turn the verify loop doesn't check; their finishes are noted.
func (s *Server) applyThreads(box string, running bool, threads []api.ThreadState) (alerts, verify, finished []api.Thread) {
	states := map[int]api.ThreadState{}
	for _, t := range threads {
		states[t.N] = t
	}
	prevStates := s.threadStates[box]
	if !running {
		delete(s.threadStates, box)
		return nil, nil, nil
	}
	s.threadStates[box] = states
	for n := range s.finishes[box] {
		if st, ok := states[n]; !ok || st.Viewed && st.State == api.ThreadWorking {
			s.clearFinish(box, n) // someone works in it, or it's gone
		}
	}
	b, err := s.store.box(box)
	if err != nil {
		return nil, nil, nil
	}
	unread := map[int]bool{}
	for _, t := range b.Threads {
		unread[t.N] = t.Unread
	}
	var out []api.Thread
	for _, t := range threads {
		// A thread that worked and stopped while nobody looked is unread, even
		// when the turn fell between two reports; looking at it, or it working
		// again, reads it.
		u := unread[t.N]
		prev, known := prevStates[t.N]
		switch {
		case t.Viewed || t.State == api.ThreadWorking:
			u = false
		case known && (prev.State == api.ThreadWorking || t.LastOutput.After(prev.LastOutput)):
			u = true
		}
		th := api.Thread{Box: box, N: t.N, Agent: t.Agent, Autonomy: t.Autonomy, Title: threadTitle(b, t),
			Created: t.Created, State: t.State, Unread: u, Dir: t.Dir}
		out = append(out, th)
		hold, start := s.noteVerify(box, prev, t, known)
		if start {
			verify = append(verify, th)
		}
		if known && t.Agent != "" && !t.Viewed &&
			(t.Bell.After(prev.Bell) || t.State == api.ThreadExited && prev.State != api.ThreadExited) {
			if hold {
				// Its round of verify.sh decides when you hear about it.
				s.verifies[verifyKey(box, t.N)].held = &th
			} else {
				alerts = append(alerts, th)
			}
		}
		// The task ended: it exited, or ended a turn. An agent that asks before
		// acting rings for its permission prompts too, so only its exit counts.
		ended := t.State == api.ThreadExited && prev.State != api.ThreadExited ||
			t.Autonomy != agents.AutonomyAsk && t.State == api.ThreadWaiting && t.Bell.After(prev.Bell)
		if known && t.Agent != "" && ended && !hold {
			s.noteFinish(box, t.N, api.Finished{Verify: api.VerifyNone})
			finished = append(finished, th)
		}
	}
	s.store.setThreads(box, out)
	return alerts, verify, finished
}

func threadTitle(b api.Box, t api.ThreadState) string {
	// The box chose these: control characters (CR, LF, BS) in them could forge
	// rows in hutch ls or rewrite the operator's terminal line.
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, rawThreadTitle(b, t))
}

func rawThreadTitle(b api.Box, t api.ThreadState) string {
	if t.Name != "" {
		return t.Name
	}
	title := strings.TrimLeftFunc(t.Title, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	dir := b.Path
	if dir == "" {
		dir = workspace
	}
	for _, sep := range []string{" | ", " - "} {
		title = strings.TrimSuffix(title, sep+filepath.Base(dir))
	}
	if title == "" || title == b.ID || strings.HasPrefix(title, b.ID+".") ||
		strings.Contains(title, "@"+b.ID+":") || title == filepath.Base(dir) {
		title = t.Prompt
	}
	if r := []rune(title); len(r) > 80 {
		title = string(r[:79]) + "…"
	}
	return title
}

func (s *Server) lostLoop(ctx context.Context) {
	started := time.Now().UTC()
	s.recur(ctx, nil, 0, func() time.Duration {
		return s.notifyLostIfDue(started, time.Now().UTC())
	})
}

// notifyLostIfDue tells you, once, when a linked worker stays unreachable for
// machines.lost_notify_after. Its boxes are never restored elsewhere without
// you: it may be cut off from this machine only, still running them.
func (s *Server) notifyLostIfDue(started, now time.Time) time.Duration {
	after := 5 * time.Minute
	if cfg, err := s.settings(); err == nil {
		after = cfg.Duration("machines.lost_notify_after")
	}
	wait := min(time.Minute, after)
	graceEnd := started.Add(min(after, 2*time.Minute))
	if now.Before(graceEnd) {
		return min(wait, graceEnd.Sub(now))
	}
	ws, err := s.store.unnotifiedLostWorkers()
	if err != nil {
		log.Printf("lost machines: %v", err)
		return wait
	}
	for _, w := range ws {
		s.mu.Lock()
		connected := s.workers[w.ID] != nil
		s.mu.Unlock()
		if connected {
			continue
		}
		if due := w.LastSeen.Add(after); now.Before(due) {
			wait = min(wait, due.Sub(now))
			continue
		}
		if err := s.store.setLostNotified(w.ID); err != nil {
			log.Printf("lost machines: %s: %v", w.ID, err)
			continue
		}
		msg := fmt.Sprintf("%s has been unreachable for %s. If it's gone for good, hutch machine rm --lost %s brings its boxes back elsewhere from the bucket; if it's only cut off, they're still running there", w.Name, after, w.Name)
		s.store.event("", "unreachable", msg)
		s.notify("unreachable", "", "Machine unreachable", msg)
	}
	return wait
}
