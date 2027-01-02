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
	maxName     = 63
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
	left, err := s.traces(id)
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
			if err := s.v1("DELETE", "/v1/environments/"+slug+"?force=true", nil, nil); err != nil {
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
		for _, c := range []struct {
			way, path string
			body      map[string]any
		}{
			{"fork", "/v1/boxes/" + source + "/fork", map[string]any{}},
			{"work", "/v1/boxes", map[string]any{"work_from": source}},
		} {
			id := box(t, "nest-"+c.way+"-"+s.nonce)
			c.body[map[bool]string{true: "name", false: "id"}[c.way == "fork"]] = id
			made, err := s.outcome("POST", c.path, c.body, "nested", "repository", "submodule")
			if err != nil {
				return errorf("%s: %v", c.way, err)
			}
			if !made {
				continue
			}
			if out, err := sh(id, check); err != nil || out != "" {
				return errorf("%s of a box with a repository inside: %s %v", c.way, out, err)
			}
		}
		return nil
	})
	// An account nobody signed in to, and one for a box that takes its environment's.
	cell("github/not-to-be-had", func(t *testing.T) error {
		for name, body := range map[string]map[string]any{
			"no-such":     {"image": "alpine", "vcpus": 1, "mem_mib": 1024},
			"environment": {"environment": e.ID},
		} {
			body["github"] = "nobody"
			if made, err := s.create(box(t, "github-"+name+"-"+s.nonce), body, "GitHub account"); err != nil || made {
				return errorf("%s: made %v: %v", name, made, err)
			}
		}
		return nil
	})
	// A branch that is on origin already: a new box starts from it, and a copy
	// asked to take its name has that name or is refused.
	cell("git/branch-on-origin", func(t *testing.T) error {
		want, _, _ := strings.Cut(remoteRef(t, "refs/heads/test"), "\t")
		id := box(t, "origin-branch-"+s.nonce)
		made, err := s.create(id, map[string]any{"environment": e.ID, "branch": "test"}, "branch", "test")
		if err != nil || !made {
			return err
		}
		got, err := sh(id, `cd /workspace && echo "$(git branch --show-current) $(git rev-parse HEAD)"`)
		if err != nil || got != "hutch/"+id+" "+want {
			return errorf("asked to start from origin's branch test (%.12s), got %q %v", want, got, err)
		}
		fork := box(t, "named-branch-"+s.nonce)
		made, err = s.outcome("POST", "/v1/boxes/"+id+"/fork", map[string]any{"name": fork, "branch": "test"}, "branch")
		if err != nil || !made {
			return err
		}
		got, err = sh(fork, `cd /workspace && echo "$(git branch --show-current) $(git rev-parse HEAD)"`)
		if err == nil && got != "test "+want {
			err = errorf("a copy asked for the branch test has %q", got)
		}
		return err
	})

	// ── secret files ──
	// secret uploads one file to an environment of its own, publishes and makes
	// a box, which must have it, or be refused by one of the words.
	secret := func(name, path string, data []byte, words ...string) {
		cell("secret/"+name, func(t *testing.T) error {
			env := s.environment("sec-"+name, map[string]string{"hutch.toml": oneRepoSize})
			accepted, err := s.outcome("POST", "/v1/environments/"+env.ID+"/secrets/file",
				map[string]any{"path": path, "data_base64": base64.StdEncoding.EncodeToString(data)}, words...)
			if err != nil || !accepted {
				return err
			}
			if out, err := env.publish(""); err != nil {
				return names(out, words...)
			}
			id := box(t, "sec-"+name+"-"+s.nonce)
			made, err := s.create(id, map[string]any{"environment": env.ID}, words...)
			if err != nil || !made {
				return err
			}
			got, err := sh(id, `cd /workspace && sha256sum < "`+path+`" | cut -c1-12`)
			if err == nil && got != sum(string(data)) {
				err = errorf("%s isn't what was uploaded", path)
			}
			return err
		})
	}
	// linked is a secret whose path, in a box that is already there, is a
	// symlink or goes through one: applying it must write inside the checkout
	// or be refused, never where the link leads.
	linked := func(name, path, prepare string) {
		cell("secret/"+name, func(t *testing.T) error {
			env := s.environment("sec-"+name, map[string]string{"hutch.toml": oneRepoSize})
			env.mustPublish("")
			id := box(t, "sec-"+name+"-"+s.nonce)
			if _, err := s.create(id, map[string]any{"environment": env.ID}); err != nil {
				return err
			}
			if _, err := sh(id, `cd /workspace && echo untouched > "$HOME/outside" && mkdir -p "$HOME/outdir" && `+prepare); err != nil {
				return err
			}
			accepted, err := s.outcome("POST", "/v1/environments/"+env.ID+"/secrets/file", map[string]any{"path": path, "text": "A=1\n"}, "symlink", "link")
			if err != nil || !accepted {
				return err
			}
			status, reply, err := s.request("POST", "/v1/environments/"+env.ID+"/apply-config", map[string]any{"boxes": []string{id}})
			if a := (answer{status, reply, err}); a.acceptable() != nil {
				return a.acceptable()
			}
			out, err := sh(id, `[ "$(cat "$HOME/outside")" = untouched ] && [ ! -e "$HOME/outdir/inside" ] || echo "written outside the checkout"`)
			if err != nil || out != "" {
				return errorf("%s %v", out, err)
			}
			if got, _ := sh(id, `cat "/workspace/`+path+`"`); got != "A=1" {
				return names(string(reply), "symlink", "link")
			}
			return nil
		})
	}
	random := make([]byte, 8<<20)
	for i := range random {
		random[i] = byte(i*7 + i>>9)
	}
	secret("empty", ".env.empty", nil)
	secret("binary", "key.bin", []byte{0, 1, 2, 255, 254, 0, '\r', '\n', 0})
	secret("large", "large.bin", random, "too large", "size limit")
	secret("new-folder", "config/deep/new/.env", []byte("A=1\n"))
	secret("tracked-file", "README", []byte("secret over a tracked file\n"), "tracked", "git", "README")
	linked("symlink", "linked", `ln -s "$HOME/outside" linked`)
	linked("symlinked-folder", "linkdir/inside", `ln -s "$HOME/outdir" linkdir`)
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
	// A failing on-create.sh leaves a usable box and says so (docs/templates.md):
	// to the CLI's caller, and to /v1's.
	cell("oncreate/fails", func(t *testing.T) error {
		id := box(t, "oc-fails-"+s.nonce)
		out, err := s.cli("new", "--env", e.Slug, "--name", id, "--cmd", "sleep 600")
		if err != nil {
			return errorf("%v: %s", err, tail(out))
		}
		if !strings.Contains(out, "on-create.sh failed") {
			return errorf("the CLI didn't say it failed: %s", tail(out))
		}
		return s.used(id)
	})
	cell("oncreate/fails-over-v1", func(t *testing.T) error {
		id := box(t, "oc-v1-fails-"+s.nonce)
		status, reply, err := s.request("POST", "/v1/boxes", map[string]any{"id": id, "environment": e.ID})
		if a := (answer{status, reply, err}); !a.ok() {
			return names(a.String(), "on-create")
		}
		if !strings.Contains(string(reply), "on-create") {
			return errorf("answered 201 with no word that on-create.sh failed")
		}
		return nil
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
	// Hutch gives the script an hour, so what is checked is that a caller can
	// end it sooner, and is left with a whole box or none.
	cell("oncreate/never-ends", func(t *testing.T) error {
		id := box(t, "oc-hangs-"+s.nonce)
		making := goDo(func() error {
			status, reply, err := s.send(5*time.Minute, "POST", "/v1/boxes", map[string]any{"id": id, "environment": e.ID})
			return answer{status, reply, err}.acceptable()
		})
		var running string
		waitFor(t, 2*time.Minute, "the create of "+id, func() bool {
			var operations []api.Operation
			s.must("GET", "/v1/operations", nil, &operations)
			for _, o := range operations {
				if o.Box == id && o.State == api.OperationRunning {
					running = o.ID
				}
			}
			b, err := s.box(id)
			return running != "" && err == nil && b.State == api.BoxRunning
		})
		time.Sleep(20 * time.Second)
		s.must("POST", "/v1/operations/"+running+"/cancel", nil, nil)
		select {
		case err := <-making:
			if err != nil {
				return errorf("the cancelled create: %v", err)
			}
		case <-time.After(time.Minute):
			return errorf("the create still waits a minute after it was cancelled")
		}
		b, err := s.reported(id)
		if err != nil || b == nil {
			return s.nothing(id)
		}
		return s.used(id)
	})

	for _, c := range []struct {
		name  string
		body  map[string]any
		words []string
	}{
		{"disk-smaller-than-template", map[string]any{"disk_bytes": 1 << 30}, []string{"disk"}},
		{"memory-beyond-any-machine", map[string]any{"mem_mib": 10_000_000}, []string{"memory", "mem", "fit"}},
		{"cpus-beyond-any-machine", map[string]any{"vcpus": 4096}, []string{"cpu", "fit"}},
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
		accepted, err := s.outcome("POST", "/v1/boxes/"+id+"/resize", map[string]any{"mem_mib": 10_000_000}, "memory", "mem", "fit")
		if err == nil && accepted {
			err = errorf("accepted")
		}
		if err != nil {
			return err
		}
		return s.used(id)
	})
	// A box that holds much of its memory is saved whole, or is refused and
	// stays as it was. Perl builds the string and copies it: it holds twice that.
	cell("size/sleep-holding-half-its-memory", func(t *testing.T) error {
		id := box(t, "full-"+s.nonce)
		if _, err := s.create(id, in()); err != nil {
			return err
		}
		if _, err := sh(id, `echo kept > "$HOME/marker"; sync
nohup perl -e '$x = chr(7) x (400 << 20); sleep 3600' >/dev/null 2>&1 </dev/null & sleep 3`); err != nil {
			return err
		}
		made, err := s.outcome("POST", "/v1/boxes/"+id+"/sleep", nil, "memory")
		out, after := sh(id, `cat "$HOME/marker"; pgrep -cx perl`)
		if after != nil || out != "kept\n1" {
			return errorf("after the save (%v) the box has lost its file or process: %q %v", err, out, after)
		}
		if err == nil && !made {
			return errorf("refused to sleep")
		}
		return err
	})
	j.finish(t)
}
