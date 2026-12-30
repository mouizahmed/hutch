package worker

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestAConsoleLogIsKeptShort(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	if err := os.MkdirAll(filepath.Dir(w.ConsolePath("b")), 0o755); err != nil {
		t.Fatal(err)
	}
	// As the VM or sandbox holds it.
	console, err := os.OpenFile(w.ConsolePath("b"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer console.Close()
	console.Write(bytes.Repeat([]byte("a"), maxConsoleBytes))
	console.WriteString("the end\n")
	if err := w.TrimConsole("b"); err != nil {
		t.Fatal(err)
	}
	console.WriteString("after\n")
	got, err := os.ReadFile(w.ConsolePath("b"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != keptConsoleBytes+len("after\n") || !bytes.HasSuffix(got, []byte("the end\nafter\n")) {
		t.Fatalf("%d bytes, ending %q", len(got), got[max(0, len(got)-20):])
	}
}
