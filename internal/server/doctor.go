package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/link"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
)

func (s *Server) hello(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.Handshake
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	if p.Protocol < api.Protocol {
		return nil, fmt.Errorf("hutch %s on this computer is too old for the machine's hutchd %s: upgrade hutch on this computer", p.Version, version.String())
	}
	if p.SSH != "" {
		s.recordLocalSSH(p.SSH)
	}
	return api.Handshake{Protocol: api.Protocol, Version: version.String()}, nil
}

func (s *Server) doctor(ctx context.Context, defaultAgent string) (api.DoctorResult, error) {
	r := api.DoctorResult{Version: version.String(), Goroutines: runtime.NumGoroutine()}
	check := func(area, name string, err error, detail, fix string) {
		c := api.Check{Area: area, Name: name, Status: "ok", Detail: detail}
		if err != nil {
			c.Status, c.Detail, c.Fix = "fail", err.Error(), fix
		}
		r.Checks = append(r.Checks, c)
	}
	warn := func(area, name, detail, fix string) {
		r.Checks = append(r.Checks, api.Check{Area: area, Name: name, Status: "warn", Detail: detail, Fix: fix})
	}

	cfg, err := s.settings()
	check("config", "machine and user layers", err, "", "hutch config validate, then hutch config edit --machine or hutch config edit")
	if err != nil {
		return r, nil
	}
	check("config", "box settings", cfg.Unsupported(), "egress "+cfg.String("network.egress"), "hutch config edit")
	r.Checks = append(r.Checks, s.doctorUser(cmp.Or(defaultAgent, cfg.String("default_agent")))...)
	s.mu.Lock()
	notes := slices.Clone(s.listenNotes)
	s.mu.Unlock()
	name := s.localID()
	if w, err := s.worker(name); err == nil {
		name = w.info.Name
	}
	for _, n := range notes {
		warn("machine", "http api", n.detail, fmt.Sprintf("hutch config set --on %s %s <an address it has>, then restart hutchd", name, n.key))
	}
	for at, err := range s.restoreBoxPorts(s.node()) {
		fix := fmt.Sprintf("free the port; or run hutch preview %s %d, which moves it to another", at.box, at.port)
		if shared, _ := s.store.shared(at, time.Now().UTC()); shared {
			fix = fmt.Sprintf("free the port, as its share links stay on it; or revoke them: hutch share ls %s", at.box)
		}
		warn("machine", "preview ports", fmt.Sprintf("the preview of %s's port %d: %v", at.box, at.port, err), fix)
	}
	r.Checks = append(r.Checks, s.doctorTailnet(ctx))
	// The last build of each machine's, for a day after it ended.
	if ops, err := s.store.ops(true, ""); err == nil {
		seen := map[string]bool{}
		for _, o := range ops {
			if o.Kind != api.OpDefaultTemplate || seen[o.Box] {
				continue
			}
			seen[o.Box] = true
			if o.State == api.OperationFailed {
				warn("machine", "default template", fmt.Sprintf("the last build of %s failed: %s", o.Box, o.Error),
					fmt.Sprintf("hutch operations %s --log; the next box that needs it builds it again", o.ID))
			}
		}
	}
	v := s.vault.Load()
	if v == nil {
		warn("machine", "bucket", "none: losing the machine loses its boxes", "hutch machine bucket")
	} else {
		broken := checkBucket(ctx, v.bucket)
		check("machine", "bucket", broken, v.cfg.Name, "replace a key that no longer works with hutch machine bucket --key; the bucket must support conditional writes and deletes")
		if w := s.cleanupWarning(time.Now()); w != "" {
			warn("machine", "bucket cleanup", w, "hutch machine gc")
		}
		if n, err := s.store.stillInOld(); err == nil && n > 0 {
			warn("machine", "bucket change", keepOld(n), "hutch machine bucket --status")
		}
		s.backupMu.Lock()
		last, at := s.backedUp, s.lastBackup
		s.backupMu.Unlock()
		if n, err := s.store.changes(); err != nil {
			check("machine", "backup", err, "", "see journalctl -u hutchd on the machine")
		} else if detail := backupWarning(n, last, at, s.started, time.Now(), cfg.Duration("backup.warn_after")); detail != "" {
			broken = errors.New(detail)
			warn("machine", "backup", detail, "see journalctl -u hutchd on the machine for backup errors")
		} else {
			check("machine", "backup", nil, "current", "")
		}
		// Never a warning: a box not saved yet is behind on a healthy machine too.
		c, err := s.store.backups()
		if err != nil {
			check("machine", "backed up", err, "", "see journalctl -u hutchd on the machine")
		} else {
			check("machine", "backed up", nil, fmt.Sprintf("boxes %d of %d, snapshots %d of %d, template versions %d of %d",
				c.Boxes.BackedUp, c.Boxes.Total, c.Snapshots.BackedUp, c.Snapshots.Total, c.TemplateVersions.BackedUp, c.TemplateVersions.Total), "")
		}
		r.Checks = append(r.Checks, bucketChecks(ctx, v, broken == nil)...)
	}

	ws, err := s.store.workers()
	if err != nil {
		return api.DoctorResult{}, err
	}
	reserve := cfg.Percent("machine.disk_reserve")
	live := 0
	for _, w := range ws {
		if !w.Gone {
			live++
		}
	}
	if live > 1 {
		r.Checks = append(r.Checks, s.doctorLead(ctx)...)
	}
	s.mu.Lock()
	local := s.local
	s.mu.Unlock()
	workerChecks := make([][]api.Check, len(ws))
	var wg sync.WaitGroup
	for i, w := range ws {
		if w.Gone {
			continue
		}
		wg.Add(1)
		go func(i int, w api.Worker) {
			defer wg.Done()
			var out []api.Check
			wcheck := func(area, name string, err error, detail, fix string) {
				c := api.Check{Area: area, Name: name, Status: "ok", Detail: detail}
				if err != nil {
					c.Status, c.Detail, c.Fix = "fail", err.Error(), fix
				}
				out = append(out, c)
			}
			wwarn := func(area, name, detail, fix string) {
				out = append(out, api.Check{Area: area, Name: name, Status: "warn", Detail: detail, Fix: fix})
			}
			area := "machine"
			if live > 1 {
				area = "machine " + w.Name
			}
			conn, err := s.worker(w.ID)
			switch {
			case err != nil && w.Version == "":
				// Its hello never arrived: it never reached the link port.
				wwarn(area, "state", "added, but it has never connected to this machine",
					"its hutchd must reach this machine's link port (machine.link_port): hutch doctor tries it from there over SSH; see journalctl -u hutchd there")
				workerChecks[i] = out
				return
			case err != nil:
				wwarn(area, "state", fmt.Sprintf("offline since %s", w.LastSeen.Format(time.DateTime)),
					"start hutchd there: sudo systemctl start hutchd; if the machine is gone for good, hutch machine rm --lost "+w.Name)
				workerChecks[i] = out
				return
			}
			s.mu.Lock()
			info := conn.info
			s.mu.Unlock()
			if w.ID != local {
				start := time.Now()
				if _, err := conn.sess.Ping(); err != nil {
					wcheck(area, "link", err, "", "see journalctl -u hutchd there")
				} else {
					wcheck(area, "link", nil, fmt.Sprintf("connected, protocol %d, round trip %s", info.Link, time.Since(start).Round(time.Millisecond)), "")
				}
			}
			runs := true
			if c, err := s.settingsOn(w.ID); err == nil {
				runs = c.Bool("machine.run_boxes")
			}
			var checks []api.Check
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err = rpc.Call(cctx, conn.sess, api.WorkerDoctor, struct{}{}, &checks)
			cancel()
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					wwarn(area, "checks", "it took more than 30 seconds to answer", "try again; if it goes on, look at journalctl -u hutchd there")
				} else {
					wwarn(area, "checks", "this hutchd can't run them: "+err.Error(), "upgrade hutchd on it")
				}
			}
			if !runs {
				wcheck(area, "boxes", nil, "none: it coordinates only (machine.run_boxes = false)", "")
			}
			for _, c := range checks {
				// A machine that runs no boxes needn't pass the checks for them.
				if !runs && boxCheck[c.Name] {
					continue
				}
				c.Area = area
				out = append(out, c)
			}
			if d := info.Disk; d.Total > 0 && 100*float64(d.Free)/float64(d.Total) < reserve {
				wwarn(area, "disk", fmt.Sprintf("%d%% free, below machine.disk_reserve; it takes no new boxes", 100*d.Free/d.Total), "remove boxes there, or give it a larger disk")
			}
			if info.Version != r.Version {
				wwarn(area, "version", "worker "+info.Version+", hutchd "+r.Version, "restart hutchd there")
			}
			workerChecks[i] = out
		}(i, w)
	}
	wg.Wait()
	for _, wc := range workerChecks {
		r.Checks = append(r.Checks, wc...)
	}

	boxes, err := s.store.boxes()
	if err != nil {
		return api.DoctorResult{}, err
	}
	sort.Slice(boxes, func(i, j int) bool { return boxes[i].ID < boxes[j].ID })
	// A box from before the keys proxy holds real logins and refreshes them
	// itself, which retires the refresh token every other box uses.
	var legacy []string
	for _, b := range boxes {
		creds, _ := s.store.boxCredentials(b.ID)
		if b.State != api.BoxRunning || len(creds) == 0 {
			continue
		}
		if w, err := s.worker(b.Worker); err == nil {
			var v int
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if rpc.Call(cctx, w.sess, api.BoxGuestVersion, api.IDParams{ID: b.ID}, &v) == nil && v < 3 {
				legacy = append(legacy, b.ID)
			}
			cancel()
		}
	}
	if len(legacy) > 0 {
		warn("logins", "real logins in boxes", strings.Join(legacy, ", ")+" predate the keys proxy: their agents refresh logins themselves, which logs every other box out",
			"move their work to new boxes and remove them, then hutch login again")
	}
	if going, err := s.overdueRemovals(time.Now()); err != nil {
		check("boxes", "deleted", err, "", "see journalctl -u hutchd on the machine")
	} else if len(going) > 0 {
		warn("boxes", "deleted", "not all freed yet: "+strings.Join(going, "; "),
			"it's tried again every minute, and when a machine connects: start one that's offline, or see journalctl -u hutchd on the machine for why it fails")
	}
	stranded, n := 0, 0
	var behind []string
	for _, b := range boxes {
		if b.Kind != api.BoxWork {
			continue
		}
		n++
		if err := s.checkFits(need{memMiB: b.MemMiB, vcpus: b.VCPUs}, ""); err != nil {
			stranded++
			check("boxes", b.ID, err, "", "hutch resize "+b.ID+" --cpu N --memory SIZE, or a bigger machine")
		}
		if v == nil {
			continue
		}
		st, err := s.storeOf(b)
		if err != nil {
			continue // this box has no store yet
		}
		owner, newest, ok, err := s.store.anchor(st.Prefix)
		if err != nil {
			return api.DoctorResult{}, fmt.Errorf("read backup record for %s: %w", b.ID, err)
		}
		if !ok || owner != st.Owner {
			newest = 0
		}
		if newest <= b.Generation && b.Worker == local {
			// A rollback of the lead's disk also rolls back its backup records.
			if newest, err = s.storedGeneration(ctx, st); err != nil {
				check("boxes", "backup", err, "", "check the bucket")
				v = nil // it won't answer for the others either
				continue
			}
		}
		// Asked again: it may have been saved since the boxes were listed.
		if now, err := s.store.box(b.ID); err == nil && newest > now.Generation {
			behind = append(behind, b.ID)
		}
	}
	if stranded == 0 {
		where := "the machine"
		if live > 1 {
			where = "a machine"
		}
		check("boxes", "fit", nil, fmt.Sprintf("all %d fit %s", n, where), "")
	}
	if len(behind) > 0 {
		warn("boxes", "backup", "new work isn't being backed up for "+strings.Join(behind, ", ")+": the bucket has newer backups, so their machines appear to have gone back to an earlier state",
			"run hutch fork <box> for each, then remove the originals once the copies are backed up")
	}
	return r, nil
}

func backupWarning(changes, backedUp int64, at, started, now time.Time, after time.Duration) string {
	if changes == backedUp {
		return ""
	}
	if at.IsZero() {
		if now.Sub(started) <= after {
			return ""
		}
		return fmt.Sprintf("no successful backup since hutchd started, %s ago", now.Sub(started).Round(time.Second))
	}
	if now.Sub(at) > after {
		return fmt.Sprintf("changes since the last backup, %s ago", now.Sub(at).Round(time.Second))
	}
	return ""
}

func (s *Server) cleanupWarning(now time.Time) string {
	cfg, err := s.settings()
	if err != nil {
		return ""
	}
	last, err := s.store.lastGC()
	since, what := last.finished, "the last one finished"
	if since.IsZero() {
		since, what = last.since, "none has finished since"
	}
	if err != nil || now.Sub(since) <= 3*cfg.Duration("gc.interval") {
		return ""
	}
	w := fmt.Sprintf("overdue: %s %s", what, since.Local().Format(time.DateTime))
	if last.error != "" {
		w += "; the last run failed: " + last.error
	}
	return w
}

// boxCheck names the worker checks that matter only to a machine running boxes.
var boxCheck = map[string]bool{"backend": true, "kernel": true, "XFS with reflink": true, "memory pressure events": true,
	"gVisor": true, "Firecracker": true}

func (s *Server) doctorLead(ctx context.Context) []api.Check {
	c := api.Check{Area: "machine", Name: "lead record", Status: "ok"}
	v := s.vault.Load()
	l, err := s.store.link()
	if v == nil || l == nil || err != nil {
		return nil
	}
	h, ok, err := link.HighestRecord(ctx, v.bucket, l.ca.Cert)
	s.mu.Lock()
	local := s.local
	s.mu.Unlock()
	switch {
	case err != nil:
		c.Status, c.Detail, c.Fix = "fail", err.Error(), "check the bucket"
	case !ok || h.Term != l.term || h.WorkerID != local:
		c.Status, c.Detail = "warn", fmt.Sprintf("the bucket's names term %d (%s); this machine leads at term %d", h.Term, h.Address, l.term)
		c.Fix = "it's written within machines.lead_check; if it stays, see journalctl -u hutchd"
	default:
		c.Detail = fmt.Sprintf("this machine leads at term %d (%s)", h.Term, h.Address)
	}
	return []api.Check{c}
}

// bucketChecks are the bucket's protection against a key holder replacing or
// deleting objects, and how workers write to it.
func bucketChecks(ctx context.Context, v *vault, works bool) []api.Check {
	s3, ok := v.bucket.(*bucket.S3)
	if !ok {
		return nil
	}
	c := api.Check{Area: "machine", Name: "bucket versioning", Status: "ok"}
	p, err := s3.Protection(ctx)
	switch {
	case works && errors.Is(err, bucket.ErrRefused):
		c.Status, c.Detail = "warn", cantSeeVersions+" Backups work."
		c.Fix = "check at your provider that versioning or Object Lock is on, if it offers them"
	case err != nil:
		c.Status, c.Detail = "warn", "can't tell whether the bucket keeps old versions: "+err.Error()
		c.Fix = "if your provider offers versioning or Object Lock, turn it on, so objects replaced or deleted can be recovered"
	case p.ObjectLock:
		c.Detail = "Object Lock on"
	case p.Versioning == "Enabled":
		c.Detail = "versioning on"
	default:
		c.Status, c.Detail = "warn", "off: objects the lead replaces or deletes, or bad backups a compromised worker writes of its boxes, can't be recovered"
		c.Fix = "turn on versioning at your provider, with a lifecycle rule that expires noncurrent versions after 30 days"
	}
	out := []api.Check{c}
	w := api.Check{Area: "machine", Name: "workers' chunks", Status: "ok", Detail: "straight to the bucket, on presigned creates"}
	if !v.creates(ctx) {
		w.Status, w.Detail = "warn", "through this machine: the bucket doesn't refuse a presigned PUT that would replace an object"
		w.Fix = "nothing to do; checkpoints from other machines use this machine's bandwidth"
	}
	return append(out, w)
}
