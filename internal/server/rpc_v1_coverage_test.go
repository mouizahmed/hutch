package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

// rpcCoverage says where a CLI RPC method is reachable otherwise: a registered
// HTTP route, or the reason it isn't there.
type rpcCoverage struct {
	route  string // "METHOD /v1/path" as registered on the mux
	reason string // why there is no route; "gap: HUTCH-n" for one that should have it
}

func viaRoute(route string) rpcCoverage { return rpcCoverage{route: route} }
func noRoute(reason string) rpcCoverage { return rpcCoverage{reason: reason} }

// rpcV1Coverage has an entry for every method served on the CLI's socket, apiMux
// and apiStreams alike. A new method fails TestEveryRPCMethodHasAV1RouteOrReason
// until it's added here.
var rpcV1Coverage = map[string]rpcCoverage{
	api.APIInfo:            viaRoute("GET /v1/health"),
	api.ProviderList:       viaRoute("GET /v1/providers"),
	api.ProviderAdd:        viaRoute("POST /v1/providers"),
	api.ProviderRm:         viaRoute("DELETE /v1/providers/{provider}"),
	api.ProviderKeyPut:     viaRoute("PUT /v1/providers/{provider}/key"),
	api.ProviderKeyRm:      viaRoute("DELETE /v1/providers/{provider}/key"),
	api.ProviderKeyUse:     viaRoute("PUT /v1/providers/{provider}/key/active"),
	api.ProviderOAuth:      viaRoute("POST /v1/providers/{provider}/oauth"),
	api.ProviderSignInRm:   viaRoute("DELETE /v1/providers/{provider}/sign-ins"),
	api.ProviderSignInUse:  viaRoute("PUT /v1/providers/{provider}/sign-ins/active"),
	api.AgentProvider:      viaRoute("PUT /v1/agents/{agent}/provider"),
	api.AuthOAuthComplete:  viaRoute("POST /v1/auth/oauth/{id}/complete"),
	api.AuthOAuthStart:     viaRoute("POST /v1/github/oauth"),
	api.AuthUsage:          viaRoute("GET /v1/auth/usage"),
	api.MCPOAuthList:       viaRoute("GET /v1/mcp/oauth"),
	api.MCPOAuthStart:      viaRoute("POST /v1/mcp/oauth/start"),
	api.MCPOAuthComplete:   viaRoute("POST /v1/mcp/oauth/{id}/complete"),
	api.MCPOAuthLogout:     viaRoute("DELETE /v1/mcp/oauth/{name}"),
	api.MCPList:            viaRoute("GET /v1/mcp"),
	api.MCPPut:             viaRoute("PUT /v1/mcp/{name}"),
	api.MCPRm:              viaRoute("DELETE /v1/mcp/{name}"),
	api.MCPFound:           viaRoute("GET /v1/mcp/found"),
	api.MCPPromote:         viaRoute("POST /v1/mcp/found/promote"),
	api.ProfileList:        viaRoute("GET /v1/credential-profiles"),
	api.ProfileCreate:      viaRoute("POST /v1/credential-profiles"),
	api.ProfileUpdate:      viaRoute("PATCH /v1/credential-profiles/{name}"),
	api.ProfileRm:          viaRoute("DELETE /v1/credential-profiles/{name}"),
	api.ProfileDefault:     viaRoute("POST /v1/credential-profiles/{name}/default"),
	api.BoxBoot:            viaRoute("POST /v1/boxes"),
	api.ModelsList:         viaRoute("GET /v1/models"),
	api.BoxCommand:         viaRoute("GET /v1/boxes/{id}/commands/{cid}"),
	api.BoxConsole:         viaRoute("GET /v1/boxes/{id}/console"),
	api.BoxExec:            viaRoute("POST /v1/boxes/{id}/exec"),
	api.BoxExecDetach:      viaRoute("POST /v1/boxes/{id}/exec"), // with "detach": true
	api.BoxFork:            viaRoute("POST /v1/boxes/{id}/fork"),
	api.BoxForkNow:         viaRoute("POST /v1/boxes/{id}/fork"),
	api.BoxList:            viaRoute("GET /v1/boxes"),
	api.BoxPlan:            viaRoute("POST /v1/boxes"), // with "dry_run": true
	api.BoxMove:            viaRoute("POST /v1/boxes/{id}/move"),
	api.BoxProfile:         viaRoute("PUT /v1/boxes/{id}/profile"),
	api.BoxResize:          viaRoute("POST /v1/boxes/{id}/resize"),
	api.BoxRm:              viaRoute("DELETE /v1/boxes/{id}"),
	api.BoxSleep:           viaRoute("POST /v1/boxes/{id}/sleep"),
	api.BoxStatus:          viaRoute("GET /v1/boxes/{id}/status"),
	api.BoxWake:            viaRoute("POST /v1/boxes/{id}/wake"),
	api.ConfigGet:          viaRoute("GET /v1/config"),
	api.ConfigPut:          viaRoute("PUT /v1/config"),
	api.Doctor:             viaRoute("GET /v1/doctor"),
	api.DoctorTemplate:     viaRoute("POST /v1/environments/{id}/doctor"),
	api.TailnetGet:         viaRoute("GET /v1/tailnet"),
	api.TailnetUp:          viaRoute("POST /v1/tailnet"),
	api.TailnetDown:        viaRoute("DELETE /v1/tailnet"),
	api.KeysIdentity:       viaRoute("GET /v1/keys/identity"),
	api.MCPMessage:         viaRoute("POST /mcp"), // the MCP endpoint, outside /v1
	api.MachineLogs:        viaRoute("GET /v1/workers/{id}/logs"),
	api.MachineMetrics:     viaRoute("GET /v1/workers/{id}/metrics"),
	api.MachineToken:       viaRoute("POST /v1/workers/enroll"),
	api.OperationCancel:    viaRoute("POST /v1/operations/{id}/cancel"),
	api.OperationGet:       viaRoute("GET /v1/operations/{id}"),
	api.OperationList:      viaRoute("GET /v1/operations"),
	api.EnvironmentInit:    viaRoute("POST /v1/environments"),
	api.EnvironmentList:    viaRoute("GET /v1/environments"),
	api.EnvironmentRm:      viaRoute("DELETE /v1/environments/{id}"),
	api.EnvironmentProfile: viaRoute("PATCH /v1/environments/{id}"),
	api.EnvironmentGitHub:  viaRoute("PATCH /v1/environments/{id}"),
	api.GitHubList:         viaRoute("GET /v1/github/accounts"),
	api.GitHubAdd:          viaRoute("POST /v1/github/accounts"),
	api.GitHubUpdate:       viaRoute("PATCH /v1/github/accounts/{login}"),
	api.GitHubRm:           viaRoute("DELETE /v1/github/accounts/{login}"),
	api.GitHubMain:         viaRoute("POST /v1/github/accounts/{login}/main"),
	api.SecretsGet:         viaRoute("GET /v1/environments/{id}/secrets"),
	api.SecretsPut:         viaRoute("PUT /v1/environments/{id}/secrets"),
	api.TemplateBox:        viaRoute("POST /v1/environments/{id}/template-box"),
	api.TemplateBuild:      viaRoute("POST /v1/environments/{id}/template-build"),
	api.TemplateList:       viaRoute("GET /v1/environments/{id}"), // the environment's template versions
	api.TemplateRm:         viaRoute("DELETE /v1/environments/{id}/templates/{version}"),
	api.TemplateSnapshot:   viaRoute("POST /v1/environments/{id}/template-snapshot"),
	api.ThreadNew:          viaRoute("POST /v1/boxes/{id}/threads"),
	api.ThreadRename:       viaRoute("PATCH /v1/boxes/{id}/threads/{n}"),
	api.ThreadResume:       viaRoute("POST /v1/boxes/{id}/threads/{n}/resume"),
	api.ThreadRm:           viaRoute("DELETE /v1/boxes/{id}/threads/{n}"),
	api.ThreadSend:         viaRoute("POST /v1/boxes/{id}/threads/{n}/send"),
	api.TokenCreate:        viaRoute("POST /v1/tokens"),
	api.TokenList:          viaRoute("GET /v1/tokens"),
	api.TokenRm:            viaRoute("DELETE /v1/tokens/{id}"),
	api.ShareCreate:        viaRoute("POST /v1/boxes/{id}/ports/{port}/shares"),
	api.ShareList:          viaRoute("GET /v1/boxes/{id}/shares"),
	api.ShareRm:            viaRoute("DELETE /v1/boxes/{id}/shares/{share}"),
	api.WebhookAdd:         viaRoute("POST /v1/webhooks"),
	api.WebhookList:        viaRoute("GET /v1/webhooks"),
	api.WebhookRm:          viaRoute("DELETE /v1/webhooks/{id}"),
	api.WebhookTest:        viaRoute("POST /v1/webhooks/{id}/test"),
	api.UserGet:            viaRoute("GET /v1/user"),
	api.UserPutConfig:      noRoute("CLI-only: hutch user sync pushes the workstation user layer over SSH RPC; /v1/user is read-only"),
	api.WorkerDrain:        viaRoute("POST /v1/workers/{id}/drain"),
	api.SizesList:          viaRoute("GET /v1/sizes"),
	api.WorkerList:         viaRoute("GET /v1/workers"),
	api.WorkerRm:           viaRoute("DELETE /v1/workers/{id}"),

	// Streams.
	api.BoxAttach: viaRoute("GET /v1/boxes/{id}/attach"),
	api.BoxRun:    viaRoute("POST /v1/boxes/{id}/run"),
	api.BoxSerial: viaRoute("GET /v1/boxes/{id}/serial"),
	api.Events:    viaRoute("GET /v1/events"),

	api.V1:        noRoute("is /v1 itself, carried over the CLI's connection"),
	api.BoxDial:   noRoute("raw TCP port forward over SSH; /v1 serves ports as an HTTP proxy at /v1/boxes/{id}/ports/{port}"),
	api.BoxExecIn: noRoute("exec with live stdin over SSH; POST /v1/boxes/{id}/exec takes stdin in the request body"),
	api.BoxPTY:    noRoute("terminal streaming over SSH; GET /v1/boxes/{id}/attach covers a thread's terminal"),

	api.CheckProvider:      noRoute("CLI preflight for split box and thread creation; POST /v1/boxes validates the requested thread before creating the box"),
	api.Hello:              noRoute("CLI-to-hutchd protocol handshake; /v1 is versioned by path and GET /v1/health reports the version"),
	api.EnvironmentConfirm: noRoute("CLI setup-form bookkeeping: remembers which settings the user already confirmed"),
	api.ServerInit:         noRoute("setup-only, before /v1 exists: gives a new machine its bucket and recovery passphrase"),
	api.WebLogin:           noRoute("mints the console's login code over SSH; the /v1 side is POST /v1/session, which redeems it"),

	api.BucketGet:   viaRoute("GET /v1/bucket"),
	api.BucketKey:   noRoute("CLI-only: rotating the bucket key requires the recovery passphrase and updates the local recovery file"),
	api.MachineLead: viaRoute("POST /v1/workers/{id}/lead"), // live handover; --from-backup promotes a dead lead's machine over SSH, CLI-only
	api.NotifyTest:  viaRoute("POST /v1/notify/test"),
	api.ServerGC:    viaRoute("POST /v1/gc"),
}

// registeredRoutes returns every pattern registered with HandleFunc or Handle in
// this package's non-test source whose path is under /v1 or is /mcp, as written:
// "GET /v1/boxes/{id}", or "/v1/boxes/{id}/ports/{port}" for any method. It walks
// the source the way TestOpenAPIDocumentsEveryV1Route does.
func registeredRoutes(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	pattern := regexp.MustCompile(`^(?:[A-Z]+ )?/(?:v1|mcp)(?:/\S*)?$`)
	fset := token.NewFileSet()
	routes := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if pat, _ := strconv.Unquote(lit.Value); pattern.MatchString(pat) {
				routes[pat] = true
			}
			return true
		})
	}
	if len(routes) < 100 {
		t.Fatalf("found only %d routes in the source; the walk is broken", len(routes))
	}
	return routes
}

// Every method the CLI can call must be reachable over /v1 (or /mcp), or say in
// rpcV1Coverage why not, so a new CLI-only feature is a decision rather than an
// accident. See "Every feature reaches every interface" in private/direction.md.
func TestEveryRPCMethodHasAV1RouteOrReason(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	methods := map[string]bool{}
	for m := range s.apiMux() {
		methods[m] = true
	}
	for m := range s.apiStreams() {
		methods[m] = true
	}
	routes := registeredRoutes(t)

	for _, m := range slices.Sorted(maps.Keys(methods)) {
		if _, ok := rpcV1Coverage[m]; !ok {
			t.Errorf("RPC method %q has no entry in rpcV1Coverage: map it to its /v1 route with viaRoute, or give noRoute a reason (\"gap: HUTCH-n\" if it should have a route)", m)
		}
	}
	for _, m := range slices.Sorted(maps.Keys(rpcV1Coverage)) {
		c := rpcV1Coverage[m]
		switch {
		case !methods[m]:
			t.Errorf("rpcV1Coverage has an entry for %q, which apiMux and apiStreams no longer serve: delete the entry", m)
		case (c.route == "") == (c.reason == ""):
			t.Errorf("rpcV1Coverage entry for %q must have exactly one of a route or a reason", m)
		case c.route != "" && !routes[c.route]:
			t.Errorf("rpcV1Coverage maps %q to %q, which no handler registers: fix the route in the entry, or use noRoute with a reason", m, c.route)
		}
	}
}
