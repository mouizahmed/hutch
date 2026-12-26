//go:build linux

package worker

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

// diskRuntime counts pauses and resumes.
type diskRuntime struct {
	boxRuntime
	pauses, resumes int
	pauseErr        error
}

func (r *diskRuntime) pause(context.Context, *Box) error { r.pauses++; return r.pauseErr }
func (r *diskRuntime) resume(context.Context, *Box)      { r.resumes++ }
func (r *diskRuntime) owns(b *Box) bool                  { return processAlive(b.PID) }

// A box frozen for a full disk refuses guest operations with an error that says
// why, runs again on resume, and is never frozen twice (HUTCH-186).
func TestPauseForDisk(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	rt := &diskRuntime{}
	w.fake = rt
	os.MkdirAll(w.boxDir("b"), 0o755)
	if err := w.save(&Box{ID: "b", State: Running, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if ok, err := w.PauseForDisk(t.Context(), "b"); err != nil || !ok {
		t.Fatalf("PauseForDisk = %v, %v; want frozen", ok, err)
	}
	if ok, _ := w.PauseForDisk(t.Context(), "b"); ok || rt.pauses != 1 {
		t.Fatalf("second PauseForDisk froze again (pauses %d)", rt.pauses)
	}
	_, err := w.Exec(t.Context(), "b", guestproto.Exec{Argv: []string{"true"}}, nil, nil)
	var dp DiskPausedError
	if !errors.As(err, &dp) || !strings.Contains(err.Error(), "disk is nearly full") {
		t.Fatalf("Exec on a frozen box = %v; want DiskPausedError naming the disk", err)
	}
	if ok, err := w.ResumeFromDisk(t.Context(), "b"); err != nil || !ok || rt.resumes != 1 || w.DiskPaused("b") {
		t.Fatalf("ResumeFromDisk = %v, %v, resumes %d, paused %v", ok, err, rt.resumes, w.DiskPaused("b"))
	}
	if ok, _ := w.ResumeFromDisk(t.Context(), "b"); ok || rt.resumes != 1 {
		t.Fatalf("resumed a box that wasn't frozen")
	}
}

// A pause that fails leaves the box unfrozen and says so.
func TestPauseForDiskFails(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	w.fake = &diskRuntime{pauseErr: errors.New("api down")}
	os.MkdirAll(w.boxDir("b"), 0o755)
	if err := w.save(&Box{ID: "b", State: Running, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if ok, err := w.PauseForDisk(t.Context(), "b"); ok || err == nil || w.DiskPaused("b") {
		t.Fatalf("PauseForDisk = %v, %v, paused %v; want the error and no freeze", ok, err, w.DiskPaused("b"))
	}
}
