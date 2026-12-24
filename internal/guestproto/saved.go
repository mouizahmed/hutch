package guestproto

import (
	"net"
	"os"
	"sync"
	"time"
)

// A save resets a box's vsock connections, and a sleep takes its network away,
// without the host's end hearing of either. Its machine rewrites a file when it
// does one (Client.Saved), and a connection opened before that is closed.
type connection struct {
	net.Conn
	saved string
	at    time.Time
	done  chan struct{}
	once  sync.Once
}

const savedPoll = 100 * time.Millisecond

func savedAt(path string) time.Time {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

func watch(conn net.Conn, path string, at time.Time) net.Conn {
	c := &connection{Conn: conn, saved: path, at: at, done: make(chan struct{})}
	go func() {
		t := time.NewTicker(savedPoll)
		defer t.Stop()
		for {
			select {
			case <-c.done:
				return
			case <-t.C:
				if Lost(c) {
					c.Close()
					return
				}
			}
		}
	}()
	return c
}

// Close resets a connection that a save or a stop ended. A FIN the box never
// acknowledged would be sent again to what wakes at its address, and a restored
// gVisor guest that gets one on a connection from before never answers its
// source port again (HUTCH-350).
func (c *connection) Close() error {
	c.once.Do(func() { close(c.done) })
	if tcp, ok := c.Conn.(*net.TCPConn); ok && Lost(c) {
		tcp.SetLinger(0)
	}
	return c.Conn.Close()
}

// Lost says whether the box was saved or stopped since conn was opened, which
// ends it.
func Lost(conn net.Conn) bool {
	c, ok := conn.(*connection)
	return ok && !savedAt(c.saved).Equal(c.at)
}
