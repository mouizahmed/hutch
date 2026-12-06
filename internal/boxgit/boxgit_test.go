package boxgit

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// local runs Git in dir, as a box's exec would in /workspace.
func local(dir string) Run {
	return func(ctx context.Context, argv, env []string) ([]byte, []byte, int, error) {
		c := exec.CommandContext(ctx, argv[0], argv[1:]...)
		c.Dir = dir
		c.Env = append(os.Environ(), append([]string{"GIT_CONFIG_NOSYSTEM=1", "HOME=" + dir}, env...)...)
		var out, errOut bytes.Buffer
		c.Stdout, c.Stderr = &out, &errOut
		err := c.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return out.Bytes(), errOut.Bytes(), exit.ExitCode(), nil
		}
		return out.Bytes(), errOut.Bytes(), 0, err
	}
}

func repo(t *testing.T) (string, Run) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	run := local(dir)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"config", "user.email", "t@example.com"}, {"config", "user.name", "t"}} {
		if _, err := git(t.Context(), run, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	return dir, run
}

func write(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func find(s Status, path string, k Kind) (File, bool) {
	for _, f := range s.Files {
		if f.Path == path && f.Kind == k {
			return f, true
		}
	}
	return File{}, false
}

// A repository with no commit yet: new files are untracked, then staged, and
// unstaging one doesn't need a HEAD.
func TestUnborn(t *testing.T) {
	ctx := t.Context()
	dir, run := repo(t)
	write(t, dir, "a b.txt", "one\n")
	s, err := GetStatus(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	f, ok := find(s, "a b.txt", Untracked)
	if !s.Unborn || s.Branch != "main" || !ok {
		t.Fatalf("status: %+v", s)
	}
	d, err := GetDiff(ctx, run, f, 0)
	if err != nil || !strings.Contains(d.Text, "+one") {
		t.Fatalf("untracked diff: %q %v", d.Text, err)
	}
	if err := StageFile(ctx, run, f); err != nil {
		t.Fatal(err)
	}
	s, _ = GetStatus(ctx, run)
	f, ok = find(s, "a b.txt", Staged)
	if !ok || !s.Staged() {
		t.Fatalf("after staging: %+v", s)
	}
	if err := UnstageFile(ctx, run, f, s.Unborn); err != nil {
		t.Fatal(err)
	}
	if s, _ = GetStatus(ctx, run); s.Staged() {
		t.Fatalf("after unstaging: %+v", s)
	}
}

// One file staged and then edited again shows in both groups; a hunk stages on
// its own; a hunk of a file that changed since it was shown is refused; reading
// writes nothing.
func TestHunksAndStale(t *testing.T) {
	ctx := t.Context()
	dir, run := repo(t)
	var lines []string
	for i := range 30 {
		lines = append(lines, "line "+string(rune('a'+i%26)))
	}
	write(t, dir, "f.txt", strings.Join(lines, "\n")+"\n")
	write(t, dir, "old.txt", "moving\n")
	write(t, dir, "bin.dat", "\x00\x01\x02")
	for _, args := range [][]string{{"add", "."}, {"commit", "-q", "-m", "first"}} {
		if _, err := git(ctx, run, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Two separate edits: two hunks.
	lines[1], lines[25] = "changed near the top", "changed near the end"
	write(t, dir, "f.txt", strings.Join(lines, "\n")+"\n")
	if _, err := git(ctx, run, nil, "mv", "old.txt", "new.txt"); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "bin.dat", "\x00\x03")

	index := filepath.Join(dir, ".git", "index")
	before, _ := os.Stat(index)
	s, err := GetStatus(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := find(s, "f.txt", Unstaged)
	d, err := GetDiff(ctx, run, f, 0)
	if err != nil || len(d.Hunks) != 2 {
		t.Fatalf("diff: %d hunks, %v\n%s", len(d.Hunks), err, d.Text)
	}
	if after, _ := os.Stat(index); !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("reading status and a diff wrote the index")
	}
	if r, ok := find(s, "new.txt", Staged); !ok || r.Orig != "old.txt" || r.Code != 'R' {
		t.Fatalf("rename: %+v", s.Files)
	}
	b, _ := find(s, "bin.dat", Unstaged)
	if bd, err := GetDiff(ctx, run, b, 0); err != nil || !bd.Binary || len(bd.Hunks) != 0 {
		t.Fatalf("binary: %+v %v", bd, err)
	}

	if err := StageHunk(ctx, run, f, d.Revision, 0); err != nil {
		t.Fatal(err)
	}
	s, _ = GetStatus(ctx, run)
	staged, ok1 := find(s, "f.txt", Staged)
	_, ok2 := find(s, "f.txt", Unstaged)
	if !ok1 || !ok2 {
		t.Fatalf("one hunk staged: want f.txt in both groups: %+v", s.Files)
	}
	sd, _ := GetDiff(ctx, run, staged, 0)
	if !strings.Contains(sd.Text, "near the top") || strings.Contains(sd.Text, "near the end") {
		t.Fatalf("staged diff:\n%s", sd.Text)
	}

	// The worktree moves on: the revision shown no longer applies.
	f, _ = find(s, "f.txt", Unstaged)
	shown, _ := GetDiff(ctx, run, f, 0)
	lines[25] = "edited again"
	write(t, dir, "f.txt", strings.Join(lines, "\n")+"\n")
	if err := StageHunk(ctx, run, f, shown.Revision, 0); !errors.Is(err, ErrStale) {
		t.Fatalf("a stale hunk: %v", err)
	}

	// Unstaging the staged hunk puts the index back.
	if err := StageHunk(ctx, run, staged, sd.Revision, 0); err != nil {
		t.Fatal(err)
	}
	s, _ = GetStatus(ctx, run)
	if _, ok := find(s, "f.txt", Staged); ok {
		t.Fatalf("after unstaging the hunk: %+v", s.Files)
	}

	if _, err := Commit(ctx, run, "  ", s.Index); err == nil {
		t.Fatal("an empty message committed")
	}
	// Something staged after the index was shown stops the commit.
	write(t, dir, "late.txt", "late\n")
	if _, err := git(ctx, run, nil, "add", "late.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := Commit(ctx, run, "move old to new", s.Index); !errors.Is(err, ErrStaleIndex) {
		t.Fatalf("a commit of a changed index: %v", err)
	}
	if _, err := git(ctx, run, nil, "rm", "--cached", "-q", "late.txt"); err != nil {
		t.Fatal(err)
	}
	s, _ = GetStatus(ctx, run)
	got, err := Commit(ctx, run, "move old to new", s.Index)
	if err != nil || !strings.HasSuffix(got, "move old to new") {
		t.Fatalf("commit: %q %v", got, err)
	}
	s, _ = GetStatus(ctx, run)
	if s.Staged() {
		t.Fatal("the commit left something staged")
	}
	if _, ok := find(s, "f.txt", Unstaged); !ok {
		t.Fatal("the commit took unstaged work")
	}
}

// A long diff is cut at the limit, and its last, partial hunk isn't offered.
func TestDiffLimit(t *testing.T) {
	var b strings.Builder
	b.WriteString("diff --git a/x b/x\n--- a/x\n+++ b/x\n")
	for range 3 {
		b.WriteString("@@ -1 +1 @@\n-a\n+b\n")
	}
	// Cut between hunks: the complete ones stay.
	if d := parseDiff([]byte(b.String()), 60); !d.Cut || len(d.Hunks) != 1 {
		t.Fatalf("cut between hunks: %d hunks, cut %v", len(d.Hunks), d.Cut)
	}
	// Cut inside the second hunk: only the first stays.
	if d := parseDiff([]byte(b.String()), 64); !d.Cut || len(d.Hunks) != 1 {
		t.Fatalf("cut inside a hunk: %d hunks, cut %v", len(d.Hunks), d.Cut)
	}
	if d := parseDiff([]byte(b.String()), 0); d.Cut || len(d.Hunks) != 3 {
		t.Fatalf("no limit: %d hunks", len(d.Hunks))
	}
}

// Unstaging one hunk of a renamed, edited file keeps the rename staged.
func TestUnstageHunkOfRename(t *testing.T) {
	ctx := t.Context()
	dir, run := repo(t)
	var lines []string
	for i := range 12 {
		lines = append(lines, "line "+string(rune('a'+i)))
	}
	write(t, dir, "a.txt", strings.Join(lines, "\n")+"\n")
	for _, args := range [][]string{{"add", "."}, {"commit", "-q", "-m", "first"}, {"mv", "a.txt", "b.txt"}} {
		if _, err := git(ctx, run, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	lines[0] = "edited"
	write(t, dir, "b.txt", strings.Join(lines, "\n")+"\n")
	if _, err := git(ctx, run, nil, "add", "b.txt"); err != nil {
		t.Fatal(err)
	}
	s, _ := GetStatus(ctx, run)
	f, ok := find(s, "b.txt", Staged)
	if !ok || f.Orig != "a.txt" {
		t.Fatalf("want a staged rename: %+v", s.Files)
	}
	d, err := GetDiff(ctx, run, f, 0)
	if err != nil || len(d.Hunks) != 1 {
		t.Fatalf("diff: %v\n%s", err, d.Text)
	}
	if err := StageHunk(ctx, run, f, d.Revision, 0); err != nil {
		t.Fatal(err)
	}
	s, _ = GetStatus(ctx, run)
	if r, ok := find(s, "b.txt", Staged); !ok || r.Orig != "a.txt" {
		t.Fatalf("the rename was undone: %+v", s.Files)
	}
	if _, ok := find(s, "b.txt", Unstaged); !ok {
		t.Fatalf("the edit should be unstaged now: %+v", s.Files)
	}
}

// A file whose name looks like a pattern is that file alone.
func TestPatternNames(t *testing.T) {
	ctx := t.Context()
	dir, run := repo(t)
	for _, name := range []string{"*.txt", "a.txt"} {
		write(t, dir, name, "old\n")
	}
	git(ctx, run, nil, "add", "--all")
	git(ctx, run, nil, "commit", "-qm", "base")
	for _, name := range []string{"*.txt", "a.txt"} {
		write(t, dir, name, "new\n")
	}
	s, _ := GetStatus(ctx, run)
	f, _ := find(s, "*.txt", Unstaged)
	if d, err := GetDiff(ctx, run, f, 0); err != nil || strings.Contains(d.Text, "a.txt") {
		t.Fatalf("the diff of *.txt: %q %v", d.Text, err)
	}
	if err := StageFile(ctx, run, f); err != nil {
		t.Fatal(err)
	}
	s, _ = GetStatus(ctx, run)
	if _, ok := find(s, "a.txt", Staged); ok {
		t.Fatalf("staging *.txt staged a.txt: %+v", s.Files)
	}
	f, _ = find(s, "*.txt", Staged)
	git(ctx, run, nil, "add", "a.txt")
	if err := UnstageFile(ctx, run, f, false); err != nil {
		t.Fatal(err)
	}
	if s, _ = GetStatus(ctx, run); !s.Staged() {
		t.Fatalf("unstaging *.txt unstaged a.txt: %+v", s.Files)
	}
}

// Each file carries its lines (a binary one none), and the branch's commits that
// no remote has are listed, newest first.
func TestCountsAndUnpushed(t *testing.T) {
	ctx := t.Context()
	dir, run := repo(t)
	write(t, dir, "a.txt", "1\n2\n3\n")
	for _, args := range [][]string{{"add", "."}, {"commit", "-qm", "first"}} {
		if _, err := git(ctx, run, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	write(t, dir, "a.txt", "1\ntwo\n3\n4\n")
	write(t, dir, "new file.txt", "x\ny\n")
	write(t, dir, "blob.bin", "\x00\x01\x02")
	s, err := GetStatus(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if f, _ := find(s, "a.txt", Unstaged); f.Added != 2 || f.Removed != 1 {
		t.Fatalf("a.txt: %+v", f)
	}
	if f, _ := find(s, "new file.txt", Untracked); f.Added != 2 {
		t.Fatalf("new file.txt: %+v", f)
	}
	if f, _ := find(s, "blob.bin", Untracked); f.Added != 0 {
		t.Fatalf("blob.bin: %+v", f)
	}
	if len(s.Commits) != 1 || s.Commits[0].Subject != "first" {
		t.Fatalf("commits: %+v", s.Commits)
	}
}

func TestKindStringBounds(t *testing.T) {
	if got := Unstaged.String(); got != "unstaged" {
		t.Fatalf("Unstaged.String() = %q", got)
	}
	for _, k := range []Kind{-1, 4, 99} {
		if got := k.String(); got == "" {
			t.Fatalf("Kind(%d).String() empty", k)
		}
	}
}

func TestParseStatusMalformedXY(t *testing.T) {
	for _, entry := range []string{
		"1 M .... 100644 100644 100644 aaa bbb path.txt\x00",
		"2 R .... 100644 100644 100644 aaa bbb R100 new.txt\x00old.txt\x00",
		"1  .... 100644 100644 100644 aaa bbb path.txt\x00",
	} {
		if _, err := parseStatus([]byte(entry)); err == nil {
			t.Fatalf("expected error for malformed entry %q", entry)
		}
	}
}

func TestGetStatusSkipsUnusedDiffsAndCommitSkipsCounts(t *testing.T) {
	ctx := t.Context()
	dir, baseRun := repo(t)
	write(t, dir, "a.txt", "1\n")
	for _, args := range [][]string{{"add", "."}, {"commit", "-qm", "init"}} {
		if _, err := git(ctx, baseRun, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var cmds [][]string
	recording := func(ctx context.Context, argv, env []string) ([]byte, []byte, int, error) {
		mu.Lock()
		cmds = append(cmds, slices.Clone(argv))
		mu.Unlock()
		return baseRun(ctx, argv, env)
	}
	hasCmd := func(substr string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range cmds {
			if strings.Contains(strings.Join(c, " "), substr) {
				return true
			}
		}
		return false
	}

	// Clean repo: neither numstat diff nor grep should run.
	if _, err := GetStatus(ctx, recording); err != nil {
		t.Fatal(err)
	}
	if hasCmd("diff --numstat") || hasCmd("diff --cached") || hasCmd("grep") {
		t.Fatalf("clean repo ran unexpected commands: %v", cmds)
	}

	// Only staged file + untracked file with colon: unstaged numstat skipped, colon counted.
	cmds = nil
	write(t, dir, "a.txt", "2\n")
	if _, err := git(ctx, baseRun, nil, "add", "a.txt"); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "foo:bar.txt", "x\ny\nz\n")
	s, err := GetStatus(ctx, recording)
	if err != nil {
		t.Fatal(err)
	}
	if hasCmd("git diff --numstat") {
		t.Fatalf("staged-only repo ran unstaged diff: %v", cmds)
	}
	if !hasCmd("git diff --cached --numstat") {
		t.Fatalf("expected staged numstat diff: %v", cmds)
	}
	if f, ok := find(s, "foo:bar.txt", Untracked); !ok || f.Added != 3 {
		t.Fatalf("foo:bar.txt: %+v (ok=%v)", f, ok)
	}

	// Commit must not run git diff or grep just to verify index.
	cmds = nil
	if _, err := Commit(ctx, recording, "update a", s.Index); err != nil {
		t.Fatal(err)
	}
	if hasCmd("diff") || hasCmd("grep") {
		t.Fatalf("Commit ran unexpected commands: %v", cmds)
	}
}

func FuzzParseStatus(f *testing.F) {
	f.Add([]byte("# branch.oid (initial)\x00# branch.head main\x00? a.txt\x00"))
	f.Add([]byte("# branch.oid abc\x00# branch.head (detached)\x00# branch.upstream origin/main\x00# branch.ab +2 -1\x001 M. N... 100644 100644 100644 h1 h2 a.go\x002 R. N... 100644 100644 100644 h1 h2 R100 b.go\x00a.go\x00u UU N... 100644 100644 100644 100644 h1 h2 h3 c.go\x00"))
	f.Add([]byte("1 M .... 1 2 3 4 5 x\x00"))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = parseStatus(data)
	})
}

func FuzzParseDiff(f *testing.F) {
	f.Add([]byte("diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n"), 60)
	f.Add([]byte("Binary files a/x and b/x differ\n"), 0)
	f.Add([]byte("GIT binary patch\nliteral 0\n"), 10)
	f.Add([]byte(""), 0)
	f.Fuzz(func(t *testing.T, data []byte, limit int) {
		d := parseDiff(data, limit)
		_ = d.Lines()
		for i := range d.Hunks {
			_, _ = d.HunkPatch(i)
		}
	})
}
