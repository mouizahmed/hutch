package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Guest frames are limited to 4 MB and file data travels base64-encoded, so calls
// carry under 2 MB of data; larger files go in parts joined in the box.
const filesBatch = 2 << 20

// batchFiles splits files into batches under maxBytes each, keeping at least one
// file per batch.
func batchFiles(files []guestproto.File, maxBytes int) [][]guestproto.File {
	var batches [][]guestproto.File
	for len(files) > 0 {
		n, size := 0, 0
		for n < len(files) && (n == 0 || size+len(files[n].Data) < maxBytes) {
			size += len(files[n].Data)
			n++
		}
		batches = append(batches, files[:n])
		files = files[n:]
	}
	return batches
}

// writeFiles writes files of any size into a box as dev.
func (s *Server) writeFiles(ctx context.Context, w *workerConn, box string, files []guestproto.File) error {
	var small []guestproto.File
	for _, f := range files {
		if len(f.Data) < filesBatch {
			small = append(small, f)
			continue
		}
		dir := "/tmp/hutch-parts-" + randomHex(8)
		var parts []string
		for i := 0; i*filesBatch < len(f.Data); i++ {
			part := fmt.Sprintf("%s/%d", dir, i)
			data := f.Data[i*filesBatch : min((i+1)*filesBatch, len(f.Data))]
			if err := rpc.Call(ctx, w.sess, api.BoxFiles, api.FilesParams{ID: box, Files: guestproto.Files{Files: []guestproto.File{{Path: part, Mode: 0o600, Data: data}}}}, nil); err != nil {
				return err
			}
			parts = append(parts, part)
		}
		join := `dst=${1/#\~/$HOME}; mode=$2; dir=$3; shift 3; mkdir -p "$(dirname "$dst")" && cat "$@" > "$dst.hutch-tmp" && chmod "$mode" "$dst.hutch-tmp" && mv "$dst.hutch-tmp" "$dst" && rm -rf "$dir"`
		mode := f.Mode
		if mode == 0 {
			mode = 0o600
		}
		if err := s.run(ctx, w, box, api.ExecParams{Argv: append([]string{"bash", "-c", join, "join", f.Path, fmt.Sprintf("%o", mode), dir}, parts...)}, io.Discard, io.Discard); err != nil {
			return fmt.Errorf("write %s: %w", f.Path, err)
		}
	}
	for _, batch := range batchFiles(small, filesBatch) {
		if err := rpc.Call(ctx, w.sess, api.BoxFiles, api.FilesParams{ID: box, Files: guestproto.Files{Files: batch}}, nil); err != nil {
			return err
		}
	}
	return nil
}

const deltaDir = "/tmp/hutch-delta"

func (s *Server) writeDelta(ctx context.Context, w *workerConn, box string, d *api.Delta) error {
	var files []guestproto.File
	for name, data := range map[string][]byte{"bundle": d.Bundle, "staged": d.Staged, "unstaged": d.Unstaged, "files": d.Files} {
		if len(data) > 0 {
			files = append(files, guestproto.File{Path: deltaDir + "/" + name, Mode: 0o600, Data: data})
		}
	}
	return s.writeFiles(ctx, w, box, files)
}

// takeOverBranch puts a box's /workspace on a branch from a laptop at commit, with
// the laptop's delta applied. The default branch continues as hutch/<box> instead,
// so agents' commits don't land on it.
func (s *Server) takeOverBranch(ctx context.Context, w *workerConn, box string, p api.ForkParams, stderr io.Writer) (string, string, error) {
	if err := s.writeDelta(ctx, w, box, p.Delta); err != nil {
		return "", "", err
	}
	var out bytes.Buffer
	if err := s.run(ctx, w, box, api.ExecParams{Dir: workspace, Argv: []string{"sh", "-ec", fetchOrigin + `base=$(git symbolic-ref --short refs/remotes/origin/HEAD | sed 's,^origin/,,')
branch=$1
if [ "$branch" = "$base" ]; then branch=hutch/$3; fi
d=` + deltaDir + `
if [ -s $d/bundle ]; then git fetch -q $d/bundle HEAD; fi
git checkout -q --no-track -B "$branch" "$2"
if [ -s $d/staged ]; then git apply --index $d/staged; fi
if [ -s $d/unstaged ]; then git apply $d/unstaged; fi
if [ -s $d/files ]; then tar -xf $d/files; fi
rm -rf $d
echo "$branch $base"`, "sh", s.offlineArg(box), p.Branch, p.Commit, box}}, &out, stderr); err != nil {
		return "", "", fmt.Errorf("apply your changes: %w", err)
	}
	branch, base, _ := strings.Cut(strings.TrimSpace(out.String()), " ")
	return branch, base, s.store.setBoxGit(box, branch, base)
}

// extractFiles unpacks a delta's tar into /workspace: a directory outside an environment.
func (s *Server) extractFiles(ctx context.Context, w *workerConn, box string, d *api.Delta, stderr io.Writer) error {
	if err := s.writeDelta(ctx, w, box, d); err != nil {
		return err
	}
	return s.run(ctx, w, box, api.ExecParams{Dir: workspace, Argv: []string{"sh", "-ec", `tar -xf "$1/files" && rm -rf "$1"`, "sh", deltaDir}}, io.Discard, stderr)
}

// mkdirOwnedScript creates directory $p and its missing parents owned by dev, so a
// tool in the box that makes one of them for dev itself (Claude Code's
// /tmp/claude-<uid>) accepts it. Parents that already exist keep their owner.
// Paths never hold newlines, so the list of missing directories is newline-separated.
const mkdirOwnedScript = `missing=
d=$p
while [ ! -e "$d" ]; do missing="$d
$missing"; d=$(dirname "$d"); done
printf '%s' "$missing" | while IFS= read -r m; do mkdir "$m"; chown dev:dev "$m"; done`

// linkPath makes /workspace also appear at the laptop directory it came from (a bind
// mount, so programs see that path as their working directory), and records it for
// threads to start in. Agents key their sessions and history by that path, so they
// read the same in the box. A path the box already uses is skipped.
func (s *Server) linkPath(ctx context.Context, w *workerConn, box, path string, stderr io.Writer) error {
	if path == "" || path == workspace {
		return nil
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\n\t\x00") {
		return fmt.Errorf("invalid path %q", path)
	}
	fstab := strings.ReplaceAll(path, " ", `\040`)
	var msg bytes.Buffer
	err := s.run(ctx, w, box, api.ExecParams{User: "root", Argv: []string{"sh", "-ec", `p=$1
if mountpoint -q "$p"; then exit 0; fi
if [ -e "$p" ] && { [ ! -d "$p" ] || [ -n "$(ls -A "$p")" ]; }; then echo "$p is already in use in the box" >&2; exit 3; fi
` + mkdirOwnedScript + `
mount --bind ` + workspace + ` "$p"
grep -qF "` + workspace + ` $2 " /etc/fstab || echo "` + workspace + ` $2 none bind 0 0" >> /etc/fstab`, "sh", path, fstab}}, io.Discard, &msg)
	if err != nil {
		fmt.Fprintf(stderr, "warning: %s; threads start in %s instead\n", strings.TrimSpace(msg.String()), workspace)
		return nil
	}
	return s.store.setBoxPath(box, path)
}

// threadDir is where a thread starts: dir if it is within the box's path, else the path.
func threadDir(b api.Box, dir string) (string, error) {
	root := b.Path
	if root == "" {
		root = workspace
	}
	if dir == "" || dir == root {
		return root, nil
	}
	// /workspace is the same folder as the box's path (a bind mount), and the
	// console names folders by it.
	if root != workspace && (dir == workspace || strings.HasPrefix(dir, workspace+"/")) {
		dir = root + strings.TrimPrefix(dir, workspace)
	}
	if rel, err := filepath.Rel(root, dir); err != nil || rel == ".." || strings.HasPrefix(rel, "../") || !filepath.IsAbs(dir) {
		return "", rpc.Errorf(rpc.Invalid, "%s is outside the box's %s", dir, root)
	}
	return dir, nil
}
