//go:build runtime && linux

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/worker"
)

// settleLimit is how long a machine has after a cut to be as its records say.
const settleLimit = time.Minute

// check reads everything back after a cut and returns what is wrong. What a
// listed bug left is cleared away, so that the test can go on.
func (c *crashes) check(cut, victim string) []violation {
	c.mu.Lock()
	cutAt := c.cutAt
	c.cutAt = time.Time{}
	c.mu.Unlock()
	power := cut == "power"
	for _, host := range c.hosts() {
		if _, err := onHost(host, "rm -f "+slowDir+"/*"); err != nil {
			return []violation{{"start", err}}
		}
	}
	if err := c.online(); err != nil {
		return []violation{{"start", err}}
	}
	// lately is whether a change may have been lost with the power.
	lately := func(at time.Time) bool { return power && cutAt.Sub(at) < powerLoss && at.After(c.synced) }
	c.forgotten = func(name string) bool {
		b := c.boxes[name]
		return power && (b != nil && (b.made.IsZero() || lately(b.made)) || strings.HasPrefix(name, c.env.Slug+"-"))
	}
	for _, b := range c.boxes {
		if b.from != nil {
			b.states = slices.Clone(b.from.states[b.fromLow:])
			b.from = nil
		}
	}

	var found []violation
	for _, e := range c.leaving {
		if err := c.finishDelete(e, false); err != nil {
			found = append(found, violation{"environment", errorf("deleting %s: %v", e.Slug, err)})
		}
	}
	c.leaving = nil
	again := false // something was repaired, which the next cut must not undo
	forget := func(name string) {
		delete(c.boxes, name)
		delete(c.gone, name)
	}
	boxes, machines, err := c.settled()
	if err != nil {
		return append(found, violation{"strays", err})
	}
	for i, m := range machines {
		for _, l := range m.leftovers() {
			found = append(found, violation{l.cell, errorf("%s", l.what)})
			if _, err := onHost(c.hosts()[i], l.fix); err != nil {
				return append(found, violation{"start", err})
			}
		}
	}
	for name, host := range c.unlisted(boxes, machines) {
		found = append(found, violation{"power/reused-name", errorf("%s is on its machine, and the lead takes it for the box removed before", name)})
		if _, err := onHost(host, "hutchd box rm "+name); err != nil {
			return append(found, violation{"delete", err})
		}
	}
	if err := c.inBucket(&found, machines); err != nil {
		return append(found, violation{"start", err})
	}
	listed := map[string]api.Box{}
	for _, b := range boxes {
		listed[b.ID] = b
	}

	var detail struct {
		Templates []api.Template `json:"templates"`
	}
	if err := c.v1("GET", "/v1/environments/"+c.env.ID, nil, &detail); err != nil {
		return append(found, violation{"records", err})
	}
	versions := map[string]bool{}
	newest := 0
	for _, v := range detail.Templates {
		versions[v.Box] = true
		newest = max(newest, v.Version)
		if _, ok := listed[v.Box]; !ok {
			found = append(found, violation{"version-left", errorf("version %d has no box %s", v.Version, v.Box)})
			c.removeVersion(&found, v.Version)
			again = true
		}
	}
	for n, at := range c.versions {
		if n > newest && !lately(at) {
			found = append(found, violation{"missing", errorf("version %d was answered as published, and the newest is %d", n, newest)})
		}
		if n > newest {
			delete(c.versions, n)
		}
	}
	template := c.env.Slug + "-template"
	if listed[template].State == api.BoxFailed {
		if _, err := c.cli("template", "build", "--env", c.env.Slug); err != nil {
			found = append(found, violation{"template-failed", errorf("%s is failed, and a build doesn't replace it: %v", template, err)})
			c.clear(&found, template)
		}
	}
	for id, b := range listed {
		if b.Kind == api.BoxDefault || b.Kind == api.BoxVersion && versions[id] || id == template {
			continue
		}
		if strings.HasPrefix(id, c.env.Slug+"-v") {
			found = append(found, violation{"kill/publish-left", errorf("box %s was left, and there is no such version", id)})
			c.clear(&found, id)
			continue
		}
		known := c.boxes[id]
		old, returned := id, false
		if i := strings.Index(id, "-returned"); i > 0 {
			old, returned = id[:i], true
		}
		_, deleted := c.gone[old]
		switch {
		case known != nil && b.Creating != "":
			found = append(found, violation{"records", errorf("%s is still being created (%s), by nobody", id, b.Creating)})
		case known != nil:
		case returned && c.forgotten(old):
			found = append(found, violation{"power/reused-name", errorf("%s was kept for the box %s that was removed before", id, old)})
			c.clear(&found, id)
		case deleted:
			found = append(found, violation{"came-back", errorf("%s was answered as deleted, and is there as %s, %s", old, id, b.State)})
		default:
			found = append(found, violation{"records", errorf("there is a box %s nobody made", id)})
		}
	}

	var mu sync.Mutex
	wrong := map[string]*violation{}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 3)
	var missing []string
	for _, name := range c.names(func(*crashBox) bool { return true }) {
		b, box := c.boxes[name], listed[name]
		if box.ID == "" {
			if !b.leaving && !b.made.IsZero() && !c.forgotten(name) {
				found = append(found, violation{"missing", errorf("%s was answered as made, and isn't there", name)})
			}
			missing = append(missing, name)
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if v := c.readBack(name, b, box, machines, cutAt, power, name == victim); v != nil {
				mu.Lock()
				defer mu.Unlock()
				wrong[name] = v
			}
		})
	}
	wg.Wait()
	for _, name := range missing {
		forget(name)
	}
	for name, v := range wrong {
		if v.err != nil {
			found = append(found, *v)
			// It ends the test, which keeps the box as it is.
			if ticketFor("random/"+v.cell, c.j.backend) == "" {
				continue
			}
		}
		c.clear(&found, name)
		forget(name)
	}
	if err := c.kept(); err != nil {
		found = append(found, violation{"secret", err})
	}
	if again {
		c.sync()
	}
	return found
}

// readBack compares one box with what is known of it. It returns nil for one
// that is right; for one that is to be removed, what is wrong with it, if
// anything is.
func (c *crashes) readBack(name string, b *crashBox, box api.Box, machines []*found, cutAt time.Time, power, killed bool) *violation {
	if b.snapshot {
		return c.readSnapshot(name, b)
	}
	on := slices.IndexFunc(machines, func(m *found) bool { return m.Boxes[name].Record != nil })
	unplugged := power && on >= 0 && c.hosts()[on] == c.cutOn
	died := unplugged || killed
	// Every write was synced before it was answered, so the disk has it, however the
	// VM ended. Its memory comes back only if it slept, its save on disk.
	slept := !killed && !b.up && b.touched.Before(c.settledAt)
	coldToo := b.cold || died && !slept
	wrong := func(cell, format string, args ...any) *violation {
		return &violation{cell, errorf("%s: %s", name, fmt.Sprintf(format, args...))}
	}
	if box.State == api.BoxFailed {
		if r := machines[max(on, 0)].Boxes[name].Record; r != nil && r.Problem != "" {
			return wrong("records", "%s", r.Problem)
		}
		if b.made.IsZero() {
			return &violation{}
		}
		return wrong("contents", "it's recorded as failed, with its state %d written", b.wrote)
	}
	newBox := c.forgotten(name) || c.wentBack
	// One whose create was never answered may not have its size yet.
	if !slices.Contains(b.mem, box.MemMiB) && !(newBox && b.made.IsZero()) {
		return wrong("records", "it has %d MiB, not one of %v", box.MemMiB, b.mem)
	}
	if box.Environment != b.env && !newBox {
		return wrong("records", "it's of the environment %q, not %q", box.Environment, b.env)
	}
	var network struct{ Egress string }
	if err := c.v1("GET", "/v1/boxes/"+name+"/network", nil, &network); err != nil {
		return wrong("records", "%v", err)
	}
	if !slices.Contains(b.egress, network.Egress) && !newBox {
		return &violation{"network", errorf("%s: its policy is %s, not one of %v", name, network.Egress, b.egress)}
	}
	got, cold, err := readHeld(name)
	if err != nil {
		return wrong("unusable", "%v", err)
	}
	if !got.fits(b.states[b.wrote:], cold) {
		return wrong("contents", "it holds %s (cold: %v), not one of its states from %d on: %v", got, cold, b.wrote, b.states[b.wrote:])
	}
	if cold && !coldToo {
		return wrong("memory", "its processes are gone, though it slept or its VM lived on")
	}
	if c.wentBack && box.UID == "" {
		return &violation{} // never uploaded: it has its files, and no place in the bucket
	}
	// Its machine's word for the policy, now that it runs.
	for _, m := range machines {
		if r := m.Boxes[name].Record; r != nil && string(r.Egress) != network.Egress && !(r.Egress == "" && network.Egress == netOpen) {
			return &violation{"network", errorf("%s: the lead has its policy as %s, and its machine as %s", name, network.Egress, r.Egress)}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	defer func() { b.touched = time.Now() }() // reading it woke it
	c.say("%s holds %s", name, map[bool]string{true: "what it did, without its memory", false: "what it did"}[cold])
	b.leaving, b.up, b.held, b.env, b.mem, b.egress = false, true, true, box.Environment, []int{box.MemMiB}, []string{network.Egress}
	if died {
		b.cold = cold
		b.states, b.wrote = []held{got}, 0
		if b.made.IsZero() || unplugged {
			b.made = b.touched
		}
		return nil
	}
	if b.made.IsZero() {
		b.made = time.Now()
	}
	b.states = b.states[:b.wrote+1]
	if !slices.Equal(got, b.states[b.wrote]) {
		b.states = append(b.states, got)
		b.wrote++
	}
	return nil
}

// readSnapshot compares a snapshot with what its box held, in a box made from it. It
// was on disk when its save was answered, its memory too, and never changes.
func (c *crashes) readSnapshot(name string, b *crashBox) *violation {
	box := name + "-read"
	if err := c.v1("POST", "/v1/boxes", map[string]any{"id": box, "from": name}, nil); err != nil {
		return &violation{"unusable", errorf("%s: no box starts from it: %v", name, err)}
	}
	got, cold, err := readHeld(box)
	if err != nil {
		return &violation{"unusable", errorf("%s: a box from it: %v", name, err)}
	}
	if err := c.v1("DELETE", "/v1/boxes/"+box+"?force=true", nil, nil); err != nil {
		return &violation{"delete", errorf("%s can't be removed: %v", box, err)}
	}
	if !got.fits(b.states, cold) {
		return &violation{"contents", errorf("%s: a box from it holds %s (cold: %v), not one of its box's states: %v", name, got, cold, b.states)}
	}
	if cold && !b.cold && !b.made.IsZero() {
		return &violation{"memory", errorf("%s: it has lost the memory it was saved with", name)}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.say("%s holds what its box did (cold: %v)", name, cold)
	b.leaving, b.states, b.wrote, b.cold, b.held = false, []held{got}, 0, cold, !cold
	if b.made.IsZero() {
		b.made = time.Now()
	}
	return nil
}

// kept is that nothing was lost of what no cut may undo.
func (c *crashes) kept() error {
	var secrets api.Secrets
	if err := c.v1("GET", "/v1/environments/"+c.env.ID+"/secrets", nil, &secrets); err != nil {
		return err
	}
	for _, want := range c.secrets {
		if !slices.ContainsFunc(secrets.Files, func(f guestproto.File) bool { return f.Path == want }) {
			return errorf("the secret file %s was answered as saved, and isn't there", want)
		}
	}
	if len(c.setting) == 0 {
		return nil
	}
	var now api.Configs
	if err := cleanupCall(api.ConfigGet, struct{}{}, &now); err != nil {
		return err
	}
	_, value, _ := strings.Cut(now.User.Content, "# crash ")
	value = strings.TrimSpace(value)
	if !slices.Contains(c.setting, value) && !(value == "" && len(c.setting) > 1) {
		return errorf("the settings say %q, not one of %q", value, c.setting)
	}
	return nil
}

// inBucket finds what the bucket still has of boxes that aren't there, and
// clears it.
func (c *crashes) inBucket(out *[]violation, machines []*found) error {
	if os.Getenv("HUTCH_TEST_BUCKET") == "" {
		return nil
	}
	var cfg bucket.Config
	if err := json.Unmarshal([]byte(os.Getenv("HUTCH_TEST_BUCKET")), &cfg); err != nil {
		return err
	}
	b, err := bucket.New(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	objects, err := b.List(ctx, "projects/")
	if err != nil {
		return err
	}
	for _, o := range objects {
		if !strings.Contains(o.Key, "/boxes/") || slices.ContainsFunc(machines, func(m *found) bool {
			for _, b := range m.Boxes {
				if b.Record != nil && b.Record.Store != nil && strings.HasPrefix(o.Key, b.Record.Store.Prefix+"/") {
					return true
				}
			}
			return false
		}) {
			continue
		}
		*out = append(*out, violation{"bucket/left", errorf("%s is of no box", o.Key)})
		if err := b.Delete(ctx, o.Key); err != nil {
			return err
		}
	}
	return nil
}

// online waits until every machine is back.
func (c *crashes) online() error {
	deadline := time.Now().Add(settleLimit)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		var workers []api.Worker
		err := call(ctx, api.WorkerList, struct{}{}, &workers)
		cancel()
		workers = slices.DeleteFunc(workers, func(w api.Worker) bool { return w.Gone })
		if err == nil && len(workers) == len(c.hosts()) && !slices.ContainsFunc(workers, func(w api.Worker) bool { return !w.Online }) {
			return nil
		}
		if time.Now().After(deadline) {
			return errorf("hutchd did not come back: %v %+v", err, workers)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// settled waits until the lead's records, the machines' records and what runs
// and exists agree, and returns them.
func (c *crashes) settled() ([]api.Box, []*found, error) {
	deadline := time.Now().Add(settleLimit)
	for {
		boxes, machines, err := c.look()
		// A save or a report under way looks the same, but not for this long.
		saving := len(c.unlisted(boxes, machines)) > 0 || slices.ContainsFunc(machines, func(m *found) bool {
			return slices.ContainsFunc(m.leftovers(), func(l leftover) bool { return strings.HasPrefix(l.cell, "save-") })
		})
		if err == nil && (!saving || time.Now().After(deadline.Add(10*time.Second-settleLimit))) {
			return boxes, machines, nil
		}
		if err != nil && time.Now().After(deadline) {
			return nil, nil, errorf("%v (%s after the cut)", err, settleLimit)
		}
		time.Sleep(time.Second)
	}
}

// unlisted is the boxes the lead forgot that only their machine knows of, and
// where they are.
func (c *crashes) unlisted(boxes []api.Box, machines []*found) map[string]string {
	out := map[string]string{}
	for i, m := range machines {
		for name := range m.Boxes {
			if c.forgotten(name) && !slices.ContainsFunc(boxes, func(l api.Box) bool { return l.ID == name }) {
				out[name] = c.hosts()[i]
			}
		}
	}
	return out
}

func (c *crashes) look() ([]api.Box, []*found, error) {
	var boxes []api.Box
	if err := cleanupCall(api.BoxList, struct{}{}, &boxes); err != nil {
		return nil, nil, err
	}
	var snapshots []api.Snapshot
	if err := c.v1("GET", "/v1/snapshots", nil, &snapshots); err != nil {
		return nil, nil, err
	}
	var machines []*found
	on := map[string]*worker.Box{}
	for i, host := range c.hosts() {
		f, err := findOn(host)
		if err == nil {
			err = f.strays()
		}
		if err != nil {
			return nil, nil, errorf("machine %d: %v", i+1, err)
		}
		machines = append(machines, f)
		for name, b := range f.Boxes {
			if on[name] != nil && !strings.HasPrefix(name, c.env.Slug) && !strings.HasPrefix(name, "hutch-default-") {
				return nil, nil, errorf("%s is on both machines", name)
			}
			if on[name] == nil {
				on[name] = b.Record
			}
		}
	}
	for _, sn := range snapshots {
		b := api.Box{ID: sn.Name, Kind: api.BoxSnapshot, Environment: sn.Environment, MemMiB: sn.MemMiB, Generation: 1}
		if r := on[sn.Name]; r != nil {
			b.State = r.State
			if !r.Snapshot || !r.State.Sleeping() {
				return nil, nil, errorf("the snapshot %s is a box, %s, on its machine", sn.Name, r.State)
			}
		}
		boxes = append(boxes, b)
	}
	for _, b := range boxes {
		r := on[b.ID]
		if r == nil {
			return nil, nil, errorf("the lead has a box %s, and no machine does", b.ID)
		}
		if b.State != r.State || b.Generation != r.Generation || b.MemMiB != r.MemMiB {
			return nil, nil, errorf("the lead has %s as %s at save %d with %d MiB, and its machine as %s at %d with %d MiB",
				b.ID, b.State, b.Generation, b.MemMiB, r.State, r.Generation, r.MemMiB)
		}
		delete(on, b.ID)
	}
	for name := range on {
		if strings.HasPrefix(name, "hutch-default-") {
			continue // which the lead doesn't list
		}
		if c.forgotten(name) {
			continue // see unlisted
		}
		return nil, nil, errorf("a machine has a box %s, and the lead doesn't", name)
	}
	return boxes, machines, nil
}

// clear removes a box whatever state a bug left it in, which must work.
func (c *crashes) clear(found *[]violation, name string) {
	path := "/v1/boxes/" + name + "?force=true"
	if b := c.boxes[name]; b != nil && b.snapshot {
		path = "/v1/snapshots/" + name
	}
	if err := c.v1("DELETE", path, nil, nil); err != nil {
		*found = append(*found, violation{"delete", errorf("%s can't be removed: %v", name, err)})
	}
}

func (c *crashes) removeVersion(found *[]violation, n int) {
	if err := c.v1("DELETE", fmt.Sprintf("/v1/environments/%s/templates/%d?force=true", c.env.ID, n), nil, nil); err != nil {
		*found = append(*found, violation{"delete", errorf("version %d can't be removed: %v", n, err)})
	}
	delete(c.versions, n)
}

// show judges what a check found, which must have the listed bugs.
func (c *crashes) show(found []violation, cells ...string) {
	c.t.Helper()
	c.judge(found)
	for _, cell := range cells {
		if !slices.ContainsFunc(found, func(v violation) bool { return v.cell == cell }) {
			c.j.report(c.t, cell, nil)
		}
	}
}

// known shows each listed bug in the way that always meets it, so that one that
// is fixed is noticed.
func (c *crashes) known() {
	c.t.Helper()
	c.round = "known, publish:"
	if _, err := c.cli("template", "build", "--env", c.env.Slug); err != nil {
		c.t.Fatal(err)
	}
	if err := killAt(c.t, boxesDir+c.env.Slug+"-v2/box.json.renamed", c.post("/v1/environments/"+c.env.ID+"/template-publish", map[string]any{})); err != nil {
		c.t.Fatal(err)
	}
	c.show(c.check("kill", ""), "kill/publish-left", "lock-left")

	if c.j.backend == "gvisor" {
		c.round = "known, save:"
		name := "rc-" + c.nonce + "-save"
		c.boxes[name] = &crashBox{made: time.Now(), mem: []int{1024}, egress: []string{netOpen}, states: []held{make(held, 2*heldBlocks)}, cold: true}
		c.must("POST", "/v1/boxes", map[string]any{"id": name, "image": "base", "vcpus": 1, "mem_mib": 1024}, nil)
		for verb, cell := range map[string]string{"pause": "save-paused", "checkpoint": "save-left"} {
			c.slow("runsc", verb, 0, 5)
			// Only a copy saves a box that stays running.
			copying := c.copy(name, name+"-"+cell)
			copying.begin()
			saving := goDo(copying.run)
			c.cut("kill", c.hosts()[0], "", after("runsc", 0, ""), 0)
			<-saving
			c.show(c.check("kill", ""), cell)
		}
	}

	if c.j.backend == "firecracker" {
		c.round = "known, jailer:"
		name := "rc-" + c.nonce + "-jail"
		c.boxes[name] = &crashBox{touched: time.Now(), mem: []int{1024}, egress: []string{netOpen}, states: []held{make(held, 2*heldBlocks)}, cold: true}
		c.slow("jailer", "", 0, 4)
		creating := goDo(c.post("/v1/boxes", map[string]any{"id": name, "image": "base", "vcpus": 1, "mem_mib": 1024}))
		c.cut("kill", c.hosts()[0], "", after("jailer", 0, ""), 0)
		<-creating
		c.show(c.check("kill", ""), "jail-left")
	}
}
