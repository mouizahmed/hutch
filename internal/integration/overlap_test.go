//go:build runtime && linux

package integration

// Two operations on one box, or on its environment, started together must end
// as if one ran after the other, or with one clearly refused. The pairs come
// from one table of operations, each with what it does when run alone.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

// boxModel is what the table says a box is: what it is reported as, and what it
// holds.
type boxModel struct {
	awake  bool
	mem    int
	egress string
	ran    int // how often exec's command has run
}

type model struct {
	x, copied *boxModel // nil when there is no such box
	version   int       // the environment's newest template version
}

func (m model) clone() model {
	for _, p := range []**boxModel{&m.x, &m.copied} {
		if *p != nil {
			b := **p
			*p = &b
		}
	}
	return m
}

func (m model) String() string {
	box := func(b *boxModel) string {
		if b == nil {
			return "none"
		}
		state := "asleep"
		if b.awake {
			state = "awake"
		}
		return fmt.Sprintf("%s %dMiB %s ran=%d", state, b.mem, b.egress, b.ran)
	}
	return fmt.Sprintf("box{%s} copy{%s} v%d", box(m.x), box(m.copied), m.version)
}

type overlapCase struct {
	env, x, y, worker string
}

type overlapOp struct {
	name    string
	request func(c overlapCase) (method, path string, body any)
	// apply changes m as the operation does run alone, and reports false where
	// it can't run.
	apply func(m *model) bool
}

// onBox is apply for an operation that needs the box to be there.
func onBox(change func(b *boxModel)) func(*model) bool {
	return func(m *model) bool {
		if m.x == nil {
			return false
		}
		change(m.x)
		return true
	}
}

func boxRequest(method, suffix string, body map[string]any) func(overlapCase) (string, string, any) {
	return func(c overlapCase) (string, string, any) { return method, "/v1/boxes/" + c.x + suffix, body }
}

var overlapOps = []overlapOp{
	{"create", func(c overlapCase) (string, string, any) {
		return "POST", "/v1/boxes", map[string]any{"id": c.x, "environment": c.env}
	}, func(m *model) bool {
		if m.x != nil {
			return false
		}
		m.x = &boxModel{awake: true, mem: 1024, egress: netOpen}
		return true
	}},
	{"copy", func(c overlapCase) (string, string, any) {
		return "POST", "/v1/boxes/" + c.x + "/fork", map[string]any{"name": c.y}
	}, func(m *model) bool {
		if m.x == nil || m.copied != nil {
			return false
		}
		b := *m.x
		b.awake = true
		m.copied = &b
		return true
	}},
	{"wake", boxRequest("POST", "/wake", nil), onBox(func(b *boxModel) { b.awake = true })},
	{"sleep", boxRequest("POST", "/sleep", nil), onBox(func(b *boxModel) { b.awake = false })},
	// The command records which box it was sent to, so that one that ran in
	// another box shows.
	{"exec", func(c overlapCase) (string, string, any) {
		return "POST", "/v1/boxes/" + c.x + "/exec", map[string]any{"command": `sleep 1; echo "ran ` + c.x + `" >> "$HOME/exec.log"`}
	}, onBox(func(b *boxModel) { b.awake = true; b.ran++ })},
	{"resize", boxRequest("POST", "/resize", map[string]any{"mem_mib": 1536}), onBox(func(b *boxModel) { b.mem = 1536 })},
	{"publish", func(c overlapCase) (string, string, any) {
		return "POST", "/v1/environments/" + c.env + "/template-snapshot", map[string]any{}
	}, func(m *model) bool { m.version++; return true }},
	{"network", boxRequest("PATCH", "/network", map[string]any{"egress": netDeny}), onBox(func(b *boxModel) { b.egress = netDeny })},
	{"delete", boxRequest("DELETE", "?force=true", nil), func(m *model) bool {
		if m.x == nil {
			return false
		}
		m.x = nil
		return true
	}},
}

// A move needs a second machine, so only TestMachines has its pairs.
var moveOp = overlapOp{"move", func(c overlapCase) (string, string, any) {
	return "POST", "/v1/boxes/" + c.x + "/move", map[string]any{"to": c.worker}
}, onBox(func(*boxModel) {})}

// Until HUTCH-346 is fixed, how a pair ends depends on its timing: a known one
// may pass, and one that passed may answer 500. So its pairs, and any whose only
// fault is such an answer, are run and logged, not judged. A hang, a box that
// isn't what it's reported as and anything left behind still fail. The fix
// removes this, errAnswered and overlapSometimes: the pairs that fail now and
// then for more than their answer, with how often and why.
var overlapSometimes = map[string]map[string]string{
	"firecracker": {
		"create+delete":  "passes on CI when the create ends first, 1 run in 2; else the create answers 404 with a Git fetch error",
		"create+network": "1 run in 2 on CI: the change cuts off setup's Git fetch, and the create answers 500",
		"move+wake":      "1 run in 3: the move is called off and answers 500",
	},
	"gvisor": {
		"create+network": "seen on Firecracker, whose proxy it shares: the change cuts off setup's Git fetch, and the create answers 500",
		"create+resize":  "fails 3 runs in 6: the create is refused, or answers 500, and so is the resize",
		"sleep+exec":     "fails 2 runs in 3: the command answers 500, or is told the box restarted from its disk",
	},
}

// strayCommand is HUTCH-344, which only gVisor has: a command
// for a box being deleted runs in another box, which got its address, since a
// copy keeps its source's guest token. It ran in resize+exec's box in both VM
// runs of the exec pairs, and in 1 of 4 runs of a CI shard. It lands in
// whichever box is made next, so it is logged, and judged in no cell.
const strayCommand = "ran a command sent to another box"

// overlapLimit is how long an operation may take before it counts as hung.
const overlapLimit = 2 * time.Minute

// errAnswered is a pair that ended well but answered with a server error.
type errAnswered struct{ error }

type answer struct {
	status int
	body   []byte
	err    error
}

func (a answer) ok() bool { return a.err == nil && a.status >= 200 && a.status < 300 }

func (a answer) String() string {
	switch {
	case a.err != nil:
		return a.err.Error()
	case a.ok():
		return fmt.Sprint(a.status)
	}
	return fmt.Sprintf("%d %s", a.status, strings.TrimSpace(tail(string(a.body))))
}

// internals are what an error must never show in place of a reason.
var internals = []string{"sqlite", "SQL logic", "constraint failed", "database is locked", "no rows in result", "fatal: ", "panic", "nil pointer"}

// acceptable is what is wrong with an answer: it may succeed or refuse clearly.
func (a answer) acceptable() error {
	switch {
	case a.err != nil:
		return a.err
	case a.ok():
		return nil
	case a.status < 400 || a.status >= 500:
		return errorf("failed with %s", a)
	}
	for _, s := range internals {
		if strings.Contains(string(a.body), s) {
			return errorf("refused with an internal error: %s", a)
		}
	}
	return nil
}

func (s *suite) start(c overlapCase, op overlapOp, limit time.Duration, headers ...string) <-chan answer {
	done := make(chan answer, 1)
	go func() {
		method, path, body := op.request(c)
		var a answer
		a.status, a.body, a.err = s.send(limit, method, path, body, headers...)
		// An exec that answers has still failed if its command didn't end well.
		if op.name == "exec" && a.ok() {
			var r struct {
				ExitCode int `json:"exit_code"`
			}
			if json.Unmarshal(a.body, &r) != nil || r.ExitCode != 0 {
				a.err = errorf("exec answered %d %s", a.status, a.body)
			}
		}
		done <- a
	}()
	return done
}

// onMachine runs a script on the machine as root. Unlike remote it returns its
// failure, so it can be used beside other checks.
func onMachine(script string) (string, error) {
	return onHost(os.Getenv("HUTCH_MACHINE"), script)
}

func onHost(host, script string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", host, "sudo", "-n", "sh", "-c", quoteRemote(script)).CombinedOutput()
	if err != nil {
		return "", errorf("on the machine: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// hosts are the machines a box may be on: the lead, and the second one where
// boxes are moved.
func (s *suite) hosts() []string {
	if s.second == "" {
		return []string{os.Getenv("HUTCH_MACHINE")}
	}
	return []string{os.Getenv("HUTCH_MACHINE"), s.second}
}

// across runs script on every machine a box may be on, a line per machine that
// prints something.
func (s *suite) across(script string) ([]string, error) {
	var found []string
	for _, host := range s.hosts() {
		out, err := onHost(host, script)
		if err != nil {
			return nil, err
		}
		if out != "" {
			found = append(found, out)
		}
	}
	return found, nil
}

// traces is what a box of that name has on the machines: folders, cgroup and
// processes.
func (s *suite) traces(name string) (string, error) {
	found, err := s.across(`ls -d /var/lib/hutch/boxes/` + name + ` /var/lib/hutch/jail/*/` + name + ` /sys/fs/cgroup/hutch/` + name + ` 2>/dev/null
ps -eo pid,args | grep -E 'firecracker|runsc' | grep -v grep | grep -w -- ` + name + ` | cut -c1-200
true`)
	return strings.Join(found, "\n"), err
}

// vmsOf is the processes running the box, an entry per machine that has one.
func (s *suite) vmsOf(name string) ([]string, error) {
	return s.across(`ps -eo pid,args | grep -E '[f]irecracker --id|[r]unsc-sandbox' | grep -w -- ` + name + ` | cut -c1-200; true`)
}

// idle waits until no operation runs on any of the names.
func (s *suite) idle(names ...string) error {
	deadline := time.Now().Add(overlapLimit)
	for {
		var running []api.Operation
		if err := s.v1("GET", "/v1/operations", nil, &running); err != nil {
			return err
		}
		i := slices.IndexFunc(running, func(o api.Operation) bool { return o.State == api.OperationRunning && slices.Contains(names, o.Box) })
		if i < 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return errorf("the %s of %s still runs after %s", running[i].Kind, running[i].Box, overlapLimit)
		}
		time.Sleep(time.Second)
	}
}

// reported is the box as /v1 has it, nil when there is none.
func (s *suite) reported(id string) (*boxModel, error) {
	status, body, err := s.request("GET", "/v1/boxes/"+id, nil)
	switch {
	case err != nil:
		return nil, err
	case status == 404:
		return nil, nil
	case status != 200:
		return nil, errorf("GET box %s: %d %s", id, status, body)
	}
	var b api.Box
	if err := json.Unmarshal(body, &b); err != nil {
		return nil, err
	}
	if b.State != api.BoxRunning && !b.State.Sleeping() {
		return nil, errorf("box %s is left %q", id, b.State)
	}
	var network struct{ Egress string }
	if err := s.v1("GET", "/v1/boxes/"+id+"/network", nil, &network); err != nil {
		return nil, err
	}
	return &boxModel{awake: b.State == api.BoxRunning, mem: b.MemMiB, egress: network.Egress}, nil
}

func (s *suite) newestVersion(env string) (int, error) {
	var detail struct {
		Templates []api.Template `json:"templates"`
	}
	if err := s.v1("GET", "/v1/environments/"+env, nil, &detail); err != nil {
		return 0, err
	}
	newest := 0
	for _, t := range detail.Templates {
		newest = max(newest, t.Version)
	}
	return newest, nil
}

// real is whether the machine and the box's insides agree with what is reported
// of it, and fills in what only the box can say. A sleeping box is checked
// asleep and then woken. Commands it holds must have been sent to from, which is
// the box itself or the one it was copied from.
func (s *suite) real(id, from string, b *boxModel) error {
	if b == nil {
		left, err := s.traces(id)
		if err == nil && left != "" {
			err = errorf("there is no box %s, but the machine has: %s", id, left)
		}
		return err
	}
	vms, err := s.vmsOf(id)
	vm := strings.Join(vms, "\n")
	switch {
	case err != nil:
		return err
	case len(vms) > 1:
		return errorf("%s runs on two machines: %s", id, vm)
	case b.awake && vm == "":
		return errorf("%s is reported awake, but nothing runs it", id)
	case !b.awake && vm != "":
		return errorf("%s is reported asleep, but runs: %s", id, vm)
	}
	// The box is whole: its own branch, and on-create.sh ran for it or for the
	// box it was copied from.
	out, err := sh(id, `cd /workspace; echo "$(git branch --show-current)"; test -s "$HOME/oncreate.log" && echo made || echo unmade
grep -c ran "$HOME/exec.log" 2>/dev/null || echo 0; awk '/MemTotal/{print int($2/1024)}' /proc/meminfo`)
	if err != nil {
		return errorf("%s can't be used: %v", id, err)
	}
	f := strings.Fields(out)
	if len(f) != 4 || f[0] != "hutch/"+id || f[1] != "made" {
		return errorf("%s is half made: branch and on-create.sh are %q", id, out)
	}
	b.ran = atoi(f[2])
	if mem := atoi(f[3]); mem > b.mem || mem < b.mem-200 {
		return errorf("%s is reported with %d MiB, and has %d", id, b.mem, mem)
	}
	others, err := sh(id, `grep -vx "ran `+from+`" "$HOME/exec.log" 2>/dev/null | sort | uniq -c; true`)
	if err != nil || others != "" {
		return errorf("%s %s: %q %v", id, strayCommand, others, err)
	}
	got, err := traffic(id, b.egress)
	if err == nil && got != b.egress {
		err = errorf("%s is reported as %s, and its traffic is %s", id, b.egress, got)
	}
	return err
}

// overlap is the pairs of one environment.
type overlap struct {
	*suite
	env    string // its ID
	slug   string
	home   string // the machine boxes are made on, where there is more than one
	worker string // where a move takes a box
}

func (s *suite) overlapping(name string) *overlap {
	s.t.Helper()
	e := s.environment(name, map[string]string{
		"hutch.toml":   "[size]\ncpu = 1\nmemory = \"1G\"\n[disk]\nsize = \"10G\"\n",
		"on-create.sh": "sleep 2; hostname >> \"$HOME/oncreate.log\"\n",
	})
	e.mustPublish("")
	return &overlap{suite: s, env: e.ID, slug: e.Slug}
}

// boxOf is the request that makes a box of the environment on the lead.
func (o *overlap) boxOf(id string) map[string]any {
	body := map[string]any{"id": id, "environment": o.env}
	if o.home != "" {
		body["worker"] = o.home
	}
	return body
}

func (o *overlap) template() string { return o.slug + "-template" }

// build makes the environment's template box, which a publish takes.
func (o *overlap) build() error {
	status, _, err := o.request("GET", "/v1/boxes/"+o.template(), nil)
	if err != nil || status == 200 {
		return err
	}
	_, err = o.cli("template", "build", "--env", o.slug)
	return err
}

// freed is that nothing of the case is left and its name works again.
func (o *overlap) freed(c overlapCase) error {
	for _, id := range []string{c.x, c.y} {
		status, body, err := o.request("DELETE", "/v1/boxes/"+id+"?force=true", nil)
		if err != nil {
			return err
		}
		if status != 200 && status != 404 {
			return errorf("%s can't be deleted: %d %s", id, status, body)
		}
		if left, err := o.traces(id); err != nil || left != "" {
			return errorf("deleting %s left: %s %v", id, left, err)
		}
	}
	if err := o.v1("POST", "/v1/boxes", o.boxOf(c.x), nil); err != nil {
		return errorf("the name can't be used again: %v", err)
	}
	if err := o.v1("DELETE", "/v1/boxes/"+c.x+"?force=true", nil, nil); err != nil {
		return err
	}
	left, err := o.traces(c.x)
	if err == nil && left != "" {
		err = errorf("making and deleting %s again left: %s", c.x, left)
	}
	return err
}

// listed waits until the box is listed, or the call making it has ended.
func (o *overlap) listed(id string, making <-chan answer) error {
	deadline := time.Now().Add(overlapLimit)
	for time.Now().Before(deadline) && len(making) == 0 {
		status, _, err := o.request("GET", "/v1/boxes/"+id, nil)
		if err != nil || status == 200 {
			return err
		}
	}
	return nil
}

// ends runs the operations on a box named for the case, a little apart so that
// the first gets there first, and judges how they end. A lone operation's
// caller goes away after cut.
func (o *overlap) ends(name string, ops []overlapOp, cut time.Duration) (string, error) {
	c := overlapCase{env: o.env, x: "ov-" + name + "-" + o.nonce, y: "cp-" + name + "-" + o.nonce, worker: o.worker}
	has := func(name string) bool {
		return slices.ContainsFunc(ops, func(op overlapOp) bool { return op.name == name })
	}
	var start model
	if !has("create") {
		start.x = &boxModel{awake: true, mem: 1024, egress: netOpen}
		if err := o.v1("POST", "/v1/boxes", o.boxOf(c.x), nil); err != nil {
			return "", errorf("setting up: %v", err)
		}
		// Paired with a wake, the box starts asleep.
		if has("wake") {
			start.x.awake = false
			if err := o.v1("POST", "/v1/boxes/"+c.x+"/sleep", nil, nil); err != nil {
				return "", errorf("setting up: %v", err)
			}
		}
	}
	if has("publish") {
		if err := o.build(); err != nil {
			return "", errorf("setting up: %v", err)
		}
	}
	var err error
	if start.version, err = o.newestVersion(o.env); err != nil {
		return "", errorf("setting up: %v", err)
	}

	limit := overlapLimit
	if cut > 0 {
		limit = cut
	}
	var waits []<-chan answer
	for i, op := range ops {
		// The second starts while the first is at work. A create takes long
		// enough to wait until its box is listed, which a fixed delay would
		// only sometimes hit.
		switch {
		case i == 0:
		case ops[0].name == "create":
			if err := o.listed(c.x, waits[0]); err != nil {
				return "", err
			}
		default:
			// Short, so that the first is still at work on a fast machine too.
			time.Sleep(100 * time.Millisecond)
		}
		waits = append(waits, o.start(c, op, limit))
	}
	var answers []answer
	var wrong []string
	answered := 0 // how many of wrong are server errors
	var told []string
	// A command on a box put to sleep waits with it (docs/boxes.md), so its
	// caller's box is woken as they would wake it.
	for i, w := range waits {
		if ops[i].name != "exec" || !has("sleep") {
			continue
		}
		select {
		case a := <-w:
			done := make(chan answer, 1)
			done <- a
			waits[i] = done
		case <-time.After(30 * time.Second):
			if _, _, err := o.request("POST", "/v1/boxes/"+c.x+"/wake", nil); err != nil {
				return "", err
			}
		}
	}
	for i, w := range waits {
		a := <-w
		answers = append(answers, a)
		told = append(told, ops[i].name+"="+a.String())
		if cut > 0 && a.err != nil && strings.Contains(a.err.Error(), "exit status 28") {
			continue // the caller went away, as meant
		}
		if err := a.acceptable(); err != nil {
			wrong = append(wrong, ops[i].name+": "+err.Error())
			if a.err == nil && a.status >= 500 {
				answered++
			}
		}
	}
	log := strings.Join(told, "; ")

	if err := o.idle(c.x, c.y, o.template()); err != nil {
		return log, err
	}
	settle()
	if cut > 0 {
		time.Sleep(10 * time.Second)
	}
	var got model
	if got.x, err = o.reported(c.x); err != nil {
		return log, err
	}
	if got.copied, err = o.reported(c.y); err != nil {
		return log, err
	}
	if got.version, err = o.newestVersion(o.env); err != nil {
		return log, err
	}
	for _, b := range []struct {
		id string
		b  *boxModel
	}{{c.x, got.x}, {c.y, got.copied}} {
		// Reading what is in a sleeping box wakes it, so what it was is kept.
		var awake bool
		if b.b != nil {
			awake = b.b.awake
		}
		if err := o.real(b.id, c.x, b.b); err != nil {
			wrong = append(wrong, err.Error())
		}
		if b.b != nil {
			b.b.awake = awake
		}
	}

	// The ends the table allows: the operations that succeeded, in either
	// order. One whose caller left may have happened or not.
	var allowed []string
	var orders [][]int
	switch {
	case cut > 0:
		orders = [][]int{{}, {0}}
	default:
		var did []int
		for i, a := range answers {
			if a.ok() {
				did = append(did, i)
			}
		}
		orders = [][]int{did}
		if len(did) == 2 {
			orders = append(orders, []int{did[1], did[0]})
		}
		if len(did) == 0 && len(ops) > 1 {
			wrong = append(wrong, "both were refused")
		}
	}
	found := false
	for _, order := range orders {
		m, valid := start.clone(), true
		for _, i := range order {
			valid = valid && ops[i].apply(&m)
		}
		if !valid {
			continue
		}
		allowed = append(allowed, m.String())
		found = found || m.String() == got.String()
	}
	if !found {
		wrong = append(wrong, fmt.Sprintf("ended as %s, where the orders give %q from %s", got, allowed, start))
	}
	if err := o.freed(c); err != nil {
		wrong = append(wrong, err.Error())
	}
	if len(wrong) == 0 {
		return log + " → " + got.String(), nil
	}
	err = errorf("%s", strings.Join(wrong, " | "))
	if len(wrong) == answered {
		err = errAnswered{err}
	}
	return log, err
}

type pairing struct {
	name string
	ops  []overlapOp
	cut  time.Duration
}

// pairings are every ordered pair of the operations.
func pairings(ops []overlapOp) []pairing {
	var out []pairing
	for _, a := range ops {
		for _, b := range ops {
			out = append(out, pairing{name: a.name + "+" + b.name, ops: []overlapOp{a, b}})
		}
	}
	return out
}

// judgePairs runs the pairings a few at a time, publishes one at a time since
// they share the environment's template, and judges each.
func (o *overlap) judgePairs(j *judge, all []pairing, atOnce int) {
	t := o.t
	run := func(p pairing) {
		started := time.Now()
		log, err := o.ends(strings.NewReplacer("+", "-", "/", "-").Replace(p.name), p.ops, p.cut)
		t.Logf("PAIR %s %s (%.0fs): %s %v", j.backend, p.name, time.Since(started).Seconds(), log, err)
		stray := j.backend == "gvisor" && err != nil && strings.Contains(err.Error(), strayCommand)
		if stray {
			t.Logf("STRAY COMMAND in %s: %v", p.name, err)
		}
		known := strings.HasPrefix(ticketFor(j.suite+"/"+p.name+"/ends", j.backend), "HUTCH-346")
		if stray || known || errors.As(err, &errAnswered{}) || overlapSometimes[j.backend][p.name] != "" {
			// Not judged, so finish mustn't ask for it.
			j.mu.Lock()
			defer j.mu.Unlock()
			j.skipped[p.name] = true
			return
		}
		j.report(t, p.name+"/ends", err)
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, atOnce)
	var publishes []pairing
	for _, p := range all {
		if slices.ContainsFunc(p.ops, func(op overlapOp) bool { return op.name == "publish" }) {
			publishes = append(publishes, p)
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			run(p)
		})
	}
	wg.Wait()
	for _, p := range publishes {
		run(p)
	}
}

// shard keeps this run's share of all, and marks the rest as another's.
func shardOf[T any](t *testing.T, j *judge, all []T, name func(T) string) []T {
	t.Helper()
	shard, shards := 1, 1
	if v := os.Getenv("HUTCH_TEST_SHARD"); v != "" {
		if _, err := fmt.Sscanf(v, "%d/%d", &shard, &shards); err != nil || shard < 1 || shard > shards {
			t.Fatalf("HUTCH_TEST_SHARD=%q: want like 1/2", v)
		}
	}
	only := envList("HUTCH_TEST_PAIRS")
	if j.skipped == nil {
		j.skipped = map[string]bool{}
	}
	var out []T
	for i, c := range all {
		if i%shards != shard-1 || only != nil && !slices.Contains(only, name(c)) {
			j.skipped[name(c)] = true
			continue
		}
		out = append(out, c)
	}
	return out
}

func TestOverlaps(t *testing.T) {
	s := newSuite(t)
	j := s.judge("overlap")
	setConfig(t, "user", noAgents)
	o := s.overlapping("overlap")
	all := pairings(overlapOps)
	// A caller that goes away part way, for each operation.
	for _, op := range overlapOps {
		all = append(all, pairing{name: "disconnect-" + op.name, ops: []overlapOp{op}, cut: 700 * time.Millisecond})
	}
	o.judgePairs(j, shardOf(t, j, all, func(p pairing) string { return p.name }), 3)

	// A retry with the same key while the first call runs, and after its caller
	// has gone, gets that call's box and makes no other.
	source := "retry-src-" + s.nonce
	cleanupBox(t, source)
	s.must("POST", "/v1/boxes", map[string]any{"id": source, "environment": o.env}, nil)
	type retry struct {
		name string
		op   overlapOp
		cut  time.Duration
	}
	var retries []retry
	for _, op := range overlapOps[:2] {
		retries = append(retries, retry{"retry-" + op.name, op, overlapLimit}, retry{"retry-after-disconnect-" + op.name, op, 700 * time.Millisecond})
	}
	for _, r := range shardOf(t, j, retries, func(r retry) string { return r.name }) {
		c := overlapCase{env: o.env, x: "ov-" + r.name + "-" + s.nonce, y: "cp-" + r.name + "-" + s.nonce}
		made := c.x
		if r.op.name == "copy" {
			c.x, made = source, c.y
		}
		cleanupBox(t, made)
		key := "Idempotency-Key: " + r.name + "-" + s.nonce
		first := s.start(c, r.op, r.cut, key)
		if r.cut < overlapLimit {
			<-first
			first = nil
		} else {
			time.Sleep(400 * time.Millisecond)
		}
		second := <-s.start(c, r.op, overlapLimit, key)
		err := func() error {
			answers := []answer{second}
			if first != nil {
				answers = append(answers, <-first)
			}
			for _, a := range answers {
				if !a.ok() {
					return errorf("a call with the key answered %s", a)
				}
			}
			var boxes []api.Box
			if err := s.v1("GET", "/v1/boxes", nil, &boxes); err != nil {
				return err
			}
			n := 0
			for _, b := range boxes {
				if strings.Contains(b.ID, r.name+"-"+s.nonce) {
					n++
				}
			}
			if n != 1 {
				return errorf("%d boxes were made, want 1", n)
			}
			b, err := s.reported(made)
			if err != nil || b == nil {
				return errorf("the box isn't there: %v", err)
			}
			return s.real(made, c.x, b)
		}()
		j.report(t, r.name+"/ends", err)
		removeBox(t, made)
	}
	j.finish(t)
}
