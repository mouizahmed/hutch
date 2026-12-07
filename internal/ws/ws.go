// Package ws implements a minimal, pure-stdlib RFC 6455 WebSocket server and
// client transport for Hutch's HTTP API terminal streaming and tests.
package ws

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// Opcodes defined by RFC 6455 section 5.2.
	OpContinuation = 0x0
	OpText         = 0x1
	OpBinary       = 0x2
	OpClose        = 0x8
	OpPing         = 0x9
	OpPong         = 0xA

	wsGUID            = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxFramePayload   = 4 << 20 // 4 MiB per message cap
)

// Conn is an RFC 6455 WebSocket connection. Reads must be called from a single
// goroutine; writes are safe for concurrent use.
type Conn struct {
	conn     net.Conn
	br       *bufio.Reader
	isServer bool

	wmu       sync.Mutex
	closeOnce sync.Once
}

// Upgrade upgrades an incoming HTTP/1.1 request to a WebSocket connection.
func Upgrade(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	if r.Method != http.MethodGet {
		http.Error(w, "websocket upgrade requires GET", http.StatusMethodNotAllowed)
		return nil, errors.New("websocket upgrade requires GET")
	}
	if !headerContainsToken(r.Header.Get("Connection"), "upgrade") ||
		!strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		http.Error(w, "missing websocket upgrade headers", http.StatusBadRequest)
		return nil, errors.New("missing websocket upgrade headers")
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "unsupported Sec-WebSocket-Version", http.StatusUpgradeRequired)
		return nil, errors.New("unsupported Sec-WebSocket-Version")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("missing Sec-WebSocket-Key")
	}

	rc := http.NewResponseController(w)
	conn, rw, err := rc.Hijack()
	if err != nil {
		return nil, fmt.Errorf("websocket hijack: %w", err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	accept := computeAccept(key)
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := conn.Write([]byte(resp)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &Conn{conn: conn, br: rw.Reader, isServer: true}, nil
}

// Dial connects a WebSocket client to rawURL (ws:// or http://) with optional headers.
func Dial(ctx context.Context, rawURL string, hdr http.Header) (*Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		switch u.Scheme {
		case "wss", "https":
			host += ":443"
		default:
			host += ":80"
		}
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}

	keyBytes := make([]byte, 16)
	_, _ = rand.Read(keyBytes)
	key := base64.StdEncoding.EncodeToString(keyBytes)

	reqURI := u.RequestURI()
	var sb strings.Builder
	fmt.Fprintf(&sb, "GET %s HTTP/1.1\r\n", reqURI)
	fmt.Fprintf(&sb, "Host: %s\r\n", u.Host)
	sb.WriteString("Upgrade: websocket\r\n")
	sb.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&sb, "Sec-WebSocket-Key: %s\r\n", key)
	sb.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vals := range hdr {
		for _, v := range vals {
			fmt.Fprintf(&sb, "%s: %s\r\n", k, v)
		}
	}
	sb.WriteString("\r\n")

	if _, err := conn.Write([]byte(sb.String())); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("websocket handshake failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")) != computeAccept(key) {
		_ = conn.Close()
		return nil, errors.New("websocket handshake: invalid Sec-WebSocket-Accept")
	}
	return &Conn{conn: conn, br: br, isServer: false}, nil
}

// ReadMessage reads the next complete text or binary WebSocket message,
// handling fragmentation, Ping/Pong control frames, and Close frames.
func (c *Conn) ReadMessage() (opcode byte, payload []byte, err error) {
	var (
		msgOp  byte
		msgBuf []byte
	)
	for {
		fin, op, frame, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch op {
		case OpPing:
			_ = c.WriteFrame(OpPong, frame)
			continue
		case OpPong:
			continue
		case OpClose:
			_ = c.WriteFrame(OpClose, nil)
			return 0, nil, io.EOF
		case OpText, OpBinary:
			if msgOp != 0 {
				return 0, nil, errors.New("websocket: unexpected data frame mid-fragment")
			}
			msgOp = op
			msgBuf = append(msgBuf, frame...)
		case OpContinuation:
			if msgOp == 0 {
				return 0, nil, errors.New("websocket: unexpected continuation frame")
			}
			msgBuf = append(msgBuf, frame...)
		default:
			return 0, nil, fmt.Errorf("websocket: unsupported opcode %d", op)
		}
		if len(msgBuf) > maxFramePayload {
			return 0, nil, errors.New("websocket: message exceeds maximum size")
		}
		if fin {
			return msgOp, msgBuf, nil
		}
	}
}

func (c *Conn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = hdr[0]&0x80 != 0
	op = hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	if c.isServer && !masked {
		return false, 0, nil, errors.New("websocket: client frames must be masked")
	}
	if !c.isServer && masked {
		return false, 0, nil, errors.New("websocket: server frames must not be masked")
	}
	var length uint64 = uint64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > maxFramePayload {
		return false, 0, nil, errors.New("websocket: frame exceeds maximum size")
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload = make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return fin, op, payload, nil
}

// WriteText writes a UTF-8 text message frame.
func (c *Conn) WriteText(data []byte) error {
	return c.WriteFrame(OpText, data)
}

// WriteBinary writes a binary message frame.
func (c *Conn) WriteBinary(data []byte) error {
	return c.WriteFrame(OpBinary, data)
}

// WriteFrame writes a single FIN WebSocket frame safely under the write lock.
func (c *Conn) WriteFrame(op byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()

	var hdr [14]byte
	hdr[0] = 0x80 | (op & 0x0f)
	n := 2
	maskBit := byte(0)
	if !c.isServer {
		maskBit = 0x80
	}
	l := len(payload)
	switch {
	case l < 126:
		hdr[1] = maskBit | byte(l)
	case l <= 65535:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(l))
		n = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(l))
		n = 10
	}

	var out []byte
	if !c.isServer {
		var maskKey [4]byte
		_, _ = rand.Read(maskKey[:])
		copy(hdr[n:n+4], maskKey[:])
		n += 4
		out = make([]byte, l)
		for i := range payload {
			out[i] = payload[i] ^ maskKey[i%4]
		}
	} else {
		out = payload
	}

	// Coalesce header + payload into one write to avoid Nagle/delayed-ACK latency.
	frame := make([]byte, n+len(out))
	copy(frame, hdr[:n])
	copy(frame[n:], out)
	_, err := c.conn.Write(frame)
	return err
}

// Close sends a best-effort close frame and immediately unblocks any pending reads.
func (c *Conn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		_ = c.conn.SetWriteDeadline(time.Now().Add(250 * time.Millisecond))
		_ = c.WriteFrame(OpClose, nil)
		_ = c.conn.SetDeadline(time.Now())
		err = c.conn.Close()
	})
	return err
}

func computeAccept(key string) string {
	h := sha1.New()
	_, _ = h.Write([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func headerContainsToken(headerVal, token string) bool {
	for _, part := range strings.Split(headerVal, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}
