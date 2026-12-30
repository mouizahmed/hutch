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
	// rawFrame, set in a frame's length, says its payload is not JSON.
	rawFrame = 1 << 31
)

// A message carrying bulk data, such as a command's output, can travel as the
// data itself: base64 inside JSON costs more than moving it does. RawFrame
// returns a nil head when the message goes as JSON.
type (
	rawWriter interface{ RawFrame() (head, data []byte) }
	rawReader interface{ ParseFrame(payload []byte) error }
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
	var flag uint32
	var head, data []byte
	if r, ok := v.(rawWriter); ok {
		head, data = r.RawFrame()
	}
	if head != nil {
		flag = rawFrame
		wb.buf.Write(head)
		wb.buf.Write(data)
	} else if err := wb.enc.Encode(v); err != nil {
		return err
	}
	b := wb.buf.Bytes()
	if flag == 0 && len(b) > 4 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	n := len(b) - 4
	if n > maxFrame {
		return fmt.Errorf("frame of %d bytes exceeds %d", n, maxFrame)
	}
	binary.BigEndian.PutUint32(b[:4], uint32(n)|flag)
	_, err := w.Write(b)
	return err
}

func ReadMax(r io.Reader, v any, maxFrame int) error {
	return read(r, v, maxFrame, maxFrame)
}

// ReadJSONMax is Read with a smaller bound on a frame that is JSON, which can
// take many times its size in memory to decode.
func ReadJSONMax(r io.Reader, v any, maxJSON int) error { return read(r, v, MaxFrame, maxJSON) }

func read(r io.Reader, v any, maxFrame, maxJSON int) error {
	if maxFrame <= 0 {
		return fmt.Errorf("invalid maxFrame %d", maxFrame)
	}
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	raw := n&rawFrame != 0
	n &^= rawFrame
	if !raw {
		maxFrame = min(maxFrame, maxJSON)
	}
	if int64(n) > int64(maxFrame) {
		return fmt.Errorf("frame of %d bytes exceeds %d", n, maxFrame)
	}
	if raw {
		p, ok := v.(rawReader)
		if !ok {
			return fmt.Errorf("unexpected raw frame")
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return err
		}
		return p.ParseFrame(b)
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
