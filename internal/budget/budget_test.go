//go:build !race

package budget

import (
	"bytes"
	"fmt"
	"go/format"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const root = "../.."

// Every Go file is formatted, whatever its build tags, and what isn't a test
// stays within its lines.
func TestSource(t *testing.T) {
	code, comments := 0, 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name := d.Name(); d.IsDir() && path != root && (strings.HasPrefix(name, ".") || name == "private" || name == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if formatted, err := format.Source(src); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		} else if !bytes.Equal(src, formatted) {
			t.Errorf("%s isn't formatted: run gofmt -w on it", strings.TrimPrefix(path, root+"/"))
		}
		if strings.HasSuffix(path, "_test.go") {
			return nil
		}
		var s scanner.Scanner
		file := token.NewFileSet().AddFile(path, -1, len(src))
		s.Init(file, src, nil, scanner.ScanComments)
		isCode, isComment := map[int]bool{}, map[int]bool{}
		for {
			pos, tok, lit := s.Scan()
			if tok == token.EOF {
				break
			}
			// The scanner's own, at a line's end.
			if tok == token.SEMICOLON && lit == "\n" {
				continue
			}
			lines := isCode
			if tok == token.COMMENT {
				lines = isComment
			}
			first := file.Line(pos)
			for line := range strings.Count(lit, "\n") + 1 {
				lines[first+line] = true
			}
		}
		code, comments = code+len(isCode), comments+len(isComment)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	Check(t, "go_lines", code)
	Check(t, "go_comment_lines", comments)
}

func TestDependencies(t *testing.T) {
	mod, err := os.ReadFile(root + "/go.mod")
	if err != nil {
		t.Fatal(err)
	}
	direct, inRequire := 0, false
	for line := range strings.Lines(string(mod)) {
		f := strings.Fields(line)
		switch {
		case len(f) == 0 || f[0] == "//":
		case f[0] == "require" && f[1] == "(":
			inRequire = true
		case f[0] == ")":
			inRequire = false
		case (inRequire || f[0] == "require") && !strings.Contains(line, "// indirect"):
			direct++
		}
	}
	Check(t, "direct_dependencies", direct)
}

// Built as scripts/release-machine.sh and release-clients.sh build them.
func TestBinarySizes(t *testing.T) {
	out := t.TempDir()
	cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags", "-s -w", "-o", out, "./cmd/hutchd", "./cmd/hutch", "./cmd/hutch-guest")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, msg)
	}
	for _, name := range []string{"hutchd", "hutch", "hutch-guest"} {
		fi, err := os.Stat(filepath.Join(out, name))
		if err != nil {
			t.Fatal(err)
		}
		Check(t, strings.ReplaceAll(name, "-", "_")+"_bytes", int(fi.Size()))
	}
}

func TestConsoleSize(t *testing.T) {
	size := 0
	err := filepath.WalkDir(root+"/internal/webui/dist", func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err == nil {
			size += int(fi.Size())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	Check(t, "console_bytes", size)
}
