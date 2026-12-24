//go:build runtime && linux

package integration

// Odd inputs either work or are refused with a 4xx that names the problem. A
// 500, a raw database or Git error, a hang or a half-made box is a failure.

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

const (
	oneRepoSize = "[size]\ncpu = 1\nmemory = \"1G\"\n[disk]\nsize = \"10G\"\n"
	// maxName is the longest name a box may have.
	maxName = 63
)

// outcome is what a request that may be refused did: nil when it succeeded, or
// was refused with a 4xx naming one of the words.
func (s *suite) outcome(method, path string, body any, words ...string) (made bool, err error) {
	status, reply, err := s.send(5*time.Minute, method, path, body)
	a := answer{status, reply, err}
	if err := a.acceptable(); err != nil {
		return false, err
	}
	if a.ok() {
		return true, nil
	}
	return false, names(string(reply), words...)
}

// names is what is wrong with an error that doesn't say what it is about.
func names(message string, words ...string) error {
	for _, w := range words {
		if strings.Contains(strings.ToLower(message), strings.ToLower(w)) {
			return nil
		}
	}
	return errorf("refused without naming the problem (%s): %s", strings.Join(words, " or "), tail(message))
}

// nothing is that no box of that name is listed or on the machine.
func (s *suite) nothing(id string) error {
	b, err := s.reported(id)
	if err != nil {
		return err
	}
	if b != nil {
		return errorf("box %s was left", id)
	}
	left, err := traces(id)
	if err == nil && left != "" {
		err = errorf("left on the machine: %s", left)
	}
	return err
}

// used is that the box runs, sleeps, wakes and keeps what it was given.
func (s *suite) used(id string) error {
	if _, err := sh(id, `echo kept > "$HOME/kept"`); err != nil {
		return err
	}
	for _, step := range []string{"/sleep", "/wake"} {
		if err := s.v1("POST", "/v1/boxes/"+id+step, nil, nil); err != nil {
			return err
		}
	}
	out, err := sh(id, `cat "$HOME/kept"`)
	if err == nil && out != "kept" {
		err = errorf("it lost what it held: %q", out)
	}
	return err
}

// create makes a box, which must then work or be refused by one of the words
// and leave nothing.
func (s *suite) create(id string, body map[string]any, words ...string) (bool, error) {
	body["id"] = id
	made, err := s.outcome("POST", "/v1/boxes", body, words...)
	if err != nil {
		return made, err
	}
	if !made {
		return false, s.nothing(id)
	}
	return true, s.used(id)
}

func TestInputs(t *testing.T) {
	s := newSuite(t)
	j := s.judge("inputs")
	setConfig(t, "user", noAgents)
	cell := func(name string, check func(t *testing.T) error) {
		if only := envList("HUTCH_TEST_INPUTS"); only != nil && !strings.Contains(strings.Join(only, ","), name) {
			return
		}
		t.Run(name, func(t *testing.T) {
			defer s.under(t)()
			started := time.Now()
			j.report(t, name, check(t))
			t.Logf("%s took %s", name, time.Since(started).Round(time.Second))
		})
	}
	box := func(t *testing.T, id string) string {
		t.Cleanup(func() { removeBox(t, id) })
		return id
	}
	long := func(prefix string, n int) string {
		return prefix + "-" + s.nonce + "-" + strings.Repeat("x", n-len(prefix)-len(s.nonce)-2)
	}
	e := s.environment("in", map[string]string{
		"hutch.toml": oneRepoSize,
		// What a box's name asks of on-create.sh. The template box asks nothing.
		"on-create.sh": `case $(hostname) in
*-fails-*) echo suite-failure >&2; exit 1 ;;
*-hangs-*) sleep infinity ;;
*-leaves-*) sleep 1000 & ;;
esac
hostname >> "$HOME/oncreate.log"
`,
	})
	e.mustPublish("")
	in := func() map[string]any { return map[string]any{"environment": e.ID} }

	// ── names ──
	cell("name/longest", func(t *testing.T) error {
		_, err := s.create(box(t, long("long", maxName)), in())
		return err
	})
	cell("name/longest-fork-unnamed", func(t *testing.T) error {
		id := box(t, long("unnamed", maxName))
		if err := s.v1("POST", "/v1/boxes", map[string]any{"id": id, "environment": e.ID}, nil); err != nil {
			return err
		}
		status, reply, err := s.request("POST", "/v1/boxes/"+id+"/fork", map[string]any{})
		a := answer{status, reply, err}
		if err := a.acceptable(); err != nil {
			return err
		}
		if !a.ok() {
			return names(string(reply), "name", "long", "63")
		}
		var b api.Box
		if err := json.Unmarshal(reply, &b); err != nil {
			return err
		}
		box(t, b.ID)
		return s.used(b.ID)
	})
	for _, c := range []struct{ name, id string }{
		{"name/too-long", long("toolong", maxName+1)},
		{"name/capitals", "Capitals-" + s.nonce},
		{"name/dots", "up..dir-" + s.nonce},
	} {
		cell(c.name, func(t *testing.T) error {
			box(t, c.id)
			status, reply, err := s.request("POST", "/v1/boxes", map[string]any{"id": c.id, "environment": e.ID})
			switch a := (answer{status, reply, err}); {
			case a.acceptable() != nil:
				return a.acceptable()
			case a.ok():
				return errorf("made a box named %q", c.id)
			}
			return names(string(reply), "name", "id")
		})
	}
	cell("name/returned", func(t *testing.T) error {
		id := box(t, "back-"+s.nonce)
		if _, err := s.create(id, in()); err != nil {
			return err
		}
		_, err := s.create(box(t, id+"-returned"), in())
		return err
	})
	// A user's box under a name Hutch takes for itself must stay theirs, and
	// publishing must still work or say why not.
	for _, suffix := range []string{"template", "v2"} {
		cell("name/reserved-"+suffix, func(t *testing.T) error {
			env := s.environment("res-"+suffix, map[string]string{"hutch.toml": oneRepoSize})
			env.mustPublish("")
			id := box(t, env.Slug+"-"+suffix)
			made, err := s.create(id, map[string]any{"environment": env.ID}, "name", "reserved", "template")
			if err != nil || !made {
				return err
			}
			if _, err := sh(id, `echo mine > "$HOME/mine"`); err != nil {
				return err
			}
			out, publishErr := env.publish("")
			if got, err := sh(id, `cat "$HOME/mine"`); err != nil || got != "mine" {
				return errorf("publishing took the user's box %s: %q %v (publish: %v)", id, got, err, publishErr)
			}
			if publishErr != nil {
				return errorf("a box named %s was accepted, and then publishing fails: %s", id, tail(out))
			}
			return nil
		})
	}
	cell("name/long-environment", func(t *testing.T) error {
		slug := long("env", 60)
		status, reply, err := s.request("POST", "/v1/environments", map[string]any{"slug": slug,
			"repos": []api.EnvironmentRepo{{Repo: suiteRepo}}, "recipe": map[string]string{"Dockerfile": suiteDockerfile, "hutch.toml": oneRepoSize}})
		a := answer{status, reply, err}
		if err := a.acceptable(); err != nil {
			return err
		}
		if !a.ok() {
			return names(string(reply), "slug", "name", "long")
		}
		env := &testEnv{s: s, Slug: slug, ID: slug}
		t.Cleanup(func() {
			removeBox(t, slug+"-template")
			removeBox(t, slug+"-v1")
			if err := cleanupCall(api.EnvironmentRm, api.EnvironmentParams{Environment: slug}, nil); err != nil {
				t.Log(err)
			}
		})
		if out, err := env.publish(""); err != nil {
			return errorf("the environment was accepted, and can't be published: %s", tail(out))
		}
		_, err = s.create(box(t, "of-long-"+s.nonce), map[string]any{"environment": slug})
		return err
	})

	// ── Git ──
	// repo makes a box of a repository and checks it with script, which prints
	// nothing when the checkout is right.
	repo := func(name, url, dockerfile, script string, words ...string) {
		cell("git/"+name, func(t *testing.T) error {
			files := map[string]string{"hutch.toml": oneRepoSize}
			if dockerfile != "" {
				files["Dockerfile"] = dockerfile
			}
			env := s.environmentOf(url, "git-"+name, files)
			if out, err := env.publish(""); err != nil {
				return names(out, words...)
			}
			id := box(t, "git-"+name+"-"+s.nonce)
			made, err := s.create(id, map[string]any{"environment": env.ID}, words...)
			if err != nil || !made {
				return err
			}
			out, err := sh(id, "cd /workspace || exit 1\n"+script)
			if err == nil && out != "" {
				err = errorf("%s", out)
			}
			return err
		})
	}
	repo("empty", "github.com/git-fixtures/empty", "", `git rev-parse --git-dir >/dev/null 2>&1 || echo "no repository"`, "empty", "no commit", "no branch")
	repo("submodules", "github.com/git-fixtures/submodule", "", `[ -n "$(ls -A basic 2>/dev/null)" ] || echo "the submodule basic is empty"`, "submodule")
	repo("lfs", "github.com/cbeams/lfs-test", suiteDockerfile+"RUN apt-get update && apt-get install -y git-lfs && git lfs install --system\n",
		`head -c 5 sample.pdf | grep -q '%PDF' || echo "sample.pdf is not the file: $(head -c 60 sample.pdf)"`, "lfs")

	// A repository inside the checkout goes where its box's work goes.
	cell("git/nested", func(t *testing.T) error {
		source := box(t, "nest-src-"+s.nonce)
		if _, err := s.create(source, in()); err != nil {
			return err
		}
		if _, err := sh(source, `cd /workspace && git init -q inner && cd inner && echo a > a && git add a &&
git -c user.name=s -c user.email=s@example.com commit -qm a && echo dirty > b`); err != nil {
			return err
		}
		const check = `cd /workspace/inner 2>/dev/null || { echo "no nested repository"; exit 0; }
[ "$(git log --format=%s)" = a ] && [ "$(cat b)" = dirty ] || echo "lost: $(ls) $(git log --format=%s)"`
		for way, body := range map[string]map[string]any{"fork": {"from": source}, "work": {"from_box": source}} {
			id := box(t, "nest-"+way+"-"+s.nonce)
			made, err := s.create(id, body, "nested", "repository", "submodule")
			if err != nil {
				return errorf("%s: %v", way, err)
			}
			if !made {
				continue
			}
			if out, err := sh(id, check); err != nil || out != "" {
				return errorf("%s of a box with a repository inside: %s %v", way, out, err)
			}
		}
		return nil
	})
	cell("git/branch-on-origin", func(t *testing.T) error {
		want, _, _ := strings.Cut(remoteRef(t, "refs/heads/test"), "\t")
		id := box(t, "origin-branch-"+s.nonce)
		made, err := s.create(id, map[string]any{"environment": e.ID, "branch": "test"}, "branch", "test")
		if err != nil || !made {
			return err
		}
		got, err := sh(id, `cd /workspace && echo "$(git branch --show-current) $(git rev-parse HEAD)"`)
		if err == nil && got != "test "+want {
			err = errorf("asked for origin's branch test (%.12s), got %q", want, got)
		}
		return err
	})

	// ── secret files ──
	// secret uploads one file to an environment of its own and makes a box,
	// which must have it, or be refused by one of the words. prepare runs when
	// the template is built.
	secret := func(name, path, prepare string, data []byte, script string, words ...string) {
		cell("secret/"+name, func(t *testing.T) error {
			files := map[string]string{"hutch.toml": oneRepoSize}
			if prepare != "" {
				files["verify.sh"] = prepare
			}
			env := s.environment("sec-"+name, files)
			env.mustPublish("")
			accepted, err := s.outcome("POST", "/v1/environments/"+env.ID+"/secrets/file",
				map[string]any{"path": path, "data_base64": base64.StdEncoding.EncodeToString(data)}, words...)
			if err != nil || !accepted {
				return err
			}
			id := box(t, "sec-"+name+"-"+s.nonce)
			made, err := s.create(id, map[string]any{"environment": env.ID}, words...)
			if err != nil || !made {
				return err
			}
			if script == "" {
				script = `[ "$(sha256sum < "` + path + `" | cut -c1-12)" = ` + sum(string(data)) + ` ] || echo "` + path + ` isn't what was uploaded: $(ls -l "` + path + `")"`
			}
			out, err := sh(id, "cd /workspace\n"+script)
			if err == nil && out != "" {
				err = errorf("%s", out)
			}
			if err != nil {
				return err
			}
			// A publish after a box has the secret still works.
			if out, err := env.publish(""); err != nil {
				return errorf("publishing again fails: %s", tail(out))
			}
			return nil
		})
	}
	random := make([]byte, 8<<20)
	for i := range random {
		random[i] = byte(i*7 + i>>9)
	}
	secret("empty", ".env.empty", "", nil, "")
	secret("binary", "key.bin", "", []byte{0, 1, 2, 255, 254, 0, '\r', '\n', 0}, "")
	secret("large", "large.bin", "", random, "")
	secret("new-folder", "config/deep/new/.env", "", []byte("A=1\n"), "")
	secret("tracked-file", "README", "", []byte("secret over a tracked file\n"), "", "tracked", "git", "README")
	// Outside must stay as it was made whatever the answer.
	const outside = `[ "$(cat "$HOME/outside")" = untouched ] && [ ! -e "$HOME/outdir/inside" ] || echo "written outside the checkout"`
	secret("symlink", "linked", `echo untouched > "$HOME/outside"; ln -sf "$HOME/outside" /workspace/linked`+"\n", []byte("A=1\n"), outside, "symlink", "link")
	secret("symlinked-folder", "linkdir/inside", `echo untouched > "$HOME/outside"; mkdir -p "$HOME/outdir"; ln -sfn "$HOME/outdir" /workspace/linkdir`+"\n",
		[]byte("A=1\n"), outside, "symlink", "link")
	for name, path := range map[string]string{"parent": "../escape", "absolute": "/etc/escape"} {
		cell("secret/"+name, func(t *testing.T) error {
			accepted, err := s.outcome("POST", "/v1/environments/"+e.ID+"/secrets/file", map[string]any{"path": path, "text": "A=1"}, "path", "workspace")
			if err == nil && accepted {
				err = errorf("accepted the path %s", path)
			}
			return err
		})
	}
	cell("secret/too-large", func(t *testing.T) error {
		accepted, err := s.outcome("POST", "/v1/environments/"+e.ID+"/secrets/file",
			map[string]any{"path": "huge.bin", "text": strings.Repeat("a", 17<<20)}, "large", "size", "MiB", "limit")
		if err == nil && accepted {
			s.must("DELETE", "/v1/environments/"+e.ID+"/secrets/file?path=huge.bin", nil, nil)
		}
		return err
	})

	// ── on-create.sh ──
	cell("oncreate/fails", func(t *testing.T) error {
		id := box(t, "oc-fails-"+s.nonce)
		made, err := s.create(id, in(), "on-create")
		if err == nil && made {
			err = errorf("made a box whose on-create.sh fails")
		}
		if err != nil {
			return err
		}
		return s.nothing(id)
	})
	cell("oncreate/leaves-a-process", func(t *testing.T) error {
		made, err := s.create(box(t, "oc-leaves-"+s.nonce), in())
		if err == nil && !made {
			err = errorf("refused")
		}
		return err
	})
	cell("oncreate/windows-line-endings", func(t *testing.T) error {
		env := s.environment("crlf", map[string]string{"hutch.toml": oneRepoSize,
			"on-create.sh": "if true; then\r\n  hostname >> \"$HOME/oncreate.log\"\r\nfi\r\n"})
		if out, err := env.publish(""); err != nil {
			return names(out, "on-create", "line ending", "CRLF")
		}
		_, err := s.create(box(t, "crlf-"+s.nonce), map[string]any{"environment": env.ID}, "on-create")
		return err
	})
	cell("oncreate/never-ends", func(t *testing.T) error {
		id := box(t, "oc-hangs-"+s.nonce)
		done := goDo(func() error {
			status, reply, err := s.send(5*time.Minute, "POST", "/v1/boxes", map[string]any{"id": id, "environment": e.ID})
			a := answer{status, reply, err}
			if err := a.acceptable(); err != nil {
				return err
			}
			if a.ok() {
				return errorf("answered %s for a box whose on-create.sh never ends", a)
			}
			return names(string(reply), "on-create", "time")
		})
		err := <-done
		// Whoever gave up waiting can cancel it, and then nothing is left.
		var operations []api.Operation
		s.must("GET", "/v1/operations", nil, &operations)
		for _, o := range operations {
			if o.Box == id && o.State == api.OperationRunning {
				s.must("POST", "/v1/operations/"+o.ID+"/cancel", nil, nil)
			}
		}
		if idle := s.idle(id); idle != nil {
			return idle
		}
		time.Sleep(10 * time.Second)
		if left := s.nothing(id); left != nil {
			return errorf("after cancelling: %v (the create: %v)", left, err)
		}
		return err
	})

	// ── sizes ──
	for _, c := range []struct {
		name  string
		body  map[string]any
		words []string
	}{
		{"disk-smaller-than-template", map[string]any{"disk_bytes": 1 << 30}, []string{"disk"}},
		{"memory-beyond-any-machine", map[string]any{"mem_mib": 10_000_000}, []string{"memory", "mem"}},
		{"cpus-beyond-any-machine", map[string]any{"vcpus": 4096}, []string{"cpu"}},
	} {
		cell("size/"+c.name, func(t *testing.T) error {
			c.body["environment"] = e.ID
			id := box(t, "size-"+c.name[:4]+"-"+s.nonce)
			made, err := s.create(id, c.body, c.words...)
			if err != nil || !made {
				return err
			}
			// Accepted: the box must then be what was asked for.
			out, err := sh(id, `echo "$(df -B1 --output=size / | tail -n1) $(awk '/MemTotal/{print int($2/1024)}' /proc/meminfo) $(nproc)"`)
			if err != nil {
				return err
			}
			return errorf("accepted %v, and the box has disk, MiB and vCPUs %s", c.body, out)
		})
	}
	cell("size/resize-beyond-any-machine", func(t *testing.T) error {
		id := box(t, "size-resize-"+s.nonce)
		if _, err := s.create(id, in()); err != nil {
			return err
		}
		accepted, err := s.outcome("POST", "/v1/boxes/"+id+"/resize", map[string]any{"mem_mib": 10_000_000}, "memory", "mem")
		if err == nil && accepted {
			err = errorf("accepted")
		}
		if err != nil {
			return err
		}
		return s.used(id)
	})
	j.finish(t)
}
