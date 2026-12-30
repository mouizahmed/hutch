package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A serial console's echo must not wait out the slow poll: input wakes the reader.
func TestFollowFileWakesOnInput(t *testing.T) {
	fast, slow, window := followFast, followSlow, followFastWindow
	followFast, followSlow, followFastWindow = 5*time.Millisecond, 5*time.Second, 20*time.Millisecond
	t.Cleanup(func() { followFast, followSlow, followFastWindow = fast, slow, window })

	path := filepath.Join(t.TempDir(), "console.log")
	if err := os.WriteFile(path, []byte("boot\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	got := make(chan string, 8)
	wake := make(chan struct{}, 1)
	checks := 0
	done := make(chan error, 1)
	go func() {
		done <- followFile(ctx, path, 0, true, func() error { checks++; return nil }, wake, func(b []byte) error {
			got <- string(b)
			return nil
		})
	}()
	if s := <-got; s != "boot\n" {
		t.Fatalf("first read = %q", s)
	}
	// Let the fast window lapse so the reader is in its 5 s slow poll.
	time.Sleep(100 * time.Millisecond)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("# l")
	f.Close()
	wake <- struct{}{}
	select {
	case s := <-got:
		if s != "# l" {
			t.Fatalf("echo = %q", s)
		}
	case <-time.After(time.Second):
		t.Fatal("echo waited for the slow poll")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if checks > 3 {
		t.Fatalf("liveness checked %d times in well under a second", checks)
	}
}

func TestFollowFileGoesOnAfterACutShortLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	if err := os.WriteFile(path, []byte("a long first line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	got := make(chan string, 8)
	go followFile(ctx, path, 0, true, nil, nil, func(b []byte) error { got <- string(b); return nil })
	for _, want := range []string{"a long first line\n", "new\n"} {
		select {
		case s := <-got:
			if s != want {
				t.Fatalf("got %q, want %q", s, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %q", want)
		}
		if err := os.WriteFile(path, []byte("new\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
