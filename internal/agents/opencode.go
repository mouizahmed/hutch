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
// machines through its own server's export and import rather than as files.
// OpenCodeScript runs one such operation against a private server it starts and
// stops, as the user whose sessions they are:
//
//	latest <dir>       the newest top-level session that ran in dir, as JSON
//	list               the top-level sessions, as JSON
//	export <id>...     each session's export, one JSON line each
//	import <id>        the import body on stdin; replaces a session of that id
//
// It runs under sh, with curl, on the laptop and in a box alike.
const OpenCodeScript = `set -e
PATH="$PATH:$HOME/.opencode/bin:$HOME/.local/bin"
command -v opencode >/dev/null || { echo "opencode is not installed" >&2; exit 3; }
op=$1; shift
dir=$(mktemp -d); pw=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
OPENCODE_SERVER_PASSWORD=$pw opencode serve --hostname 127.0.0.1 --port 0 >"$dir/log" 2>&1 &
pid=$!
trap 'kill $pid 2>/dev/null; rm -rf "$dir"' EXIT
i=0
until url=$(sed -n 's/^server listening on //p' "$dir/log") && [ -n "$url" ]; do
  i=$((i+1)); [ $i -lt 300 ] && kill -0 $pid 2>/dev/null || { cat "$dir/log" >&2; exit 1; }
  sleep 0.1
done
c() { curl -sS --fail-with-body -u "opencode:$pw" "$@"; }
case $op in
latest) c -G "$url/api/session" --data-urlencode "directory=$1" --data-urlencode parentID=null --data-urlencode limit=1 --data-urlencode order=desc ;;
list) c -G "$url/api/session" --data-urlencode parentID=null --data-urlencode order=desc ;;
export) for id; do c "$url/api/experimental/session/$id/export"; echo; done ;;
import)
  cat >"$dir/body"
  curl -sS -o /dev/null -u "opencode:$pw" -X DELETE "$url/api/session/$1"
  c -H 'content-type: application/json' --data-binary @"$dir/body" "$url/api/experimental/session/import" ;;
*) echo "unknown operation $op" >&2; exit 2 ;;
esac
`

// ErrNoOpenCode: OpenCode isn't installed where the script ran.
var ErrNoOpenCode = errors.New("opencode is not installed")

// openCodeList is a page of OpenCode's GET /api/session.
type openCodeList struct {
	Data []struct {
		ID   string `json:"id"`
		Time struct {
			Updated int64 `json:"updated"`
		} `json:"time"`
	} `json:"data"`
}

// ParseOpenCodeSessions reads the sessions a latest or list operation printed:
// their ids and when each was last written.
func ParseOpenCodeSessions(out []byte) ([]Session, error) {
	var l openCodeList
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("OpenCode's session list: %w", err)
	}
	var ss []Session
	for _, s := range l.Data {
		if s.ID != "" {
			ss = append(ss, Session{Agent: "opencode", ID: s.ID, Modified: time.UnixMilli(s.Time.Updated)})
		}
	}
	return ss, nil
}

// OpenCodeImport turns a session's export (as the export operation prints it)
// into the import operation's input for a machine where the session's directory
// from is at to: the session's location and every path in its history move.
func OpenCodeImport(export []byte, from, to string) (id string, body []byte, err error) {
	_, export = Relocate("opencode", "", bytes.TrimSpace(export), from, to)
	var e struct {
		Data struct {
			Info     json.RawMessage `json:"info"`
			Messages json.RawMessage `json:"messages"`
		} `json:"data"`
	}
	if err := json.Unmarshal(export, &e); err != nil {
		return "", nil, fmt.Errorf("OpenCode session export: %w", err)
	}
	var info struct {
		ID       string `json:"id"`
		Location struct {
			Directory string `json:"directory"`
		} `json:"location"`
	}
	if err := json.Unmarshal(e.Data.Info, &info); err != nil || info.ID == "" || e.Data.Messages == nil {
		return "", nil, errors.New("OpenCode session export: no session in it")
	}
	// The location moved with the paths; a session from elsewhere keeps its own.
	body, err = json.Marshal(map[string]any{
		"info": e.Data.Info, "messages": e.Data.Messages,
		"location": map[string]string{"directory": info.Location.Directory},
	})
	return info.ID, body, err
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

// latestOpenCode is LatestSession for OpenCode: the newest top-level session in
// dir, found by asking OpenCode, or nil when OpenCode isn't installed here.
func latestOpenCode(a *Adapter, home, dir string) (*Session, error) {
	if _, err := os.Stat(filepath.Join(home, a.SessionsRoot())); err != nil {
		return nil, nil // never run here
	}
	out, err := RunOpenCode(home, nil, "latest", dir)
	if errors.Is(err, ErrNoOpenCode) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ss, err := ParseOpenCodeSessions(out)
	if err != nil || len(ss) == 0 {
		return nil, err
	}
	ss[0].Agent = a.Name
	return &ss[0], nil
}
