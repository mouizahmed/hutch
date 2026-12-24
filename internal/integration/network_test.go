//go:build runtime && linux

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

// probe makes real outbound connections from inside a box: plain HTTP, HTTPS
// and a TCP port that no proxy carries.
const probe = `
http=$(curl -s -o /dev/null -w '%{http_code}' -m 8 http://example.com || true)
https=$(curl -s -o /dev/null -w '%{http_code}' -m 8 https://github.com || true)
tcp=blocked; timeout 8 bash -c 'exec 3<>/dev/tcp/github.com/22' 2>/dev/null && tcp=open
[ "$http" = 200 ] && http=200 || http=blocked
[ "$https" = 200 ] && https=200 || https=blocked
echo "http=$http github=$https tcp22=$tcp"`

const (
	reachesAll  = "http=200 github=200 tcp22=open"
	reachesNone = "http=blocked github=blocked tcp22=blocked"
)

// httpAPI turns on the lead's HTTP API and returns a call to it, made on the
// machine itself.
func httpAPI(t *testing.T) func(method, path, body string, out any) {
	t.Helper()
	var before api.Configs
	mustCall(t, api.ConfigGet, struct{}{}, &before)
	content := before.Machine.Content
	if strings.TrimSpace(content) == "" {
		content = "version = 1\n"
	}
	var written api.ConfigPutResult
	mustCall(t, api.ConfigPut, api.ConfigPutParams{Name: "machine", BaseVersion: before.Machine.Version,
		Content: "api.listen = \"127.0.0.1:7420\"\n" + content}, &written)
	if written.Conflict {
		t.Fatal("machine config conflict")
	}
	var token api.TokenCreateResult
	mustCall(t, api.TokenCreate, api.TokenCreateParams{Name: fmt.Sprintf("runtime-%d", time.Now().UnixNano()), Scopes: []string{"admin"}}, &token)
	// The next test runs on this machine: put its config back, and check.
	t.Cleanup(func() {
		// The test's own context is canceled by now.
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if err := call(ctx, api.TokenRm, api.IDParams{ID: token.Token.ID}, nil); err != nil {
			t.Errorf("revoke the test's token: %v", err)
		}
		if err := call(ctx, api.ConfigPut, api.ConfigPutParams{Name: "machine", BaseVersion: written.Doc.Version, Content: before.Machine.Content}, nil); err != nil {
			t.Errorf("restore the machine config: %v", err)
		}
		remote(t, "systemctl", "restart", "hutchd")
		for {
			var after api.Configs
			err := call(ctx, api.ConfigGet, struct{}{}, &after)
			if err == nil {
				if after.Machine.Content != before.Machine.Content {
					t.Errorf("the machine config is %q, want %q", after.Machine.Content, before.Machine.Content)
				}
				return
			}
			select {
			case <-ctx.Done():
				t.Errorf("read the restored machine config: %v", err)
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
	})
	remote(t, "systemctl", "restart", "hutchd")
	daemonReady(t)
	return func(method, path, body string, out any) {
		t.Helper()
		reply := remote(t, "curl", "-sS", "--fail-with-body", "--retry", "20", "--retry-connrefused", "--retry-delay", "1", "-X", method,
			"-H", quoteRemote("Authorization: Bearer "+token.Secret), "-H", quoteRemote("Content-Type: application/json"),
			"-d", quoteRemote(body), "http://127.0.0.1:7420"+path)
		if out != nil {
			if err := json.Unmarshal([]byte(reply), out); err != nil {
				t.Fatalf("%s %s: %v: %s", method, path, err, reply)
			}
		}
	}
}

type network struct {
	Egress  string `json:"egress"`
	Applied string `json:"applied"`
}

// reaches fails unless the box's real traffic is want and Hutch reports egress.
func reaches(t *testing.T, call func(string, string, string, any), id, when, egress, want string) {
	t.Helper()
	got := inBox(t, id, probe)
	var n network
	call("GET", "/v1/boxes/"+id+"/network", "", &n)
	t.Logf("%-28s %s/%s  %s", when+":", n.Egress, n.Applied, got)
	if got != want || n.Egress != egress || n.Applied != "live" {
		t.Errorf("%s: reported %s/%s and %q, want %s/live and %q", when, n.Egress, n.Applied, got, egress, want)
	}
}

func TestNetworkPolicy(t *testing.T) {
	disposableRuntime(t)
	call := httpAPI(t)
	id := fmt.Sprintf("network-%d", time.Now().Unix())
	cleanupRuntimeBox(t, id)
	mustCall(t, api.BoxBoot, api.BootParams{ID: id, Image: "base", VCPUs: 1, MemMiB: 1024}, nil)
	reaches(t, call, id, "open, control", "open", reachesAll)

	// Each change is made while the box sleeps.
	asleep := func(body string) {
		t.Helper()
		mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
		var n network
		call("PATCH", "/v1/boxes/"+id+"/network", body, &n)
		if n.Applied != "on_wake" {
			t.Fatalf("PATCH %s of a sleeping box: applied %q", body, n.Applied)
		}
	}
	wake := func() {
		t.Helper()
		mustCall(t, api.BoxWake, api.IDParams{ID: id}, nil)
	}

	asleep(`{"egress":"deny"}`)
	wake()
	reaches(t, call, id, "deny, after wake", "deny", reachesNone)
	asleep(`{"egress":"open"}`)
	wake()
	reaches(t, call, id, "loosened, after wake", "open", reachesAll)
	asleep(`{"egress":"allowlist","domains":["github.com"]}`)
	wake()
	reaches(t, call, id, "allowlist, after wake", "allowlist", "http=blocked github=200 tcp22=blocked")

	asleep(`{"egress":"deny"}`)
	remote(t, "hutchd", "box", "archive", id)
	wake()
	reaches(t, call, id, "deny, after cold boot", "deny", reachesNone)

	mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
	mustCall(t, api.BoxResize, api.ResizeParams{ID: id, VCPUs: 2, MemMiB: 1024}, nil)
	wake()
	reaches(t, call, id, "deny, after resize", "deny", reachesNone)

	call("PATCH", "/v1/boxes/"+id+"/network", `{"egress":"open"}`, nil)
	reaches(t, call, id, "opened while running", "open", reachesAll)

	// Every way of copying a blocked box gives a blocked one. The source stays
	// asleep while the copies are made.
	call("PATCH", "/v1/boxes/"+id+"/network", `{"egress":"deny"}`, nil)
	mustCall(t, api.BoxSleep, api.IDParams{ID: id}, nil)
	for i, c := range []struct {
		way  string
		make func(name string)
	}{
		{"POST /v1/boxes from", func(name string) {
			call("POST", "/v1/boxes", fmt.Sprintf(`{"id":%q,"from":%q}`, name, id), nil)
		}},
		{"fork", func(name string) {
			call("POST", "/v1/boxes/"+id+"/fork", fmt.Sprintf(`{"name":%q}`, name), nil)
		}},
		{"snapshot restore", func(name string) {
			call("POST", "/v1/snapshots/"+id+"@0/restore", fmt.Sprintf(`{"name":%q}`, name), nil)
		}},
		{"hutch new --from", func(name string) {
			mustCall(t, api.BoxFork, api.ForkParams{Source: id, ID: name, Credentials: []string{"*"}}, nil)
		}},
		{"hutch fork", func(name string) {
			mustCall(t, api.BoxForkNow, api.ForkParams{Source: id, ID: name}, nil)
		}},
	} {
		name := fmt.Sprintf("%s-copy-%d", id, i)
		cleanupRuntimeBox(t, name)
		c.make(name)
		reaches(t, call, name, "copy by "+c.way, "deny", reachesNone)
		mustCall(t, api.BoxRm, api.RmParams{ID: name, Force: true}, nil)
	}
}
