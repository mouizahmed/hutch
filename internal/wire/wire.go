package wire

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

// MaxFrame bounds frames from guests, which are untrusted. MaxRPCFrame bounds calls
// between the CLI, server, and workers, which carry user layers and environment secrets.
const (
	MaxFrame    = 4 << 20
	MaxRPCFrame = 64 << 20

	maxPooledFrameBuf = 256 << 10
)

type writeBuf struct {
	buf bytes.Buffer
	enc *json.Encoder
}

var writeBufPool = sync.Pool{
	New: func() any {
		wb := &writeBuf{}
		wb.enc = json.NewEncoder(&wb.buf)
		return wb
	},
}

var readBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4096)
		return &b
	},
}

// Write sends v as one frame: a 4-byte big-endian length, then JSON.
func Write(w io.Writer, v any) error { return WriteMax(w, v, MaxFrame) }

func Read(r io.Reader, v any) error { return ReadMax(r, v, MaxFrame) }

func WriteMax(w io.Writer, v any, maxFrame int) error {
	if maxFrame <= 0 {
		return fmt.Errorf("invalid maxFrame %d", maxFrame)
	}
	wb := writeBufPool.Get().(*writeBuf)
	wb.buf.Reset()
	defer func() {
		if wb.buf.Cap() <= maxPooledFrameBuf {
			wb.buf.Reset()
			writeBufPool.Put(wb)
		}
	}()
	var hdr [4]byte
	wb.buf.Write(hdr[:])
	if err := wb.enc.Encode(v); err != nil {
		return err
	}
	b := wb.buf.Bytes()
	if len(b) > 4 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	n := len(b) - 4
	if n > maxFrame {
		return fmt.Errorf("frame of %d bytes exceeds %d", n, maxFrame)
	}
	binary.BigEndian.PutUint32(b[:4], uint32(n))
	_, err := w.Write(b)
	return err
}

func ReadMax(r io.Reader, v any, maxFrame int) error {
	if maxFrame <= 0 {
		return fmt.Errorf("invalid maxFrame %d", maxFrame)
	}
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if int64(n) > int64(maxFrame) {
		return fmt.Errorf("frame of %d bytes exceeds %d", n, maxFrame)
	}
	if int(n) <= maxPooledFrameBuf {
		bp := readBufPool.Get().(*[]byte)
		b := *bp
		if cap(b) < int(n) {
			b = make([]byte, n)
		} else {
			b = b[:n]
		}
		_, err := io.ReadFull(r, b)
		if err == nil {
			err = json.Unmarshal(b, v)
		}
		if cap(b) <= maxPooledFrameBuf {
			*bp = b[:0]
			readBufPool.Put(bp)
		}
		return err
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
