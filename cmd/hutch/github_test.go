//go:build linux

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/yamux"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestGitHubAccountOfABox(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	old := openCommandServer
	defer func() { openCommandServer = old }()
	var sent []string
	openCommandServer = func(context.Context) (*yamux.Session, error) {
		return testPeer(t, rpc.Mux{
			api.BoxList: func(context.Context, json.RawMessage, *rpc.Out) (any, error) {
				return []api.Box{{ID: "b1", GitHub: "alice"}}, nil
			},
			api.UserGet: func(context.Context, json.RawMessage, *rpc.Out) (any, error) { return api.UserState{}, nil },
			api.BoxBoot: rpc.Typed(func(_ context.Context, p api.BootParams, _ *rpc.Out) (any, error) {
				sent = append(sent, "boot "+p.GitHub)
				return nil, rpc.Errorf(rpc.Conflict, "enough")
			}),
			api.BoxFork: rpc.Typed(func(_ context.Context, p api.ForkParams, _ *rpc.Out) (any, error) {
				sent = append(sent, "fork "+p.GitHub)
				return nil, rpc.Errorf(rpc.Conflict, "enough")
			}),
		}, v1Stream(t, answers{"PATCH /v1/boxes/b1": func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			sent = append(sent, strings.TrimSpace(string(body)))
			var p struct{ GitHub string }
			if _ = json.Unmarshal(body, &p); p.GitHub == "none" {
				p.GitHub = ""
			}
			_ = json.NewEncoder(w).Encode(api.Box{ID: "b1", GitHub: p.GitHub})
		}})), nil
	}
	for _, tc := range []struct {
		args, out, sent string
	}{
		{"github box b1", "b1 uses the GitHub account alice\n", ""},
		{"github box b1 bob", "b1 uses the GitHub account bob\n", `{"github":"bob"}`},
		{"github box b1 none", "b1 has no GitHub account\n", `{"github":"none"}`},
		{"new --image alpine --cmd bash --github bob", "", "boot bob"},
		{"new --image alpine --cmd bash --github none", "", "boot none"},
		{"new --image alpine --cmd bash", "", "boot "},
		{"new --from b1 --cmd bash --github bob", "", "fork bob"},
	} {
		sent = nil
		out, err := runHutch(t, strings.Fields(tc.args)...)
		if tc.out != "" && (err != nil || out != tc.out) || tc.sent != "" && !slices.Equal(sent, []string{tc.sent}) || tc.sent == "" && sent != nil {
			t.Errorf("hutch %s printed %q, %v and sent %q", tc.args, out, err, sent)
		}
	}
}
