package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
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
	return s.testNotify(ctx)
}

// testNotify sends a test notification everywhere one goes: notify.command,
// when set, and every device subscribed to Web Push.
func (s *Server) testNotify(ctx context.Context) (api.NotifyTestResult, error) {
	cfg, err := s.settings()
	if err != nil {
		return api.NotifyTestResult{}, err
	}
	cmd := cfg.String("notify.command")
	devs, err := s.store.pushDevices()
	if err != nil {
		return api.NotifyTestResult{}, err
	}
	if cmd == "" && len(devs) == 0 {
		return api.NotifyTestResult{}, rpc.Errorf(rpc.Invalid, "notify.command is empty and no device is subscribed to push (Notify this device, in the console's Config page)")
	}
	res := api.NotifyTestResult{OK: true}
	if cmd != "" {
		res = runTestCommand(ctx, cmd)
	}
	res.Push = s.pushAll(ctx, pushMessage{Title: "Hutch", Body: "Notifications from your machine work.", Tag: "hutch-test", URL: "/"})
	if len(res.Push.Errors) > 0 {
		res.OK = false
	}
	return res, nil
}

func runTestCommand(ctx context.Context, cmd string) api.NotifyTestResult {
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c := exec.CommandContext(runCtx, "sh", "-c", cmd)
	c.WaitDelay = 5 * time.Second
	c.Env = append(os.Environ(),
		"HUTCH_EVENT=test",
		"HUTCH_BOX=",
		"HUTCH_TITLE=Hutch",
		"HUTCH_MESSAGE=Notifications from your machine work.",
	)
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	res := api.NotifyTestResult{
		OK:      err == nil,
		Command: true,
		Stdout:  stdout.String(),
		Stderr:  stderr.String(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		res.Error = err.Error()
	}
	return res
}

func (s *Server) httpNotifyTest(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	res, err := s.testNotify(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// alert tells you an agent wants you or finished: the user's notify command,
// every device subscribed to Web Push, and the event stream.
func (s *Server) alert(t api.Thread) {
	s.events.send(api.Event{Type: api.EventAlert, Thread: &t})
	title, msg := "Agent wants you", fmt.Sprintf("%s/%d: %s", t.Box, t.N, t.Title)
	event := "bell"
	if t.State == api.ThreadExited {
		title, msg, event = "Agent exited", fmt.Sprintf("%s/%d exited: %s", t.Box, t.N, t.Title), "exited"
	}
	s.notify(event, t.Box, title, msg)
	s.pushAlert(pushMessage{Title: title, Body: msg, Tag: fmt.Sprintf("hutch-%s-%d", t.Box, t.N), URL: "/#/boxes/" + url.PathEscape(t.Box)})
}
