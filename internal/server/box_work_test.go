package server

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/mcpserver"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestCopyBoxGitWork(t *testing.T) {
	template, src, dst := t.TempDir(), t.TempDir(), t.TempDir()
	run := func(dir string, stdin []byte, argv ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
		cmd.Dir = dir
		cmd.Stdin = bytes.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				t.Fatalf("%s: %v\n%s", argv[0], err, exit.Stderr)
			}
			t.Fatalf("%s: %v", argv[0], err)
		}
		return out
	}
	git := func(dir string, argv ...string) string {
		t.Helper()
		return string(run(dir, nil, append([]string{"git", "-c", "user.name=Test", "-c", "user.email=test@example.org"}, argv...)...))
	}
	write := func(dir, name string, content []byte, perm os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), content, perm); err != nil {
			t.Fatal(err)
		}
	}
	read := func(dir, name string) []byte {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	git(template, "init", "-q", "-b", "main")
	write(template, ".gitignore", []byte("ignored\n"), 0o644)
	write(template, "tracked", []byte("template\n"), 0o644)
	write(template, "bin", []byte{0, 1, 2}, 0o644)
	git(template, "add", ".")
	git(template, "commit", "-qm", "Template")
	templateCommit := strings.TrimSpace(git(template, "rev-parse", "HEAD"))
	git(src, "clone", "-q", "--no-hardlinks", template, ".")
	git(dst, "clone", "-q", "--no-hardlinks", template, ".")
	git(src, "switch", "-qc", "review/feature")
	write(src, "local-commit", []byte("never pushed\n"), 0o644)
	git(src, "add", "local-commit")
	git(src, "commit", "-qm", "Local commit")
	git(src, "branch", "-M", "review/current")
	git(dst, "remote", "set-url", "origin", filepath.Join(dst, "unreachable"))
	write(src, "tracked", []byte("staged\n"), 0o644)
	write(src, "bin", []byte{0, 1, 3}, 0o644)
	git(src, "add", "tracked", "bin")
	write(src, "tracked", []byte("unstaged\n"), 0o644)
	write(src, "bin", []byte{0, 1, 4}, 0o644)
	write(src, "ignored", []byte("ignore me\n"), 0o644)
	oddName := "-work\nfile"
	write(src, oddName, []byte("new file\n"), 0o755)
	if err := os.Symlink(oddName, filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}

	sourceStatus := git(src, "status", "--porcelain=v1", "-z")
	sourceIndex := read(src, ".git/index")
	work := run(src, nil, "sh", "-ec", captureBoxWorkScript, "sh", templateCommit)
	if !bytes.Equal(read(src, ".git/index"), sourceIndex) {
		t.Fatal("capture changed the source index")
	}
	if got := string(run(dst, work, "sh", "-ec", applyBoxWorkScript(), "sh", "")); got != "review/current\nmain\n" {
		t.Fatalf("applied branch and base = %q", got)
	}
	if got := git(dst, "rev-parse", "HEAD"); got != git(src, "rev-parse", "HEAD") {
		t.Fatalf("destination HEAD = %s, want source HEAD", got)
	}
	if got := git(dst, "status", "--porcelain=v1", "-z"); got != sourceStatus || git(src, "status", "--porcelain=v1", "-z") != sourceStatus {
		t.Fatalf("destination status %q, want unchanged source status %q", got, sourceStatus)
	}
	for _, arg := range [][]string{{"diff", "--binary"}, {"diff", "--binary", "--staged"}} {
		if git(dst, arg...) != git(src, arg...) {
			t.Fatalf("differs after %v", arg)
		}
	}
	if got := read(dst, oddName); !bytes.Equal(got, read(src, oddName)) {
		t.Errorf("untracked file = %q", got)
	}
	if info, err := os.Stat(filepath.Join(dst, oddName)); err != nil || info.Mode().Perm() != 0o755 {
		t.Errorf("untracked executable mode = %v, %v", info, err)
	}
	if got, err := os.Readlink(filepath.Join(dst, "link")); got != oddName || err != nil {
		t.Errorf("untracked symlink = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "ignored")); !os.IsNotExist(err) {
		t.Errorf("ignored file appeared in the destination: %v", err)
	}

	// A worktree's work is its own, found by its branch.
	git(src, "worktree", "add", "-q", "-b", "side", filepath.Join(t.TempDir(), "a side"), templateCommit)
	list := strings.Split(git(src, "worktree", "list", "--porcelain"), "\nworktree ")
	side, _, _ := strings.Cut(list[len(list)-1], "\n")
	write(side, "side-file", []byte("side\n"), 0o644)
	other := t.TempDir()
	git(other, "clone", "-q", "--no-hardlinks", template, ".")
	work = run(src, nil, "sh", "-ec", captureBoxWorkScript, "sh", templateCommit, "side")
	if got := string(run(other, work, "sh", "-ec", applyBoxWorkScript(), "sh", "main")); got != "side\nmain\n" {
		t.Fatalf("worktree branch and base = %q", got)
	}
	if got := git(other, "status", "--porcelain=v1", "-z"); got != "?? side-file\x00" {
		t.Fatalf("worktree status = %q", got)
	}

	// A repository inside the checkout goes too, whole. A linked worktree there
	// can't, and is named.
	git(src, "init", "-q", "a dir/inner")
	inner := filepath.Join(src, "a dir", "inner")
	write(inner, "a", []byte("a\n"), 0o644)
	git(inner, "add", "a")
	git(inner, "commit", "-qm", "Inner")
	write(inner, "dirty", []byte("dirty\n"), 0o644)
	git(src, "worktree", "add", "-q", "-b", "within", "within", templateCommit)
	nested := t.TempDir()
	git(nested, "clone", "-q", "--no-hardlinks", template, ".")
	capture := exec.CommandContext(t.Context(), "sh", "-ec", captureBoxWorkScript, "sh", templateCommit)
	var warned bytes.Buffer
	capture.Dir, capture.Stderr = src, &warned
	work, err := capture.Output()
	if err != nil {
		t.Fatalf("capture: %v: %s", err, warned.String())
	}
	if !strings.Contains(warned.String(), "warning: within is a linked worktree") {
		t.Errorf("warned %q", warned.String())
	}
	run(nested, work, "sh", "-ec", applyBoxWorkScript(), "sh", "main")
	copied := filepath.Join(nested, "a dir", "inner")
	if got := git(copied, "log", "--format=%s"); got != "Inner\n" {
		t.Errorf("nested log = %q", got)
	}
	if got := string(read(copied, "dirty")); got != "dirty\n" {
		t.Errorf("nested file = %q", got)
	}
	if _, err := os.Stat(filepath.Join(nested, "within")); !os.IsNotExist(err) {
		t.Errorf("the linked worktree appeared: %v", err)
	}
	git(src, "worktree", "remove", "--force", "within")
	if err := os.RemoveAll(filepath.Join(src, "a dir")); err != nil {
		t.Fatal(err)
	}

	// The repo's default branch name is preserved even when its commit is
	// already in the template and there is no bundle to fetch.
	git(src, "reset", "-q", "--hard", templateCommit)
	git(src, "switch", "-q", "main")
	work = run(src, nil, "sh", "-ec", captureBoxWorkScript, "sh", templateCommit)
	clean := t.TempDir()
	git(clean, "clone", "-q", "--no-hardlinks", template, ".")
	if got := string(run(clean, work, "sh", "-ec", applyBoxWorkScript(), "sh", "main")); got != "main\nmain\n" {
		t.Fatalf("default branch and base = %q", got)
	}
}

func TestCreateFromBoxAccess(t *testing.T) {
	s := newTestServer(t)
	const request = `{"id":"copy","work_from":"source"}`
	scoped := &api.APIToken{Scopes: []string{"boxes:read", "boxes:write"}, Boxes: []string{"copy"}}
	reply := idemCall(t, s.httpCreateBox, scoped, "/v1/boxes", "", "", request)
	if reply.status != 403 || reply.body["error"] != "forbidden: this token can't reach source" {
		t.Fatalf("HTTP status=%d response=%v", reply.status, reply.body)
	}
	reply = idemCall(t, s.httpCreateBox, scoped, "/v1/boxes", "", "", `{"id":"copy","work_from":"source","dry_run":true}`)
	if reply.status != 403 || reply.body["error"] != "forbidden: this token can't reach source" {
		t.Fatalf("HTTP dry run status=%d response=%v", reply.status, reply.body)
	}
	srv := mcpserver.New(&tokenMCPBackend{s: s, tok: scoped}, "test")
	result, _ := srv.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hutch_create_box","arguments":`+request+`}}`))
	if !bytes.Contains(result, []byte(`"isError":true`)) || !bytes.Contains(result, []byte("this token can't reach source")) {
		t.Fatalf("MCP response=%s", result)
	}

	both := &api.APIToken{Scopes: scoped.Scopes, Boxes: []string{"source", "copy"}}
	req := createBoxHTTPRequest{ID: "copy", WorkFrom: "source"}
	if _, status, err := s.createBoxFromReq(t.Context(), both, req); status != 403 || !strings.Contains(err.Error(), "can't start environment boxes") {
		t.Fatalf("box-scoped creation status=%d err=%v", status, err)
	}

	admin := &api.APIToken{Scopes: []string{"admin"}}
	req.Branch = "override"
	if _, status, err := s.createBoxFromReq(t.Context(), admin, req); status != 400 || err == nil {
		t.Fatalf("conflicting branch status=%d err=%v", status, err)
	}
	req.Branch = ""
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "test-worker"}, rpc.Mux{}, nil)
	if err := s.store.putBox(api.Box{ID: "source", Worker: "w1", State: api.BoxAsleep}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.addTestEnvironment("test/environment", "environment"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putMeta("source", boxMeta{environment: "test/environment"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.createBoxFromReq(t.Context(), admin, req); rpc.KindOf(err) != rpc.Conflict {
		t.Fatalf("sleeping source error=%v, want conflict", err)
	}
	if source, err := s.store.box("source"); err != nil || source.State != api.BoxAsleep {
		t.Fatalf("source = %+v, %v, want still asleep", source, err)
	}
}
