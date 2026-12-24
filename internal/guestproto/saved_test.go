package guestproto

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A connection that a save or a stop ends is reset, so that nothing of it is
// sent again to what wakes at the box's address (HUTCH-350).
func TestSavedConnectionsAreReset(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	saved := filepath.Join(t.TempDir(), "saved")
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn := watch(raw, saved, savedAt(saved))
	defer conn.Close()
	box, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	if err := os.WriteFile(saved, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	box.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := box.Read(make([]byte, 1)); !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("the box's end read %v, want a reset", err)
	}
}
