package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/bucket"
	"github.com/mouizahmed/hutch/internal/durable"
)

func TestHTTPGCMatchesCLI(t *testing.T) {
	for _, mode := range []string{"http", "cli"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s, b := bucketServer(t)
			if _, _, err := s.store.putConfig("machine", 0, "version = 1\ngc.grace = '1h'\nretention.box_checkpoints = 1\n"); err != nil {
				t.Fatal(err)
			}
			st := &durable.Store{Bucket: b}
			prefix := s.environmentPrefix("p")
			key := s.master.EnvironmentKey("p")
			put := func(gen int, age time.Duration) (string, string) {
				t.Helper()
				data := fmt.Appendf(nil, "disk generation %d", gen)
				b.Now = func() time.Time { return time.Now().Add(-age) }
				defer func() { b.Now = nil }()
				f, _, err := st.PutFile(ctx, key, bytes.NewReader(data), int64(len(data)), nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				name := durable.ManifestName(prefix+"/boxes/b-web", "1.2", gen)
				if err := st.PutManifest(ctx, key, name, &durable.Manifest{Files: map[string]*durable.File{"rootfs.ext4": f}}); err != nil {
					t.Fatal(err)
				}
				return name, durable.ChunkKey(f.Chunks[0])
			}
			record := prefix + "/id"
			if err := st.PutObject(ctx, s.master.ServerKey(), record, []byte("p")); err != nil {
				t.Fatal(err)
			}
			old, orphan := put(1, 2*time.Hour)
			recent, protected := put(2, 30*time.Minute)
			latest, referenced := put(3, 2*time.Hour)

			list := func() map[string]bucket.Object {
				t.Helper()
				objects, err := b.List(ctx, "")
				if err != nil {
					t.Fatal(err)
				}
				byKey := make(map[string]bucket.Object, len(objects))
				for _, obj := range objects {
					byKey[obj.Key] = obj
				}
				return byKey
			}
			before := list()
			want := api.GCResult{
				Manifests: 1, Chunks: 3, Pruned: 2, Deleted: 1,
				PrunedBytes: before[old].Size + before[recent].Size,
				Bytes:       before[orphan].Size,
			}
			var result api.GCResult
			if mode == "http" {
				token, err := s.createToken(api.TokenCreateParams{Name: "gc", Scopes: []string{"admin"}})
				if err != nil {
					t.Fatal(err)
				}
				ts := httptest.NewServer(s.HTTPHandler())
				defer ts.Close()
				request := func(body any, status int) api.GCResult {
					t.Helper()
					resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/gc", token.Secret, body)
					defer resp.Body.Close()
					if resp.StatusCode != status {
						t.Fatalf("POST /v1/gc %v returned %d, want %d", body, resp.StatusCode, status)
					}
					var r api.GCResult
					if status == http.StatusOK {
						if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
							t.Fatal(err)
						}
					}
					return r
				}
				request(map[string]any{}, http.StatusBadRequest)
				request(map[string]any{"dry_run": nil}, http.StatusBadRequest)
				if preview := request(map[string]bool{"dry_run": true}, http.StatusOK); preview != want {
					t.Fatalf("preview = %+v, want %+v", preview, want)
				}
				if after := list(); !reflect.DeepEqual(before, after) {
					t.Fatalf("preview changed the bucket: before %v, after %v", before, after)
				}
				result = request(map[string]bool{"dry_run": false}, http.StatusOK)
				if next := request(map[string]bool{"dry_run": true}, http.StatusOK); next.Pruned != 0 || next.Deleted != 0 {
					t.Fatalf("second preview found eligible objects: %+v", next)
				}
			} else {
				r, err := s.serverGC(ctx, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				result = r.(api.GCResult)
			}
			if result != want {
				t.Fatalf("result = %+v, want %+v", result, want)
			}
			after := list()
			for _, key := range []string{old, recent, orphan} {
				if _, ok := after[key]; ok {
					t.Errorf("GC kept %q", key)
				}
			}
			for _, key := range []string{record, latest, referenced, protected} {
				if obj, ok := after[key]; !ok || obj != before[key] {
					t.Errorf("GC changed or removed %q", key)
				}
			}
			if len(after) != len(before)-3 {
				t.Errorf("bucket has %d objects, want %d", len(after), len(before)-3)
			}
		})
	}
}

func TestHTTPGCRefusesRestrictedTokens(t *testing.T) {
	s, ts := setupEnvironmentTokenTestServer(t)
	for _, p := range []api.TokenCreateParams{
		{Name: "non-admin", Scopes: []string{"boxes:write"}},
		{Name: "environment-admin", Scopes: []string{"admin"}, Environment: "github.com/acme/alpha"},
	} {
		t.Run(p.Name, func(t *testing.T) {
			token, err := s.createToken(p)
			if err != nil {
				t.Fatal(err)
			}
			for _, dryRun := range []bool{true, false} {
				resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/gc", token.Secret, map[string]bool{"dry_run": dryRun})
				resp.Body.Close()
				if resp.StatusCode != http.StatusForbidden {
					t.Errorf("dry_run=%t returned %d, want 403", dryRun, resp.StatusCode)
				}
			}
		})
	}
}
