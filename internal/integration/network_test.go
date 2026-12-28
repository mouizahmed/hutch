//go:build runtime && linux

package integration

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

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

func httpAPI(t *testing.T) func(method, path, body string, out any) {
	t.Helper()
	secret := listenAPI(t)
	return func(method, path, body string, out any) {
		t.Helper()
		reply := remote(t, "curl", "-sS", "--fail-with-body", "--retry", "20", "--retry-connrefused", "--retry-delay", "1", "-X", method,
			"-H", quoteRemote("Authorization: Bearer "+secret), "-H", quoteRemote("Content-Type: application/json"),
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
	mustV1(t, "POST", "/v1/boxes/"+id+"/resize", map[string]int{"vcpus": 2, "mem_mib": 1024}, nil)
	wake()
	reaches(t, call, id, "deny, after resize", "deny", reachesNone)

	call("PATCH", "/v1/boxes/"+id+"/network", `{"egress":"open"}`, nil)
	reaches(t, call, id, "opened while running", "open", reachesAll)

	// Connections open when the policy tightens are cut with the rest.
	inBox(t, id, `cat >/tmp/held.sh <<'EOF'
if [ $1 = direct ]; then exec 3<>/dev/tcp/example.com/80
else exec 3<>/dev/tcp/169.254.0.21/3128; printf 'CONNECT example.com:80 HTTP/1.1\r\nHost: example.com:80\r\n\r\n' >&3; while read -r l <&3 && [ ${#l} -gt 1 ]; do :; done; fi
req() { printf 'HEAD / HTTP/1.1\r\nHost: example.com\r\n\r\n' >&3; }
req; while read -t 8 -r l <&3 && [ ${#l} -gt 1 ]; do echo "$l"; done >/tmp/held-$1
touch /tmp/ready-$1; while [ ! -e /tmp/go ]; do sleep 1; done
req; timeout 8 head -n1 <&3 >/tmp/after-$1
EOF
for how in direct proxy; do nohup bash /tmp/held.sh $how >/dev/null 2>&1 & done
timeout 30 sh -c 'until [ -e /tmp/ready-direct ] && [ -e /tmp/ready-proxy ]; do sleep 1; done'`)
	call("PATCH", "/v1/boxes/"+id+"/network", `{"egress":"deny"}`, nil)
	held := inBox(t, id, `touch /tmp/go; sleep 10; for how in direct proxy; do echo "$how before=$(grep -c 200 /tmp/held-$how) after=$(grep -c HTTP /tmp/after-$how)"; done`)
	if want := "direct before=1 after=0\nproxy before=1 after=0"; strings.TrimSpace(held) != want {
		t.Errorf("connections held open across deny: %q, want %q", held, want)
	}
	call("PATCH", "/v1/boxes/"+id+"/network", `{"egress":"open"}`, nil)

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
		{"hutch new --from", func(name string) {
			mustCall(t, api.BoxFork, api.ForkParams{Source: id, ID: name, Credentials: []string{"*"}}, nil)
		}},
		{"hutch fork", func(name string) {
			mustCall(t, api.BoxFork, api.ForkParams{Source: id, ID: name}, nil)
		}},
	} {
		name := fmt.Sprintf("%s-copy-%d", id, i)
		cleanupRuntimeBox(t, name)
		c.make(name)
		reaches(t, call, name, "copy by "+c.way, "deny", reachesNone)
		mustV1(t, "DELETE", "/v1/boxes/"+name+"?force=true", nil, nil)
	}
}

// outsideService tries an outside host for as long as the box lives, directly
// and through the keys proxy, and logs each time it answers. beat shows it
// runs. A refusal is an HTTP error, so curl must fail on those (-f).
const outsideService = `while :; do for u in http://example.com https://example.com; do curl -sf -o /dev/null -m 3 "$u" && echo "$u" >> /var/tmp/reached; done; curl -sf -o /dev/null -m 3 -x http://169.254.0.21:3128 https://example.com && echo proxy >> /var/tmp/reached; echo >> /var/tmp/beat; sleep 0.1; done`

// behindOrigin is a verify.sh that leaves a template's checkout knowing nothing
// newer than suiteOldCommit, so a box reaches suiteHead only by fetching it.
const behindOrigin = `set -e
cd /workspace
git checkout -q --detach ` + suiteOldCommit + `
git remote set-head origin -d
git for-each-ref --format='delete %(refname)' refs/heads refs/remotes refs/tags | git update-ref --stdin
git update-ref refs/remotes/origin/master ` + suiteOldCommit + `
git remote set-head origin master
rm -f .git/FETCH_HEAD .git/ORIG_HEAD
git reflog expire --expire=now --all
git gc -q --prune=now
! git cat-file -e ` + suiteHead + ` 2>/dev/null
`

// A box of a limited environment with a repository is made on origin's newest
// commit, and nothing already running in its template reaches outside at any
// moment of its setup. An open environment shows the probe sees what answers.
func TestSetupNeverOpens(t *testing.T) {
	s := newSuite(t)
	setConfig(t, "user", `agents = ["claude"]`)
	for name, network := range map[string]string{
		"open":      "",
		"deny":      "[network]\negress = \"deny\"\n",
		"allowlist": "[network]\negress = \"allowlist\"\ndomains = [\"registry.npmjs.org\"]\n",
	} {
		t.Run(name, func(t *testing.T) {
			defer s.under(t)()
			e := s.environment("never-"+name, map[string]string{
				"hutch.toml": "[size]\ncpu = 1\nmemory = \"1G\"\n" + network,
				"services":   outsideService + "\n",
				"verify.sh":  behindOrigin,
			})
			e.mustPublish("")
			all := s.boxWays(e)
			for _, way := range slices.Sorted(maps.Keys(all)) {
				if !strings.HasPrefix(way, "template/") {
					continue
				}
				box := "never-" + name + "-" + strings.ReplaceAll(way, "/", "-") + "-" + s.nonce
				cleanupBox(t, box)
				if err := all[way](box); err != nil {
					t.Errorf("%s: %v", way, err)
					continue
				}
				// The loop has been round since the box was made.
				got, err := sh(box, `n=$(wc -l < /var/tmp/beat); sleep 5; [ "$(wc -l < /var/tmp/beat)" -gt "$n" ] && echo beating
echo "head=$(git -C /workspace rev-parse HEAD)"
echo "reached=$(cat /var/tmp/reached 2>/dev/null | wc -l)"`)
				if err != nil {
					t.Errorf("%s: %v", way, err)
					continue
				}
				t.Logf("%s: %s", way, strings.ReplaceAll(got, "\n", " "))
				if !strings.Contains(got, "beating") || !strings.Contains(got, "head="+suiteHead) {
					t.Errorf("%s: want the service running and HEAD %s:\n%s", way, suiteHead, got)
				}
				if silent := strings.HasSuffix(got, "reached=0"); silent == (name == "open") {
					out, _ := sh(box, `sort /var/tmp/reached 2>/dev/null | uniq -c`)
					t.Errorf("%s in %s: the service logged:\n%s", way, name, out)
				}
				removeBox(t, box)
			}
		})
	}
}
