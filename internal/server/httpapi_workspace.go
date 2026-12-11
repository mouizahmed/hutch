package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/wire"
)

// The browser's file browser and editor work on /workspace only, as dev. Paths
// are relative to /workspace; the box resolves them, refuses anything that
// resolves outside it (through a symlink, say), and writes atomically with a
// revision check so an edit never silently overwrites an agent's.
const (
	maxWorkspaceEntries   = 5000
	maxWorkspaceListBytes = 8 << 20  // listing output from the box
	maxEditorFileBytes    = 2 << 20  // opened in the editor
	maxDownloadBytes      = 32 << 20 // downloaded as-is
	maxWorkspaceWrite     = 8 << 20  // saved from the editor
)

// maxUploadBytes caps a raw upload, as maxDownloadBytes caps a download.
const maxUploadBytes = maxDownloadBytes

// isRawUpload is a PUT whose body is the file's bytes, not JSON.
func isRawUpload(r *http.Request) bool {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return mt == "application/octet-stream"
}

// readRawUpload reads a raw upload's body. It answers 413 itself when the body
// passes maxUploadBytes, and returns false.
func readRawUpload(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	defer r.Body.Close()
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxUploadBytes))
	if err != nil {
		if errors.As(err, new(*http.MaxBytesError)) {
			writeJSONErrorCode(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("uploads stop at %d bytes", maxUploadBytes))
		} else {
			writeJSONError(w, http.StatusBadRequest, "read body: "+err.Error())
		}
		return nil, false
	}
	return data, true
}

// Exit codes the scripts below use.
const (
	wsExitNoWorkspace = 44
	wsExitNotFound    = 45
	wsExitOutside     = 46
	wsExitSymlink     = 47
	wsExitNotFile     = 48
	wsExitChanged     = 49
	wsExitExists      = 51
	wsExitTooLarge    = 52
	wsExitNotDir      = 53
	wsExitNoTool      = 54
)

// wsPrelude finds the workspace's real path and defines the confinement checks.
// anc resolves the nearest existing ancestor of a path (for paths about to be
// created, renamed or removed); real resolves an existing path, every component
// and the final symlink included.
const wsPrelude = `root=$(cd /workspace 2>/dev/null && pwd -P) || { echo "this box has no /workspace" >&2; exit 44; }
inside() { case "$1" in "$root"|"$root"/*) return 0;; esac; return 1; }
anc() { d=$1; while [ ! -e "$d" ] && [ ! -L "$d" ]; do d=$(dirname -- "$d"); done
  r=$(cd -- "$d" 2>/dev/null && pwd -P) || { echo "not a directory: $d" >&2; exit 53; }
  inside "$r" || { echo "outside the workspace" >&2; exit 46; }; }
real() { r=$(readlink -f -- "$1" 2>/dev/null) && [ -n "$r" ] || { echo "cannot resolve $1" >&2; exit 54; }
  inside "$r" || { echo "outside the workspace" >&2; exit 46; }; }
fsize() { stat -c %s -- "$1" 2>/dev/null || wc -c < "$1" | tr -d ' '; }
rev() { if command -v sha256sum >/dev/null 2>&1; then sha256sum < "$1" | cut -d' ' -f1; else echo "sha256sum is missing in this box" >&2; exit 54; fi; }
`

const wsListScript = wsPrelude + `p=$1
[ -e "$p" ] || { echo "no such directory" >&2; exit 45; }
real "$p"
[ -d "$p" ] || { echo "not a directory" >&2; exit 53; }
cd -- "$p" || exit 45
{ find . -mindepth 1 -maxdepth 1 -printf '%y\t%Y\t%s\t%T@\t%f\0' 2>/dev/null || {
  for f in .* *; do
    case "$f" in .|..) continue;; esac
    [ -e "$f" ] || [ -L "$f" ] || continue
    if [ -L "$f" ]; then t=l; if [ -d "$f" ]; then y=d; elif [ -e "$f" ]; then y=f; else y=N; fi
    elif [ -d "$f" ]; then t=d; y=d; elif [ -f "$f" ]; then t=f; y=f; else t=o; y=o; fi
    s=0; [ "$t" = f ] && s=$(fsize "$f")
    m=$(stat -c %Y -- "$f" 2>/dev/null || echo 0)
    printf '%s\t%s\t%s\t%s\t%s\0' "$t" "$y" "$s" "$m" "$f"
  done; }; } | head -c ` + "8388608"

// wsReadScript prints "<size> <mode>\n" and then, below the limit ($2), the content.
const wsReadScript = wsPrelude + `p=$1
[ -e "$p" ] || [ -L "$p" ] || { echo "no such file" >&2; exit 45; }
[ -e "$p" ] || { echo "broken symbolic link" >&2; exit 45; }
real "$p"
[ -f "$p" ] || { echo "not a regular file" >&2; exit 48; }
s=$(fsize "$p"); m=$(stat -c %a -- "$p" 2>/dev/null || echo "")
printf '%s %s\n' "$s" "$m"
[ "$s" -le "$2" ] || exit 52
cat -- "$p"`

// wsStatScript prints the file's size and, up to $2 bytes, its revision on the
// next line: what the editor polls to notice an agent's change without reading
// the file.
const wsStatScript = wsPrelude + `p=$1
[ -e "$p" ] || { echo "no such file" >&2; exit 45; }
real "$p"
[ -f "$p" ] || { echo "not a regular file" >&2; exit 48; }
s=$(fsize "$p")
printf '%s\n' "$s"
[ "$s" -le "$2" ] || exit 52
rev "$p"`

// wsWriteScript replaces $1 with stdin when its revision is still $2 ("" means it
// must not exist yet, "*" overwrites whatever is there), keeping its mode.
const wsWriteScript = wsPrelude + `p=$1; base=$2
dir=$(dirname -- "$p"); name=$(basename -- "$p")
anc "$dir"
if [ -L "$p" ]; then echo "$name is a symbolic link; edit its target" >&2; exit 47; fi
mode=
if [ -e "$p" ]; then
  [ -f "$p" ] || { echo "not a regular file" >&2; exit 48; }
  if [ "$base" != "*" ]; then
    [ -n "$base" ] || { echo "$name already exists" >&2; exit 51; }
    cur=$(rev "$p") || exit $?
    [ "$cur" = "$base" ] || { printf '%s' "$cur"; echo "$name changed since it was opened" >&2; exit 49; }
  fi
  mode=$(stat -c %a -- "$p" 2>/dev/null || echo "")
elif [ -n "$base" ] && [ "$base" != "*" ]; then
  echo "$name was deleted since it was opened" >&2; exit 49
fi
mkdir -p -- "$dir" || exit 1
tmp="$dir/.$name.hutch-$$"
cat > "$tmp" || { rm -f -- "$tmp"; exit 1; }
[ -z "$mode" ] || chmod "$mode" "$tmp"
mv -f -- "$tmp" "$p"`

const wsMkdirScript = wsPrelude + `anc "$1"
[ ! -e "$1" ] || { echo "$(basename -- "$1") already exists" >&2; exit 51; }
mkdir -p -- "$1"`

const wsRenameScript = wsPrelude + `from=$1; to=$2
[ -e "$from" ] || [ -L "$from" ] || { echo "no such file" >&2; exit 45; }
anc "$(dirname -- "$from")"; anc "$(dirname -- "$to")"
[ -d "$(dirname -- "$to")" ] || { echo "the destination folder does not exist" >&2; exit 53; }
[ ! -e "$to" ] && [ ! -L "$to" ] || { echo "$(basename -- "$to") already exists" >&2; exit 51; }
mv -- "$from" "$to"`

// wsDeleteScript removes a file or symlink (its revision checked when $2 is
// set), or a directory when $3 is 1.
const wsDeleteScript = wsPrelude + `p=$1; base=$2
[ -e "$p" ] || [ -L "$p" ] || { echo "no such file" >&2; exit 45; }
anc "$(dirname -- "$p")"
if [ -d "$p" ] && [ ! -L "$p" ]; then
  [ "$3" = 1 ] || { echo "$(basename -- "$p") is a folder; confirm deleting it and everything in it" >&2; exit 48; }
  real "$p"; [ "$(cd -- "$p" && pwd -P)" != "$root" ] || { echo "refusing to delete /workspace" >&2; exit 46; }
  rm -rf -- "$p"
else
  if [ -n "$base" ] && [ -f "$p" ] && [ ! -L "$p" ]; then
    cur=$(rev "$p") || exit $?
    [ "$cur" = "$base" ] || { printf '%s' "$cur"; echo "$(basename -- "$p") changed since it was opened" >&2; exit 49; }
  fi
  rm -f -- "$p"
fi`

func (s *Server) registerWorkspaceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/boxes/{id}/workspace/list", s.withBoxAuth("boxes:read", s.httpWorkspaceList))
	mux.HandleFunc("GET /v1/boxes/{id}/workspace/file", s.withBoxAuth("boxes:read", s.httpWorkspaceRead))
	mux.HandleFunc("GET /v1/boxes/{id}/workspace/stat", s.withBoxAuth("boxes:read", s.httpWorkspaceStat))
	mux.HandleFunc("GET /v1/boxes/{id}/workspace/download", s.withBoxAuth("boxes:read", s.httpWorkspaceDownload))
	mux.HandleFunc("PUT /v1/boxes/{id}/workspace/file", s.withBoxAuth("boxes:write", s.httpWorkspaceWrite))
	mux.HandleFunc("DELETE /v1/boxes/{id}/workspace/file", s.withBoxAuth("boxes:write", s.httpWorkspaceDelete))
	mux.HandleFunc("POST /v1/boxes/{id}/workspace/mkdir", s.withBoxAuth("boxes:write", s.httpWorkspaceMkdir))
	mux.HandleFunc("POST /v1/boxes/{id}/workspace/rename", s.withBoxAuth("boxes:write", s.httpWorkspaceRename))
}

// workspacePath turns a path relative to /workspace into the absolute path in the
// box and its clean relative form ("" for the root). Absolute paths and ".."
// escapes are refused; symlinks are checked in the box.
func workspacePath(rel string) (abs, clean string, err error) {
	if strings.ContainsRune(rel, 0) {
		return "", "", errors.New("invalid path")
	}
	if rel == "" || rel == "." || rel == "/" {
		return workspace, "", nil
	}
	if strings.HasPrefix(rel, "/") {
		return "", "", errors.New("paths are relative to /workspace")
	}
	c := path.Clean(rel)
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", "", errors.New("the path is outside the workspace")
	}
	if c == "." {
		return workspace, "", nil
	}
	return workspace + "/" + c, c, nil
}

// wsError is a workspace operation's failure with its HTTP status.
type wsError struct {
	status  int
	code    string
	msg     string
	current string // the file's revision, on a conflict
}

func (e *wsError) Error() string { return e.msg }

func writeWSError(w http.ResponseWriter, err error) {
	var we *wsError
	if errors.As(err, &we) {
		body := map[string]any{"error": we.msg}
		if we.code != "" {
			body["code"] = we.code
		}
		if we.code == "conflict" {
			body["current_revision"] = we.current
		}
		writeJSON(w, we.status, body)
		return
	}
	writeErr(w, err)
}

// wsResult maps a script's exit to a wsError, or nil on success.
func wsResult(res execHTTPResponse) error {
	if res.ExitCode == 0 {
		return nil
	}
	msg := strings.TrimSpace(res.Stderr)
	if msg == "" {
		msg = fmt.Sprintf("exited %d", res.ExitCode)
	}
	e := &wsError{status: http.StatusInternalServerError, msg: msg}
	switch res.ExitCode {
	case wsExitNoWorkspace, wsExitNotFound:
		e.status, e.code = http.StatusNotFound, "not_found"
	case wsExitOutside:
		e.status, e.code = http.StatusBadRequest, "outside_workspace"
	case wsExitSymlink, wsExitNotFile, wsExitNotDir:
		e.status, e.code = http.StatusBadRequest, "invalid_target"
	case wsExitChanged:
		e.status, e.code, e.current = http.StatusConflict, "conflict", strings.TrimSpace(res.Stdout)
	case wsExitExists:
		e.status, e.code = http.StatusConflict, "exists"
	case wsExitTooLarge:
		e.status, e.code = http.StatusRequestEntityTooLarge, "too_large"
	case wsExitNoTool:
		e.status, e.code = http.StatusNotImplemented, "unsupported"
	}
	return e
}

func (s *Server) wsExec(ctx context.Context, id, script string, args ...string) (execHTTPResponse, error) {
	argv := append([]string{"sh", "-c", script, "sh"}, args...)
	return s.execInBox(ctx, id, execHTTPRequest{Argv: argv, User: "dev"})
}

type workspaceEntry struct {
	Name     string  `json:"name"`
	Path     string  `json:"path"`
	Type     string  `json:"type"` // file, dir, symlink, other
	Target   string  `json:"target,omitempty"`
	Size     int64   `json:"size"`
	Modified float64 `json:"modified,omitempty"` // Unix seconds
}

type workspaceListing struct {
	Path      string           `json:"path"`
	Entries   []workspaceEntry `json:"entries"`
	Truncated bool             `json:"truncated,omitempty"`
}

func entryType(c string) string {
	switch c {
	case "f":
		return "file"
	case "d":
		return "dir"
	case "l":
		return "symlink"
	}
	return "other"
}

// parseWorkspaceListing reads NUL-terminated "type\ttarget-type\tsize\tmtime\tname" records.
func parseWorkspaceListing(rel string, out string) workspaceListing {
	l := workspaceListing{Path: rel, Entries: []workspaceEntry{}}
	recs := strings.Split(out, "\x00")
	// The last record is empty, or cut short by the output limit.
	if last := recs[len(recs)-1]; last != "" {
		l.Truncated = true
	}
	recs = recs[:len(recs)-1]
	for _, rec := range recs {
		f := strings.SplitN(rec, "\t", 5)
		if len(f) != 5 || f[4] == "" || f[4] == "." || f[4] == ".." {
			continue
		}
		e := workspaceEntry{Name: f[4], Type: entryType(f[0])}
		if e.Type == "symlink" {
			switch f[1] {
			case "d":
				e.Target = "dir"
			case "f":
				e.Target = "file"
			case "N", "L":
				e.Target = "broken"
			default:
				e.Target = "other"
			}
		}
		e.Size, _ = strconv.ParseInt(f[2], 10, 64)
		e.Modified, _ = strconv.ParseFloat(f[3], 64)
		if rel == "" {
			e.Path = e.Name
		} else {
			e.Path = rel + "/" + e.Name
		}
		l.Entries = append(l.Entries, e)
	}
	sort.Slice(l.Entries, func(i, j int) bool {
		a, b := l.Entries[i], l.Entries[j]
		ad := a.Type == "dir" || a.Target == "dir"
		bd := b.Type == "dir" || b.Target == "dir"
		if ad != bd {
			return ad
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	if len(l.Entries) > maxWorkspaceEntries {
		l.Entries = l.Entries[:maxWorkspaceEntries]
		l.Truncated = true
	}
	return l
}

func (s *Server) httpWorkspaceList(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if !s.checkNoWake(w, r, id) {
		return
	}
	abs, rel, err := workspacePath(r.URL.Query().Get("path"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.wsExec(r.Context(), id, wsListScript, abs)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := wsResult(res); err != nil {
		writeWSError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, parseWorkspaceListing(rel, res.Stdout))
}

type workspaceFile struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Mode     string `json:"mode,omitempty"`
	Revision string `json:"revision,omitempty"`
	Binary   bool   `json:"binary,omitempty"`
	TooLarge bool   `json:"too_large,omitempty"`
	Content  string `json:"content"`
}

func revision(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// looksBinary is true for content the editor shouldn't open as text.
func looksBinary(b []byte) bool {
	head := b
	if len(head) > 8192 {
		head = head[:8192]
	}
	return bytes.IndexByte(head, 0) >= 0 || !utf8.Valid(b)
}

// readWorkspaceFile reads a file up to limit; above it, only its size and mode.
func (s *Server) readWorkspaceFile(ctx context.Context, id, abs, rel string, limit int) (workspaceFile, []byte, error) {
	res, err := s.wsExec(ctx, id, wsReadScript, abs, strconv.Itoa(limit))
	if err != nil {
		return workspaceFile{}, nil, err
	}
	head, body, _ := strings.Cut(res.Stdout, "\n")
	f := workspaceFile{Path: rel}
	if size, mode, ok := strings.Cut(head, " "); ok {
		f.Size, _ = strconv.ParseInt(size, 10, 64)
		f.Mode = mode
	}
	if res.ExitCode == wsExitTooLarge {
		f.TooLarge = true
		return f, nil, nil
	}
	if err := wsResult(res); err != nil {
		return workspaceFile{}, nil, err
	}
	data := []byte(body)
	f.Revision = revision(data)
	return f, data, nil
}

func (s *Server) httpWorkspaceRead(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if !s.checkNoWake(w, r, id) {
		return
	}
	abs, rel, err := workspacePath(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		writeJSONError(w, http.StatusBadRequest, cmpErr(err, "path is required"))
		return
	}
	f, data, err := s.readWorkspaceFile(r.Context(), id, abs, rel, maxEditorFileBytes)
	if err != nil {
		writeWSError(w, err)
		return
	}
	if !f.TooLarge {
		if looksBinary(data) {
			f.Binary = true
		} else {
			f.Content = string(data)
		}
	}
	writeJSON(w, http.StatusOK, f)
}

type workspaceStat struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Revision string `json:"revision,omitempty"`
	TooLarge bool   `json:"too_large,omitempty"`
}

// httpWorkspaceStat reports a file's size and revision (the sha256 the editor
// saves against) without its content, so an open file can be checked cheaply.
func (s *Server) httpWorkspaceStat(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if !s.checkNoWake(w, r, id) {
		return
	}
	abs, rel, err := workspacePath(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		writeJSONError(w, http.StatusBadRequest, cmpErr(err, "path is required"))
		return
	}
	res, err := s.wsExec(r.Context(), id, wsStatScript, abs, strconv.Itoa(maxEditorFileBytes))
	if err != nil {
		writeErr(w, err)
		return
	}
	size, rev, _ := strings.Cut(res.Stdout, "\n")
	st := workspaceStat{Path: rel}
	st.Size, _ = strconv.ParseInt(strings.TrimSpace(size), 10, 64)
	if res.ExitCode == wsExitTooLarge {
		st.TooLarge = true
		writeJSON(w, http.StatusOK, st)
		return
	}
	if err := wsResult(res); err != nil {
		writeWSError(w, err)
		return
	}
	st.Revision = strings.TrimSpace(rev)
	writeJSON(w, http.StatusOK, st)
}

func cmpErr(err error, fallback string) string {
	if err != nil {
		return err.Error()
	}
	return fallback
}

func (s *Server) httpWorkspaceDownload(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if !s.checkNoWake(w, r, id) {
		return
	}
	abs, rel, err := workspacePath(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		writeJSONError(w, http.StatusBadRequest, cmpErr(err, "path is required"))
		return
	}
	f, data, err := s.readWorkspaceFile(r.Context(), id, abs, rel, maxDownloadBytes)
	if err != nil {
		writeWSError(w, err)
		return
	}
	if f.TooLarge {
		writeJSONErrorCode(w, http.StatusRequestEntityTooLarge, "too_large",
			fmt.Sprintf("%s is %d bytes; downloads stop at %d (use scp %s.hutch:%s)", rel, f.Size, maxDownloadBytes, id, abs))
		return
	}
	// Always an attachment of opaque bytes, never rendered on the console's origin.
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(rel)}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

type workspaceWriteRequest struct {
	Path string `json:"path"`
	// Content is the whole new file.
	Content string `json:"content"`
	// BaseRevision is the revision the edit started from; empty creates a new file.
	BaseRevision string `json:"base_revision"`
	// Overwrite replaces the file whatever its revision.
	Overwrite bool `json:"overwrite"`
}

// execWithStdin runs argv in a box as dev with data on its stdin.
func (s *Server) execWithStdin(ctx context.Context, id string, argv []string, data []byte) (execHTTPResponse, error) {
	wk, err := s.awake(ctx, id)
	if err != nil {
		return execHTTPResponse{}, err
	}
	var stdout, stderr strings.Builder
	code, err := execInWithStdin(ctx, wk, api.ExecParams{ID: id, Argv: argv, User: "dev"}, data, &stdout, &stderr)
	if err != nil {
		return execHTTPResponse{}, err
	}
	return execHTTPResponse{ExitCode: code, Stdout: stdout.String(), Stderr: stderr.String()}, nil
}

// execInWithStdin runs p in the box wk is on with data on its stdin.
func execInWithStdin(ctx context.Context, wk *workerConn, p api.ExecParams, data []byte, stdout, stderr io.Writer) (int, error) {
	wc, err := rpc.OpenStream(ctx, wk.sess, api.BoxExecIn, p)
	if err != nil {
		return 0, err
	}
	defer wc.Close()
	stop := context.AfterFunc(ctx, func() { _ = wc.Close() })
	defer stop()
	for off := 0; off < len(data); off += stdinChunkBytes {
		end := min(off+stdinChunkBytes, len(data))
		if err := wire.Write(wc, guestproto.Input{Type: guestproto.InputStdin, Data: data[off:end]}); err != nil {
			return 0, err
		}
	}
	if err := wire.Write(wc, guestproto.Input{Type: guestproto.InputEOF}); err != nil {
		return 0, err
	}
	for {
		var resp guestproto.Response
		if err := wire.Read(wc, &resp); err != nil {
			if errors.Is(err, io.EOF) {
				return 0, errors.New("the box closed the stream before the command exited")
			}
			return 0, err
		}
		switch resp.Type {
		case guestproto.RespStdout:
			stdout.Write(resp.Data)
		case guestproto.RespStderr:
			stderr.Write(resp.Data)
		case guestproto.RespError:
			return 0, errors.New(resp.Error)
		case guestproto.RespExit:
			return resp.ExitCode, nil
		}
	}
}

func (s *Server) httpWorkspaceWrite(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if !s.checkNoWake(w, r, id) {
		return
	}
	var req workspaceWriteRequest
	var data []byte
	if isRawUpload(r) {
		// The file's bytes are the body; the rest of the request is in the query.
		q := r.URL.Query()
		req.Path, req.BaseRevision = q.Get("path"), q.Get("base_revision")
		req.Overwrite = q.Get("overwrite") == "1" || strings.EqualFold(q.Get("overwrite"), "true")
		var ok bool
		if data, ok = readRawUpload(w, r); !ok {
			return
		}
	} else {
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if len(req.Content) > maxWorkspaceWrite {
			writeJSONErrorCode(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("files saved from the browser stop at %d bytes", maxWorkspaceWrite))
			return
		}
		data = []byte(req.Content)
	}
	abs, rel, err := workspacePath(req.Path)
	if err != nil || rel == "" {
		writeJSONError(w, http.StatusBadRequest, cmpErr(err, "path is required"))
		return
	}
	base := strings.TrimSpace(req.BaseRevision)
	if req.Overwrite {
		base = "*"
	}
	res, err := s.execWithStdin(r.Context(), id, []string{"sh", "-c", wsWriteScript, "sh", abs, base}, data)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := wsResult(res); err != nil {
		writeWSError(w, err)
		return
	}
	s.store.event(id, "file", "saved "+rel)
	writeJSON(w, http.StatusOK, workspaceSavedHTTPResponse{Path: rel, Revision: revision(data), Size: len(data)})
}

type workspaceSavedHTTPResponse struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
	Size     int    `json:"size"`
}

type workspaceDeletedHTTPResponse struct {
	Deleted bool   `json:"deleted"`
	Path    string `json:"path"`
}

func (s *Server) httpWorkspaceDelete(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if !s.checkNoWake(w, r, id) {
		return
	}
	q := r.URL.Query()
	abs, rel, err := workspacePath(q.Get("path"))
	if err != nil || rel == "" {
		writeJSONError(w, http.StatusBadRequest, cmpErr(err, "path is required"))
		return
	}
	recursive := "0"
	if v := q.Get("recursive"); v == "1" || strings.EqualFold(v, "true") {
		recursive = "1"
	}
	res, err := s.wsExec(r.Context(), id, wsDeleteScript, abs, strings.TrimSpace(q.Get("base_revision")), recursive)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := wsResult(res); err != nil {
		writeWSError(w, err)
		return
	}
	s.store.event(id, "file", "deleted "+rel)
	writeJSON(w, http.StatusOK, workspaceDeletedHTTPResponse{Deleted: true, Path: rel})
}

type workspacePathRequest struct {
	Path string `json:"path"`
	From string `json:"from"`
	To   string `json:"to"`
}

type workspacePathHTTPResponse struct {
	Path string `json:"path"`
}

type workspaceRenamedHTTPResponse struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func (s *Server) httpWorkspaceMkdir(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if !s.checkNoWake(w, r, id) {
		return
	}
	var req workspacePathRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	abs, rel, err := workspacePath(req.Path)
	if err != nil || rel == "" {
		writeJSONError(w, http.StatusBadRequest, cmpErr(err, "path is required"))
		return
	}
	res, err := s.wsExec(r.Context(), id, wsMkdirScript, abs)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := wsResult(res); err != nil {
		writeWSError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, workspacePathHTTPResponse{Path: rel})
}

func (s *Server) httpWorkspaceRename(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	if !s.checkNoWake(w, r, id) {
		return
	}
	var req workspacePathRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	fromAbs, from, err := workspacePath(req.From)
	if err != nil || from == "" {
		writeJSONError(w, http.StatusBadRequest, cmpErr(err, "from is required"))
		return
	}
	toAbs, to, err := workspacePath(req.To)
	if err != nil || to == "" {
		writeJSONError(w, http.StatusBadRequest, cmpErr(err, "to is required"))
		return
	}
	res, err := s.wsExec(r.Context(), id, wsRenameScript, fromAbs, toAbs)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := wsResult(res); err != nil {
		writeWSError(w, err)
		return
	}
	s.store.event(id, "file", "renamed "+from+" to "+to)
	writeJSON(w, http.StatusOK, workspaceRenamedHTTPResponse{From: from, To: to})
}
