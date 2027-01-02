package server

import (
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestADesktopInUseIsSaidOnlyWhileTheBoxRunsOnAConnectedMachine(t *testing.T) {
	s := newTestServer(t)
	testBox(t, s)
	s.workers["w1"] = &workerConn{id: "w1"}
	b, err := s.store.box("b1")
	if err != nil {
		t.Fatal(err)
	}
	report := func(inUse bool) {
		t.Helper()
		r := api.Report{Boxes: []api.BoxReport{{Box: b, DesktopInUse: inUse}}}
		if _, err := s.workerMux("w1")[api.WorkerReport](t.Context(), mustJSON(r), nil); err != nil {
			t.Fatal(err)
		}
	}
	// As an open page has it, which an event changes only if the boxes differ.
	said := func(when string, want bool) {
		t.Helper()
		if err := s.refreshEvents(); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.events.box("b1"); got.DesktopInUse != want {
			t.Errorf("%s: desktop in use %t, want %t", when, got.DesktopInUse, want)
		}
	}
	report(true)
	said("reported", true)
	ch, _ := s.events.subscribe()
	defer s.events.unsubscribe(ch)
	report(false)
	said("reported done", false)
	for told := false; !told; {
		select {
		case e := <-ch:
			told = e.Type == api.EventBox && !e.Box.DesktopInUse
		default:
			t.Fatal("no event said the desktop is no longer in use")
		}
	}
	report(true)
	if err := s.store.setBoxAsleep("b1"); err != nil {
		t.Fatal(err)
	}
	said("asleep", false)
	b.Rev++
	report(true)
	said("running again", true)
	delete(s.workers, "w1")
	said("machine away", false)
}
