package wire

import (
	"bytes"
	"strings"
	"testing"
)

type sampleFrame struct {
	Type string `json:"type"`
	Data []byte `json:"data,omitempty"`
}

func TestWriteReadRoundTripAndLimits(t *testing.T) {
	var buf bytes.Buffer
	want := sampleFrame{Type: "stdout", Data: []byte("hello world")}
	if err := Write(&buf, want); err != nil {
		t.Fatal(err)
	}
	var got sampleFrame
	if err := Read(&buf, &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != want.Type || !bytes.Equal(got.Data, want.Data) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if err := WriteMax(&buf, want, 8); err == nil {
		t.Fatal("expected maxFrame error on write")
	}
	buf.Reset()
	if err := WriteMax(&buf, want, 1024); err != nil {
		t.Fatal(err)
	}
	if err := ReadMax(&buf, &got, 8); err == nil {
		t.Fatal("expected maxFrame error on read")
	}
	for _, bad := range []int{0, -1} {
		if err := WriteMax(&buf, want, bad); err == nil {
			t.Fatalf("expected error for WriteMax maxFrame=%d", bad)
		}
		if err := ReadMax(&buf, &got, bad); err == nil {
			t.Fatalf("expected error for ReadMax maxFrame=%d", bad)
		}
	}
}

type countWriter struct {
	buf    bytes.Buffer
	writes int
}

func (w *countWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.buf.Write(p)
}

func TestWriteMaxSingleWrite(t *testing.T) {
	var cw countWriter
	want := sampleFrame{Type: "stdout", Data: []byte("hello")}
	if err := Write(&cw, want); err != nil {
		t.Fatal(err)
	}
	if cw.writes != 1 {
		t.Fatalf("expected 1 Write call, got %d", cw.writes)
	}
	var got sampleFrame
	if err := Read(&cw.buf, &got); err != nil {
		t.Fatal(err)
	}
	if got.Type != want.Type || !bytes.Equal(got.Data, want.Data) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func FuzzReadMax(f *testing.F) {
	var valid bytes.Buffer
	_ = Write(&valid, sampleFrame{Type: "stdout", Data: []byte("abc")})
	f.Add(valid.Bytes(), 1024)
	f.Add([]byte{0, 0, 0, 2, '{', '}'}, 1024)
	f.Add([]byte{0, 0, 0, 10, '{'}, 1024)
	f.Add([]byte{0xff, 0xff, 0xff, 0xff}, 1024)
	f.Add([]byte{}, 0)
	f.Add([]byte{0, 0, 0, 2, '{', '}'}, -5)
	f.Fuzz(func(t *testing.T, data []byte, maxFrame int) {
		if maxFrame > 1<<20 {
			maxFrame = 1 << 20
		}
		var out sampleFrame
		_ = ReadMax(bytes.NewReader(data), &out, maxFrame)
	})
}

func BenchmarkWriteReadSmall(b *testing.B) {
	msg := sampleFrame{Type: "stdout", Data: []byte(strings.Repeat("x", 128))}
	var buf bytes.Buffer
	var out sampleFrame
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		buf.Reset()
		if err := Write(&buf, msg); err != nil {
			b.Fatal(err)
		}
		if err := Read(&buf, &out); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWriteRead64KiB(b *testing.B) {
	msg := sampleFrame{Type: "stdout", Data: bytes.Repeat([]byte("a"), 64<<10)}
	var buf bytes.Buffer
	var out sampleFrame
	b.SetBytes(64 << 10)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		buf.Reset()
		if err := Write(&buf, msg); err != nil {
			b.Fatal(err)
		}
		if err := Read(&buf, &out); err != nil {
			b.Fatal(err)
		}
	}
}
