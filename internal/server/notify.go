package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// notify runs the user's notify command for an event, if they set one.
func (s *Server) notify(event, box, title, message string) {
	cfg, err := s.settings()
	if err != nil {
		return
	}
	cmd := cfg.String("notify.command")
	if cmd == "" {
		return
	}
	go func() {
		if err := runNotify(cmd, event, box, title, message); err != nil {
			log.Printf("notify %s: %v", event, err)
		}
	}()
}

func runNotify(cmd, event, box, title, message string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "sh", "-c", cmd)
	c.WaitDelay = 5 * time.Second
	c.Env = append(os.Environ(), "HUTCH_EVENT="+event, "HUTCH_BOX="+box, "HUTCH_TITLE="+title, "HUTCH_MESSAGE="+message)
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// diskEvents records, and notifies about, the boxes a worker froze because its
// disk is nearly full, and the ones it let run again.
func (s *Server) diskEvents(w *workerConn, workerID string, r api.Report) {
	if len(r.DiskPaused)+len(r.DiskResumed) == 0 {
		return
	}
	machine := workerID
	if w != nil {
		machine = w.info.Name
	}
	free := "no disk reading"
	if r.Disk.Total > 0 {
		free = fmt.Sprintf("%.1f%% (%.1f GB) free", 100*float64(r.Disk.Free)/float64(r.Disk.Total), float64(r.Disk.Free)/1e9)
	}
	for _, id := range r.DiskPaused {
		msg := fmt.Sprintf("%s was paused: %s's disk is nearly full, %s, below half of machine.disk_reserve; it runs again once space is freed (hutch machine gc, or remove boxes there)", id, machine, free)
		s.store.event(id, "disk-paused", msg)
		s.notify("disk-paused", id, "Box paused: disk full", msg)
	}
	for _, id := range r.DiskResumed {
		msg := fmt.Sprintf("%s runs again: %s's disk has space, %s", id, machine, free)
		s.store.event(id, "disk-resumed", msg)
		s.notify("disk-resumed", id, "Box running again", msg)
	}
}

// coldWakeEvents tells the user why a wake lost its running processes.
func (s *Server) coldWakeEvents(w *workerConn, workerID string, r api.Report) {
	machine := workerID
	if w != nil {
		machine = w.info.Name
	}
	for _, wake := range r.WokeCold {
		msg := fmt.Sprintf("%s's processes restarted from its disk on %s because this machine refused its memory snapshot: %s", wake.Box, machine, wake.Reason)
		s.store.event(wake.Box, "woke-cold", msg)
		s.notify("woke-cold", wake.Box, "Box woke cold", msg)
	}
}

// notifyTest runs notify.command now and reports how it went.
func (s *Server) notifyTest(ctx context.Context, _ json.RawMessage, _ *rpc.Out) (any, error) {
	cfg, err := s.settings()
	if err != nil {
		return nil, err
	}
	cmd := cfg.String("notify.command")
	if cmd == "" {
		return nil, errors.New("notify.command is empty")
	}
	return nil, runNotify(cmd, "test", "", "Hutch", "Notifications from your machine work.")
}

// alert tells you an agent wants you: the user's notify command, and the event stream.
func (s *Server) alert(t api.Thread) {
	s.events.send(api.Event{Type: api.EventAlert, Thread: &t})
	if t.State == api.ThreadExited {
		s.notify("exited", t.Box, "Agent exited", fmt.Sprintf("%s/%d exited: %s", t.Box, t.N, t.Title))
	} else {
		s.notify("bell", t.Box, "Agent wants you", fmt.Sprintf("%s/%d: %s", t.Box, t.N, t.Title))
	}
}
