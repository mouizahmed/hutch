//go:build runtime && linux

package integration

// A new box starts on the latest base branch whatever the template's build left
// in its checkout (HUTCH-310). Each case is what one build leaves.

import (
	"strings"
	"testing"
)

func TestGit(t *testing.T) {
	s := newSuite(t)
	j := s.judge("git")
	setConfig(t, "user", `agents = ["claude"]`)
	head, _, _ := strings.Cut(remoteRef(t, "refs/heads/master"), "\t")
	const identity = "git config user.name suite && git config user.email suite@example.com\n"
	for _, c := range []struct{ name, ref, base, verify string }{
		{"changed-file", suiteOldCommit, "", "echo build-changed >> README\n"},
		{"merge-in-progress", "", "", identity + `git checkout -q -b theirs && echo theirs > README && git commit -qam theirs
git checkout -q --detach HEAD~1 && echo ours > README && git commit -qam ours
git merge -q theirs || true
`},
		{"replaced-branch", "", "", "git update-ref -d refs/remotes/origin/test && git update-ref refs/remotes/origin/test/old HEAD\n"},
		{"failing-hook", "", "", "printf '#!/bin/sh\\nexit 1\\n' > .git/hooks/post-checkout && chmod +x .git/hooks/post-checkout\n"},
		{"renamed-default", "", "", "git update-ref refs/remotes/origin/old-default " + suiteOldCommit + " && git symbolic-ref refs/remotes/origin/HEAD refs/remotes/origin/old-default\n"},
		{"deleted-base", "", "gone", "git update-ref refs/remotes/origin/gone " + suiteOldCommit + "\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			defer s.under(t)()
			toml := "[size]\ncpu = 1\nmemory = \"1G\"\n"
			if c.base != "" {
				toml = "base = \"" + c.base + "\"\n" + toml
			}
			e := s.environment("git-"+c.name, map[string]string{"hutch.toml": toml, "verify.sh": c.verify})
			// A publish fetches origin too, so what a box would fail at can stop it.
			if out, err := e.publish(c.ref); err != nil {
				j.report(t, c.name, errorf("%v\n%s", err, tail(out)))
				return
			}
			box := "git-" + c.name + "-" + s.nonce
			cleanupBox(t, box)
			// The CLI, which is the one that sends the base branch today.
			_, err := s.cli("new", "--env", e.Slug, "--name", box, "--cmd", "sleep 600")
			if c.base != "" {
				// The branch isn't on origin: the box must be refused by name.
				switch {
				case err == nil:
					err = errorf("made a box from the deleted branch %s", c.base)
				case strings.Contains(err.Error(), c.base):
					err = nil
				}
			} else if err == nil {
				var got string
				if got, err = sh(box, "cd /workspace && git rev-parse HEAD && git status --porcelain --untracked-files=no"); err == nil && got != head {
					err = errorf("the box's checkout is %q, want a clean %.12s", got, head)
				}
			}
			j.report(t, c.name, err)
			removeBox(t, box)
		})
	}
	j.finish(t)
}
