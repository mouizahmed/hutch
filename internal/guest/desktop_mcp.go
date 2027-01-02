//go:build linux

package guest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	markFile       = "hutch-agent-input"
	markAt         = 0
	actedAt        = 20
	personQuiet    = 5 * time.Second
	desktopRefusal = "Nothing was done: someone is using this desktop. Wait until 5 seconds after they stop, look again, then go on from what you see."
	// A GTK program can run a dialog inside the click that opened it: it never responds then.
	stuckAdvice = "Retry once the app responds."
	stuckWayOut = "Waiting won't help: this dialog takes no keys, because of how it was opened. Click its Cancel button by point. Then open it again with a shortcut, or by clicking the menu and then its item, each by point, not by row, name or menu. If Cancel is off the screen, end the program and start it again."
)

// desktopMCP is one agent's connection to the desktop's driver. X can't say who
// typed, so what it has as its last input is a person's when it came after the mark:
// the time up to which the input was agents'. All connections share the mark's file,
// and hold a lock on it while their input is under way. Showing the pointer goes by
// the time after the mark, of their last action.
type desktopMCP struct {
	mark   *os.File
	mu     sync.Mutex
	acting map[string]bool // by request ID
}

// DesktopMCP passes MCP between in and out and the driver it starts, argv, except for
// calls that would act on the desktop while a person uses it: those it refuses. The
// process is to end with it, which is what closes the mark.
func DesktopMCP(dir string, argv []string, in io.Reader, out io.Writer) error {
	mark, err := os.OpenFile(filepath.Join(dir, markFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	d := &desktopMCP{mark: mark, acting: map[string]bool{}}
	var writing sync.Mutex
	write := func(line []byte) error {
		writing.Lock()
		defer writing.Unlock()
		_, err := out.Write(line)
		return err
	}
	go func() {
		defer stdin.Close()
		for r := bufio.NewReader(in); ; {
			line, err := r.ReadBytes('\n')
			if id := d.refuses(line); id != nil {
				_ = write(fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":%q}],"isError":true}}`+"\n", id, desktopRefusal))
			} else if _, err := stdin.Write(line); err != nil {
				return
			}
			if err != nil {
				return
			}
		}
	}()
	for r := bufio.NewReader(stdout); ; {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			d.answered(line)
			if bytes.Contains(line, []byte("app_running_element_action")) {
				line = bytes.ReplaceAll(line, []byte(stuckAdvice), []byte(stuckWayOut))
			}
			if err := write(line); err != nil {
				return err
			}
		}
		if err != nil {
			return cmd.Wait()
		}
	}
}

// refuses returns the ID of a request that isn't to reach the driver.
func (d *desktopMCP) refuses(line []byte) json.RawMessage {
	var req struct {
		ID     json.RawMessage
		Method string
		Params struct {
			Name      string
			Arguments json.RawMessage
			RequestID json.RawMessage
		}
	}
	if json.Unmarshal(line, &req) != nil {
		return nil
	}
	if req.Method == "notifications/cancelled" {
		// It gets no answer, and the driver lets go of keys and buttons first.
		time.AfterFunc(time.Second, func() { d.end(string(req.Params.RequestID)) })
	}
	if req.Method != "tools/call" || req.ID == nil {
		return nil
	}
	acts := !looks(req.Params.Name, req.Params.Arguments)
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.acting) == 0 {
		if d.personActive() {
			if acts {
				return req.ID
			}
			return nil
		}
		// Most calls leave no trace in X, and the box would sleep under the agent.
		if _, err := onDisplay("xset", "s", "reset"); err != nil {
			log.Print(err)
		}
		d.write(markAt, monotonic())
	}
	if acts {
		if len(d.acting) == 0 {
			_ = unix.Flock(int(d.mark.Fd()), unix.LOCK_SH)
			d.write(markAt, math.MaxInt64) // what stays if this is killed
		}
		d.write(actedAt, monotonic())
		d.acting[string(req.ID)] = true
	}
	return nil
}

// looks says whether a call leaves the pointer, the keyboard and the focus alone.
func looks(tool string, args json.RawMessage) bool {
	var a struct {
		Actions []json.RawMessage
		Launch  string
		Focus   bool
	}
	if len(args) > 0 && json.Unmarshal(args, &a) != nil {
		return false
	}
	return tool == "computer" && len(a.Actions) == 0 || tool == "apps" && a.Launch == "" && !a.Focus
}

func (d *desktopMCP) personActive() bool {
	now := monotonic()
	out, err := onDisplay("xprintidle")
	idle, perr := parseIdle(out)
	if err != nil || perr != nil {
		log.Print("when the desktop was last used: ", err, perr)
		return false
	}
	return d.byPerson(now, idle)
}

// byPerson says whether the desktop's last input, idle before now, is a person's and recent.
func (d *desktopMCP) byPerson(now, idle time.Duration) bool {
	// While another agent is acting, it may be that one's input.
	return idle < personQuiet && now-idle > d.read(markAt) && !d.othersAct()
}

func (d *desktopMCP) othersAct() bool {
	fd := int(d.mark.Fd())
	if unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		return true
	}
	_ = unix.Flock(fd, unix.LOCK_UN)
	return false
}

// answered ends the call that line answers, if it's one that acts.
func (d *desktopMCP) answered(line []byte) {
	d.mu.Lock()
	n := len(d.acting)
	d.mu.Unlock()
	if n == 0 {
		return
	}
	// The ID comes before the pictures, which can be many MiB.
	dec := json.NewDecoder(bytes.NewReader(line))
	_, _ = dec.Token()
	for dec.More() {
		key, _ := dec.Token()
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return
		}
		if key == "id" {
			d.end(string(v))
			return
		}
	}
}

func (d *desktopMCP) end(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.acting[id] {
		return
	}
	delete(d.acting, id)
	if len(d.acting) == 0 {
		d.write(markAt, monotonic())
		d.write(actedAt, monotonic())
		_ = unix.Flock(int(d.mark.Fd()), unix.LOCK_UN)
	}
}

func (d *desktopMCP) write(offset int64, at time.Duration) {
	if _, err := d.mark.WriteAt(fmt.Appendf(nil, "%019d", at), offset); err != nil {
		log.Print(err)
	}
}

func (d *desktopMCP) read(offset int64) time.Duration {
	b := make([]byte, 19)
	n, _ := d.mark.ReadAt(b, offset)
	at, _ := strconv.ParseInt(string(b[:n]), 10, 64)
	return time.Duration(at)
}

// monotonic is the clock X measures idle time with, which a sleep of the box doesn't upset.
func monotonic() time.Duration {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return time.Duration(ts.Nano())
}

func onDisplay(argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
	return string(out), err
}

func parseIdle(out string) (time.Duration, error) {
	ms, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	return time.Duration(ms) * time.Millisecond, err
}
