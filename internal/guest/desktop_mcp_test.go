//go:build linux

package guest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeDesktop has an X whose last input is when the file it returns was written, and
// a driver that says what it was sent. A call named slow is answered by the next line.
func fakeDesktop(t *testing.T) (dir, input string) {
	dir = t.TempDir()
	input = filepath.Join(dir, "input")
	for name, script := range map[string]string{
		"xprintidle": `echo $((($(date +%s%N) - $(date -r ` + input + ` +%s%N)) / 1000000))`,
		"xset":       `touch ` + input,
		"driver": `while IFS= read -r line; do
  printf '%s\n' "$line" >>` + dir + `/sent
  case $line in *slow*) held=$line; continue ;; *cancelled*) continue ;; esac
  for l in "$held" "$line"; do
    [ -z "$l" ] || { case $l in *actions*) touch ` + input + ` ;; esac; echo "{\"jsonrpc\":\"2.0\",\"id\":$(echo "$l" | sed 's/.*"id":\([0-9]*\).*/\1/'),\"result\":{}}"; }
  done; held=
done; exit 7`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	old := time.Now().Add(-time.Minute)
	if err := os.WriteFile(input, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(input, old, old); err != nil {
		t.Fatal(err)
	}
	return dir, input
}

type agent struct {
	t    *testing.T
	in   *io.PipeWriter
	out  *bufio.Reader
	err  chan error
	sent int
}

func newAgent(t *testing.T, dir string) *agent {
	stdin, in := io.Pipe()
	out, stdout := io.Pipe()
	a := &agent{t: t, in: in, out: bufio.NewReader(out), err: make(chan error, 1)}
	go func() { a.err <- DesktopMCP(dir, []string{"driver"}, stdin, stdout); stdout.Close() }()
	t.Cleanup(func() { in.Close() })
	return a
}

func (a *agent) send(tool, args string) {
	a.t.Helper()
	a.sent++
	if _, err := fmt.Fprintf(a.in, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`+"\n", a.sent, tool, args); err != nil {
		a.t.Fatal(err)
	}
}

func (a *agent) answer(id int) (refused bool) {
	a.t.Helper()
	line, err := a.out.ReadString('\n')
	var r struct {
		ID     int
		Result struct{ IsError bool }
	}
	if err != nil || json.Unmarshal([]byte(line), &r) != nil || r.ID != id {
		a.t.Fatalf("the answer to %d is %q, %v", id, line, err)
	}
	if r.Result.IsError != strings.Contains(line, "someone is using this desktop") {
		a.t.Fatalf("answered %s", line)
	}
	return r.Result.IsError
}

func (a *agent) call(tool, args string) (refused bool) {
	a.t.Helper()
	a.send(tool, args)
	return a.answer(a.sent)
}

const click = `{"view":1,"actions":[{"click":{"row":1}}]}`

func touch(t *testing.T, file string, ago time.Duration) {
	t.Helper()
	at := time.Now().Add(-ago)
	if err := os.Chtimes(file, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestAnAgentWaitsForAPerson(t *testing.T) {
	dir, input := fakeDesktop(t)
	a := newAgent(t, dir)
	if a.call("computer", click) {
		t.Error("refused with nobody there")
	}
	time.Sleep(time.Second) // longer than asking X takes on a busy machine
	touch(t, input, 0)
	for _, c := range []struct {
		tool, args string
		acts       bool
	}{
		{"computer", click, true}, {"apps", `{"launch":"mousepad"}`, true}, {"apps", `{"select":7,"focus":true}`, true},
		{"click", `{"x":1,"y":1}`, true}, {"computer", `{"actions":"x"}`, true},
		{"computer", `{}`, false}, {"computer", `{"actions":[],"query":"a"}`, false}, {"apps", `{}`, false}, {"apps", `{"select":7,"focus":false}`, false},
		// Having looked, it still knows of the person.
		{"computer", click, true},
	} {
		if refused := a.call(c.tool, c.args); refused != c.acts {
			t.Errorf("%s %s with a person there: refused %t", c.tool, c.args, refused)
		}
	}
	sent, err := os.ReadFile(filepath.Join(dir, "sent"))
	if n := strings.Count(string(sent), "click"); err != nil || n != 1 {
		t.Errorf("the driver was sent %d clicks, %v:\n%s", n, err, sent)
	}
	touch(t, input, personQuiet)
	if a.call("computer", click) {
		t.Error("refused once they had stopped")
	}
	a.in.Close()
	if err := <-a.err; err == nil || err.Error() != "exit status 7" {
		t.Errorf("the driver's exit is %v", err)
	}
}

func TestAgentsDontPassForAPerson(t *testing.T) {
	dir, input := fakeDesktop(t)
	a, b := newAgent(t, dir), newAgent(t, dir)
	for range 5 {
		if a.call("computer", click) || b.call("computer", click) || b.call("apps", `{}`) {
			t.Fatal("refused after another agent's call")
		}
	}
	a.send("slow", click)
	time.Sleep(200 * time.Millisecond)
	touch(t, input, 0)
	if b.call("computer", click) {
		t.Error("refused during another agent's call")
	}
	// A cancelled call is never answered.
	fmt.Fprintln(a.in, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":6}}`)
	time.Sleep(2 * time.Second)
	touch(t, input, 0)
	if !b.call("computer", click) {
		t.Error("a cancelled call still counts as under way")
	}
}

func TestAStuckDialogsAdvice(t *testing.T) {
	dir, _ := fakeDesktop(t)
	const refused = `{"id":1,"result":{"content":[{"type":"text","text":"app_unresponsive, %s: Nothing was done. Retry once the app responds."}]}}` + "\n"
	for reason, want := range map[string]string{"app_running_element_action": stuckWayOut, "hung": stuckAdvice} {
		line := fmt.Sprintf(refused, reason)
		if err := os.WriteFile(filepath.Join(dir, "driver"), []byte("#!/bin/sh\nread -r _; echo '"+strings.TrimSpace(line)+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		a := newAgent(t, dir)
		a.send("computer", click)
		if got, err := a.out.ReadString('\n'); err != nil || got != strings.Replace(line, stuckAdvice, want, 1) {
			t.Errorf("%s: %s, %v", reason, got, err)
		}
	}
}

func TestLongLinesToAndFromTheDriver(t *testing.T) {
	dir, _ := fakeDesktop(t)
	if err := os.WriteFile(filepath.Join(dir, "driver"), []byte("#!/bin/sh\nexec cat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := newAgent(t, dir)
	line := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"computer","arguments":{"actions":["` + strings.Repeat("x", 8<<20) + `"]}}}` + "\n"
	go io.WriteString(a.in, line)
	if got, err := a.out.ReadString('\n'); err != nil || got != line {
		t.Errorf("got %d bytes of %d, %v", len(got), len(line), err)
	}
}
