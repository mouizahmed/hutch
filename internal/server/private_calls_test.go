package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

// privateCalls says why the CLI calls a method of its own, and not a /v1 route,
// for every method served on its socket, apiMux and apiStreams alike. A new
// method fails TestEveryPrivateCallHasAReason until it's added here.
var privateCalls = map[string]string{
	api.V1:    "is /v1 itself, carried over the CLI's connection",
	api.Hello: "CLI-to-hutchd protocol handshake; /v1 is versioned by path",

	// A worker whose lead is down serves these to the CLI too (ServeCLI), and no /v1.
	api.BoxList:    "a worker serves it without its lead",
	api.BoxStatus:  "a worker serves it without its lead",
	api.BoxConsole: "a worker serves it without its lead",
	api.BoxSleep:   "a worker serves it without its lead",
	api.BoxWake:    "a worker serves it without its lead",
	api.BoxExec:    "a worker serves it without its lead, and it streams the output",

	// Streams.
	api.BoxAttach:   "a terminal's own frames; /v1 has a WebSocket for browsers",
	api.BoxPTY:      "a terminal's own frames, which a worker serves without its lead",
	api.BoxSerial:   "a console's own frames, which a worker serves without its lead",
	api.BoxDial:     "raw TCP port forward; /v1 serves ports as an HTTP proxy",
	api.BoxExecIn:   "exec with live input; the route takes input in the request body",
	api.BoxRun:      "a run may last hours, and a handover doesn't wait for it as it would for a request",
	api.Events:      "says when the caller fell behind, which the route doesn't",
	api.MachineLogs: "the log's own bytes as they come; the route frames them for browsers",

	// The route would need a new kind of behaviour.
	api.BoxBoot:       "shows the create's output and its operation, which POST /v1/boxes answers without",
	api.BoxFork:       "as box.boot, and hutch cloud sends its uncommitted work",
	api.BoxNewBatch:   "as box.boot",
	api.BoxExecDetach: "takes binary input and has no time limit; the route's is at most an hour",
	api.ServerGC:      "runs as an operation and shows its progress, which POST /v1/gc doesn't",
	api.WorkerRm:      "shows each box it moves, and takes --down",
	api.MachineLead:   "shows its progress, and a request would wait on its own handover",
	api.MCPMessage:    "POST /mcp is outside /v1, and a handover would wait for a tool that waits",
	api.APIInfo:       "GET /v1/health is public, and this says how the machine listens",
	api.UserGet:       "what hutch user sync compares with: whole files, and digests of what is sealed",

	// No route.
	api.UserPutConfig: "CLI-only: hutch user sync pushes the workstation user layer; /v1/user is read-only",
	api.CheckProvider: "CLI preflight for split box and thread creation; POST /v1/boxes validates the requested thread before creating the box",
	api.ServerInit:    "setup-only, before /v1 exists: gives a new machine its bucket and recovery passphrase",
	api.WebLogin:      "mints the console's login code; the /v1 side is POST /v1/session, which redeems it",
	api.BucketKey:     "CLI-only: rotating the bucket key requires the recovery passphrase and updates the local recovery file",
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

// The CLI goes through /v1: a method of its own is a decision, with its reason in
// privateCalls, rather than an accident. See "Every feature reaches every
// interface" in private/direction.md.
func TestEveryPrivateCallHasAReason(t *testing.T) {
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
	for m := range methods {
		if privateCalls[m] == "" {
			t.Errorf("the CLI has a call of its own, %q: use a /v1 route, or say in privateCalls why there can't be one", m)
		}
	}
	for m := range privateCalls {
		if !methods[m] {
			t.Errorf("privateCalls has %q, which apiMux and apiStreams don't serve: delete it", m)
		}
	}
}
