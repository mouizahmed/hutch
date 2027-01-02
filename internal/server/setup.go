package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Every box is set up by makeBox. What differs between the ways of making one
// is the table below: each row says where a new box's parts come from.

type (
	diskFrom    int // what it starts from, which also says where it can be placed
	codeFrom    int
	secretsFrom int
	networkFrom int // the network, the inbound lock and the allowed addresses
	loginsFrom  int
	agentsFrom  int
)

const (
	diskVersion diskFrom = iota // the environment's template version in use
	diskSource                  // the copied box's, on its machine
	diskImage                   // a cold boot of an image
	diskDefault                 // the machine's default template, built from the default image
)

const (
	codeNone        codeFrom = iota
	codeLatest               // each repository's latest base branch, on hutch/<box>
	codeSources              // the source's, uncommitted too, on a branch of its own
	codeWork                 // the source's Git work on its branch; other repositories latest
	codeClone                // cloned fresh
	codeCloneBranch          // cloned fresh, on hutch/template
	codeTemplate             // the version's, on hutch/template
)

const (
	secretsNone    secretsFrom = iota
	secretsInDisk              // whatever its disk holds: the source's, or its version's
	secretsCurrent             // the environment's secrets as they are now
)

const (
	netEnvironment networkFrom = iota // the environment's, else your settings'; the request may change it
	netCopy                           // the source's, no looser than its environment asks now
	netStricter                       // the stricter of the source's and what a new box of the environment gets
	netGiven                          // the caller settled it, from the recipe or a version's build settings
)

const (
	loginsProfile   loginsFrom = iota // those asked for, from the environment's or default profile
	loginsSource                      // the source's, unless the caller asks for others and may
	loginsNoneAdded                   // recorded or set by the row's own steps: no user layer
)

const (
	agentsInDisk agentsFrom = iota // whatever its disk has
	agentsImage                    // installed once it's made; a failure is a warning
	agentsSetup                    // installed as part of setting it up, then the network is locked
)

// boxRow is one way of making a box. One that copies no box's disk takes its
// settings from its environment's and yours (applySettings); a copy keeps its
// source's.
type boxRow struct {
	name     string
	own      bool // a box someone works in: its own place in the bucket
	disk     diskFrom
	code     codeFrom
	secrets  secretsFrom
	onCreate bool // runs the recipe's on-create.sh
	network  networkFrom
	logins   loginsFrom
	agents   agentsFrom
	keep     bool // a failed setup leaves the box to look at
}

var (
	fromTemplate = boxRow{name: "template", own: true,
		disk: diskVersion, code: codeLatest, secrets: secretsCurrent,
		onCreate: true, network: netEnvironment, logins: loginsProfile}

	// Fork and --from.
	fromBoxCopy = boxRow{name: "copy", own: true,
		disk: diskSource, code: codeSources, secrets: secretsInDisk,
		network: netCopy, logins: loginsSource}

	// The same, of a snapshot, which may be older than the environment's secrets.
	fromSnapshot = boxRow{name: "copy of a snapshot", own: true,
		disk: diskSource, code: codeSources, secrets: secretsCurrent,
		network: netCopy, logins: loginsSource}

	// hutch snapshot save: the box as it is, never started.
	asSnapshot = boxRow{name: "snapshot", own: true,
		disk: diskSource, secrets: secretsInDisk,
		network: netGiven, logins: loginsNoneAdded}

	// --work-from.
	fromWork = boxRow{name: "work", own: true,
		disk: diskVersion, code: codeWork, secrets: secretsCurrent,
		onCreate: true, network: netStricter, logins: loginsSource}

	fromImage = boxRow{name: "image", own: true,
		disk: diskImage, secrets: secretsNone,
		network: netEnvironment, logins: loginsProfile, agents: agentsImage}

	fromDefaultImage = boxRow{name: "default image", own: true,
		disk: diskDefault, secrets: secretsNone,
		network: netEnvironment, logins: loginsProfile}

	// Hutch's own boxes, which others are made from.
	templateFromVersion = boxRow{name: "template box of a version",
		disk: diskVersion, code: codeTemplate, secrets: secretsInDisk,
		network: netGiven, logins: loginsProfile}

	templateFromScratch = boxRow{name: "new template box",
		disk: diskImage, code: codeCloneBranch, secrets: secretsCurrent,
		network: netGiven, logins: loginsProfile, agents: agentsSetup}

	buildingTemplate = boxRow{name: "template build",
		disk: diskImage, code: codeClone, secrets: secretsNone,
		network: netGiven, logins: loginsProfile, keep: true}

	templateRefresh = boxRow{name: "template refresh",
		disk: diskVersion, secrets: secretsInDisk,
		network: netGiven, logins: loginsNoneAdded}

	defaultTemplateBuild = boxRow{name: "default template",
		disk: diskImage, secrets: secretsNone,
		network: netGiven, logins: loginsNoneAdded, keep: true} // ensureDefaultTemplate removes it
)

// newBox is one box to make.
type newBox struct {
	row boxRow
	// What's asked for: ID, size of the request's network, logins and so on.
	// The row settles what the box gets.
	api.ForkParams
	image     string
	diskBytes int64

	env     api.Environment // whose box it is; zero outside one
	source  api.Box         // the box copied, or whose Git work is taken
	netEnv  api.Environment // the environment whose network limits a copy
	version api.Template    // the template version it starts from
	unpin   func()          // releases version once the box records it
	taken   func()          // releases source once the box has what it takes from it
	meta    boxMeta
	recipe  *api.TemplateParams // a build's or template box's
	imageID string              // a diagnostic build's own image
	from    string              // what a built image was built from
	// skipped is what of the environment the box goes without, for its warnings.
	skipped []string
	// settings are what applySettings read them from.
	settings *config.Config
	// intent is its create's, until that ends; none for a box Hutch keeps.
	intent intent
	// then is what only this row does, after the setup every box gets.
	then func(ctx context.Context, w *workerConn, b api.Box) error
}

// makeBox makes n. The box it returns is as its worker reported it, with the
// branch and base it was put on. A box that isn't kept is removed when any step
// fails.
func (s *Server) makeBox(ctx context.Context, n *newBox, stdout, stderr io.Writer) (_ api.Box, _ *workerConn, err error) {
	n.intent.id = "create " + randomHex(8)
	if ctx, err = s.live.begin(ctx, n.intent.id, "the create of "+n.ID, n.env.ID); err != nil {
		return api.Box{}, nil, err
	}
	defer s.live.end(n.intent.id)
	defer func(ctx context.Context) { err = stopped(ctx, err) }(ctx)
	if err := s.settle(ctx, n); err != nil {
		return api.Box{}, nil, err
	}
	var repos []api.EnvironmentRepo
	var work *os.File
	switch n.row.code {
	case codeLatest, codeWork:
		var err error
		if repos, err = n.checkoutRepos(stderr); err != nil {
			return api.Box{}, nil, err
		}
		if n.row.code == codeWork {
			step(stdout, "read Git work from %s", n.source.ID)
			// Spooled before the box is placed: a failed read leaves no box,
			// and a queued create holds no source open.
			var left strings.Builder
			if work, err = s.captureBoxWork(ctx, n.source, n.FromWorktree, n.version.RootCommit(), &left); err != nil {
				return api.Box{}, nil, err
			}
			for line := range strings.Lines(left.String()) {
				n.skip(stderr, strings.TrimPrefix(strings.TrimSpace(line), "warning: "))
			}
			defer os.Remove(work.Name())
			defer work.Close()
			n.releaseSource()
		}
	case codeNone, codeSources, codeClone, codeCloneBranch, codeTemplate:
	}

	if n.row.disk == diskImage {
		if n.recipe != nil {
			n.image = cmp.Or(n.imageID, templateImageName(n.env.Slug, *n.recipe))
		}
		defer s.pinImage(n.image)()
	}
	w, release, err := s.placeBox(ctx, n, stdout, stderr)
	if err != nil {
		return api.Box{}, nil, err
	}
	begin(ctx)
	ctx, cctx, done, err := s.beginCreate(ctx, n, w)
	if err != nil {
		release()
		return api.Box{}, nil, err
	}
	defer done()
	var b api.Box
	limit := bootLimit
	if n.Snapshot {
		limit = saveLimit(n.source.MemMiB) // it's written to the disk
	}
	err = bounded(ctx, limit, io.Discard, io.Discard, func(ctx context.Context, _, _ io.Writer) (err error) {
		b, err = s.startBox(ctx, w, n)
		return err
	})
	if errors.Is(err, errStalled) {
		err = fmt.Errorf("start %s: %w", n.ID, err)
	}
	// From here the box counts for itself.
	release()
	if n.row.disk == diskSource {
		n.releaseSource()
	}
	if err != nil {
		// A box whose VM failed to start is kept to look into, with its place in the
		// bucket. Else there may still be one: it could be the answer that was lost.
		if _, berr := s.store.box(n.ID); berr == nil {
			err = errors.Join(err, s.store.putMeta(n.ID, n.meta))
			s.dropIntent(n.intent.id)
		} else {
			s.giveUp(context.WithoutCancel(ctx), n.intent)
		}
		return b, w, err
	}
	// A version's saved memory with an older guest than this machine's, or other
	// agents than there are now, is replaced in the background.
	if n.row.disk == diskVersion && n.row.name != templateRefresh.name && (b.StaleGuest || s.agentsOutdated(n.version)) {
		b.StaleGuest = false
		s.refreshTemplate(ctx, n.env.ID, n.version.Version)
	}

	// A delete ends cctx, and with it whatever is left of the create.
	setup := func() error { return s.setUpBox(cctx, w, n, &b, repos, work, stdout, stderr) }
	if !n.row.keep && n.recipe == nil {
		// A build has its own limit, and the default template's steps theirs.
		setup = func() error {
			return bounded(cctx, setupStall, stdout, stderr, func(ctx context.Context, stdout, stderr io.Writer) error {
				return s.setUpBox(ctx, w, n, &b, repos, work, stdout, stderr)
			})
		}
	}
	if n.row.keep {
		// On disk before its machine's mark goes: that is all that tells a build the
		// lead lost its record of from a box to keep.
		err = s.store.putMeta(n.ID, n.meta)
		if err == nil {
			err = s.store.dropIntentOnDisk(n.intent.id)
		}
		if err != nil {
			s.giveUp(context.WithoutCancel(ctx), n.intent)
			return b, w, fmt.Errorf("record that %s has started: %w", n.ID, err)
		}
		s.tellCreated(context.WithoutCancel(ctx), n.ID)
		err := setup()
		return b, w, cmp.Or(deletedWhileCreating(cctx, n.ID), err)
	}
	method := api.BoxFork
	if n.row.disk == diskImage || n.row.disk == diskDefault {
		method = api.BoxBoot
	}
	if err := s.finish(cctx, b.ID, method, func() error { return cmp.Or(setup(), s.live.keep(n.intent.id)) }); err != nil {
		// A delete that called the create off removes the box itself.
		if deletedWhileCreating(cctx, b.ID) == nil {
			s.giveUp(context.WithoutCancel(ctx), n.intent)
		}
		return api.Box{}, w, err
	}
	if n.row.onCreate || n.row.agents == agentsImage {
		n.intent.kind, n.intent.Script = intentOnCreate, n.row.onCreate
		if err := s.store.updateIntent(n.intent); err != nil {
			s.giveUp(context.WithoutCancel(ctx), n.intent)
			return api.Box{}, w, fmt.Errorf("record that %s is set up: %w", b.ID, err)
		}
		defer s.created(context.WithoutCancel(ctx), n)
	} else {
		s.created(context.WithoutCancel(ctx), n)
	}
	// Someone's from here on: a delete of its environment is refused for it.
	s.live.end(n.intent.id)
	if n.row.onCreate {
		s.onCreate(cctx, w, n, b.ID, stdout, stderr)
	}
	// An image of your own has no template with the agents in it: they're
	// installed now. A failed install leaves a usable box.
	if n.row.agents == agentsImage {
		if err := s.installAgents(cctx, w, b.ID, nil, stdout, stderr); err != nil {
			s.warnBox(b.ID, stderr, "agents and their tools weren't all installed (%v)", err)
		}
	}
	if err := deletedWhileCreating(cctx, b.ID); err != nil {
		return api.Box{}, w, err
	}
	// Read from the record while it was still being set up.
	b.Creating = ""
	b.Withheld = withheld(n.settings, n.env)
	if recorded, err := s.store.box(b.ID); err == nil {
		b.Warnings, b.Desktop = recorded.Warnings, recorded.Desktop
	}
	return b, w, nil
}

// skip tells out what the box will go without, before there is a box to record
// it on.
func (n *newBox) skip(out io.Writer, msg string) {
	fmt.Fprintf(out, "warning: %s\n", msg)
	n.skipped = append(n.skipped, msg)
}

// disk is the box whose disk n's starts as, "" for an image.
func (n *newBox) disk() string {
	switch n.row.disk {
	case diskVersion:
		return n.version.Box
	case diskSource:
		return n.source.ID
	case diskDefault:
		return n.Source
	case diskImage:
	}
	return ""
}

// warnBox records that something of box id's setup failed or was skipped, so
// the box says so from then on, and tells out.
func (s *Server) warnBox(id string, out io.Writer, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	fmt.Fprintf(out, "warning: %s\n", msg)
	if err := s.store.addWarning(id, msg); err != nil {
		log.Printf("record a warning of %s (%s): %v", id, msg, err)
	}
	s.store.event(id, "warning", msg)
}

func (n *newBox) releaseSource() {
	if n.taken != nil {
		n.taken()
	}
}

// beginCreate holds n's box until done, and records that it's being created on w,
// which takes its name: until it's set up, or for one Hutch keeps to look into
// (row.keep), until it has started.
// hctx carries the hold; cctx also ends when a delete calls the create off.
func (s *Server) beginCreate(ctx context.Context, n *newBox, w *workerConn) (hctx, cctx context.Context, done func(), err error) {
	hctx, release, busy := s.tryHold(ctx, n.ID, holdOpen, "being created")
	if busy == "being created" {
		return nil, nil, nil, rpc.Errorf(rpc.Conflict, "box %q already exists", n.ID)
	} else if busy != "" {
		return nil, nil, nil, rpc.Errorf(rpc.Conflict, "%s is %s: try again", n.ID, busy)
	}
	if !n.row.keep {
		s.markCreating(hctx, n.ID)
	}
	cctx, stop := s.callable(hctx, n.ID, true)
	var uid string
	if n.row.own {
		uid = "b-" + randomHex(8)
		n.meta.uid = uid
	}
	n.intent = intent{id: n.intent.id, kind: intentCreate, target: n.ID, worker: w.id,
		intentData: intentData{Environment: n.env.ID, UID: uid}}
	done = func() {
		stop()
		release()
	}
	if !n.row.own {
		// One of Hutch's cut off on a machine that is away doesn't keep this one waiting.
		cut, err := s.store.intents(intentCreate)
		if err != nil {
			done()
			return nil, nil, nil, err
		}
		for _, in := range cut {
			if in.target == n.ID {
				s.undo(in)
			}
		}
	}
	if err := s.store.putCreate(n.intent, n.row.own); err != nil {
		done()
		return nil, nil, nil, err
	}
	return hctx, cctx, done, nil
}

// created is on disk before anyone has the box: with its intent back after a power
// cut, it would be one to remove.
func (s *Server) created(ctx context.Context, n *newBox) {
	if err := s.store.dropIntentOnDisk(n.intent.id); err != nil {
		log.Printf("intents: %v", err)
	}
	s.tellCreated(ctx, n.ID)
}

func (s *Server) dropIntent(id string) {
	if err := s.store.dropIntent(id); err != nil {
		log.Printf("intents: %v", err)
	}
}

// tellCreated lets the box's machine put it to sleep when idle, and save it now
// and then: it leaves a box alone while the box is being created.
func (s *Server) tellCreated(ctx context.Context, id string) {
	w, err := s.workerFor(id)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := rpc.Call(ctx, w.sess, api.BoxCreated, api.IDParams{ID: id}, nil); err != nil {
		log.Printf("%s: tell its machine it was created: %v", id, err)
	}
}

// settle decides the network and logins n gets, and refuses what it may not.
func (s *Server) settle(ctx context.Context, n *newBox) error {
	var err error
	if n.row.own && n.row.disk != diskSource {
		if err := s.applySettings(n); err != nil {
			return err
		}
	}
	if n.row.logins == loginsSource {
		if err := s.sourceLogins(n); err != nil {
			return err
		}
	}
	switch n.row.logins {
	case loginsProfile:
		// A build's were settled with its recipe's, and are checked again here.
		if n.Credentials, err = s.grantsFor(ctx, n.Credentials, n.Profile, n.source.ID, n.env.ID); err != nil {
			return err
		}
	case loginsSource:
		if n.Credentials, err = s.grantsFor(ctx, n.Credentials, n.Profile, n.source.ID, n.source.Environment); err != nil {
			return err
		}
	case loginsNoneAdded:
	}
	n.Profile = "" // the grants carry it, and the worker takes neither
	if n.GitHub != "" {
		if n.meta.github, _, err = s.chooseGitHub(ctx, n.GitHub, n.Credentials); err != nil {
			return err
		}
		n.GitHub = ""
	}

	// The disk the box starts with, when it has been used before.
	disk, what := "", ""
	switch {
	case n.row.disk == diskSource && n.source.Kind.Yours():
		disk, what = n.source.ID, n.source.ID
	case n.row.disk == diskVersion && n.row.own:
		disk, what = n.version.Box, fmt.Sprintf("template v%d of %s", n.version.Version, n.env.Slug)
	}
	// Before the logins, which a rebuild alone settles for an isolated one.
	if disk != "" && s.isolatedEnvironment(cmp.Or(n.env.ID, n.source.Environment)) {
		if err := s.checkCleanDisk(disk, what); err != nil {
			return err
		}
	}

	switch n.row.network {
	case netEnvironment:
		want, allow, err := s.newNetwork(ctx, n.env, n.Egress, n.Domains)
		if err != nil {
			return err
		}
		n.Egress, n.Domains, n.Allow = want.Mode, want.Domains, allow
	case netCopy, netStricter:
		if err := s.copyNetwork(ctx, n.source, n.netEnv, n.row.network == netStricter, &n.ForkParams); err != nil {
			return err
		}
	case netGiven:
	}

	// A disk may hold real logins, so its box can't be granted fewer.
	switch {
	case n.row.logins == loginsNoneAdded:
	case n.row.disk == diskSource:
		return s.forkLogins(n.source.ID, n.Credentials)
	case n.row.disk == diskVersion:
		return s.forkLogins(n.version.Box, n.Credentials)
	}
	return nil
}

// sourceLogins is what a box made from another takes unasked, "*" included: its
// source's logins. A box with only its Git work gets none the source lacks; a
// copy's caller may ask for more, where its request allows it.
func (s *Server) sourceLogins(n *newBox) error {
	had, err := s.store.boxCredentials(n.source.ID)
	if err != nil {
		return err
	}
	all := n.Credentials == nil || slices.Equal(n.Credentials, []string{"*"})
	switch {
	case had == nil: // its history is unknown, so all
		if n.Credentials == nil {
			n.Credentials = []string{"*"}
		}
	case all:
		n.Credentials = append([]string{}, unqualifiedGrants(had)...)
	case n.row.disk != diskSource:
		for _, c := range n.Credentials {
			if !granted(unqualifiedGrants(had), unqualified(c)) {
				return rpc.Errorf(rpc.Invalid, "a box made from %s can't be granted %q, which it lacks", n.source.ID, c)
			}
		}
	}
	return nil
}

func (n *newBox) checkoutRepos(stderr io.Writer) ([]api.EnvironmentRepo, error) {
	repos, skipped := checkoutRepos(n.env, n.version.Commits)
	if len(repos) == 0 || repos[0].Path != api.RootPath {
		if n.row.code == codeWork {
			return nil, rpc.Errorf(rpc.Invalid, "%s has no Git repository at %q to copy work from: make a copy of box %s instead", n.env.Slug, api.RootPath, n.source.ID)
		}
		if n.Branch != "" || n.Base != "" {
			return nil, rpc.Errorf(rpc.Invalid, "%s has no Git repository at %q to check out a branch in", n.env.Slug, api.RootPath)
		}
	}
	for _, r := range skipped {
		n.skip(stderr, fmt.Sprintf("%s was added after template v%d, so the box doesn't have it: rebuild the template", r.Repo, n.version.Version))
	}
	return repos, nil
}

// placeBox picks n's machine, holding room on it until release, and gets what
// the box starts from there.
func (s *Server) placeBox(ctx context.Context, n *newBox, stdout, stderr io.Writer) (w *workerConn, release func(), err error) {
	switch n.row.disk {
	case diskVersion:
		w, release, n.Source, err = s.placeVersionWorker(ctx, n.version, n.Worker, n.ID, stderr, n.row.name == templateRefresh.name, n.row.own)
		return w, release, err
	case diskSource:
		if w, err = s.worker(n.source.Worker); err != nil {
			return nil, nil, err
		}
		if n.Worker != "" && n.Worker != w.id && n.Worker != w.info.Name {
			return nil, nil, fmt.Errorf("a fork of %s is made where %s is, on %s", n.source.ID, n.source.ID, w.info.Name)
		}
		n.Source = n.source.ID
		// A copy is a box like any other and waits for room; a snapshot never runs.
		release = func() {}
		if !n.Snapshot {
			size := need{
				vcpus: cmp.Or(n.VCPUs, n.source.VCPUs), memMiB: cmp.Or(n.MemMiB, n.source.MemMiB),
				creating: true, beside: true,
			}
			waiting, done := s.waitingCopy(ctx, n.source.ID)
			defer done()
			// Refused at once if the machine could never hold it, and before a
			// running source is checkpointed.
			if _, release, err = s.placeWait(waiting, size, w.id, n.ID, stderr); err != nil {
				if waiting.Err() != nil && ctx.Err() == nil {
					err = rpc.Errorf(rpc.Conflict, "%s wasn't copied: %w", n.source.ID, context.Cause(waiting))
				}
				return nil, nil, err
			}
		}
		if n.source.State == api.BoxRunning {
			begin(ctx) // a detached caller is answered before the save, which takes a while
			step(stdout, "save %s, to copy it as it is now", n.source.ID)
			if err := bounded(ctx, saveLimit(n.source.MemMiB), stdout, stderr, func(ctx context.Context, _, _ io.Writer) error {
				_, err := s.callForBox(ctx, w, api.BoxSave, api.IDParams{ID: n.source.ID})
				return err
			}); err != nil {
				release()
				return nil, nil, fmt.Errorf("save %s: %w", n.source.ID, err)
			}
			// The save may have found its VM dead, and its disk gone back.
			if n.meta.environment != "" {
				m, err := s.store.meta(n.source.ID)
				if err != nil {
					release()
					return nil, nil, err
				}
				n.meta.secrets, n.meta.secretState, n.meta.configVersion = m.secrets, m.secretState, m.configVersion
			}
		}
		return w, release, nil
	case diskImage, diskDefault:
	}
	// The default template's machine is the one it's being built on.
	if n.row.name == defaultTemplateBuild.name {
		w, err = s.worker(n.Worker)
		return w, func() {}, err
	}
	size := need{memMiB: n.MemMiB, vcpus: n.VCPUs}
	if n.row.disk == diskDefault {
		size = s.defaultTemplateSize()
		size.memMiB, size.vcpus = cmp.Or(n.MemMiB, size.memMiB), cmp.Or(n.VCPUs, size.vcpus)
	}
	if err := s.checkFits(size, n.Worker); err != nil {
		return nil, nil, err
	}
	size.creating = n.row.own
	if w, release, err = s.placeWait(ctx, size, n.Worker, n.ID, stderr); err != nil {
		return nil, nil, err
	}
	switch {
	case n.row.disk == diskDefault:
		n.Source, err = s.ensureDefaultTemplate(ctx, w, stdout)
	case n.recipe != nil:
		if n.image, n.from, err = s.buildImage(ctx, w, n.image, *n.recipe, stdout, n.imageID != ""); err == nil {
			step(stdout, "boot %s (%d vCPU, %d MiB)", n.ID, n.VCPUs, n.MemMiB)
		}
	}
	if err != nil {
		release()
		return nil, nil, err
	}
	return w, release, nil
}

// startBox has w boot or fork n's box, and records it. It is the only place
// the server makes a box.
func (s *Server) startBox(ctx context.Context, w *workerConn, n *newBox) (api.Box, error) {
	p := n.ForkParams
	p.WorkFrom, p.FromWorktree = "", ""
	p.Creating = true
	p.VCPUs, p.MemMiB = 0, 0
	// A copy's branch is made in the box, not by its worker.
	if n.row.code == codeSources {
		p.Branch = ""
	}
	// A version that has never run can start with this machine's guest.
	p.FreshGuest = n.row.disk == diskVersion
	if n.row.own {
		p.Store = s.boxStore(n.env.ID, n.meta.uid, "")
		s.hostEnvironment(ctx, w, p.Store.Environment)
		// A box outside an environment made from the default template, or from
		// one that was, shares its chunks.
		if n.env.ID == "" && (n.row.disk == diskDefault || n.row.disk == diskSource) {
			shared, err := s.sharedBy(n.Source)
			if err != nil {
				return api.Box{}, err
			}
			p.Store.Shared, n.meta.shared = shared, shared
			s.hostEnvironment(ctx, w, shared)
		}
	}
	if err := s.clearName(ctx, w, p.ID); err != nil {
		return api.Box{}, err
	}
	var method string
	var params any
	var boot api.BootParams
	if n.row.disk == diskImage {
		method = api.BoxBoot
		boot = api.BootParams{ID: p.ID, Creating: p.Creating, Image: n.image, VCPUs: n.VCPUs, MemMiB: n.MemMiB, DiskBytes: n.diskBytes,
			Worker: p.Worker, Idle: p.Idle, Allow: p.Allow, Egress: p.Egress, Domains: p.Domains, Store: p.Store}
		// A build with a limited network is open while Hutch sets it up, until
		// lockDown; the recorded policy is the locked one all along.
		if n.recipe != nil {
			boot.Worker = ""
			if p.Egress.Restricted() {
				boot.Egress, boot.Domains = keys.EgressOpen, nil
			}
		}
		params = boot
	} else {
		method, params = api.BoxFork, p
	}
	b, err := s.callForBox(ctx, w, method, params)
	if err == nil {
		return b, nil
	}
	log.Printf("create %s on %s (%s): kind=%q: %v", p.ID, w.id, n.row.name, rpc.KindOf(err), err)
	if method == api.BoxBoot && n.row.name != defaultTemplateBuild.name && rpc.Answered(err) {
		return b, s.bootFailed(w, boot, err)
	}
	return b, err
}

// setUpBox is everything done to a box once it exists, in order. Each step is
// taken or left by the box's row.
func (s *Server) setUpBox(ctx context.Context, w *workerConn, n *newBox, b *api.Box, repos []api.EnvironmentRepo, work *os.File, stdout, stderr io.Writer) error {
	// What it is: its record, and the version or image behind it.
	if err := s.store.putMeta(b.ID, n.meta); err != nil {
		return err
	}
	if n.unpin != nil {
		n.unpin()
	}
	// What its disk was set up without, it lacks too.
	if err := s.store.copyWarnings(n.disk(), b.ID); err != nil {
		return err
	}
	// Read now: the source may have got its desktop while this waited for it.
	if from, err := s.store.box(n.disk()); err == nil && from.Desktop {
		if err := s.store.setDesktop(b.ID); err != nil {
			return err
		}
	}
	if from, err := s.store.box(b.ID); err == nil {
		for _, w := range from.Warnings {
			fmt.Fprintf(stderr, "warning: %s\n", w)
		}
	}
	for _, msg := range n.skipped {
		s.warnBox(b.ID, io.Discard, "%s", msg)
	}
	if n.recipe != nil && n.row.disk == diskImage || n.row.name == templateRefresh.name {
		if err := s.store.setImage(b.ID, n.from); err != nil {
			return err
		}
	}
	if n.recipe != nil && n.row.disk == diskImage {
		// The record is the locked policy, not the open one the box has until
		// lockDown.
		if n.Egress.Restricted() {
			if err := s.store.recordBoxNetwork(b.ID, n.Egress, n.Domains, n.Allow, api.InboundProxy); err != nil {
				return err
			}
		}
		if err := s.ensureTools(ctx, w, b.ID, stdout, stderr); err != nil {
			return err
		}
	}
	if err := s.linkPath(ctx, w, b.ID, n.Path, stderr); err != nil {
		return err
	}
	// Logins: those of another profile go, then the user layer brings its own.
	if n.row.logins != loginsNoneAdded {
		if n.row.disk == diskVersion || n.row.disk == diskSource {
			if err := s.dropOtherLogins(ctx, w, b.ID, n.Credentials); err != nil {
				return err
			}
		}
		if err := s.applyUserLayer(ctx, w, b.ID, n.Credentials); err != nil {
			return err
		}
	}
	if err := s.setUpCode(ctx, w, n, b, repos, work, stdout, stderr); err != nil {
		return err
	}
	// As a build does, so the setup agent can start in it, and so what's tried
	// in it has the files a build would.
	if n.row.agents == agentsSetup {
		if err := errors.Join(s.installAgents(ctx, w, b.ID, n.recipe.Recipe["hutch.toml"], stdout, stderr), s.lockDown(context.WithoutCancel(ctx), *b, *n.recipe)); err != nil {
			return err
		}
	}
	// A template box's, once its network is locked; other boxes' come with
	// their checkout.
	if n.row.code == codeCloneBranch || n.row.code == codeTemplate {
		submodules := n.env.Repos
		if n.row.code == codeTemplate {
			submodules, _ = checkoutRepos(n.env, n.version.Commits)
		}
		if err := s.initSubmodules(ctx, w, b.ID, submodules, stderr); err != nil {
			return err
		}
	}
	if n.row.secrets == secretsCurrent {
		if err := s.currentSecrets(ctx, w, n, b.ID, stdout); err != nil {
			return err
		}
	}
	// These two start at their disk's size, not necessarily the one asked for.
	if n.row.disk == diskDefault || n.row.disk == diskSource {
		if err := s.resizeBox(ctx, b, n.VCPUs, n.MemMiB, stdout, stderr); err != nil {
			return err
		}
	}
	if n.then != nil {
		return n.then(ctx, w, *b)
	}
	return nil
}

func (s *Server) setUpCode(ctx context.Context, w *workerConn, n *newBox, b *api.Box, repos []api.EnvironmentRepo, work *os.File, stdout, stderr io.Writer) error {
	switch n.row.code {
	case codeNone:
		// A copy of a box outside an environment may carry a directory.
		if n.row.disk == diskSource && n.Delta.Size() > 0 {
			return s.extractFiles(ctx, w, b.ID, n.Delta, stderr)
		}
		if n.row.disk == diskSource && n.source.Kind.Yours() && !n.Snapshot {
			return s.branchOthers(ctx, w, n, b.ID, "hutch/"+b.ID, nil)
		}
	case codeLatest, codeWork:
		return s.checkOutLatest(ctx, w, n, b, repos, work, stdout, stderr)
	case codeSources:
		if err := s.branchCopy(ctx, w, n, b.ID, stderr); err != nil {
			return err
		}
		var err error
		*b, err = s.store.box(b.ID)
		return err
	case codeClone, codeCloneBranch:
		for _, r := range cloneOrder(n.env.Repos) {
			if err := s.cloneRepo(ctx, w, b.ID, r, n.recipe.CloneURL, n.recipe.RootCommit(), stdout, stderr); err != nil {
				return err
			}
		}
		// Without a clone to make it, /workspace may not be there.
		if len(n.env.Repos) == 0 {
			if err := s.run(ctx, w, b.ID, api.ExecParams{User: "root", Argv: []string{"sh", "-c", "mkdir -p " + workspace + " && chown dev:dev " + workspace}}, stdout, stderr); err != nil {
				return err
			}
		}
		if err := s.writeRecipe(ctx, w, b.ID, *n.recipe); err != nil {
			return err
		}
		if n.row.code == codeClone {
			return nil
		}
		var err error
		b.Branch, b.Base, err = s.templateBranches(ctx, w, b.ID, n.env.Repos, *n.recipe, stderr)
		return err
	case codeTemplate:
		if err := s.writeRecipe(ctx, w, b.ID, *n.recipe); err != nil {
			return err
		}
		repos, _ := checkoutRepos(n.env, n.version.Commits)
		var err error
		b.Branch, b.Base, err = s.templateBranches(ctx, w, b.ID, repos, *n.recipe, stderr)
		return err
	}
	return nil
}

// checkOutLatest puts each repository of a box made from a template version on
// the box's branch from its latest base, or, with work, the root one on its
// source's work.
func (s *Server) checkOutLatest(ctx context.Context, w *workerConn, n *newBox, b *api.Box, repos []api.EnvironmentRepo, work *os.File, stdout, stderr io.Writer) error {
	fetch := repos
	// A source box's Git work comes with what it needs.
	if work != nil {
		fetch = slices.DeleteFunc(slices.Clone(repos), func(r api.EnvironmentRepo) bool { return r.Path == api.RootPath })
	}
	if len(fetch) > 0 {
		step(stdout, "fetch from origin")
	}
	if err := s.fetchOrigins(ctx, w, b.ID, fetch); err != nil {
		return err
	}
	for _, r := range repos {
		var err error
		switch {
		case r.Path != api.RootPath:
			_, err = s.checkoutDir(ctx, w, b.ID, repoDir(r.Path), "hutch/"+b.ID, r.Ref, true, stderr)
		case work != nil:
			b.Branch, b.Base, err = s.applyBoxWork(ctx, w, b.ID, n.source.Base, work, stderr)
		case n.Branch != "":
			step(stdout, "your changes")
			err = s.takeOver(ctx, w, n, b, stderr)
		default:
			b.Branch, b.Base, err = s.checkoutBranch(ctx, w, b.ID, "hutch/"+b.ID, cmp.Or(n.Base, n.settings.String("base"), r.Ref), stderr)
		}
		if err != nil {
			if r.Path != api.RootPath {
				err = fmt.Errorf("%s: %w", r.Path, err)
			}
			return err
		}
	}
	return nil
}

// takeOver puts the root repository on the laptop's branch (hutch cloud),
// compared with the base setting where there is one.
func (s *Server) takeOver(ctx context.Context, w *workerConn, n *newBox, b *api.Box, stderr io.Writer) error {
	base, p := n.settings.String("base"), n.ForkParams
	// Work on the base itself moves to the box's own branch, as on the default one.
	if base != "" && p.Branch == base {
		p.Branch = "hutch/" + b.ID
	}
	var err error
	if b.Branch, b.Base, err = s.takeOverBranch(ctx, w, b.ID, p, stderr); err != nil || base == "" {
		return err
	}
	if err := s.run(ctx, w, b.ID, api.ExecParams{Dir: workspace, Argv: []string{"git", "rev-parse", "-q", "--verify", "refs/remotes/origin/" + base}}, io.Discard, stderr); err != nil {
		return rpc.Errorf(rpc.Invalid, "base %q is not a branch on origin", base)
	}
	b.Base = base
	return s.store.setBoxGit(b.ID, b.Branch, b.Base)
}

// branchCopy starts a copy's own branch (n.Branch, else hutch/<box>) in each of
// its environment's repositories, from where the source's work stands,
// uncommitted changes included.
func (s *Server) branchCopy(ctx context.Context, w *workerConn, n *newBox, box string, stderr io.Writer) error {
	branch := cmp.Or(n.Branch, "hutch/"+box)
	repos, _ := checkoutRepos(n.env, n.meta.commits)
	for _, r := range repos {
		base := ""
		if r.Path == api.RootPath {
			base = n.source.Base
		}
		base, err := s.branchFork(ctx, w, box, repoDir(r.Path), branch, base, stderr)
		if err != nil {
			return err
		}
		if r.Path == api.RootPath {
			if err := s.store.setBoxGit(box, branch, base); err != nil {
				return err
			}
		}
	}
	return s.branchOthers(ctx, w, n, box, branch, repos)
}

// resizeBox gives a new box the size asked for, where it differs from the one
// it has. A forked save's memory only restores at its own size, so another
// one costs a cold boot.
func (s *Server) resizeBox(ctx context.Context, b *api.Box, vcpus, memMiB int, stdout, stderr io.Writer) error {
	resize := api.ResizeParams{ID: b.ID}
	if vcpus > 0 && vcpus != b.VCPUs {
		resize.VCPUs = vcpus
	}
	if memMiB > 0 && memMiB != b.MemMiB {
		resize.MemMiB = memMiB
	}
	if resize.VCPUs == 0 && resize.MemMiB == 0 {
		return nil
	}
	if _, err := s.resize(ctx, resize, stdout, stderr); err != nil {
		return fmt.Errorf("resize %s: %w", b.ID, err)
	}
	resized, err := s.store.box(b.ID)
	if err == nil {
		*b = resized
	}
	return err
}

// onCreate runs the recipe's on-create.sh. A failing one is reported, not
// fatal: the box is usable.
func (s *Server) onCreate(ctx context.Context, w *workerConn, n *newBox, box string, stdout, stderr io.Writer) {
	ctx, cancel := context.WithTimeout(ctx, onCreateTimeout)
	defer cancel()
	hook := api.ExecParams{Dir: workspace, Argv: []string{"bash", "-c", `if [[ -f "$1" ]]; then
	printf '\n==> on-create.sh\n'
	exec bash -eo pipefail "$1"
fi`, "bash", recipeDir + "/on-create.sh"}}
	if err := s.run(ctx, w, box, hook, stdout, stderr); err != nil && deletedWhileCreating(ctx, box) == nil {
		note := ""
		if n.Egress.Restricted() {
			note = limitNote(n.Egress)
		}
		s.warnBox(box, stderr, "on-create.sh failed (%v), and the box is created anyway, without what it sets up: run it in the box to see why, with bash -eo pipefail %s/on-create.sh%s", err, recipeDir, note)
	}
}
