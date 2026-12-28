//go:build runtime && linux

package integration

// Random work under random kills and power cuts. Each round takes from the seed
// what runs at once, on which boxes, and what is cut when. Then everything is
// read back and compared with what was answered.

import (
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

// powerLoss is how long before a power cut a change may have been made and still
// be lost: about 30 seconds (docs/backups.md), which Linux checks every 5. Logins,
// secrets, settings and removals never are.
const powerLoss = 35 * time.Second

type crashBox struct {
	made    time.Time // when its create was answered; zero if it never was
	env     string
	mem     []int    // what its size may be
	egress  []string // what its policy may be
	states  []held   // what it held, each state a write after the one before
	wrote   int      // the newest state whose write was answered
	touched time.Time
	up      bool
	held    bool // its memory holds blocks: it was read or written since a cold boot
	cold    bool // its last save has no such memory
	leaving bool // a delete was begun
	// A snapshot is a box that is only copied and deleted.
	snapshot bool
	// A copy holds what its source did from state fromLow on.
	from    *crashBox
	fromLow int
}

type step struct {
	op, box string
	asleep  bool // the box is put to sleep first, which reading it back ended
	run     func() error
	begin   func() // what holds once it was asked for
	done    func() // what holds once it was answered
}

type violation struct {
	cell string
	err  error
}

type crashes struct {
	*suite
	t       *testing.T
	j       *judge
	seed    uint64
	started time.Time
	env     *testEnv
	stamp   int

	mu        sync.Mutex
	round     string
	boxes     map[string]*crashBox
	gone      map[string]time.Time // boxes whose delete was answered, and when
	versions  map[int]time.Time
	secrets   []string // the secret files the environment has
	setting   []string // what the user's settings may say
	cutAt     time.Time
	killedAt  time.Time                // when the last VM was killed
	cutOn     string                   // the machine
	synced    time.Time                // what was answered before is on the disk
	settledAt time.Time                // and so are the saves from before this
	usual     map[string]time.Duration // how long each operation takes
	outlived  []violation
	leaving   []*testEnv             // environments whose delete was begun while they were busy
	wentBack  bool                   // the lead's database is from during the round
	forgotten func(name string) bool // whether the lead may have lost what it knew of a box with the power
}

func (c *crashes) say(format string, args ...any) {
	c.t.Logf("%6.1fs %s %s", time.Since(c.started).Seconds(), c.round, fmt.Sprintf(format, args...))
}

func TestRandomCrashes(t *testing.T) {
	limit := 5 * time.Minute
	if v := os.Getenv("HUTCH_TEST_DURATION"); v != "" {
		var err error
		if limit, err = time.ParseDuration(v); err != nil {
			t.Fatal(err)
		}
	}
	seed := uint64(time.Now().UnixNano()) % 1e9
	if v := os.Getenv("HUTCH_TEST_SEED"); v != "" {
		var err error
		if seed, err = strconv.ParseUint(v, 10, 64); err != nil {
			t.Fatal(err)
		}
	}
	var s *suite
	placing := func(string) {}
	if host := os.Getenv("HUTCH_TEST_WORKER"); host != "" {
		_, second := connectSecond(t)
		s = startSuite(t)
		s.second = host
		placing = func(how string) { s.must("POST", "/v1/workers/"+second.ID+"/"+how, nil, nil) }
	} else {
		s = newSuite(t)
	}
	c := &crashes{suite: s, t: t, j: s.judge("random"), seed: seed, started: time.Now(), boxes: map[string]*crashBox{},
		gone: map[string]time.Time{}, versions: map[int]time.Time{}, usual: map[string]time.Duration{}}
	t.Logf("SEED %d: repeat with HUTCH_TEST_SEED=%[1]d HUTCH_TEST_DURATION=%s HUTCH_TEST_BACKEND=%s", seed, limit, c.j.backend)
	setConfig(t, "user", noAgents)
	c.env = s.environment("random", map[string]string{
		"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n",
	})
	c.env.mustPublish("")
	c.versions[1] = time.Now()
	for _, host := range s.hosts() {
		if _, err := onHost(host, prepareCuts); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for name, b := range c.boxes {
			if b.snapshot {
				if status, body, err := s.request("DELETE", "/v1/snapshots/"+name, nil); err != nil || status != 200 && status != 404 {
					t.Errorf("remove snapshot %s: %d %s %v", name, status, body, err)
				}
				continue
			}
			removeBox(t, name)
		}
	})
	waitForDaemon(t)

	placing("drain") // the known bugs are shown on the lead
	c.known()
	placing("undrain")
	c.sync() // a power cut may take it back
	for n := 0; time.Since(c.started) < limit; n++ {
		c.round = fmt.Sprintf("round %d:", n)
		c.run(rand.New(rand.NewPCG(seed, uint64(n))))
	}
	c.round = "end:"
	c.j.finish(t)
}

// judge reports what a check found. The first that isn't a listed bug ends the
// test, with what is needed to understand it kept.
func (c *crashes) judge(found []violation) {
	c.t.Helper()
	for _, v := range found {
		c.say("VIOLATION %s: %v", v.cell, v.err)
		if ticketFor("random/"+v.cell, c.j.backend) == "" {
			c.keep()
			c.j.report(c.t, v.cell, v.err)
			c.t.Fatalf("stopped at %s; repeat with HUTCH_TEST_SEED=%d (timing between processes can differ)", c.round, c.seed)
		}
		c.j.report(c.t, v.cell, v.err)
	}
}

// keep writes the journal, the records and the listing of the folders to
// HUTCH_TEST_KEEP, or a directory it names.
func (c *crashes) keep() {
	dir := os.Getenv("HUTCH_TEST_KEEP")
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "hutch-random-"+c.nonce)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		c.t.Error(err)
		return
	}
	for i, host := range c.hosts() {
		for name, script := range map[string]string{
			"journal":   "journalctl -u hutchd --no-pager -o short-precise --since '-30min'",
			"kernel":    "journalctl -k --no-pager -o short-precise --since '-30min' | tail -n 500",
			"folders":   "find /var/lib/hutch/boxes /var/lib/hutch/jail -printf '%y %s %TT %p\\n'; ls -l /run/hutch/runsc /run/netns",
			"records":   "tail -n +1 /var/lib/hutch/boxes/*/box.json",
			"machine":   python(findAll),
			"sandboxes": "tail -n +1 /run/hutch/runsc/*.state; ps -eo pid,ppid,stat,wchan:20,etimes,args --forest; tail -n 20 /var/lib/hutch/boxes/*/console.log",
		} {
			out, err := exec.Command("ssh", "-o", "BatchMode=yes", host, "sudo", "-n", "sh", "-c", quoteRemote(script+" 2>&1; true")).Output()
			if err != nil {
				out = append(out, err.Error()...)
			}
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%d.txt", name, i+1)), out, 0o600); err != nil {
				c.t.Error(err)
			}
		}
	}
	_, lead, err := c.request("GET", "/v1/boxes", nil)
	if err != nil {
		lead = []byte(err.Error())
	}
	_ = os.WriteFile(filepath.Join(dir, "lead.json"), lead, 0o600)
	c.t.Logf("kept in %s", dir)
}

// start runs a step, and says how it was answered. An answer after the power
// was cut doesn't count.
func (c *crashes) start(st step) <-chan error {
	c.say("%s %s", st.op, st.box)
	c.mu.Lock()
	st.begin()
	c.mu.Unlock()
	return goDo(func() error {
		began := time.Now()
		err := st.run()
		took := time.Since(began)
		c.mu.Lock()
		defer c.mu.Unlock()
		if err == nil && !c.cutAt.IsZero() {
			err = errorf("answered after the power was cut")
		}
		if err == nil {
			st.done()
			if u := c.usual[st.op]; u > 0 {
				took = (took + u) / 2
			}
			c.usual[st.op] = took
			c.say("%s %s: done", st.op, st.box)
		} else {
			c.say("%s %s: %s", st.op, st.box, tail(err.Error()))
		}
		return err
	})
}

func (c *crashes) run(rng *rand.Rand) {
	c.t.Helper()
	cuts := map[string]int{"none": 8, "kill": 25, "kill twice": 10, "kill at start": 12, "kill a VM": 12, "restart": 5, "power": 22}
	if c.second != "" {
		cuts["go back"], cuts["remove a machine"] = 20, 8
	}
	cut := pick(rng, cuts)
	c.wentBack = cut == "go back"
	busy := map[string]bool{}
	var steps []step
	for range 1 + rng.IntN(3) {
		if st, ok := c.plan(rng, busy, cut); ok {
			steps = append(steps, st)
		}
	}
	host := c.hosts()[rng.IntN(len(c.hosts()))]
	if i := slices.IndexFunc(steps, func(st step) bool { return strings.HasPrefix(st.op, "hutchd box") }); i >= 0 {
		host = c.hostOf(steps[i].box)
		if cut != "power" {
			cut = "kill" // only a start settles what a killed command left
		}
	}
	for _, st := range steps {
		if st.asleep && c.boxes[st.box].up {
			if err := <-c.start(c.change(rng, "sleep", st.box)); err != nil {
				c.judge([]violation{{"refused", errorf("sleep %s, with nothing cut: %v", st.box, err)}})
			}
		}
	}
	if len(steps) == 0 {
		return
	}
	aim := steps[rng.IntN(len(steps))]
	// With older changes on the disk, a cut takes only what the round did.
	if p := rng.IntN(8); cut == "power" && p > 0 {
		if err := c.settle(); err != nil {
			c.judge([]violation{{"unsettled", err}})
		}
		if p > 4 {
			c.sync()
		}
	}
	// What has the most to lose by it.
	at := map[bool]string{true: "delete", false: "wake"}[cut == "power"]
	if i := slices.IndexFunc(steps, func(st step) bool { return strings.HasSuffix(st.op, at) }); i >= 0 {
		aim = steps[i]
	}
	usual := c.usual[aim.op]
	if usual == 0 {
		usual = 4 * time.Second
	}
	wait, child, answered := time.Duration(rng.Float64()*1.1*float64(usual)), "", false
	switch p := rng.IntN(10); {
	case cut == "power" && p < 6 || p < 2 || strings.HasPrefix(aim.op, "make, use"):
		answered, wait = true, time.Duration(rng.IntN(1500))*time.Millisecond
	case p < 9:
		children := []string{"umount", "runsc"}
		if strings.HasPrefix(aim.op, "make") || strings.HasPrefix(aim.op, "copy") || strings.Contains(aim.op, "wake") {
			children = []string{"mount", "mount", "mount", "mount", "umount", "runsc"}
		}
		if c.j.backend == "firecracker" {
			children = []string{"jailer"}
		}
		child = children[rng.IntN(len(children))]
		wait = time.Duration(rng.IntN(1000)) * time.Millisecond
		skip := 0
		if child == "runsc" {
			skip = rng.IntN(6)
		}
		// hutchd is back after two seconds: longer, and the command outlives it.
		c.slow(child, "", skip, 2.5+3*rng.Float64())
	}
	victim := ""
	var killed *crashBox
	if up := c.names(func(b *crashBox) bool { return b.up && !b.leaving }); cut == "kill a VM" {
		if len(up) == 0 {
			cut = "kill"
		} else {
			victim = up[rng.IntN(len(up))]
			killed = c.boxes[victim]
			host = c.hostOf(victim)
		}
	}
	c.say("cut: %s %s (%s in; slow %q; after the answer to %s: %v)", cut, victim, wait.Round(time.Millisecond), child, aim.op, answered)

	var waits []<-chan error
	var aimed <-chan error
	for _, st := range steps {
		w := c.start(st)
		waits = append(waits, w)
		if st.op == aim.op && st.box == aim.box {
			aimed = w
		}
		time.Sleep(time.Duration(rng.IntN(300)) * time.Millisecond)
	}
	if answered {
		err := <-aimed
		again := make(chan error, 1)
		again <- err
		for i := range waits {
			if waits[i] == aimed {
				waits[i] = again
			}
		}
	}
	var removed <-chan error
	switch cut {
	case "go back":
		time.Sleep(wait)
		if err := c.backUp("", ""); err != nil {
			c.t.Fatal(err)
		}
	case "remove a machine":
		removed = goDo(func() error { _, err := c.cli("machine", "rm", "second"); return err })
	default:
		c.cut(cut, host, victim, after(child, wait, ""), time.Duration(rng.IntN(1500))*time.Millisecond)
	}

	var found []violation
	deadline := time.After(3 * time.Minute)
	for i, w := range waits {
		select {
		case err := <-w:
			if err != nil && (cut == "none" || c.wentBack) {
				found = append(found, violation{"refused", errorf("%s %s, with nothing cut: %v", steps[i].op, steps[i].box, err)})
			}
		case <-deadline:
			found = append(found, violation{"hung", errorf("%s %s has no answer after 3 minutes", steps[i].op, steps[i].box)})
			c.judge(found)
		}
	}
	c.judge(append(found, c.outlived...))
	// A copy not answered before its source's VM was killed may have only its disk.
	for _, b := range c.boxes {
		if killed != nil && b.from == killed && (b.made.IsZero() || b.made.After(c.killedAt)) {
			b.cold, b.held = true, false
		}
	}
	if c.wentBack {
		if err := c.goBack(); err != nil {
			c.t.Fatal(err)
		}
	} else if removed != nil {
		// Refused, it has every box still.
		c.say("remove a machine: %v", <-removed)
		addSecond(c.t)
	}
	c.judge(c.check(cut, victim))
}

// slow makes one call of a command that hutchd runs wait first, after skip
// others. With a verb, only calls that have it among their arguments count.
func (c *crashes) slow(child, verb string, skip int, seconds float64) {
	c.t.Helper()
	script := "cd " + slowDir + "; rm -f *"
	for i := range skip {
		script += fmt.Sprintf("; echo 0 >%s.%d", child, i)
	}
	for _, host := range c.hosts() {
		if _, err := onHost(host, fmt.Sprintf("%s; echo %.1f %s >%s.%d", script, seconds, verb, child, skip)); err != nil {
			c.t.Fatal(err)
		}
	}
}

// settle waits until every box's save is on disk, by the machines' word.
func (c *crashes) settle() error {
	deadline := time.Now().Add(settleLimit)
	for {
		at := time.Now()
		var left []string
		for _, host := range c.hosts() {
			f, err := findOn(host)
			if err != nil {
				return err
			}
			for name, b := range f.Boxes {
				if len(b.Unsynced) > 0 {
					left = append(left, fmt.Sprintf("%s %q", name, b.Unsynced))
				}
			}
		}
		if len(left) == 0 {
			c.settledAt = at
			return nil
		}
		if at.After(deadline) {
			return errorf("%s after the last cut, saves aren't on disk: %q", settleLimit, left)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (c *crashes) sync() {
	c.t.Helper()
	at := time.Now()
	for _, host := range c.hosts() {
		if _, err := onHost(host, "sync"); err != nil {
			c.t.Fatal(err)
		}
	}
	c.synced = at
}

func pick(rng *rand.Rand, weights map[string]int) string {
	var names []string
	total := 0
	for n, w := range weights {
		names = append(names, n)
		total += w
	}
	slices.Sort(names)
	at := rng.IntN(total)
	for _, n := range names {
		if at -= weights[n]; at < 0 {
			return n
		}
	}
	panic("unreachable")
}

// cut does one, once first has run on the machine.
func (c *crashes) cut(kind, host, victim, first string, again time.Duration) {
	c.t.Helper()
	c.cutOn = host
	script := map[string]string{
		"none":       "true",
		"kill":       killHutchd,
		"kill twice": killHutchd + `; sleep 4; ` + fmt.Sprintf("sleep %.3f; ", again.Seconds()) + killHutchd,
		"kill at start": `pid() { systemctl show -p MainPID --value hutchd; }; was=$(pid); ` + killHutchd +
			`; i=0; until now=$(pid); [ "$now" != 0 ] && [ "$now" != "$was" ] || [ $i -gt 200 ]; do i=$((i+1)); sleep 0.05; done; ` +
			fmt.Sprintf("sleep %.3f; ", again.Seconds()) + killHutchd,
		"kill a VM": `kill -9 $(python3 -c 'import json; print(json.load(open("` + boxesDir + victim + `/box.json"))["pid"])')`,
		"restart":   uncount + "systemctl restart hutchd",
	}[kind]
	if kind == "power" || kind == "kill a VM" {
		if _, err := onHost(host, first+" true"); err != nil {
			c.t.Fatal(err)
		}
		first = ""
		c.mu.Lock()
		if kind == "power" {
			script, c.cutAt = python(powerCut), time.Now()
		} else {
			c.killedAt = time.Now()
		}
		c.mu.Unlock()
	}
	out, err := onHost(host, first+" "+script)
	// The VM may be gone, or the machine have too many starts to count.
	if err != nil && kind != "kill a VM" {
		c.t.Fatalf("cut: %v %s", err, out)
	}
	c.say("cut: %s done", kind)
}

// names is the boxes ok says yes to, sorted.
func (c *crashes) names(ok func(b *crashBox) bool) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for n, b := range c.boxes {
		if ok(b) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// plan is a step that can be done now, on a box no other step of the round has.
func (c *crashes) plan(rng *rand.Rand, busy map[string]bool, cut string) (step, bool) {
	var free []string
	for i := range 6 {
		if n := fmt.Sprintf("rc%d-%s", i, c.nonce); c.boxes[n] == nil && !busy[n] {
			free = append(free, n)
		}
	}
	any := c.names(func(b *crashBox) bool { return !b.snapshot })
	any = slices.DeleteFunc(any, func(n string) bool { return busy[n] })
	saved := c.names(func(b *crashBox) bool { return b.snapshot })
	snapshots := slices.DeleteFunc(slices.Clone(saved), func(n string) bool { return busy[n] })
	weights := map[string]int{"make": 3, "secret": 1, "setting": 1, "publish": 1, "brief": 2, "environment": 2}
	if len(any) > 0 {
		weights = map[string]int{"make": 1, "copy": 9, "sleep": 5, "wake": 12, "write": 8, "resize": 2, "archive": 2, "delete": 4,
			"network": 1, "hutchd box": 4, "publish": 1, "brief": 2, "secret": 1, "setting": 1, "environment": 5}
		if cut == "power" {
			weights["delete"], weights["network"] = 10, 3
		}
		if len(saved) < 2 && !busy["save"] {
			weights["save"] = 8
		}
		if len(snapshots) > 0 {
			weights["use"], weights["forget"] = 4, 4
		}
		if c.second != "" {
			weights["move"] = 6
		}
	}
	if cut == "go back" { // what the machines and the bucket know as well as the lead
		weights = map[string]int{"make": 3}
		if len(any) > 0 {
			weights = map[string]int{"make": 2, "copy": 5, "sleep": 2, "wake": 2, "write": 5, "move": 14, "delete": 2}
		}
	}
	if cut == "remove a machine" { // a save by hand, as the lead moves the box, is newer work
		delete(weights, "archive")
		delete(weights, "hutchd box")
	}
	if len(any)+len(busy) < 3 {
		weights["make"] += 10
	}
	if len(free) <= 1 {
		delete(weights, "make")
		delete(weights, "copy")
		delete(weights, "use")
		delete(weights, "brief")
	}
	if busy["publish"] {
		delete(weights, "publish")
	}
	op := pick(rng, weights)
	switch op {
	case "make", "brief":
		name := free[rng.IntN(len(free))]
		busy[name] = true
		return c.make(rng, op, name), true
	case "secret", "setting":
		if busy[op] {
			return step{}, false
		}
		busy[op] = true
		return c.record(op), true
	case "hutchd box":
		if busy[op] {
			return step{}, false
		}
		busy[op] = true
	case "publish":
		busy[op] = true
		return c.publish(), true
	case "environment":
		if busy[op] {
			return step{}, false
		}
		busy[op] = true
		return c.environment(rng), true
	case "use":
		from, to := snapshots[rng.IntN(len(snapshots))], free[rng.IntN(len(free))]
		busy[from], busy[to] = true, true
		return c.copy(from, to), true
	case "forget":
		name := snapshots[rng.IntN(len(snapshots))]
		busy[name] = true
		return c.change(rng, "forget", name), true
	}
	if len(any) == 0 {
		return step{}, false
	}
	name := any[rng.IntN(len(any))]
	busy[name] = true
	if op == "save" {
		c.stamp++
		busy[op] = true
		st := c.save(name, fmt.Sprintf("sn%d-%s", c.stamp, c.nonce))
		st.asleep = rng.IntN(2) == 0
		return st, true
	}
	if op == "copy" {
		to := free[rng.IntN(len(free))]
		busy[to] = true
		st := c.copy(name, to)
		st.asleep = rng.IntN(2) == 0
		return st, true
	}
	st := c.change(rng, op, name)
	st.asleep = st.asleep || op == "wake" || op == "delete" && rng.IntN(3) == 0
	return st, true
}

func (c *crashes) post(path string, body any) func() error {
	return func() error { return c.v1("POST", path, body, nil) }
}

func (c *crashes) make(rng *rand.Rand, op, name string) step {
	body := map[string]any{"id": name}
	b := &crashBox{mem: []int{1024}, egress: []string{netOpen}, states: []held{make(held, 2*heldBlocks)}, cold: true}
	kind := []string{"image", "version", "default"}[rng.IntN(3)]
	switch kind {
	case "image":
		body["image"], body["vcpus"], body["mem_mib"] = "base", 1, 1024
	case "version":
		body["environment"], b.env = c.env.ID, c.env.ID
	case "default":
		body["vcpus"], body["mem_mib"] = 1, 1024
	}
	st := step{op: "make (" + kind + ")", box: name, run: c.post("/v1/boxes", body)}
	st.begin = func() { b.touched = time.Now(); c.boxes[name] = b; delete(c.gone, name) }
	st.done = func() { b.made, b.touched, b.up = time.Now(), time.Now(), true }
	if op == "brief" {
		// Deleted before it was ever saved, with a command running in it, which
		// must end with the box.
		st.op, b.leaving = "make, use and delete ("+kind+")", true
		create := st.run
		st.run = func() error {
			if err := create(); err != nil {
				return err
			}
			using := goDo(func() error { _, err := sh(name, "echo in; sleep 100"); return err })
			time.Sleep(time.Second)
			if err := c.v1("DELETE", "/v1/boxes/"+name+"?force=true", nil, nil); err != nil {
				return err
			}
			select {
			case <-using:
				return nil
			case <-time.After(20 * time.Second):
				c.mu.Lock()
				defer c.mu.Unlock()
				c.outlived = append(c.outlived, violation{"outlived", errorf("a command in %s still runs 20 seconds after the box was deleted", name)})
				return nil
			}
		}
		st.done = func() { delete(c.boxes, name); c.gone[name] = time.Now() }
	}
	return st
}

func (c *crashes) copy(from, to string) step {
	src := c.boxes[from]
	b := &crashBox{env: src.env, mem: src.mem, egress: src.egress, from: src}
	return step{op: "copy to " + to + " from", box: from, run: c.post("/v1/boxes/"+from+"/fork", map[string]any{"name": to}),
		begin: func() {
			b.fromLow, b.cold, b.held, b.touched, src.touched = src.wrote, src.cold, src.held, time.Now(), time.Now()
			c.boxes[to] = b
			delete(c.gone, to)
		},
		done: func() {
			// Copying a running box saves it.
			src.saved()
			b.made, b.touched, b.up, src.touched = time.Now(), time.Now(), true, time.Now()
		}}
}

func (c *crashes) save(from, to string) step {
	src := c.boxes[from]
	b := &crashBox{env: src.env, mem: src.mem, egress: src.egress, from: src, snapshot: true}
	return step{op: "save as " + to + " box", box: from, run: c.post("/v1/snapshots", map[string]any{"box": from, "name": to}),
		begin: func() {
			b.fromLow, b.cold, b.touched, src.touched = src.wrote, src.cold && !(src.up && src.held), time.Now(), time.Now()
			b.held = !b.cold
			c.boxes[to] = b
		},
		done: func() {
			src.saved()
			b.made, b.touched, src.touched = time.Now(), time.Now(), time.Now()
		}}
}

// saved notes that the box as it was left is now what a wake brings back.
func (b *crashBox) saved() {
	if b.held {
		b.cold = false
	}
}

func (c *crashes) change(rng *rand.Rand, op, name string) step {
	b := c.boxes[name]
	path := "/v1/boxes/" + name
	st := step{op: op, box: name, begin: func() { b.touched = time.Now() }}
	saved := b.saved
	switch op {
	case "wake":
		st.run, st.done = c.post(path+"/wake", nil), func() { b.up = true }
	case "sleep":
		st.run, st.done = c.post(path+"/sleep", nil), func() { saved(); b.up = false }
	case "write":
		c.stamp++
		stamp, blocks := c.stamp, rng.Perm(heldBlocks)[:1+rng.IntN(heldBlocks/2)]
		var i int
		st.op = fmt.Sprintf("write %d to %d blocks of", stamp, len(blocks))
		st.run = func() error { return writeHeld(name, stamp, blocks) }
		st.begin = func() {
			i = len(b.states)
			b.states = append(b.states, b.states[i-1].write(stamp, blocks))
		}
		st.done = func() { b.wrote, b.up, b.held = i, true, true }
	case "resize":
		mem := 1536
		if b.mem[len(b.mem)-1] == mem {
			mem = 1024
		}
		st.op = fmt.Sprintf("resize to %d MiB", mem)
		st.run = c.post(path+"/resize", map[string]any{"mem_mib": mem})
		st.begin = func() { b.touched, b.cold, b.held, b.mem = time.Now(), true, false, append(b.mem, mem) }
		st.done = func() { b.mem, b.up = []int{mem}, false }
	case "archive":
		st.begin = func() { b.touched, b.cold, b.held = time.Now(), true, false }
		st.run = func() error {
			if err := c.v1("POST", path+"/sleep", nil, nil); err != nil {
				return err
			}
			_, err := onHost(c.hostOf(name), "hutchd box archive "+name)
			return err
		}
		st.done = func() { b.up = false }
	case "delete":
		if rng.IntN(2) == 0 {
			st.op, path = "forced delete", path+"?force=true"
		}
		st.run = func() error { return c.v1("DELETE", path, nil, nil) }
		st.begin = func() { b.leaving, b.touched = true, time.Now() }
		st.done = func() { delete(c.boxes, name); c.gone[name] = time.Now() }
	case "forget":
		st.op = "delete snapshot"
		st.run = func() error { return c.v1("DELETE", "/v1/snapshots/"+name, nil, nil) }
		st.begin = func() { b.leaving, b.touched = true, time.Now() }
		st.done = func() { delete(c.boxes, name); c.gone[name] = time.Now() }
	case "network":
		want := netDeny
		if b.egress[len(b.egress)-1] == netDeny {
			want = netOpen
		}
		st.op = "network " + want
		st.run = func() error { return c.v1("PATCH", path+"/network", map[string]any{"egress": want}, nil) }
		st.begin = func() { b.egress, b.touched = append(b.egress, want), time.Now() }
		st.done = func() { b.egress = []string{want} }
	case "hutchd box":
		cmd := []string{"sleep", "wake", "checkpoint"}[rng.IntN(3)]
		limit := 0.05 + 0.8*rng.Float64()
		st.asleep = cmd == "wake"
		st.op = fmt.Sprintf("hutchd box %s, killed after %.2fs,", cmd, limit)
		st.run = func() error {
			_, err := onHost(c.hostOf(name), fmt.Sprintf("timeout --signal=KILL %.2f hutchd box %s %s", limit, cmd, name))
			return err
		}
		st.done = func() {}
	case "move":
		st.run = func() error {
			host := c.hostOf(name)
			for _, w := range c.workers() {
				if !w.Gone && (host == os.Getenv("HUTCH_MACHINE")) != w.Lead {
					return c.v1("POST", path+"/move", map[string]any{"to": w.Name}, nil)
				}
			}
			return errorf("no machine to move it to")
		}
		st.done = func() { saved(); b.touched = time.Now() }
	}
	done := st.done
	st.done = func() { done(); b.touched = time.Now() }
	return st
}

// record changes something that no power cut may undo.
func (c *crashes) record(what string) step {
	c.stamp++
	value := fmt.Sprint(c.stamp)
	if what == "secret" {
		// Hutch never shows what one holds, only which there are.
		file := ".env.crash-" + value
		return step{op: what, box: value, begin: func() {}, done: func() { c.secrets = append(c.secrets, file) },
			run: c.post("/v1/environments/"+c.env.ID+"/secrets/file", map[string]any{"path": file, "text": value})}
	}
	return step{op: what, box: value, begin: func() { c.setting = append(c.setting, value) }, done: func() { c.setting = []string{value} }, run: func() error {
		var now api.Configs
		if err := cleanupV1("GET", "/v1/config", nil, &now); err != nil {
			return err
		}
		text, _, _ := strings.Cut(now.User.Content, "# crash ")
		return cleanupV1("PUT", "/v1/config", api.ConfigPutParams{Name: "user", BaseVersion: now.User.Version, Content: strings.TrimSpace(text) + "\n# crash " + value + "\n"}, nil)
	}}
}

func (c *crashes) publish() step {
	n := 0
	return step{op: "publish", begin: func() {}, run: func() error {
		if _, err := c.cli("template", "build", "--env", c.env.Slug); err != nil {
			return err
		}
		if err := c.v1("POST", "/v1/environments/"+c.env.ID+"/template-publish", map[string]any{}, nil); err != nil {
			return err
		}
		var err error
		n, err = c.newestVersion(c.env.ID)
		return err
	}, done: func() { c.versions[n] = time.Now() }}
}

// environment deletes one of its own while a build or a box is made in it. check
// finds what's left (finishDelete).
func (c *crashes) environment(rng *rand.Rand) step {
	c.stamp++
	e := &testEnv{s: c.suite, Slug: fmt.Sprintf("busy%d-%s", c.stamp, c.nonce)}
	busy := time.Duration(rng.IntN(9000)) * time.Millisecond
	kind := []string{"build", "publish", "doctor"}[rng.IntN(3)]
	return step{op: "delete an environment", box: fmt.Sprintf("%s, %s into a %s", e.Slug, busy, kind), begin: func() {}, run: func() error {
		var created struct {
			Environment api.Environment `json:"environment"`
		}
		if err := c.v1("POST", "/v1/environments", map[string]any{"slug": e.Slug, "recipe": map[string]string{"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n"}}, &created); err != nil {
			return err
		}
		e.ID = created.Environment.ID
		// Lost with the power, it would leave nothing to look at.
		if _, err := onHost(c.hosts()[0], "sync"); err != nil {
			return err
		}
		c.mu.Lock()
		c.leaving = append(c.leaving, e)
		c.mu.Unlock()
		working := c.work(e, kind)
		time.Sleep(busy)
		err := c.v1("DELETE", "/v1/environments/"+e.ID+"?force=true", nil, nil)
		<-working
		return err
	}, done: func() {}}
}

func (c *crashes) workers() []api.Worker {
	var out []api.Worker
	if err := cleanupV1("GET", "/v1/workers", nil, &out); err != nil {
		return nil
	}
	return out
}

func (c *crashes) hostOf(name string) string {
	hosts := c.hosts()
	if len(hosts) > 1 {
		if _, err := onHost(hosts[1], "test -d "+boxesDir+name); err == nil {
			return hosts[1]
		}
	}
	return hosts[0]
}
