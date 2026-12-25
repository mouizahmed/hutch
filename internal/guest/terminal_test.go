//go:build linux

package guest

import (
	"fmt"
	"runtime"
	"strconv"
	"testing"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// The pty library once handed the kernel the address of a variable as an integer.
// A collection that shrank the stack before the call left it pointing at the old
// one, so a new terminal was named /dev/pts/0 and its size was lost (HUTCH-380).
func TestTerminalAsTheStackShrinks(t *testing.T) {
	stop, done := make(chan struct{}), make(chan struct{})
	defer func() { close(stop); <-done }()
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	}()
	want := pty.Winsize{Rows: 40, Cols: 120}
	for i := range 2000 {
		errs := make(chan error)
		go func() {
			grow(16 + i%64) // a stack that the collector may shrink
			m, s, err := pty.Open()
			if err != nil {
				errs <- err
				return
			}
			defer m.Close()
			defer s.Close()
			size := want
			if err := pty.Setsize(m, &size); err != nil {
				errs <- err
				return
			}
			n, err := unix.IoctlGetInt(int(m.Fd()), unix.TIOCGPTN)
			if err != nil {
				errs <- err
				return
			}
			got, err := unix.IoctlGetWinsize(int(m.Fd()), unix.TIOCGWINSZ)
			if err == nil && (s.Name() != "/dev/pts/"+strconv.Itoa(n) || got.Row != want.Rows || got.Col != want.Cols) {
				err = fmt.Errorf("terminal %d was opened as %s, sized %dx%d", n, s.Name(), got.Row, got.Col)
			}
			errs <- err
		}()
		if err := <-errs; err != nil {
			t.Fatalf("terminal %d of the run: %v", i+1, err)
		}
	}
}

//go:noinline
func grow(frames int) byte {
	var b [512]byte
	if frames > 0 {
		b[frames%len(b)] = grow(frames - 1)
	}
	return b[0]
}
