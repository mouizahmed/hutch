//go:build linux

// Package image builds box images on the machine: an OCI image from a Dockerfile
// (BuildKit, with every build step in a gVisor sandbox), Hutch's layer on top, and
// the result flattened into the ext4 disk both backends boot.
package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"
	"golang.org/x/sys/unix"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/disk"
)

// Under Root (/var/lib/hutch):
//
//	images/<name>/{rootfs.ext4,image.json}
//	layer/{hutch-guest,terminfo.tar}   what Hutch adds to every image
//	buildkit/<version>/bin/   buildkit/state/   buildkit/buildkitd.log
//	gvisor/<version>/{runsc,gvisor-bin/}
const Socket = "/run/hutch/buildkit.sock"

// Default is the image projects without a Dockerfile use.
const Default = api.DefaultImage

const DefaultRef = api.DefaultImageRef

//go:embed default.Dockerfile
var defaultDockerfile []byte

// DefaultDigest is the default image published with this release, set as
// version.Version is. Other builds have none, and build the image on the machine.
var DefaultDigest = ""

type Info struct {
	Name    string    `json:"name"`
	Sources []Source  `json:"sources"`
	Built   time.Time `json:"built"`
	// Layer identifies the Hutch layer it was built with; a new one means a rebuild.
	Layer string `json:"layer"`
	// Managed: built for the lead, which says when nothing needs it (Sweep).
	Managed bool `json:"managed,omitempty"`
}

func (b *Builder) LayerID() string {
	h := sha256.New()
	for _, f := range []string{"hutch-guest", "terminfo.tar"} {
		if data, err := os.ReadFile(filepath.Join(b.Root, "layer", f)); err == nil {
			h.Write(data)
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

type Source struct {
	Ref    string `json:"ref"`
	Digest string `json:"digest"`
}

func (s Source) String() string { return s.Ref + "@" + s.Digest }

type Builder struct {
	Root       string
	CacheBytes int64
	Managed    bool
	mu         sync.Mutex
}

func (b *Builder) Dir(name string) string { return filepath.Join(b.Root, "images", name) }

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// checkName refuses an image name that isn't one directory under images/.
func checkName(name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("invalid image name %q: letters, digits, '.', '_' and '-', starting with a letter or digit", name)
	}
	return nil
}

func (b *Builder) Get(name string) (Info, error) {
	var info Info
	if err := checkName(name); err != nil {
		return info, err
	}
	data, err := os.ReadFile(filepath.Join(b.Dir(name), "image.json"))
	if errors.Is(err, os.ErrNotExist) {
		return info, fmt.Errorf("no image %q", name)
	}
	if err != nil {
		return info, err
	}
	return info, json.Unmarshal(data, &info)
}

// Sweep removes lead-built images outside keep, unless a build is under way, busy,
// maybe one the lead has called off.
func (b *Builder) Sweep(ctx context.Context, keep []string) (busy bool, err error) {
	lock, err := os.Open(filepath.Join(b.Root, "buildkit", "build.lock"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	dir := filepath.Join(b.Root, "images")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || checkName(name) != nil || name == Default || slices.Contains(keep, name) {
			continue
		}
		info, err := b.Get(name)
		if err != nil || !info.Managed {
			continue
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		trash := filepath.Join(dir, "..remove-"+name)
		if err := os.RemoveAll(trash); err != nil {
			return false, err
		}
		if err := os.Rename(b.Dir(name), trash); err != nil {
			return false, err
		}
		if err := disk.SyncOne(dir); err != nil {
			return false, err
		}
		if err := os.RemoveAll(trash); err != nil {
			return false, err
		}
	}
	return false, nil
}

// BuildDefaultDiagnostic leaves the machine's default image and OCI layout alone.
func (b *Builder) BuildDefaultDiagnostic(ctx context.Context, name string, out io.Writer) (Info, error) {
	return b.Build(ctx, name, map[string][]byte{"Dockerfile": defaultDockerfile, "tools.sh": agents.Tools}, Options{NoCache: true}, out)
}

func (b *Builder) BuildDefault(ctx context.Context, out io.Writer) (Info, error) {
	return pullOrBuild(ctx, DefaultDigest, b.buildDefault, out)
}

// pullOrBuild uses the published image at digest, to which tools.sh adds the Chrome
// it lacks, and builds the whole image when there's no digest or that fails.
func pullOrBuild(ctx context.Context, digest string, build func(context.Context, []byte, io.Writer) (Info, error), out io.Writer) (Info, error) {
	if digest != "" {
		var log bytes.Buffer
		info, err := build(ctx, []byte("FROM "+DefaultRef+"@"+digest+"\nCOPY tools.sh /tmp/\nRUN sh -e /tmp/tools.sh && rm -rf /tmp/* /root/.npm\n"), io.MultiWriter(out, &log))
		if err == nil || ctx.Err() != nil {
			return info, err
		}
		reason := err.Error()
		for line := range strings.Lines(log.String()) {
			if said, ok := strings.CutPrefix(line, "error: "); ok {
				reason = strings.TrimSpace(said)
			}
		}
		fmt.Fprintf(out, "%s: %s\n", api.DefaultImageNotPulled, reason)
	}
	return build(ctx, defaultDockerfile, out)
}

func (b *Builder) buildDefault(ctx context.Context, dockerfile []byte, out io.Writer) (Info, error) {
	layout := filepath.Join(b.Dir(Default), "oci")
	staged := layout + ".tmp"
	files := map[string][]byte{"Dockerfile": dockerfile, "tools.sh": agents.Tools}
	build := func(out io.Writer) (Info, error) {
		if err := os.RemoveAll(staged); err != nil {
			return Info{}, err
		}
		if err := os.MkdirAll(b.Dir(Default), 0o755); err != nil {
			return Info{}, err
		}
		info, err := b.build(ctx, Default, files, nil, out, func() error { return swap(staged, layout) }, "--output", "type=oci,tar=false,dest="+staged)
		if err != nil {
			return info, err
		}
		return info, os.RemoveAll(staged)
	}
	var log bytes.Buffer
	info, err := build(io.MultiWriter(out, &log))
	if err != nil && ctx.Err() == nil && transientProvenanceError(log.String()) {
		fmt.Fprintln(out, "Retrying after BuildKit failed to read cgroup memory.stat for provenance")
		return build(out)
	}
	return info, err
}

func swap(staged, dir string) error {
	if err := disk.Sync(staged); err != nil {
		return err
	}
	err := unix.Renameat2(unix.AT_FDCWD, staged, unix.AT_FDCWD, dir, unix.RENAME_EXCHANGE)
	if errors.Is(err, unix.ENOENT) {
		return os.Rename(staged, dir)
	}
	return err
}

func transientProvenanceError(log string) bool {
	for line := range strings.SplitSeq(log, "\n") {
		if path, ok := strings.CutPrefix(line, "error: failed to solve: failed to capture provenance: failed to read /sys/fs/cgroup/buildkit/"); ok &&
			strings.Contains(path, "/memory.stat:") {
			return true
		}
	}
	return false
}

type Options struct {
	// Pins are base images ("ref@sha256:…") used at those digests, whatever
	// their tags point to now.
	Pins    []string
	NoCache bool
}

var errDownload = errors.New("a Dockerfile's ADD can't download from a URL or a Git repository: use RUN curl or RUN git clone instead")

func (b *Builder) FromRef(ctx context.Context, name, ref string, opts Options, out io.Writer) (Info, error) {
	if ref == "" || strings.ContainsFunc(ref, unicode.IsSpace) {
		return Info{}, fmt.Errorf("invalid image reference %q", ref)
	}
	return b.Build(ctx, name, map[string][]byte{"Dockerfile": []byte("FROM " + ref + "\n")}, opts, out)
}

func (b *Builder) Build(ctx context.Context, name string, files map[string][]byte, opts Options, out io.Writer) (Info, error) {
	if err := checkName(name); err != nil {
		return Info{}, err
	}
	layout := filepath.Join(b.Dir(Default), "oci")
	digest, err := layoutDigest(layout)
	if err != nil {
		return Info{}, fmt.Errorf("the default image: %w (hutch machine upgrade builds it)", err)
	}
	args := []string{"--oci-layout", "hutch-default=" + layout, "--opt", "context:" + DefaultRef + "=oci-layout://hutch-default@" + digest}
	if opts.NoCache {
		args = append(args, "--no-cache", "--opt", "image-resolve-mode=pull")
	}
	var log bytes.Buffer
	info, err := b.build(ctx, name, files, sourcePolicy(opts.Pins), io.MultiWriter(out, &log), nil, args...)
	if err != nil && strings.Contains(log.String(), "source denied by policy") {
		return Info{}, errDownload
	}
	return info, err
}

// sourcePolicy makes BuildKit resolve each pinned image at its digest. The default
// image isn't pinned: it always comes from the machine's own copy. It refuses what
// ADD would download: BuildKit fetches that itself, from the machine's own network,
// where the firewall around RUN steps doesn't reach.
func sourcePolicy(pins []string) []byte {
	type rule struct {
		Action   string            `json:"action"`
		Selector map[string]string `json:"selector"`
		Updates  map[string]string `json:"updates,omitempty"`
	}
	var rules []rule
	for _, scheme := range []string{"http", "https", "git"} {
		rules = append(rules, rule{Action: "DENY", Selector: map[string]string{"identifier": scheme + "://*"}})
	}
	for _, p := range pins {
		ref, digest, ok := strings.Cut(p, "@sha256:")
		if !ok || strings.HasPrefix(ref, DefaultRef) {
			continue
		}
		full := normalize(ref)
		rules = append(rules, rule{Action: "CONVERT", Selector: map[string]string{"identifier": "docker-image://" + full},
			Updates: map[string]string{"identifier": "docker-image://" + full + "@sha256:" + digest}})
	}
	data, _ := json.Marshal(map[string]any{"rules": rules})
	return data
}

// normalize spells an image reference out as BuildKit matches it:
// node:22 is docker.io/library/node:22.
func normalize(ref string) string {
	first, _, hasSlash := strings.Cut(ref, "/")
	if !hasSlash || !(strings.ContainsAny(first, ".:") || first == "localhost") {
		if !hasSlash {
			ref = "library/" + ref
		}
		ref = "docker.io/" + ref
	}
	if last := ref[strings.LastIndex(ref, "/")+1:]; !strings.Contains(last, ":") {
		ref += ":latest"
	}
	return ref
}

func layoutDigest(layout string) (string, error) {
	data, err := os.ReadFile(filepath.Join(layout, "index.json"))
	if err != nil {
		return "", err
	}
	var index struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(data, &index); err != nil || len(index.Manifests) == 0 {
		return "", fmt.Errorf("bad OCI layout %s", layout)
	}
	return index.Manifests[0].Digest, nil
}

// build builds an image. It calls built, if any, last before the image is recorded.
func (b *Builder) build(ctx context.Context, name string, files map[string][]byte, policy []byte, out io.Writer, built func() error, extra ...string) (Info, error) {
	lock, err := lockBuildkit(b.Root, b.buildkitReady, b.ensure)
	if err != nil {
		return Info{}, fmt.Errorf("start buildkit: %w", err)
	}
	defer lock.Close()
	if err := firewall(); err != nil {
		return Info{}, err
	}
	if err := os.MkdirAll(filepath.Join(b.Root, "tmp"), 0o755); err != nil {
		return Info{}, err
	}
	tmp, err := os.MkdirTemp(filepath.Join(b.Root, "tmp"), "build-"+name+"-")
	if err != nil {
		return Info{}, err
	}
	defer os.RemoveAll(tmp)
	bctx, tree := filepath.Join(tmp, "context"), filepath.Join(tmp, "tree")
	for _, d := range []string{bctx, tree} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return Info{}, err
		}
	}
	for n, data := range files {
		p := filepath.Join(bctx, filepath.Clean("/"+n))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return Info{}, err
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			return Info{}, err
		}
	}

	if policy != nil {
		path := filepath.Join(tmp, "policy.json")
		if err := os.WriteFile(path, policy, 0o644); err != nil {
			return Info{}, err
		}
		extra = append(extra, "--source-policy-file", path)
	}

	// The tar export keeps owners and xattrs; a directory export would not.
	args := append([]string{"--addr", "unix://" + Socket, "build",
		"--frontend", "dockerfile.v0", "--local", "context=" + bctx, "--local", "dockerfile=" + bctx,
		"--opt", "attest:provenance=mode=min", "--output", "type=tar,dest=-", "--progress", "plain"}, extra...)
	build := exec.CommandContext(ctx, b.bin("buildctl"), args...)
	untar := exec.CommandContext(ctx, "tar", "-x", "-p", "--numeric-owner", "--xattrs", "--xattrs-include=*", "-f", "-", "-C", tree)
	pipe, err := build.StdoutPipe()
	if err != nil {
		return Info{}, err
	}
	var tarErr bytes.Buffer
	build.Stderr, untar.Stdin, untar.Stderr = out, pipe, &tarErr
	if err := untar.Start(); err != nil {
		return Info{}, err
	}
	if err := build.Run(); err != nil {
		untar.Wait()
		return Info{}, fmt.Errorf("build failed: %w", err)
	}
	if err := untar.Wait(); err != nil {
		return Info{}, fmt.Errorf("unpack: %w: %s", err, bytes.TrimSpace(tarErr.Bytes()))
	}

	info := Info{Name: name, Built: time.Now().UTC(), Layer: b.LayerID(), Managed: b.Managed && name != Default}
	if info.Sources, err = provenance(filepath.Join(tree, "provenance.json")); err != nil {
		return Info{}, err
	}
	os.Remove(filepath.Join(tree, "provenance.json"))
	fmt.Fprintln(out, "\n==> Hutch's layer")
	if err := applyLayer(tree, filepath.Join(b.Root, "layer")); err != nil {
		return Info{}, fmt.Errorf("hutch layer: %w", err)
	}
	fmt.Fprintln(out, "==> disk")
	dir := b.Dir(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Info{}, err
	}
	if err := flatten(tree, filepath.Join(dir, "rootfs.ext4")); err != nil {
		return Info{}, err
	}
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return Info{}, err
	}
	if built != nil {
		if err := built(); err != nil {
			return Info{}, err
		}
	}
	return info, disk.Write(filepath.Join(dir, "image.json"), append(data, '\n'), 0o644)
}

// Clean removes what builds cut short left, unless one is running now.
func (b *Builder) Clean() error {
	lock, err := os.Open(filepath.Join(b.Root, "buildkit", "build.lock"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
		return nil
	} else if err != nil {
		return err
	}
	var cut []string
	for _, pattern := range []string{"tmp/build-*", "images/..remove-*", "images/*/rootfs.ext4.tmp", "images/*/image.json.tmp", "images/*/oci.tmp"} {
		found, err := filepath.Glob(filepath.Join(b.Root, pattern))
		if err != nil {
			return err
		}
		cut = append(cut, found...)
	}
	images, err := filepath.Glob(filepath.Join(b.Root, "images", "*"))
	if err != nil {
		return err
	}
	for _, dir := range images {
		if _, err := os.Stat(filepath.Join(dir, "image.json")); errors.Is(err, os.ErrNotExist) {
			cut = append(cut, dir)
		}
	}
	for _, path := range cut {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}

func provenance(path string) ([]Source, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("provenance: %w", err)
	}
	var p struct {
		Predicate struct {
			BuildDefinition struct {
				ResolvedDependencies []struct {
					URI    string            `json:"uri"`
					Digest map[string]string `json:"digest"`
				} `json:"resolvedDependencies"`
			} `json:"buildDefinition"`
		} `json:"predicate"`
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("provenance: %w", err)
	}
	var out []Source
	for _, m := range p.Predicate.BuildDefinition.ResolvedDependencies {
		if m.Digest["sha256"] == "" || !strings.HasPrefix(m.URI, "pkg:") {
			continue
		}
		// pkg:docker/alpine@3.20?platform=… is alpine:3.20.
		ref, _, _ := strings.Cut(m.URI[strings.Index(m.URI, "/")+1:], "?")
		if i := strings.LastIndex(ref, "@"); i > strings.LastIndex(ref, "/") {
			ref = ref[:i] + ":" + ref[i+1:]
		}
		out = append(out, Source{Ref: ref, Digest: "sha256:" + m.Digest["sha256"]})
	}
	return out, nil
}

// flatten makes an ext4 disk holding tree, with room to spare; boxes grow it to
// their disk size.
func flatten(tree, path string) error {
	used, err := duBytes(tree)
	if err != nil {
		return err
	}
	size := used*5/4 + 1<<30
	tmp := path + ".tmp"
	os.Remove(tmp)
	if out, err := exec.Command("mkfs.ext4", "-q", "-L", "rootfs", "-d", tree, tmp, fmt.Sprintf("%dk", size>>10)).CombinedOutput(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("mkfs.ext4: %w: %s", err, out)
	}
	return disk.Rename(tmp, path)
}

func duBytes(dir string) (int64, error) {
	out, err := exec.Command("du", "-sb", dir).Output()
	if err != nil {
		return 0, err
	}
	var n int64
	_, err = fmt.Sscan(string(out), &n)
	return n, err
}

func newest(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && e.Name() != "state" {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return "", fmt.Errorf("nothing installed in %s: run hutch setup again", dir)
	}
	sort.Strings(names)
	return filepath.Join(dir, names[len(names)-1]), nil
}

func (b *Builder) bin(name string) string {
	dir, err := newest(filepath.Join(b.Root, "buildkit"))
	if err != nil {
		return name
	}
	return filepath.Join(dir, "bin", name)
}

func Runsc(root string) (string, error) {
	dir, err := newest(filepath.Join(root, "gvisor"))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "runsc"), nil
}

// shim lets BuildKit, which drives runc, run each step in gVisor: runsc has no
// --keep, its root overlay must be off for BuildKit to see a step's changes, and
// it uses the step's network namespace as BuildKit set it up.
const shim = `#!/bin/sh
for a; do shift; [ "$a" = --keep ] || set -- "$@" "$a"; done
exec %s --overlay2=none --network=host "$@"
`

// buildNet is BuildKit's bridge network; build steps reach the internet only.
const buildNet = "10.10.0.0/16"

func (b *Builder) SetRegistryMirrors(hosts []string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	path := filepath.Join(b.Root, "buildkit", "registry-mirrors")
	if len(hosts) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	for _, host := range hosts {
		if strings.ContainsFunc(host, unicode.IsSpace) || host == "" {
			return fmt.Errorf("invalid registry mirror %q", host)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return disk.Write(path, []byte(strings.Join(hosts, "\n")+"\n"), 0o644)
}

func (b *Builder) buildkitConfig() ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(b.Root, "buildkit", "registry-mirrors"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	cache := b.CacheBytes >> 20
	var conf bytes.Buffer
	fmt.Fprintf(&conf, "[dns]\n  nameservers = [\"1.1.1.1\", \"8.8.8.8\"]\n\n[worker.oci]\n  gc = true\n  reservedSpace = \"%dMB\"\n  maxUsedSpace = \"%dMB\"\n", cache, cache)
	if hosts := strings.Fields(string(data)); len(hosts) > 0 {
		if err := toml.NewEncoder(&conf).Encode(map[string]any{"registry": map[string]any{"docker.io": map[string]any{"mirrors": hosts}}}); err != nil {
			return nil, err
		}
	}
	return conf.Bytes(), nil
}

// stopBuildkit signals the daemon owning the socket, including one started by
// another hutchd process (setup and upgrade build images outside the daemon).
func stopBuildkit(c *net.UnixConn) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var cred *unix.Ucred
	var socketErr error
	if err := raw.Control(func(fd uintptr) {
		cred, socketErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if socketErr != nil {
		return socketErr
	}
	fd, err := unix.PidfdOpen(int(cred.Pid), 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	// BuildKit's graceful gRPC shutdown waits for open connections, including
	// this probe, even though it has never sent a request.
	if err := c.Close(); err != nil {
		return err
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGTERM, nil, 0); err != nil {
		return err
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		n, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, max(0, int(time.Until(deadline).Milliseconds())))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("buildkitd did not stop after its configuration changed")
		}
		return nil
	}
}

// lockBuildkit holds a shared lock for an active build. Configuration changes
// take an exclusive lock before restarting, so they wait for existing builds.
// Never upgrade a shared lock: release it and recheck under the exclusive lock.
func lockBuildkit(root string, ready func() (bool, error), ensure func() error) (*os.File, error) {
	if err := os.MkdirAll(filepath.Join(root, "buildkit"), 0o755); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(root, "buildkit", "build.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		ok, err := ready()
		if err != nil {
			lock.Close()
			return nil, err
		}
		if !ok {
			if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
				lock.Close()
				return nil, err
			}
			// Another builder may have applied the config while we waited.
			ok, err = ready()
			if err == nil && !ok {
				err = ensure()
			}
			_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
			if err != nil {
				lock.Close()
				return nil, err
			}
		}
		if err := unix.Flock(int(lock.Fd()), unix.LOCK_SH); err != nil {
			lock.Close()
			return nil, err
		}
		// Settings may have changed between releasing EX and taking SH.
		ok, err = ready()
		if err != nil {
			lock.Close()
			return nil, err
		}
		if ok {
			return lock, nil
		}
		if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
			lock.Close()
			return nil, err
		}
	}
}

func (b *Builder) buildkitReady() (bool, error) {
	want, err := b.buildkitConfig()
	if err != nil {
		return false, err
	}
	current, err := os.ReadFile(filepath.Join(b.Root, "buildkit", "state", "buildkitd.toml"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !bytes.Equal(current, want) {
		return false, nil
	}
	c, err := net.Dial("unix", Socket)
	if err != nil {
		return false, nil
	}
	c.Close()
	return true, nil
}

// ensure starts or reconfigures buildkitd while lockBuildkit holds LOCK_EX.
func (b *Builder) ensure() error {
	config, err := b.buildkitConfig()
	if err != nil {
		return err
	}
	state := filepath.Join(b.Root, "buildkit", "state")
	conf := filepath.Join(state, "buildkitd.toml")
	if c, err := net.Dial("unix", Socket); err == nil {
		current, err := os.ReadFile(conf)
		if err == nil && bytes.Equal(current, config) {
			c.Close()
			return firewall()
		}
		err = stopBuildkit(c.(*net.UnixConn))
		c.Close()
		if err != nil {
			return err
		}
	}

	runsc, err := Runsc(b.Root)
	if err != nil {
		return err
	}
	bk, err := newest(filepath.Join(b.Root, "buildkit"))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	shimPath := filepath.Join(state, "runsc-shim")
	if err := os.WriteFile(shimPath, []byte(fmt.Sprintf(shim, runsc)), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(conf, config, 0o644); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(b.Root, "buildkit", "buildkitd.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer logf.Close()
	os.MkdirAll(filepath.Dir(Socket), 0o755)
	// BuildKit mounts what it builds in its temporary directory: keep that out of /tmp.
	tmp := filepath.Join(state, "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}
	cmd := exec.Command(filepath.Join(bk, "bin", "buildkitd"), "--config", conf, "--root", state, "--addr", "unix://"+Socket,
		"--oci-worker-binary", shimPath, "--oci-worker-net", "bridge", "--containerd-worker=false")
	// containerd's mounts follow XDG_RUNTIME_DIR, when set, rather than TMPDIR.
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(bk, "bin")+":/usr/sbin:/usr/bin:/sbin:/bin", "TMPDIR="+tmp, "XDG_RUNTIME_DIR=")
	cmd.Stdout, cmd.Stderr = logf, logf
	// It stops with hutchd, and starts again on the next build.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM, Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if c, err := net.Dial("unix", Socket); err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			return fmt.Errorf("buildkitd did not start; see %s", logf.Name())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := firewall(); err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		_ = os.Remove(Socket)
		return err
	}
	return nil
}

// Private ranges a build step must never reach: the machine's LAN, other private
// networks, link-local (cloud metadata), Azure's WireServer (which hands out its
// VM's secrets), and the machine itself.
var blocked = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16", "168.63.129.16/32"}

// firewall keeps build steps off the machine and private networks. The
// private ranges are dropped in the raw table, before any filter chain: the CNI
// bridge plugin inserts its own FORWARD rules, which accept the step's traffic,
// above anything put in FORWARD before it.
func firewall() error {
	for _, r := range firewallRules() {
		if exec.Command("iptables", append([]string{"-t", r.table, "-C"}, r.rule...)...).Run() == nil {
			continue
		}
		if out, err := exec.Command("iptables", append([]string{"-t", r.table, "-I"}, r.rule...)...).CombinedOutput(); err != nil {
			return fmt.Errorf("iptables: %w: %s", err, out)
		}
	}
	return nil
}

type tableRule struct {
	table string
	rule  []string
}

func firewallRules() []tableRule {
	rules := []tableRule{{"filter", []string{"INPUT", "-s", buildNet, "-m", "conntrack", "--ctstate", "NEW", "-j", "DROP"}}}
	for _, c := range blocked {
		rules = append(rules, tableRule{"raw", []string{"PREROUTING", "-s", buildNet, "-d", c, "-j", "DROP"}})
	}
	return rules
}
