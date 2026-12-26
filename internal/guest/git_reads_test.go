//go:build linux

package guest

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mouizahmed/hutch/internal/boxgit/boxgittest"
)

// poll is the status script in dir with its copy of the index in state. A state
// that doesn't exist makes it read the repository's own, the answer to compare
// with.
func poll(t *testing.T, dir, state string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", gitStatusScript, "sh", state)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	return string(out)
}

func sh(t *testing.T, dir, script string) {
	t.Helper()
	cmd := exec.Command("sh", "-ec", script)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
}

// check polls, which must answer as a plain read does without creating an index
// or its lock anywhere under the repository's Git directory.
func check(t *testing.T, dir, state string) string {
	t.Helper()
	want := poll(t, dir, "/nonexistent")
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	gitDir := exec.Command("git", "rev-parse", "--path-format=absolute", "--git-common-dir")
	gitDir.Dir = dir
	root, err := gitDir.Output()
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(strings.TrimSpace(string(root)), func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		_, err = unix.InotifyAddWatch(fd, path, unix.IN_CREATE|unix.IN_MOVED_TO)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	got := poll(t, dir, state)
	buf := make([]byte, 1<<16)
	n, _ := unix.Read(fd, buf)
	for _, name := range []string{"index\x00", "index.lock\x00"} {
		if n > 0 && bytes.Contains(buf[:n], []byte(name)) {
			t.Errorf("the poll created %q in the repository", strings.TrimRight(name, "\x00"))
		}
	}
	if got != want {
		t.Errorf("status = %q, want %q", got, want)
	}
	return got
}

// The status hutch-guest reads every few seconds leaves the index alone.
func TestGitStatusOnlyReads(t *testing.T) {
	dir, state := boxgittest.Repo(t), t.TempDir()
	out := boxgittest.OnlyReads(t, dir, func() (string, error) { return poll(t, dir, state), nil })
	// Branch, changes, unpushed commits, then lines added and removed.
	if want := "work\n3\n1\n4 0\n"; out != want {
		t.Errorf("status = %q, want %q", out, want)
	}
	// Later polls read their copy, not the repository's index (as root, which
	// reads anything, this shows nothing).
	if err := os.Chmod(filepath.Join(dir, ".git", "index"), 0); err != nil {
		t.Fatal(err)
	}
	if again := poll(t, dir, state); again != out {
		t.Errorf("status without the repository's index = %q, want %q", again, out)
	}
}

// The poll is right after each thing done to the repository, and its copy of the
// index settles: files that only look changed, as all do in a gVisor box after a
// wake or in a copy, are not read again.
func TestGitStatusFollowsRepository(t *testing.T) {
	dir, state := boxgittest.Repo(t), t.TempDir()
	for _, step := range []string{
		`true`,
		`git add changed.txt`,
		`git commit -qm three`,
		`git checkout -q -b other HEAD~1`,
		`git reset -q --hard work`,
		`printf 'SAME\n' >same.txt`,
		`for f in *.txt; do cp -p $f $f.new; mv $f.new $f; done`,
		`git checkout -q -b left; echo left >same.txt; git commit -qam left; git checkout -q other
		 echo right >same.txt; git commit -qam right; ! git merge -q left`,
	} {
		sh(t, dir, step)
		check(t, dir, state)
		check(t, dir, state)
		copies, _ := filepath.Glob(filepath.Join(state, "index-*"))
		slices.SortFunc(copies, func(a, b string) int { return modTime(t, a).Compare(modTime(t, b)) })
		stale := exec.Command("git", "diff-files", "--diff-filter=a", "--name-only")
		stale.Dir = dir
		stale.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_INDEX_FILE="+copies[len(copies)-1])
		real := exec.Command("sh", "-c", `git diff --name-only`)
		real.Dir = dir
		real.Env = append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(t.TempDir(), "i"))
		sh(t, dir, "cp -p .git/index "+strings.TrimPrefix(real.Env[len(real.Env)-1], "GIT_INDEX_FILE="))
		got, err := stale.Output()
		if err != nil {
			t.Fatal(err)
		}
		want, err := real.Output()
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("after %s: the copy lists %q as changed, want %q", step, got, want)
		}
	}
}

func modTime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

// A change of the same size within the second the index was written is only seen
// by reading the file, which git decides by the index's time: the copy keeps it.
func TestGitStatusSeesRacyChange(t *testing.T) {
	dir, state := boxgittest.Repo(t), t.TempDir()
	then := time.Unix(1_000_000_000, 0)
	at := func(name string) {
		t.Helper()
		if err := os.Chtimes(filepath.Join(dir, name), then, then); err != nil {
			t.Fatal(err)
		}
	}
	sh(t, dir, `git config core.trustctime false; git config core.checkStat minimal`)
	at("same.txt")
	sh(t, dir, `git add same.txt`)
	at(".git/index")
	sh(t, dir, `printf 'SAME\n' >same.txt`)
	at("same.txt")
	for range 2 {
		if out := check(t, dir, state); out != "work\n4\n1\n5 1\n" {
			t.Errorf("status = %q", out)
		}
	}
}

// Repositories of other shapes.
func TestGitStatusRepositoryShapes(t *testing.T) {
	for name, c := range map[string]struct{ setup, at string }{
		"no index yet":   {`git init -q new; echo a >new/a`, "new"},
		"a worktree":     {`git worktree add -q linked -b linked; echo more >>linked/changed.txt`, "linked"},
		"a split index":  {`git update-index --split-index; echo more >>changed.txt`, "."},
		"a submodule":    {`git init -q ../sub; cd ../sub; echo s >s; git add s; git -c user.name=t -c user.email=t@t commit -qm s; cd -; git -c protocol.file.allow=always submodule add -q ../sub m; touch -d @1000000000 m/s`, "."},
		"in a submodule": {`git init -q ../sub2; cd ../sub2; echo s >s; git add s; git -c user.name=t -c user.email=t@t commit -qm s; cd -; git -c protocol.file.allow=always submodule add -q ../sub2 m; echo x >>m/s`, "m"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, state := boxgittest.Repo(t), t.TempDir()
			sh(t, dir, c.setup)
			at := filepath.Join(dir, c.at)
			before, _ := filepath.Glob(filepath.Join(dir, ".git", "sharedindex.*"))
			check(t, at, state)
			check(t, at, state)
			after, _ := filepath.Glob(filepath.Join(dir, ".git", "sharedindex.*"))
			if !slices.Equal(before, after) {
				t.Errorf("shared indexes %v, were %v", after, before)
			}
		})
	}
}

// Whatever a poll leaves behind, the next one is right and has a good copy
// again.
func TestGitStatusRecovers(t *testing.T) {
	const copies = `for c in "$STATE"/index-*; do `
	for name, damage := range map[string]string{
		"an empty copy":     copies + `: >"$c"; done`,
		"a cut off copy":    copies + `truncate -s 50 "$c"; done`,
		"garbage":           copies + `echo garbage >"$c"; done`,
		"no copy":           `rm "$STATE"/*`,
		"a killed poll's":   copies + `head -c 50 "$c" >"$c.123"; : >"$c.123.lock"; touch -d @1000000000 "$c.123" "$c.123.lock"; done`,
		"another index's":   `: >"$STATE/index-1"; touch -d @1000000000 "$STATE/index-1"`,
		"no directory left": `rm -r "$STATE"`,
	} {
		t.Run(name, func(t *testing.T) {
			dir, state := boxgittest.Repo(t), t.TempDir()
			check(t, dir, state)
			t.Setenv("STATE", state)
			sh(t, dir, damage)
			check(t, dir, state)
			check(t, dir, state)
			left, _ := filepath.Glob(filepath.Join(state, "*"))
			if name != "no directory left" && len(left) != 1 {
				t.Errorf("left %v, want one copy", left)
			}
			for _, copy := range left {
				sh(t, dir, "GIT_INDEX_FILE='"+copy+"' GIT_OPTIONAL_LOCKS=0 git ls-files >/dev/null")
			}
		})
	}
}

// Two polls at once, and polls killed at any point, leave the next one right.
func TestGitStatusTogetherAndKilled(t *testing.T) {
	dir, state := boxgittest.Repo(t), t.TempDir()
	want := poll(t, dir, "/nonexistent")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 10 {
				if got := poll(t, dir, state); got != want {
					t.Errorf("together: status = %q, want %q", got, want)
				}
			}
		})
	}
	wg.Wait()
	for i := range 40 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Duration(i)*time.Millisecond)
		cmd := exec.CommandContext(ctx, "sh", "-c", gitStatusScript, "sh", state)
		cmd.Dir = dir
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		_ = cmd.Run()
		cancel()
		sh(t, dir, "touch same.txt")
	}
	check(t, dir, state)
}
