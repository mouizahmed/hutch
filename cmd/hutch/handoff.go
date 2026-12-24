package main

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/dirtar"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/names"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// What hutch cloud carries in one call to the server, which takes up to 64 MB.
const maxHandoff = 32 << 20

func handoffCommands() []*cobra.Command {
	var o cloudOpts
	cloud := &cobra.Command{
		Use:     "cloud [<dir>]",
		Short:   "Move this work and its agent session into a new box",
		GroupID: "boxes",
		Args:    cobra.MaximumNArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			dir := "."
			if len(args) > 0 {
				dir = args[0]
			}
			_, err := moveToBox(ctx, sess, dir, o, os.Stdout)
			return err
		}),
	}
	cloud.Flags().StringVar(&o.name, "name", "", "box name (default: generated)")
	cloud.Flags().StringVar(&o.agent, "agent", "", "only hand over this agent's session")
	cloud.Flags().StringVar(&o.profile, "profile", "", "credential profile the box's logins, default agent and model come from (default: the environment's, else its GitHub account's, else the default profile)")
	cloud.Flags().StringVar(&o.environment, "env", "", "environment to move into, ID or slug, when several share this repository")
	cloud.Flags().BoolVar(&o.noSession, "no-session", false, "move only the code; start a new agent")
	cloud.MarkFlagsMutuallyExclusive("agent", "no-session")

	local := &cobra.Command{
		Use:     "local <box>",
		Short:   "Bring a box's branch and agent sessions into this checkout; the box sleeps",
		GroupID: "boxes",
		Args:    cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			_, err := bringBack(ctx, sess, args[0], ".", os.Stdout)
			return err
		}),
	}
	return []*cobra.Command{cloud, local}
}

// cloudOpts are hutch cloud's flags: the box's name and credential profile, and
// which agent's session goes with the work (agent), or none.
type cloudOpts struct {
	name, agent, profile, environment string
	noSession                         bool
}

// movedToBox is where hutch cloud put the work: the box, and the thread running
// its agent, resumed from the session found here or new.
type movedToBox struct {
	Box     string `json:"box"`
	Thread  int    `json:"thread"`
	Agent   string `json:"agent"`
	Session string `json:"session,omitempty"`
	Stash   string `json:"stash,omitempty"`
}

// moveToBox is hutch cloud: it forks the environment's template into a new box with
// the Git work in dir that origin lacks, and resumes the newest agent session
// recorded for dir in a thread there. It writes its progress to out.
func moveToBox(ctx context.Context, sess *yamux.Session, dir string, o cloudOpts, out io.Writer) (movedToBox, error) {
	var res movedToBox
	// Agents record the resolved directory they ran in.
	dir, err := filepath.Abs(dir)
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return res, err
	}
	cfg, err := loadConfigIn(ctx, sess, "", dir)
	if err != nil {
		return res, err
	}
	if cfg, err = applyGrants(ctx, sess, cfg, func() (*config.Config, error) { return loadConfigIn(ctx, sess, "", dir) }); err != nil {
		return res, err
	}
	ensureGitIdentity(ctx, sess)
	name, noSession := o.name, o.noSession
	if name == "" {
		if name, err = newBoxName(ctx, sess); err != nil {
			return res, err
		}
	}
	p := api.ForkParams{ID: name, Idle: api.Idle{Timeout: cfg.Duration("idle_timeout"), CPUThreshold: cfg.Percent("idle.cpu_threshold")},
		Credentials: cfg.List("credentials"), Profile: o.profile, Allow: cfg.List("network.allow")}
	if err := checkAllow(p.Allow); err != nil {
		return res, err
	}
	repo, err := config.FindRepo(dir)
	if err != nil {
		return res, err
	}
	environment, ref := false, ""
	if repo != nil {
		ref = repo.ID
		if o.environment != "" {
			e, err := environmentFor(ctx, sess, o.environment)
			if err != nil {
				return res, err
			}
			if !strings.EqualFold(e.RootRepo(), repo.ID) {
				return res, fmt.Errorf("%s checks out %s at /workspace, not %s: hutch cloud moves work into that repository", e.Slug, cmp.Or(e.RootRepo(), "no repository"), repo.ID)
			}
			ref = e.ID
		}
		var versions []api.Template
		if err := rpc.Call(ctx, sess, api.TemplateList, api.EnvironmentParams{Environment: ref}, &versions); err != nil {
			return res, err
		}
		environment = len(versions) > 0
	}
	if !environment {
		return res, fmt.Errorf("%s has no environment template to start from: run hutch init in its Git repository, then hutch template build, and retry hutch cloud", dir)
	}
	p.Environment, p.Path = ref, laptopPath(repo.Root)
	if err := gitDelta(repo.Root, &p, out); err != nil {
		return res, err
	}
	if p.Delta.Size() > maxHandoff {
		return res, fmt.Errorf("the changes come to %s; hutch cloud carries up to %s: commit and push large files first, or ignore them", size(p.Delta.Size()), size(maxHandoff))
	}

	set := agents.Builtin()
	if !movesSessions && !noSession {
		noSession = true
		fmt.Fprintln(out, "Session:  agent sessions don't move between Windows and boxes; the box starts a new one")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return res, err
	}
	var found *agents.Session
	for _, a := range set.Sorted() {
		if noSession || !a.Agent() || a.Resume == "" || (o.agent != "" && a.Name != o.agent) {
			continue
		}
		s, err := agents.LatestSession(a, home, dir)
		if err != nil {
			return res, err
		}
		if s != nil && (found == nil || s.Modified.After(found.Modified)) {
			found = s
		}
	}
	tp := api.ThreadParams{Agent: o.agent, Autonomy: agents.Autonomy(cfg.String("autonomy")), Dir: boxDir(repo.Root, dir)}
	if tp.Agent == "" {
		tp.Agent = cfg.String("default_agent")
	}
	var openCodeExport []byte // the found OpenCode session, imported once the box exists
	if found != nil {
		tp.Agent, tp.Resume = found.Agent, found.ID
		total := 0
		if set[found.Agent].Transcript == "opencode" {
			if openCodeExport, err = agents.RunOpenCode(home, nil, "export", found.ID); err != nil {
				return res, err
			}
			total = len(openCodeExport)
		}
		for _, rel := range found.Files {
			data, err := os.ReadFile(filepath.Join(home, rel))
			if err != nil {
				return res, err
			}
			total += len(data)
			tp.Files = append(tp.Files, guestproto.File{Path: "~/" + filepath.ToSlash(rel), Mode: 0o600, Data: data})
		}
		if total > maxHandoff {
			return res, fmt.Errorf("the %s session is %s; hutch cloud carries up to %s", found.Agent, size(total), size(maxHandoff))
		}
		fmt.Fprintf(out, "Session:  %s session %s, last written %s\n", found.Agent, found.ID, ago(found.Modified))
		if time.Since(found.Modified) < 30*time.Second {
			fmt.Fprintf(out, "          If %s is still running here, quit it: what it does from now on stays on this laptop.\n", found.Agent)
		}
	} else if !noSession {
		fmt.Fprintf(out, "Session:  none found for %s; starting a new %s\n", dir, cmp.Or(tp.Agent, "session of the credential profile's default agent"))
	}

	start := time.Now()
	var b api.Box
	if err := callOperation(ctx, sess, api.BoxFork, p, &b, out, out); err != nil {
		return res, err
	}
	res.Box = b.ID
	tp.Box = b.ID
	if openCodeExport != nil {
		// The box has the work at this same path.
		err := importOpenCode(ctx, sess, b.ID, openCodeExport, dir, dir)
		if errors.Is(err, agents.ErrOpenCodeVersions) {
			fmt.Fprintf(out, "Session:  %v, so the box starts a new one\n", err)
			fmt.Fprint(out, openCodeUpgrade(home))
			tp.Resume = ""
		} else if err != nil {
			return res, fmt.Errorf("box %s has your work, but its OpenCode session didn't go in: %w", b.ID, err)
		}
	}
	var t api.Thread
	if err := rpc.Call(ctx, sess, api.ThreadNew, tp, &t); err != nil {
		return res, fmt.Errorf("box %s has your work, but its terminal failed: %w", b.ID, err)
	}
	res.Thread, res.Agent, res.Session = t.N, t.Agent, tp.Resume
	verb := "started"
	if tp.Resume != "" {
		verb = "resumed your session"
	}
	fmt.Fprintf(out, "\n✓ %s/%d %s %s in %s\n  hutch attach %s/%d\n", b.ID, t.N, t.Agent, verb, time.Since(start).Round(100*time.Millisecond), b.ID, t.N)
	if dirty, _ := git(repo.Root, "status", "--porcelain"); dirty != "" {
		msg := "hutch cloud " + b.ID
		if _, err := git(repo.Root, "stash", "push", "-q", "-u", "-m", msg); err != nil {
			fmt.Fprintf(out, "Couldn't stash your local changes (%v); the box has them too.\n", err)
		} else {
			res.Stash = msg
			fmt.Fprintf(out, "Stashed your local changes as %q; the box has them, so drop it once you're done.\n", msg)
		}
	}
	fmt.Fprintln(out, "You can close your laptop.")
	return res, nil
}

// openCodeUpgrade is the hint after a session that couldn't move between
// OpenCode 1 and 2, when this computer has 1: boxes run OpenCode 2.
func openCodeUpgrade(home string) string {
	if v, err := agents.RunOpenCode(home, nil, "version"); err == nil && agents.OpenCodeVersion(v) == 1 {
		return "          Upgrade OpenCode here to keep sessions: curl -fsSL https://opencode.ai/v2/install | bash\n"
	}
	return ""
}

// broughtBack is what hutch local checked out, and how to continue each agent's
// sessions here.
type broughtBack struct {
	Box      string            `json:"box"`
	Branch   string            `json:"branch"`
	Head     string            `json:"head"`
	Checkout string            `json:"checkout"`
	WIP      bool              `json:"wip,omitempty"`
	Asleep   bool              `json:"asleep"`
	Continue map[string]string `json:"continue,omitempty"`
}

// bringBack is hutch local: it commits box id's work, checks its branch out in
// the clean checkout at dir, copies its agents' sessions here, and puts it to
// sleep. It writes its progress to out.
func bringBack(ctx context.Context, sess *yamux.Session, id, dir string, out io.Writer) (broughtBack, error) {
	res := broughtBack{Box: id}
	b, err := boxBranch(ctx, sess, id)
	if err != nil {
		return res, err
	}
	repo, err := config.FindRepo(dir)
	if err != nil {
		return res, err
	}
	var environment api.Environment
	if b.Environment != "" {
		if environment, err = environmentFor(ctx, sess, b.Environment); err != nil {
			return res, err
		}
	}
	if repo == nil || !strings.EqualFold(repo.ID, environment.RootRepo()) {
		return res, fmt.Errorf("run this in a checkout of %s", cmp.Or(environment.RootRepo(), "its repository"))
	}
	// Every session of the box's agents comes back; the agent's own picker
	// chooses among them.
	var agentNames []string
	for _, t := range b.Threads {
		if t.Agent != "" && !slices.Contains(agentNames, t.Agent) {
			agentNames = append(agentNames, t.Agent)
		}
	}

	if dirty, err := git(repo.Root, "status", "--porcelain"); err != nil {
		return res, err
	} else if dirty != "" {
		return res, fmt.Errorf("%s has uncommitted changes; commit or stash them first, so the box's branch can come in", repo.Root)
	}

	branch, head, wip, err := commitBox(ctx, sess, id)
	if err != nil {
		return res, err
	}
	if wip {
		fmt.Fprintf(out, "Committed %s's uncommitted work as \"WIP (hutch)\".\n", id)
	}
	if err := fetchBox(ctx, sess, id, repo.Root, "refs/heads/"+branch, head); err != nil {
		return res, err
	}

	set := agents.Builtin()
	if !movesSessions {
		// Their paths are the box's; on Windows they stay there.
		agentNames = nil
	}
	sessions, err := boxSessions(ctx, sess, id, set, agentNames, out)
	if err != nil {
		return res, err
	}
	if err := checkoutHere(repo.Root, branch, head); err != nil {
		return res, err
	}
	res.Branch, res.Head, res.Checkout, res.WIP = branch, head, repo.Root, wip
	var slept api.Box
	asleep := fmt.Sprintf("✓ %s is asleep", id)
	if err := rpc.Call(ctx, sess, api.BoxSleep, api.IDParams{ID: id}, &slept); err != nil {
		asleep = fmt.Sprintf("! %s is still awake (sleep failed: %v): hutch sleep %s", id, err, id)
	} else {
		res.Asleep = true
	}

	from := b.Path
	if from == "" {
		from = "/workspace"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return res, err
	}
	openCodeHere := 0     // OpenCode's major version here, once a session needs it
	upgradeShown := false // the OpenCode upgrade hint, printed once
	for _, f := range sessions {
		if f.transcript == "opencode" {
			if openCodeHere == 0 {
				openCodeHere = -1
				if v, err := agents.RunOpenCode(home, nil, "version"); err != nil {
					fmt.Fprintf(out, "warning: %s's OpenCode sessions stay there: %v\n", id, err)
				} else {
					openCodeHere = agents.OpenCodeVersion(v)
				}
			}
			if openCodeHere < 0 {
				continue
			}
			sid, dir, body, err := agents.OpenCodeImport(f.data, from, repo.Root, openCodeHere)
			if err == nil {
				_, err = agents.RunOpenCode(home, bytes.NewReader(body), "import", sid, dir)
			}
			if err != nil {
				fmt.Fprintf(out, "warning: OpenCode session %s didn't come back: %v\n", sid, err)
				if errors.Is(err, agents.ErrOpenCodeVersions) && !upgradeShown {
					upgradeShown = true
					fmt.Fprint(out, openCodeUpgrade(home))
				}
			}
			continue
		}
		rel, data := agents.Relocate(f.transcript, f.rel, f.data, from, repo.Root)
		dst := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return res, err
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return res, err
		}
	}

	subject, _ := git(repo.Root, "log", "-1", "--format=%h %s")
	fmt.Fprintf(out, "\n✓ %s at %s\n  in %s\n%s\n", branch, subject, repo.Root, asleep)
	for _, name := range agentNames {
		argv, err := set.PickArgv(name, "ask")
		if err != nil {
			continue
		}
		if res.Continue == nil {
			res.Continue = map[string]string{}
		}
		res.Continue[name] = strings.Join(argv, " ")
		fmt.Fprintf(out, "\nContinue a %s session here:\n  %s\n", name, res.Continue[name])
	}
	return res, nil
}

func newBoxName(ctx context.Context, sess *yamux.Session) (string, error) {
	boxes, err := listBoxes(ctx, sess)
	if err != nil {
		return "", err
	}
	taken := map[string]bool{}
	for _, b := range boxes {
		taken[b.ID] = true
	}
	return names.New(taken), nil
}

// gitDelta fills in what a box needs to continue the current branch: HEAD, the
// commits origin lacks, staged and unstaged changes, and untracked files.
func gitDelta(root string, p *api.ForkParams, out io.Writer) error {
	branch, _ := git(root, "symbolic-ref", "--short", "-q", "HEAD")
	if branch == "" {
		return errors.New("HEAD is detached; check out a branch first (the box continues your branch)")
	}
	commit, err := git(root, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	d := &api.Delta{}
	ahead, _ := git(root, "rev-list", "--count", "HEAD", "--not", "--remotes=origin")
	if ahead != "0" && ahead != "" {
		f, err := os.CreateTemp("", "hutch-bundle-*")
		if err != nil {
			return err
		}
		f.Close()
		defer os.Remove(f.Name())
		if _, err := git(root, "bundle", "create", "-q", f.Name(), "HEAD", "--not", "--remotes=origin"); err != nil {
			return err
		}
		if d.Bundle, err = os.ReadFile(f.Name()); err != nil {
			return err
		}
	}
	if d.Staged, err = gitRaw(root, "diff", "--cached", "--binary"); err != nil {
		return err
	}
	if d.Unstaged, err = gitRaw(root, "diff", "--binary"); err != nil {
		return err
	}
	list, err := gitRaw(root, "ls-files", "-o", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	untracked := splitNul(list)
	if d.Files, err = tarFiles(root, untracked); err != nil {
		return err
	}
	if len(untracked) == 0 {
		d.Files = nil
	}
	changed, _ := git(root, "diff", "--name-only", "HEAD")
	nChanged := 0
	if changed != "" {
		nChanged = len(strings.Split(changed, "\n"))
	}
	p.Branch, p.Commit, p.Delta = branch, commit, d
	if def, _ := git(root, "symbolic-ref", "--short", "-q", "refs/remotes/origin/HEAD"); def == "origin/"+branch {
		fmt.Fprintf(out, "Branch:   %s @ %s (the default branch, so the box works on hutch/%s from here)\n", branch, commit[:7], p.ID)
	} else {
		fmt.Fprintf(out, "Branch:   %s @ %s (the box continues this branch)\n", branch, commit[:7])
	}
	delta := fmt.Sprintf("%d changed, %d untracked", nChanged, len(untracked))
	if ahead != "0" && ahead != "" {
		delta = plural(ahead, "commit") + " not on origin, " + delta
	}
	fmt.Fprintf(out, "Delta:    %s (%s)\n", delta, size(d.Size()))
	return nil
}

func gitRaw(root string, args ...string) ([]byte, error) {
	out, err := exec.Command("git", append([]string{"-C", root}, args...)...).Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return nil, fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(ee.Stderr)))
	}
	return out, err
}

func splitNul(b []byte) []string {
	var out []string
	for _, s := range strings.Split(string(b), "\x00") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// tarFiles archives files and symlinks under root; anything else is skipped.
func tarFiles(root string, files []string) ([]byte, error) {
	var buf bytes.Buffer
	if err := dirtar.Write(&buf, root, files); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type sessionFile struct {
	transcript, rel string
	data            []byte
}

// boxSessions copies the agents' session files out of a box, with the transcript
// format of each: everything under each agent's sessions directory, since a box
// works on one checkout.
// boxDir is where dir, in the checkout at root, is in a box.
func boxDir(root, dir string) string {
	if laptopPath(root) != "" {
		return dir
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	return "/workspace/" + filepath.ToSlash(rel)
}

func boxSessions(ctx context.Context, sess *yamux.Session, box string, set agents.Set, names []string, warn io.Writer) ([]sessionFile, error) {
	var out []sessionFile
	for _, name := range names {
		a := set[name]
		if a == nil || a.Sessions == "" {
			continue
		}
		if a.Transcript == "opencode" {
			ss, err := boxOpenCodeSessions(ctx, sess, box)
			if err != nil {
				return nil, fmt.Errorf("%s's opencode sessions: %w", box, err)
			}
			if len(ss) == 0 {
				fmt.Fprintf(warn, "warning: no %s sessions in %s\n", name, box)
			}
			out = append(out, ss...)
			continue
		}
		var buf, stderr bytes.Buffer
		script := `cd && [ -d "$1" ] || exit 0; find "$1" -type f -print0 | tar --null -T - -cf -`
		code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: box, Argv: []string{"sh", "-c", script, "sh", a.SessionsRoot()}}, &buf, &stderr)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit %d: %s", code, strings.TrimSpace(stderr.String()))
		}
		if err != nil {
			return nil, fmt.Errorf("%s's %s sessions: %w", box, name, err)
		}
		tr := tar.NewReader(&buf)
		found := false
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
			if h.Typeflag != tar.TypeReg || strings.Contains(h.Name, "..") {
				continue
			}
			data, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			out = append(out, sessionFile{transcript: a.Transcript, rel: h.Name, data: data})
			found = true
		}
		if !found {
			fmt.Fprintf(warn, "warning: no %s session files in %s\n", name, box)
		}
	}
	return out, nil
}

// commitBox commits a box's uncommitted work as WIP, the one commit Hutch makes,
// and returns its branch and head.
func commitBox(ctx context.Context, sess *yamux.Session, box string) (branch, head string, wip bool, err error) {
	// A box made before it had a git identity commits as this computer's.
	script := `set -e
branch=$(git symbolic-ref --short -q HEAD) || { echo "HEAD is detached in the box; check out a branch first" >&2; exit 3; }
wip=no
git add -A
if ! git diff --cached --quiet; then
  if git config user.email >/dev/null; then git commit -q -m "WIP (hutch)"
  else git -c "user.name=$1" -c "user.email=$2" commit -q -m "WIP (hutch)"; fi
  wip=yes
fi
echo "$branch $(git rev-parse HEAD) $wip"`
	var out, stderr bytes.Buffer
	code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: box, Dir: "/workspace", Argv: []string{"sh", "-c", script, "sh", gitGlobal("user.name"), gitGlobal("user.email")}}, &out, &stderr)
	if err == nil && code != 0 {
		err = errors.New(strings.TrimSpace(stderr.String()))
	}
	if err != nil {
		return "", "", false, fmt.Errorf("%s: %w", box, err)
	}
	f := strings.Fields(out.String())
	if len(f) != 3 {
		return "", "", false, fmt.Errorf("%s: unexpected answer %q", box, out.String())
	}
	return f[0], f[1], f[2] == "yes", nil
}

// fetchBox brings a box's commits up to head, at ref there, into the repository at
// root as a git bundle over Hutch's connection, so no remote is needed: everything
// since the commits this repository's branches already have.
func fetchBox(ctx context.Context, sess *yamux.Session, box, root, ref, head string) error {
	if _, err := git(root, "cat-file", "-e", head+"^{commit}"); err == nil {
		return nil
	}
	tips, err := git(root, "for-each-ref", "--format=%(objectname)", "refs/heads", "refs/remotes", "refs/tags")
	if err != nil {
		return err
	}
	script := `not=
for c; do git cat-file -e "$c^{commit}" 2>/dev/null && not="$not ^$c"; done
git bundle create -q - "$0" $not`
	f, err := os.CreateTemp("", "hutch-bundle-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	var stderr bytes.Buffer
	code, err := rpc.Exec(ctx, sess, api.BoxExec, api.ExecParams{ID: box, Dir: "/workspace", Argv: append([]string{"sh", "-c", script, ref}, strings.Fields(tips)...)}, f, &stderr)
	f.Close()
	if err == nil && code != 0 {
		err = errors.New(strings.TrimSpace(stderr.String()))
	}
	if err != nil {
		return fmt.Errorf("bundle %s's commits: %w", box, err)
	}
	if _, err := git(root, "fetch", "-q", f.Name(), ref); err != nil {
		return fmt.Errorf("take in %s's commits: %w", box, err)
	}
	return nil
}

// checkoutHere checks out branch at head in the clean checkout at root: a new
// branch, or a fast-forward of the one here. One that has diverged is left alone.
func checkoutHere(root, branch, head string) error {
	if _, err := git(root, "rev-parse", "-q", "--verify", "refs/heads/"+branch); err != nil {
		_, err := git(root, "checkout", "-q", "--no-track", "-b", branch, head)
		return err
	}
	if _, err := git(root, "merge-base", "--is-ancestor", "refs/heads/"+branch, head); err != nil {
		return fmt.Errorf("your %s has commits the box's doesn't; nothing was changed here. Merge the box's work with: git switch %s && git merge %s", branch, branch, head[:12])
	}
	if _, err := git(root, "checkout", "-q", branch); err != nil {
		return err
	}
	_, err := git(root, "merge", "-q", "--ff-only", head)
	return err
}

func size(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

func plural(n, word string) string {
	switch {
	case n == "1":
		return n + " " + word
	case strings.HasSuffix(word, "x"):
		return n + " " + word + "es"
	}
	return n + " " + word + "s"
}

// openCodeInBox runs agents.OpenCodeScript in a box as dev, with in as its input.
func openCodeInBox(ctx context.Context, sess *yamux.Session, box string, in []byte, args ...string) ([]byte, error) {
	var out, stderr bytes.Buffer
	code, err := execWithInput(ctx, sess, api.ExecParams{ID: box, User: "dev", Argv: append([]string{"sh", "-c", agents.OpenCodeScript, "sh"}, args...)},
		bytes.NewReader(in), &out, &stderr)
	switch {
	case err == nil && code == 3:
		err = agents.ErrNoOpenCode
	case err == nil && code != 0:
		err = fmt.Errorf("opencode %s: exit %d: %s", args[0], code, strings.TrimSpace(stderr.String()))
	}
	return out.Bytes(), err
}

// importOpenCode puts a session's export into a box's OpenCode, its directory
// from becoming to.
func importOpenCode(ctx context.Context, sess *yamux.Session, box string, export []byte, from, to string) error {
	v, err := openCodeInBox(ctx, sess, box, nil, "version")
	if err != nil {
		return err
	}
	id, dir, body, err := agents.OpenCodeImport(export, from, to, agents.OpenCodeVersion(v))
	if err != nil {
		return err
	}
	_, err = openCodeInBox(ctx, sess, box, body, "import", id, dir)
	return err
}

// boxOpenCodeSessions exports every top-level OpenCode session in a box, each as
// a sessionFile whose data is its export.
func boxOpenCodeSessions(ctx context.Context, sess *yamux.Session, box string) ([]sessionFile, error) {
	list, err := openCodeInBox(ctx, sess, box, nil, "list", "/workspace")
	if errors.Is(err, agents.ErrNoOpenCode) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ss, err := agents.ParseOpenCodeSessions(list)
	if err != nil || len(ss) == 0 {
		return nil, err
	}
	ids := []string{"export"}
	for _, s := range ss {
		ids = append(ids, s.ID)
	}
	exports, err := openCodeInBox(ctx, sess, box, nil, ids...)
	if err != nil {
		return nil, err
	}
	split, err := agents.SplitOpenCodeExports(exports)
	var out []sessionFile
	for _, e := range split {
		out = append(out, sessionFile{transcript: "opencode", data: e})
	}
	return out, err
}
