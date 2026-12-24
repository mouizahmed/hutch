package durable

import (
	"bytes"
	"context"
	"testing"

	"github.com/mouizahmed/hutch/internal/bucket"
)

func BenchmarkAllZero4MiB(b *testing.B) {
	buf := make([]byte, ChunkSize)
	b.SetBytes(ChunkSize)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !allZero(buf) {
			b.Fatal("expected all zero")
		}
	}
}

func BenchmarkChunkID4MiB(b *testing.B) {
	k := NewKey().EnvironmentKey("github.com/me/app")
	buf := bytes.Repeat([]byte("abcdefgh01234567"), ChunkSize/16)
	b.SetBytes(ChunkSize)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = k.ChunkID(buf)
	}
}

func BenchmarkSealOpen1MiB(b *testing.B) {
	k := NewKey().EnvironmentKey("github.com/me/app")
	plain := bytes.Repeat([]byte("abcdefgh01234567"), (1<<20)/16)
	b.SetBytes(int64(len(plain)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		sealed := k.Seal("chunk-1", plain)
		if _, err := k.Open("chunk-1", sealed); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPutFileDedupe(b *testing.B) {
	ctx := context.Background()
	mem := bucket.NewMem()
	s := &Store{Bucket: mem}
	k := NewKey().EnvironmentKey("github.com/me/app")
	data := make([]byte, 4*ChunkSize)
	for i := range 4 {
		chunk := data[i*ChunkSize : (i+1)*ChunkSize]
		for j := range chunk {
			chunk[j] = byte((i*31 + j*17) & 0xff)
		}
	}
	r := bytes.NewReader(data)
	if _, _, err := s.PutFile(ctx, k, r, int64(len(data)), nil, nil); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, _, err := s.PutFile(ctx, k, r, int64(len(data)), nil, nil); err != nil {
			b.Fatal(err)
		}
	}
}
