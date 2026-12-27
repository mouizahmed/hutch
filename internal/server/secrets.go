package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Environment secrets are sealed with the environment's key, so a copy of the database alone
// doesn't expose them.
func (s *Server) secretsKey(environment string) (durable.Key, string) {
	return s.master.EnvironmentKey(environment), "secrets/" + environment
}

// environmentSecretFiles returns the stored secrets of an environment and their digest.
func (s *Server) environmentSecretFiles(environment string) ([]guestproto.File, string, error) {
	digest, sealed, err := s.store.environmentSecrets(environment)
	if err != nil || sealed == nil {
		return nil, digest, err
	}
	k, aad := s.secretsKey(environment)
	plain, err := k.Open(aad, sealed)
	if err != nil {
		return nil, "", err
	}
	var files []guestproto.File
	if err := json.Unmarshal(plain, &files); err != nil {
		return nil, "", err
	}
	return files, digest, nil
}

func (s *Server) secretsGet(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.EnvironmentParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	var err error
	if p.Environment, err = s.resolveEnvironmentRef(p.Environment); err != nil {
		return nil, err
	}
	files, digest, err := s.environmentSecretFiles(p.Environment)
	if err != nil {
		return nil, err
	}
	for i := range files {
		files[i].Data = nil
	}
	return api.Secrets{Environment: p.Environment, Digest: digest, Files: files}, nil
}

func (s *Server) secretsPut(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.Secrets
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	e, err := s.lookupEnvironment(p.Environment)
	if err != nil {
		return nil, err
	}
	p.Environment = e.ID
	seen := make(map[string]bool, len(p.Files))
	size := 0
	for _, f := range p.Files {
		size += len(f.Data) + len(f.Path) + 256
		if seen[f.Path] {
			return nil, fmt.Errorf("duplicate secret path %q", f.Path)
		}
		seen[f.Path] = true
	}
	if size > api.MaxSecretsSize {
		return nil, rpc.Errorf(rpc.Invalid, "too large: an environment's secret files are limited to %d MiB together, counting each file's path and 256 bytes; this would make %d bytes", api.MaxSecretsSize>>20, size)
	}
	plain, err := json.Marshal(p.Files)
	if err != nil {
		return nil, err
	}
	k, aad := s.secretsKey(p.Environment)
	sealed := k.Seal(aad, plain)
	res := api.Secrets{Environment: p.Environment, Digest: api.SecretsDigest(p.Files)}
	if e.Isolated && len(p.Files) > 0 {
		res.Warning = "this environment is isolated, but the code in its boxes can read these files: don't store anything you wouldn't give that code"
	}
	return res, s.store.putEnvironmentSecrets(p.Environment, res.Digest, sealed)
}

// secretRecord is the secret files on a box's disk that Hutch wrote: by path,
// the SHA-256 of each content it may have left there. One whose files are those
// of its environment has one for each, of its contents.
type secretRecord map[string][]string

func recordOf(files []guestproto.File) secretRecord {
	r := secretRecord{}
	for _, f := range files {
		r[f.Path] = []string{fmt.Sprintf("%x", sha256.Sum256(f.Data))}
	}
	return r
}

func (r secretRecord) equal(o secretRecord) bool { return maps.EqualFunc(r, o, slices.Equal) }

type secretState struct {
	Known      secretRecord `json:"known"`
	Files      secretRecord `json:"files"` // nil when the disk's contents are uncertain
	Generation int          `json:"generation,omitempty"`
}

func (r secretState) encode() string {
	data, _ := json.Marshal(r)
	return string(data)
}

// bringSecrets makes box's secret files those of environment e: it writes them,
// deletes those it wrote that e no longer has, and keeps Git from committing
// them. With keep, a file changed in the box since is left, and named in the
// error. Without any to change it does nothing, unless edited says that the box's
// own may be changed ones. It reports whether e's may be others than the box was
// given. The caller holds the box.
func (s *Server) bringSecrets(ctx context.Context, w *workerConn, box, environment string, keep, edited bool, stdout io.Writer) (bool, error) {
	files, _, err := s.environmentSecretFiles(environment)
	if err != nil {
		return false, err
	}
	m, err := s.store.meta(box)
	if err != nil {
		return false, err
	}
	want := recordOf(files)
	state := m.secretState
	same := (state.Files != nil || state.Known == nil) && m.secrets.equal(want)
	if same && (!edited || len(want) == 0) {
		return false, nil
	}
	if keep {
		b, err := s.store.box(box)
		if err != nil {
			return false, err
		}
		state.Generation = b.Generation
	}
	step(stdout, "environment secrets (%d files)", len(files))
	send := guestproto.Files{Root: workspace, Keep: keep}
	was := state.Files
	if was == nil {
		was = state.Known
	}
	var paths []string
	for _, f := range files {
		paths = append(paths, f.Path)
		send.Files = append(send.Files, guestproto.File{Path: f.Path, Mode: 0o600, Data: f.Data, Was: was[f.Path]})
	}
	for _, path := range slices.Sorted(maps.Keys(was)) {
		if want[path] == nil {
			send.Files = append(send.Files, guestproto.File{Path: path, Remove: true, Was: was[path]})
		}
	}
	either := maps.Clone(want)
	for path, had := range state.Known {
		either[path] = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(had), either[path]...))))
	}
	state.Known, state.Files = either, nil
	if err := s.store.setBoxSecrets(box, state, false); err != nil {
		return false, err
	}
	// Excluded before they're there to commit.
	if len(paths) > 0 {
		if err := s.run(ctx, w, box, api.ExecParams{Dir: workspace, Argv: append([]string{"sh", "-c", excludeSecretsScript, "sh"}, paths...)}, io.Discard, io.Discard); err != nil {
			return false, err
		}
	}
	if err := rpc.Call(ctx, w.sess, api.BoxFiles, api.FilesParams{ID: box, Files: send, Generation: state.Generation}, nil); err != nil {
		return false, err
	}
	state.Files = want
	return !same, s.store.setBoxSecrets(box, state, keep)
}

// currentSecrets gives a box being set up its environment's secret files as
// they are now, whatever its disk has. Services that were running from the disk
// hold the old values, so those are restarted when the files differ.
func (s *Server) currentSecrets(ctx context.Context, w *workerConn, n *newBox, box string, stdout io.Writer) error {
	changed, err := s.bringSecrets(ctx, w, box, n.env.ID, false, n.row.disk == diskSource, stdout)
	if err != nil {
		return err
	}
	if changed {
		if err := s.run(ctx, w, box, api.ExecParams{User: "root", Argv: []string{"sh", "-c", restartServicesScript}}, io.Discard, io.Discard); err != nil {
			return fmt.Errorf("restart services: %w", err)
		}
	}
	// With them it has all that applying the environment's config would give it. A box
	// from a snapshot may not: its logins are as old as that.
	if n.row.disk != diskSource {
		n.meta.configVersion = n.env.ConfigVersion
	}
	return s.store.putMeta(box, n.meta)
}

// restartServicesScript stops the recipe's services, which init runs as dev,
// waits for them to end, and has init start them again.
const restartServicesScript = `f=` + guestproto.ServicesPath + `
[ -f "$f" ] || exit 0
pids=$(` + servicePIDs + `)
mv "$f" "$f.restart" && kill -HUP 1 || exit
for i in $(seq 100); do
  left=$(` + servicePIDs + `)
  for p in $pids; do kill -0 -- -$p 2>/dev/null && left="$left -$p"; done
  [ -z "$left" ] && break
  sleep 0.1
done
for p in $pids; do kill -KILL -- -$p 2>/dev/null; done
mv "$f.restart" "$f" && kill -HUP 1`

// excludeSecretsScript excludes each path, relative to /workspace, in every
// repository that holds it: the root one and any nested around it, but none
// behind a symlink.
const excludeSecretsScript = `for p; do
  d=. rest=$p
  while [ ! -h "$d" ]; do
    if [ -e "$d/.git" ]; then
      (cd "$d" && x=$(git rev-parse --git-path info/exclude) && mkdir -p "$(dirname "$x")" &&
        { grep -qxF "/$rest" "$x" 2>/dev/null || echo "/$rest" >> "$x"; }) || exit
    fi
    case $rest in */*) d=$d/${rest%%/*} rest=${rest#*/} ;; *) break ;; esac
  done
done`
