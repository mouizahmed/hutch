package server

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Claude Code's bell comes from hooks only in a box whose hutch-guest gives
// its terminal to dev (protocol 5), the only place they can ring it. A box
// still on an older guest (its template's) keeps Claude Code's own idle bell,
// so its turns still ring: never neither, never both.
func TestClaudeBellSeedsFollowTheGuest(t *testing.T) {
	s := newTestServer(t)
	var (
		mu    sync.Mutex
		wrote = map[string][]string{}
	)
	guests := map[string]int{"old-guest": 4, "new-guest": 5}
	ok := func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return rpc.ExitCode(0), nil }
	serveWorkerWithStreams(t, s, "w1", api.Worker{ID: "w1", Name: "m1", CPUs: 32, MemMiB: 65536}, rpc.Mux{
		api.BoxBoot: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.BootParams
			_ = json.Unmarshal(raw, &p)
			return api.Box{ID: p.ID, State: "running", Image: p.Image, VCPUs: p.VCPUs, MemMiB: p.MemMiB, Created: time.Now().UTC()}, nil
		},
		api.BoxGuestVersion: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.IDParams
			_ = json.Unmarshal(raw, &p)
			return guests[p.ID], nil
		},
		api.BoxExec: ok,
		api.BoxFiles: func(_ context.Context, raw json.RawMessage, _ *rpc.Out) (any, error) {
			var p api.FilesParams
			_ = json.Unmarshal(raw, &p)
			mu.Lock()
			defer mu.Unlock()
			for _, f := range p.Files.Files {
				wrote[p.ID] = append(wrote[p.ID], f.Path+"="+string(f.Data))
			}
			return nil, nil
		},
	}, nil)
	for id := range guests {
		raw, _ := json.Marshal(api.BootParams{ID: id, Image: "base"})
		if _, err := s.boxBoot(t.Context(), raw, nil); err != nil {
			t.Fatalf("boot %s: %v", id, err)
		}
	}
	seeded := func(id, path, want string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, f := range wrote[id] {
			if strings.HasPrefix(f, path+"=") && strings.Contains(f, want) {
				return true
			}
		}
		return false
	}
	const managed = "/etc/claude-code/managed-settings.json"
	for _, c := range []struct {
		box, path, want string
		has             bool
	}{
		{"old-guest", "~/.claude.json", `"preferredNotifChannel":"terminal_bell"`, true},
		{"old-guest", "~/.claude.json", `"messageIdleNotifThresholdMs":1000`, true},
		{"old-guest", "~/.claude.json", "notifications_disabled", false},
		{"old-guest", managed, "Stop", false},
		{"new-guest", "~/.claude.json", `"preferredNotifChannel":"notifications_disabled"`, true},
		{"new-guest", "~/.claude.json", "terminal_bell", false},
		{"new-guest", managed, "Stop", true},
		{"new-guest", managed, "permission_prompt", true},
		// Both get the first-run seed.
		{"old-guest", "~/.claude.json", `"hasCompletedOnboarding":true`, true},
		{"new-guest", "~/.claude.json", `"hasCompletedOnboarding":true`, true},
	} {
		if got := seeded(c.box, c.path, c.want); got != c.has {
			t.Errorf("%s: %s with %s = %v, want %v", c.box, c.path, c.want, got, c.has)
		}
	}
}
