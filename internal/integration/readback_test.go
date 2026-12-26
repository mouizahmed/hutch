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
	for _, b := range c.boxes {
		if b.from != nil {
			b.states = slices.Clone(b.from.states[b.fromLow:])
			b.from = nil
		}
	}

	var found []violation
	again := false // something was repaired, which the next cut must not undo
	forget := func(name string) {
		delete(c.boxes, name)
		delete(c.gone, name)
	}
	if power {
		cleared, err := c.clearUnreadable(&found, cutAt)
		if err != nil {
			return append(found, violation{"start", err})
		}
		for _, name := range cleared {
			forget(name)
			// New boxes start from the newest version: there must be another.
			if n, ok := strings.CutPrefix(name, c.env.Slug+"-v"); ok {
				if _, err := c.env.publish(""); err != nil {
					return append(found, violation{"start", err})
				}
				newest, err := c.newestVersion(c.env.ID)
				if err != nil {
					return append(found, violation{"records", err})
				}
				// The lead may have lost it too, and used the number again.
				if newest != atoi(n) {
					c.removeVersion(&found, atoi(n))
				}
			}
			again = true
		}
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
		at, deleted := c.gone[old]
		switch {
		case known != nil && b.Creating != "" && known.made.IsZero():
			found = append(found, violation{"kill/create-left", errorf("%s is still being created (%s), by nobody", id, b.Creating)})
			c.clear(&found, id)
			forget(id)
		case known != nil:
		case strings.HasPrefix(id, "hutch-default-"):
			found = append(found, violation{"kill/create-left", errorf("%s's default template is listed as an ordinary box", b.Machine)})
			c.clear(&found, id)
		case returned && c.boxes[old] != nil && c.boxes[old].made.IsZero():
			found = append(found, violation{"kill/create-left", errorf("%s was left by a create of %s that was cut off", id, old)})
			c.clear(&found, id)
		case returned && deleted && lately(at):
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
	for _, name := range c.names(func(*crashBox) bool { return true }) {
		b, box := c.boxes[name], listed[name]
		if box.ID == "" {
			if !b.leaving && !b.made.IsZero() && !lately(b.made) {
				found = append(found, violation{"missing", errorf("%s was answered as made, and isn't there", name)})
			}
			forget(name)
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
	i := slices.Index(c.hosts(), c.cutOn)
	unplugged := power && machines[i].Boxes[name].Record != nil
	died := unplugged || killed
	low, kept := b.wrote, true
	if died {
		low, kept = 0, false
		for _, s := range b.saves {
			if !unplugged || cutAt.Sub(s.at) >= powerLoss || s.at.Before(c.synced) {
				low, kept = s.state, true
			}
		}
	}
	// A power cut can tear what was saved just before it (HUTCH-393).
	wrong := func(cell, format string, args ...any) *violation {
		if unplugged && cutAt.Sub(b.touched) < 2*powerLoss {
			cell = "power/snapshot"
		}
		return &violation{cell, errorf("%s: %s", name, fmt.Sprintf(format, args...))}
	}
	if box.State == api.BoxFailed {
		if died && !kept {
			c.say("%s was never saved, and is lost with its VM", name)
			return &violation{}
		}
		if b.made.IsZero() {
			return &violation{}
		}
		return wrong("contents", "it's recorded as failed, with its state %d saved", low)
	}
	if !slices.Contains(b.mem, box.MemMiB) {
		return wrong("records", "it has %d MiB, not one of %v", box.MemMiB, b.mem)
	}
	newBox := power && cutAt.Sub(b.made) < powerLoss && b.made.After(c.synced)
	if box.Environment != b.env && b.made.IsZero() {
		return &violation{"kill/create-left", errorf("%s: it was left by a create that was cut off, without its environment", name)}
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
	if !got.fits(b.states[low:], cold) {
		return wrong("contents", "it holds %s (cold: %v), not one of its states from %d on: %v", got, cold, low, b.states[low:])
	}
	if cold && !b.cold && !(unplugged && !kept) {
		return wrong("memory", "its processes are gone, though its memory was saved")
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
	b.leaving, b.up, b.held, b.mem, b.egress = false, true, true, []int{box.MemMiB}, []string{network.Egress}
	if died {
		b.states, b.wrote, b.saves = []held{got}, 0, []save{{0, b.touched}}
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
		// A save under way looks the same, but not for this long.
		saving := slices.ContainsFunc(machines, func(m *found) bool {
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

func (c *crashes) look() ([]api.Box, []*found, error) {
	var boxes []api.Box
	if err := cleanupCall(api.BoxList, struct{}{}, &boxes); err != nil {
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
	for _, b := range boxes {
		r := on[b.ID]
		if r == nil {
			return nil, nil, errorf("the lead has a box %s, and no machine does", b.ID)
		}
		if b.State != r.State || b.Generation != r.Generation || b.MemMiB != r.MemMiB {
			return nil, nil, errorf("the lead has %s as %s at snapshot %d with %d MiB, and its machine as %s at %d with %d MiB",
				b.ID, b.State, b.Generation, b.MemMiB, r.State, r.Generation, r.MemMiB)
		}
		delete(on, b.ID)
	}
	for name := range on {
		if strings.HasPrefix(name, "hutch-default-") {
			continue // which the lead doesn't list
		}
		return nil, nil, errorf("a machine has a box %s, and the lead doesn't", name)
	}
	return boxes, machines, nil
}

// clear removes a box whatever state a bug left it in, which must work.
func (c *crashes) clear(found *[]violation, name string) {
	if err := c.v1("DELETE", "/v1/boxes/"+name+"?force=true", nil, nil); err != nil {
		*found = append(*found, violation{"delete", errorf("%s can't be removed: %v", name, err)})
	}
}

func (c *crashes) removeVersion(found *[]violation, n int) {
	if err := c.v1("DELETE", fmt.Sprintf("/v1/environments/%s/templates/%d?force=true", c.env.ID, n), nil, nil); err != nil {
		*found = append(*found, violation{"delete", errorf("version %d can't be removed: %v", n, err)})
	}
	delete(c.versions, n)
}

// clearUnreadable removes the folders whose record a power cut emptied, which
// Hutch doesn't, and returns the boxes they were.
func (c *crashes) clearUnreadable(out *[]violation, cutAt time.Time) ([]string, error) {
	var cleared []string
	for _, host := range c.hosts() {
		f, err := findOn(host)
		if err != nil {
			return nil, err
		}
		for name, b := range f.Boxes {
			if b.Record != nil || strings.HasPrefix(name, ".") || strings.Contains(b.Bad, "FileNotFound") {
				continue
			}
			cell := "power/record"
			if known := c.boxes[name]; known != nil && cutAt.Sub(known.touched) >= 2*powerLoss {
				cell = "records"
			}
			*out = append(*out, violation{cell, errorf("the record of %s can't be read: %s", name, b.Bad)})
			cleared = append(cleared, name)
			if _, err := onHost(host, "rm -rf "+boxesDir+name+" "+boxesDir+"."+name+".lock "+jailsDir+worker.JailID(name)+"; "+uncount+"systemctl restart hutchd"); err != nil {
				return nil, err
			}
		}
	}
	return cleared, c.online()
}

// known shows each listed bug in the way that always meets it, so that one that
// is fixed is noticed.
func (c *crashes) known() {
	c.t.Helper()
	show := func(cells []string, found []violation) {
		c.judge(found)
		for _, cell := range cells {
			if !slices.ContainsFunc(found, func(v violation) bool { return v.cell == cell }) {
				c.j.report(c.t, cell, nil)
			}
		}
	}

	c.round = "known, create:"
	slow := "rc-" + c.nonce + "-slow"
	c.boxes[slow] = &crashBox{env: c.env.ID, touched: time.Now()}
	creating := goDo(c.post("/v1/boxes", map[string]any{"id": slow, "environment": c.env.ID}))
	waitFor(c.t, 2*time.Minute, "box "+slow, func() bool { b, err := c.box(slow); return err == nil && b.Creating == api.CreatingOnCreate })
	c.cut("kill", c.hosts()[0], "", "", 0)
	<-creating
	show([]string{"kill/create-left"}, c.check("kill", ""))

	c.round = "known, publish:"
	if _, err := c.cli("template", "build", "--env", c.env.Slug); err != nil {
		c.t.Fatal(err)
	}
	if err := killAt(c.t, boxesDir+c.env.Slug+"-v2/box.json.renamed", c.post("/v1/environments/"+c.env.ID+"/template-snapshot", map[string]any{})); err != nil {
		c.t.Fatal(err)
	}
	show([]string{"kill/publish-left", "lock-left"}, c.check("kill", ""))

	c.round = "known, template:"
	if _, err := c.cli("template", "build", "--env", c.env.Slug); err != nil {
		c.t.Fatal(err)
	}
	c.cut("kill a VM", c.hosts()[0], c.env.Slug+"-template", "", 0)
	waitFor(c.t, time.Minute, "the loss of the template box", func() bool { b, err := c.box(c.env.Slug + "-template"); return err == nil && b.State == api.BoxFailed })
	show([]string{"template-failed"}, c.check("kill a VM", ""))

	if c.j.backend == "gvisor" {
		c.round = "known, save:"
		name := "rc-" + c.nonce + "-save"
		c.boxes[name] = &crashBox{made: time.Now(), mem: []int{1024}, egress: []string{netOpen}, states: []held{make(held, 2*heldBlocks)}, cold: true}
		c.must("POST", "/v1/boxes", map[string]any{"id": name, "image": "base", "vcpus": 1, "mem_mib": 1024}, nil)
		// The first call a save makes asks for the CPU's features.
		for i, cell := range []string{"save-paused", "save-left"} {
			c.slow("runsc", 1+i, 5)
			saving := goDo(c.post("/v1/boxes/"+name+"/snapshot", nil))
			c.cut("kill", c.hosts()[0], "", after("runsc", 0, ""), 0)
			<-saving
			show([]string{cell}, c.check("kill", ""))
		}
	}

	if c.j.backend == "firecracker" {
		c.round = "known, jailer:"
		name := "rc-" + c.nonce + "-jail"
		c.boxes[name] = &crashBox{touched: time.Now(), mem: []int{1024}, egress: []string{netOpen}, states: []held{make(held, 2*heldBlocks)}, cold: true}
		c.slow("jailer", 0, 4)
		creating := goDo(c.post("/v1/boxes", map[string]any{"id": name, "image": "base", "vcpus": 1, "mem_mib": 1024}))
		c.cut("kill", c.hosts()[0], "", after("jailer", 0, ""), 0)
		<-creating
		show([]string{"jail-left"}, c.check("kill", ""))
	}

	if os.Getenv("HUTCH_TEST_BUCKET") == "" {
		c.j.skipped = map[string]bool{"bucket": true}
	} else {
		c.round = "known, bucket:"
		name := "rc-" + c.nonce + "-stored"
		c.must("POST", "/v1/boxes", map[string]any{"id": name, "image": "base", "vcpus": 1, "mem_mib": 1024}, nil)
		c.must("POST", "/v1/boxes/"+name+"/sleep", nil, nil)
		waitFor(c.t, 5*time.Minute, "the upload of "+name, func() bool { b, err := c.box(name); return err == nil && b.Uploaded == b.Generation })
		remote(c.t, "docker", "stop", "rustfs")
		c.must("DELETE", "/v1/boxes/"+name+"?force=true", nil, nil)
		remote(c.t, "docker", "start", "rustfs")
		time.Sleep(5 * time.Second)
		show([]string{"bucket/left"}, c.check("none", ""))
	}

	// Something else synced makes the disk keep that a file is there, and not
	// yet what is in it.
	c.round = "known, power:"
	var names []string
	for _, what := range []string{"record", "snapshot"} {
		name := "rc-" + c.nonce + "-" + what
		names = append(names, name)
		b := &crashBox{made: time.Now(), mem: []int{1024}, egress: []string{netOpen}, states: []held{make(held, 2*heldBlocks)}}
		c.boxes[name] = b
		c.must("POST", "/v1/boxes", map[string]any{"id": name, "image": "base", "vcpus": 1, "mem_mib": 1024}, nil)
		// Firecracker syncs a box's first snapshot itself, not one with only
		// what changed since.
		for i := range 2 {
			c.must("POST", "/v1/boxes/"+name+"/wake", nil, nil)
			if err := writeHeld(name, i+1, []int{i}); err != nil {
				c.t.Fatal(err)
			}
			b.states, b.wrote = append(b.states, b.states[i].write(i+1, []int{i})), i+1
			if i == 0 {
				c.must("POST", "/v1/boxes/"+name+"/sleep", nil, nil)
			}
		}
	}
	c.env.mustPublish("")
	newest, err := c.newestVersion(c.env.ID)
	if err != nil {
		c.t.Fatal(err)
	}
	c.versions[newest] = time.Now()
	c.sync()
	for _, name := range names {
		c.must("POST", "/v1/boxes/"+name+"/sleep", nil, nil)
		c.boxes[name].saves, c.boxes[name].touched = []save{{2, time.Now()}}, time.Now()
	}
	c.must("DELETE", "/v1/environments/"+c.env.ID+"/templates/1?force=true", nil, nil)
	delete(c.versions, 1)
	remotePython(c.t, "import os,sys\nfor f in sys.argv[1:]: os.fsync(os.open(f,os.O_RDWR|os.O_CREAT))\nos.remove(sys.argv[2])", boxesDir+names[1]+"/box.json", "/var/lib/hutch/synced")
	c.cut("power", c.hosts()[0], "", "", 0)
	cells, found := []string{"power/record", "power/snapshot", "version-left"}, c.check("power", "")
	if os.Getenv("HUTCH_TEST_BUCKET") != "" {
		// Uploads sync files too, so these may not show here.
		for _, cell := range cells {
			c.j.seen["random/"+cell] = "not shown"
		}
		cells = nil
	}
	show(cells, found)
	c.stamp = 2
}
