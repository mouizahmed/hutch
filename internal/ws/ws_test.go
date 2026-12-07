package ws

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebSocketRoundTripTextBinaryPingAndLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			op, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			if err := c.WriteFrame(op, data); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	c, err := Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	// Text frame
	if err := c.WriteText([]byte(`{"type":"resize","rows":40,"cols":120}`)); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	op, got, err := c.ReadMessage()
	if err != nil || op != OpText || string(got) != `{"type":"resize","rows":40,"cols":120}` {
		t.Fatalf("text echo = (%d, %q, %v)", op, got, err)
	}

	// Ping (handled transparently by server) + large >64 KiB binary frame
	if err := c.WriteFrame(OpPing, []byte("ping")); err != nil {
		t.Fatalf("WriteFrame ping: %v", err)
	}
	large := bytes.Repeat([]byte{0x41, 0x00, 0xff, 0x1b}, 25000) // 100 KiB
	if err := c.WriteBinary(large); err != nil {
		t.Fatalf("WriteBinary: %v", err)
	}
	op, got, err = c.ReadMessage()
	if err != nil || op != OpBinary || !bytes.Equal(got, large) {
		t.Fatalf("binary echo failed: op=%d len=%d err=%v", op, len(got), err)
	}

	// Clean close
	_ = c.Close()
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("expected error after close")
	}
	_ = io.EOF
}
