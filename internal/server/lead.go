package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/link"
)

// leadTick checks the lead record and writes this lead's heartbeat, and returns how
// long to wait before the next: machines.lead_check. This machine writes its term's
// record, claims a term after a restore, and stops leading when the record names a
// higher term.
func (s *Server) leadTick(ctx context.Context) time.Duration {
	every := 30 * time.Second
	if cfg, err := s.settings(); err == nil {
		every = cfg.Duration("machines.lead_check")
	}
	err := s.checkLead(ctx)
	if err != nil && !errors.Is(err, errNotLead) {
		log.Printf("lead record: %v", err)
	}
	// Alive and leading, whatever else failed: only a lead passed by a higher
	// term stops.
	if v := s.vault.Load(); !errors.Is(err, errNotLead) && v != nil {
		// A bucket that never answers is one that takes no writes.
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := link.PutAlive(pctx, v.bucket, "lead", every)
		cancel()
		if err != nil {
			log.Printf("heartbeat: %v", err)
		}
		// One cut short by hutchd stopping says nothing about the bucket.
		if ctx.Err() == nil {
			s.watchBucket(err)
		}
	}
	// A new lead claims its term as soon as its own worker attaches.
	if l, err := s.store.link(); err == nil && l != nil && l.term == 0 && s.vault.Load() != nil {
		return time.Second
	}
	return every
}

// watchBucket tells the user once when the bucket has taken no write for
// backup.warn_after, and once when it takes one again. putErr is how the last
// write went. What was said is in the database, so a restart doesn't say it again.
func (s *Server) watchBucket(putErr error) {
	since, told, err := s.store.bucketDown()
	if err != nil {
		log.Printf("bucket health: %v", err)
		return
	}
	now := time.Now()
	if putErr == nil {
		s.lastWrite = now
		if since.IsZero() {
			return
		}
		if err := s.store.clearBucketDown(); err != nil {
			log.Printf("bucket health: %v", err)
		} else if told {
			s.tellBackups("backup-restored", "Backups work again", "The backup bucket takes writes again. What changed meanwhile is being uploaded.")
		}
		return
	}
	cfg, err := s.settings()
	if err != nil || told {
		return
	}
	first := since.IsZero()
	if first {
		if since = s.lastWrite; since.IsZero() {
			since = now
		}
	}
	due := now.Sub(since) >= cfg.Duration("backup.warn_after")
	if !first && !due {
		return
	}
	// Recorded before it's said: a restart in between loses one, never repeats it.
	if err := s.store.setBucketDown(since, due); err != nil {
		log.Printf("bucket health: %v", err)
	} else if due {
		s.tellBackups("backup-failing", "Backups are failing", fmt.Sprintf("The backup bucket hasn't taken a write for %s, so new work isn't backed up. Check that the bucket is up and its access key still works.", strings.TrimSuffix(now.Sub(since).Round(time.Minute).String(), "0s")))
	}
}

func (s *Server) tellBackups(event, title, msg string) {
	s.store.event("", event, msg)
	s.notify(event, "", title, msg)
	s.pushAlert(pushMessage{Title: title, Body: msg, Tag: "hutch-backup", URL: "/machines?tab=backups"})
}

var errNotLead = errors.New("this machine no longer leads")

func notLead(r *link.Record) error {
	return fmt.Errorf("%w: the machine at %s does (term %d)", errNotLead, r.Address, r.Term)
}

// checkLead returns errNotLead once another machine leads at a higher term. With
// workers and a bucket, it makes sure the bucket's lead record is this
// machine's: it writes its term's record, or after a restore (term 0) claims the
// term above the highest one in the bucket.
func (s *Server) checkLead(ctx context.Context) error {
	if r := s.superseded.Load(); r != nil {
		return notLead(r)
	}
	v := s.vault.Load()
	l, err := s.store.link()
	if v == nil || l == nil || err != nil {
		return err
	}
	s.leadMu.Lock()
	defer s.leadMu.Unlock()
	cfg, err := s.settings()
	if err != nil {
		return err
	}
	addr := net.JoinHostPort(l.address, strconv.FormatInt(cfg.Int("machine.link_port"), 10))
	h, ok, err := link.HighestRecord(ctx, v.bucket, l.ca.Cert)
	if err != nil {
		return err
	}
	if ok && h.Term > l.term && l.term > 0 {
		s.stepDown(&h)
		return notLead(&h)
	}
	s.mu.Lock()
	local := s.local
	s.mu.Unlock()
	if local == "" {
		return nil // until this machine's own worker attaches
	}
	mine := link.Record{Term: l.term, Address: addr, WorkerID: local}
	switch {
	case l.term == 0:
		mine.Term = 1
		if ok {
			mine.Term = h.Term + 1
		}
		// A term another machine took first is passed over: it's stale as soon
		// as it reads the higher one.
		for {
			err := link.PutRecord(ctx, v.bucket, l.ca, mine, false)
			if !errors.Is(err, bucket.ErrExists) {
				if err != nil {
					return err
				}
				break
			}
			mine.Term++
		}
		if err := s.store.setTerm(mine.Term); err != nil {
			return err
		}
		log.Printf("lead record: this machine leads at term %d (%s)", mine.Term, addr)
		s.store.event("", "lead", fmt.Sprintf("leads at term %d", mine.Term))
		return nil
	case ok && (h.Term > l.term || h.Term == l.term && h.WorkerID != local):
		s.stepDown(&h)
		return notLead(&h)
	case ok && h.Term == l.term:
		if h.Address != addr {
			return link.PutRecord(ctx, v.bucket, l.ca, mine, true)
		}
		return nil
	}
	// No valid record of this term: the first, or one that's malformed or
	// wrongly signed, which nobody acts on.
	err = link.PutRecord(ctx, v.bucket, l.ca, mine, false)
	if errors.Is(err, bucket.ErrExists) {
		err = link.PutRecord(ctx, v.bucket, l.ca, mine, true)
	}
	return err
}

func (s *Server) stepDown(r *link.Record) {
	if !s.superseded.CompareAndSwap(nil, r) {
		return
	}
	msg := fmt.Sprintf("the machine at %s leads at term %d, above this one's: this machine stopped leading (no new boxes, backups, or GC); its boxes keep running", r.Address, r.Term)
	log.Printf("lead record: %s", msg)
	s.store.event("", "lead", msg)
	s.notify("lead", "", "This machine stopped leading", msg)
	s.mu.Lock()
	for id, w := range s.workers {
		if id != s.local {
			w.sess.Close()
		}
	}
	s.mu.Unlock()
	// It restarts fenced: its state goes aside, its boxes to sleep, and it
	// rejoins as a worker when added again.
	if s.cfg.Fence != nil {
		s.cfg.Fence(fmt.Sprintf("the machine at %s leads at term %d", r.Address, r.Term))
	}
}

func (s *store) setTerm(term int64) error {
	_, err := s.exec(`UPDATE link SET term = ? WHERE id = 1`, term)
	return err
}

// backupName is a backup's name in the bucket: by term, then time.
func backupName(term int64, at time.Time) string {
	return fmt.Sprintf("server/backups/%010d-%016d", term, at.UnixMilli())
}

func parseBackup(key string) (term int64, at time.Time, ok bool) {
	t, ms, found := strings.Cut(key[len("server/backups/"):], "-")
	if !found {
		return 0, time.Time{}, false
	}
	term, err1 := strconv.ParseInt(t, 10, 64)
	n, err2 := strconv.ParseInt(ms, 10, 64)
	return term, time.UnixMilli(n).UTC(), err1 == nil && err2 == nil
}

func newerBackup(a, b string) bool {
	at, att, _ := parseBackup(a)
	bt, btt, _ := parseBackup(b)
	return at > bt || at == bt && att.After(btt)
}
