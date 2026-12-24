package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
	"github.com/mouizahmed/hutch/internal/pki"
)

func TestBuildBoxRefusesNonTemplateBox(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.ensureWorker("w-1", "w-1"); err != nil {
		t.Fatal(err)
	}
	environment, err := s.store.addTestEnvironment("github.com/me/demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	id := templateBoxID(environment)
	if err := s.store.putBox(api.Box{
		ID:      id,
		Worker:  "w-1",
		State:   "running",
		Created: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	// Kind == "" (regular user box), NOT api.BoxTemplate.
	if err := s.store.putMeta(id, boxMeta{environment: environment.ID, kind: ""}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	_, err = s.buildBox(context.Background(), environment, api.TemplateParams{
		Environment:  environment.ID,
		BuildTimeout: time.Minute,
	}, id, &out, io.Discard, false)
	if err == nil || !strings.Contains(err.Error(), "not a template box") {
		t.Fatalf("expected non-template box error, got %v", err)
	}
	if _, err := s.store.box(id); err != nil {
		t.Fatalf("user box %s was deleted: %v", id, err)
	}
}

func TestRecipeImageNameExcludesNonImageFiles(t *testing.T) {
	base := map[string][]byte{
		"Dockerfile":      []byte("FROM ubuntu:24.04\nRUN echo hi\n"),
		"helper.sh":       []byte("echo helper\n"),
		"on-create.sh":    []byte("echo v1\n"),
		"verify.sh":       []byte("echo v1\n"),
		"services":        []byte("svc1\n"),
		"uploads.txt":     []byte("a.txt\n"),
		"hutch.toml":      []byte("cpu = 2\n"),
		"SETUP_PROMPT.md": []byte("prompt v1\n"),
		"fingerprint.sh":  []byte("echo fp1\n"),
	}
	name1 := recipeImageName("myapp", base)

	// Mutate every excluded Hutch runtime/config file: image hash must stay identical.
	edited := map[string][]byte{
		"Dockerfile":      []byte("FROM ubuntu:24.04\nRUN echo hi\n"),
		"helper.sh":       []byte("echo helper\n"),
		"on-create.sh":    []byte("echo v2-changed\n"),
		"verify.sh":       []byte("echo v2-changed\n"),
		"services":        []byte("svc2\n"),
		"uploads.txt":     []byte("b.txt\n"),
		"hutch.toml":      []byte("cpu = 4\n"),
		"SETUP_PROMPT.md": []byte("prompt v2\n"),
		"fingerprint.sh":  []byte("echo fp2\n"),
	}
	name2 := recipeImageName("myapp", edited)
	if name1 != name2 {
		t.Fatalf("image hash changed when only excluded files changed: %q != %q", name1, name2)
	}

	// Mutating Dockerfile or an auxiliary build file MUST change the hash.
	editedDocker := map[string][]byte{
		"Dockerfile": []byte("FROM ubuntu:24.04\nRUN echo changed\n"),
		"helper.sh":  []byte("echo helper\n"),
	}
	if name3 := recipeImageName("myapp", editedDocker); name3 == name1 {
		t.Fatalf("image hash did not change when Dockerfile changed: %q", name3)
	}
	editedHelper := map[string][]byte{
		"Dockerfile": []byte("FROM ubuntu:24.04\nRUN echo hi\n"),
		"helper.sh":  []byte("echo changed\n"),
	}
	if name4 := recipeImageName("myapp", editedHelper); name4 == name1 {
		t.Fatalf("image hash did not change when helper.sh changed: %q", name4)
	}
}

func TestSecretsPutRejectsDuplicatePaths(t *testing.T) {
	s, err := New(Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	environment, err := s.store.addTestEnvironment("github.com/me/sec", "sec")
	if err != nil {
		t.Fatal(err)
	}

	dupParams, err := json.Marshal(api.Secrets{
		Environment: environment.ID,
		Files: []guestproto.File{
			{Path: ".env", Data: []byte("A=1")},
			{Path: ".env", Data: []byte("A=2")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.secretsPut(context.Background(), dupParams, nil); err == nil || !strings.Contains(err.Error(), "duplicate secret path") {
		t.Fatalf("expected duplicate path error, got %v", err)
	}

	okParams, err := json.Marshal(api.Secrets{
		Environment: environment.ID,
		Files: []guestproto.File{
			{Path: ".env", Data: []byte("A=1")},
			{Path: ".env.local", Data: []byte("B=2")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.secretsPut(context.Background(), okParams, nil); err != nil {
		t.Fatalf("unique paths failed: %v", err)
	}
	files, _, err := s.environmentSecretFiles(environment.ID)
	if err != nil || len(files) != 2 {
		t.Fatalf("environmentSecretFiles: got %d files, err=%v", len(files), err)
	}
}

func TestLinkCertCacheRenewsNearExpiryAndCAChange(t *testing.T) {
	ca1, _, err := pki.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	ca2, _, err := pki.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cache := &linkCertCache{now: func() time.Time { return now }}
	ls := &linkState{ca: ca1, address: "10.0.0.1", term: 1}

	c1, err := cache.get(ls)
	if err != nil {
		t.Fatal(err)
	}
	if c1.Leaf == nil {
		t.Fatal("expected parsed Leaf on cached cert")
	}

	// Still well before expiry: should return the same cached cert.
	c2, err := cache.get(ls)
	if err != nil {
		t.Fatal(err)
	}
	if c2 != c1 {
		t.Fatal("expected cached cert to be reused when not near expiry")
	}

	// Simulate nil Leaf and advance clock to within 29 days of NotAfter: must renew.
	notAfter := c1.Leaf.NotAfter
	c1.Leaf = nil
	now = notAfter.Add(-29 * 24 * time.Hour)
	c3, err := cache.get(ls)
	if err != nil {
		t.Fatal(err)
	}
	if c3 == c1 {
		t.Fatal("expected cert to be renewed when within 30 days of expiry")
	}

	// Changing the CA must also renew even if cert is fresh.
	now = time.Now()
	ls2 := &linkState{ca: ca2, address: "10.0.0.1", term: 1}
	c4, err := cache.get(ls2)
	if err != nil {
		t.Fatal(err)
	}
	if c4 == c3 {
		t.Fatal("expected cert to be renewed when CA changes")
	}
}

func TestGateSerializesHandover(t *testing.T) {
	var g gate
	if !g.beginHandover() {
		t.Fatal("first beginHandover should succeed")
	}
	if g.beginHandover() {
		t.Fatal("concurrent beginHandover should be rejected")
	}
	g.endHandover()
	if !g.beginHandover() {
		t.Fatal("beginHandover after endHandover should succeed")
	}
}
