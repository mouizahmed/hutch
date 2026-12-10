package agents

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// OpenCode keeps its sessions in one SQLite database, so they move between
// machines through its own export and import rather than as files. OpenCode 1
// does that with its export and import commands; OpenCode 2 only through its
// server's API, so the script starts a private one. Neither imports the other's
// export.
//
// OpenCodeScript runs one operation, under sh as the user whose sessions they
// are, on the laptop and in a box alike:
//
//	version            OpenCode's major version: 1 or 2
//	list <dir>         the top-level sessions of dir's project, as JSON
//	export <id>...     each session's export, as JSON
//	import <id> <dir>  the import (OpenCodeImport) on stdin, for a session in
//	                   dir; it replaces a session of that id
//
// It exits 3 when OpenCode isn't installed.
const OpenCodeScript = `set -e
PATH="$PATH:$HOME/.opencode/bin:$HOME/.local/bin"
command -v opencode >/dev/null || { echo "opencode is not installed" >&2; exit 3; }
op=$1; shift
case $(opencode --version 2>/dev/null) in 0.*|1.*) v=1 ;; *) v=2 ;; esac
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
if [ "$op" = version ]; then echo $v; exit 0; fi
if [ "$op" = import ]; then cat >"$tmp/body"; fi
if [ $v = 1 ]; then
  case $op in
  list) cd "$1" && opencode session list --format json ;;
  export) for id; do opencode export "$id" 2>/dev/null; done ;;
  import)
    # OpenCode 1 puts an imported session in the directory it runs in.
    cd "$2" 2>/dev/null || cd
    opencode session delete "$1" >/dev/null 2>&1 || true
    opencode import "$tmp/body" >/dev/null ;;
  *) echo "unknown operation $op" >&2; exit 2 ;;
  esac
  exit 0
fi
pw=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
OPENCODE_SERVER_PASSWORD=$pw opencode serve --hostname 127.0.0.1 --port 0 >"$tmp/log" 2>&1 &
pid=$!
trap 'kill $pid 2>/dev/null; rm -rf "$tmp"' EXIT
i=0
until url=$(sed -n 's/^server listening on //p' "$tmp/log") && [ -n "$url" ]; do
  i=$((i+1)); [ $i -lt 300 ] && kill -0 $pid 2>/dev/null || { cat "$tmp/log" >&2; exit 1; }
  sleep 0.1
done
c() { curl -sS --fail-with-body -u "opencode:$pw" "$@"; }
case $op in
list) c -G "$url/api/session" --data-urlencode parentID=null --data-urlencode order=desc ;;
export) for id; do c "$url/api/experimental/session/$id/export"; echo; done ;;
import)
  curl -sS -o /dev/null -u "opencode:$pw" -X DELETE "$url/api/session/$1"
  c -H 'content-type: application/json' --data-binary @"$tmp/body" "$url/api/experimental/session/import" >/dev/null ;;
*) echo "unknown operation $op" >&2; exit 2 ;;
esac
`

// ErrNoOpenCode: OpenCode isn't installed where the script ran.
var ErrNoOpenCode = errors.New("opencode is not installed")

// ErrOpenCodeVersions: a session from one OpenCode major version can't go into
// the other.
var ErrOpenCodeVersions = errors.New("OpenCode 1 and OpenCode 2 can't import each other's sessions")

// OpenCodeSession is a top-level session a list operation printed.
type OpenCodeSession struct {
	ID       string
	Dir      string
	Modified time.Time
}

// ParseOpenCodeSessions reads what a list operation printed: OpenCode 1's array
// or OpenCode 2's page.
func ParseOpenCodeSessions(out []byte) ([]OpenCodeSession, error) {
	type session struct {
		ID        string `json:"id"`
		Directory string `json:"directory"` // 1
		Updated   int64  `json:"updated"`   // 1
		Location  struct {
			Directory string `json:"directory"`
		} `json:"location"` // 2
		Time struct {
			Updated int64 `json:"updated"`
		} `json:"time"` // 2
	}
	var list []session
	if out = bytes.TrimSpace(out); len(out) == 0 {
		return nil, nil // OpenCode 1 prints nothing when there are none
	}
	if out[0] == '[' {
		if err := json.Unmarshal(out, &list); err != nil {
			return nil, fmt.Errorf("OpenCode's session list: %w", err)
		}
	} else {
		var page struct {
			Data []session `json:"data"`
		}
		if err := json.Unmarshal(out, &page); err != nil {
			return nil, fmt.Errorf("OpenCode's session list: %w", err)
		}
		list = page.Data
	}
	var ss []OpenCodeSession
	for _, s := range list {
		if s.ID == "" {
			continue
		}
		o := OpenCodeSession{ID: s.ID, Dir: s.Directory, Modified: time.UnixMilli(s.Updated)}
		if s.Location.Directory != "" {
			o.Dir, o.Modified = s.Location.Directory, time.UnixMilli(s.Time.Updated)
		}
		ss = append(ss, o)
	}
	return ss, nil
}

// SplitOpenCodeExports splits what an export operation printed into each
// session's export.
func SplitOpenCodeExports(out []byte) ([][]byte, error) {
	var exports [][]byte
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			return exports, nil
		}
		if err != nil {
			return nil, fmt.Errorf("OpenCode session export: %w", err)
		}
		exports = append(exports, raw)
	}
}

// OpenCodeImport turns a session's export into the import operation's input for
// an OpenCode of major version dest, on a machine where the session's directory
// from is at to: its location and every path in its history move. It returns
// the session's id and the directory it goes in.
func OpenCodeImport(export []byte, from, to string, dest int) (id, dir string, body []byte, err error) {
	_, export = Relocate("opencode", "", bytes.TrimSpace(export), from, to)
	var e struct {
		Data *struct {
			Info     json.RawMessage `json:"info"`
			Messages json.RawMessage `json:"messages"`
		} `json:"data"` // 2
		Info     json.RawMessage `json:"info"`     // 1
		Messages json.RawMessage `json:"messages"` // 1
	}
	if err := json.Unmarshal(export, &e); err != nil {
		return "", "", nil, fmt.Errorf("OpenCode session export: %w", err)
	}
	source := 1
	if e.Data != nil {
		source, e.Info, e.Messages = 2, e.Data.Info, e.Data.Messages
	}
	var info struct {
		ID        string `json:"id"`
		Directory string `json:"directory"` // 1
		Location  struct {
			Directory string `json:"directory"`
		} `json:"location"` // 2
	}
	if err := json.Unmarshal(e.Info, &info); err != nil || info.ID == "" || e.Messages == nil {
		return "", "", nil, errors.New("OpenCode session export: no session in it")
	}
	if source != dest {
		return info.ID, "", nil, ErrOpenCodeVersions
	}
	if source == 1 {
		return info.ID, info.Directory, export, nil
	}
	dir = info.Location.Directory
	body, err = json.Marshal(map[string]any{"info": e.Info, "messages": e.Messages, "location": map[string]string{"directory": dir}})
	return info.ID, dir, body, err
}

// RunOpenCode runs OpenCodeScript here, as this user with home as HOME, with in
// as its input.
func RunOpenCode(home string, in io.Reader, args ...string) ([]byte, error) {
	cmd := exec.Command("sh", append([]string{"-c", OpenCodeScript, "sh"}, args...)...)
	cmd.Env = append(os.Environ(), "HOME="+home)
	cmd.Stdin = in
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 3 {
		return nil, ErrNoOpenCode
	}
	if err != nil {
		return nil, fmt.Errorf("opencode %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()+" "+string(out)))
	}
	return out, nil
}

// OpenCodeVersion is the major version the version operation printed.
func OpenCodeVersion(out []byte) int {
	if strings.TrimSpace(string(out)) == "1" {
		return 1
	}
	return 2
}

// openCodeData is where OpenCode keeps its database under home.
func openCodeData(home string) string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "opencode")
	}
	return filepath.Join(home, ".local/share/opencode")
}

// latestOpenCode is LatestSession for OpenCode: the newest top-level session in
// dir, found by asking OpenCode, or nil when OpenCode hasn't run here.
func latestOpenCode(a *Adapter, home, dir string) (*Session, error) {
	if _, err := os.Stat(openCodeData(home)); err != nil {
		return nil, nil
	}
	out, err := RunOpenCode(home, nil, "list", dir)
	if errors.Is(err, ErrNoOpenCode) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ss, err := ParseOpenCodeSessions(out)
	if err != nil {
		return nil, err
	}
	var best *Session
	for _, s := range ss {
		if s.Dir == dir && (best == nil || s.Modified.After(best.Modified)) {
			best = &Session{Agent: a.Name, ID: s.ID, Modified: s.Modified}
		}
	}
	return best, nil
}
