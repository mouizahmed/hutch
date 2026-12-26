package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

type webhookHit struct {
	event, signature string
	body             []byte
}

// webhookReceiver records what it's sent and answers with status(n), n
// counting from 1.
func webhookReceiver(t *testing.T, status func(n int) int) (*httptest.Server, func() []webhookHit) {
	var mu sync.Mutex
	var hits []webhookHit
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		hits = append(hits, webhookHit{r.Header.Get("Hutch-Event"), r.Header.Get("Hutch-Signature"), body})
		n := len(hits)
		mu.Unlock()
		w.WriteHeader(status(n))
	}))
	t.Cleanup(ts.Close)
	return ts, func() []webhookHit {
		mu.Lock()
		defer mu.Unlock()
		return append([]webhookHit(nil), hits...)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startWebhooks runs the dispatcher and waits until it follows the hub.
func startWebhooks(t *testing.T, s *Server) {
	go s.webhookLoop(t.Context())
	waitFor(t, "the dispatcher to subscribe", func() bool {
		s.events.mu.Lock()
		defer s.events.mu.Unlock()
		return len(s.events.subs) > 0
	})
}

// checkSignature verifies a delivery as the docs' snippet does.
func checkSignature(t *testing.T, secret string, h webhookHit) {
	t.Helper()
	var ts, sig string
	for part := range strings.SplitSeq(h.signature, ",") {
		k, v, _ := strings.Cut(part, "=")
		switch k {
		case "t":
			ts = v
		case "v1":
			sig = v
		}
	}
	if ts == "" || sig == "" || sig != webhookSignature(secret, ts, h.body) {
		t.Fatalf("bad signature %q for %s", h.signature, h.body)
	}
}

// Each endpoint gets the events it asked for, signed with its secret, as the
// JSON hutch events --json prints; the state before it was added isn't sent.
func TestWebhookDeliveriesSignedAndFiltered(t *testing.T) {
	s := newTestServer(t)
	if err := s.store.ensureWorker("w1", "host1"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.putBox(api.Box{ID: "old", Worker: "w1", State: api.BoxRunning, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	all, allHits := webhookReceiver(t, func(int) int { return http.StatusOK })
	removed, removedHits := webhookReceiver(t, func(int) int { return http.StatusNoContent })
	a, err := s.addWebhook(api.WebhookAddParams{URL: all.URL, Events: []string{"created", "removed", "asleep", "attention"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(a.Secret, "whsec_") {
		t.Fatalf("made-up secret: %q", a.Secret)
	}
	b, err := s.addWebhook(api.WebhookAddParams{URL: removed.URL, Events: []string{"finished", "removed"}, Secret: "mine"})
	if err != nil || b.Secret != "mine" {
		t.Fatalf("given secret: %+v %v", b, err)
	}
	if _, err := s.addWebhook(api.WebhookAddParams{URL: all.URL, Events: []string{"exploded"}}); err == nil {
		t.Fatal("unknown event accepted")
	}
	if _, err := s.addWebhook(api.WebhookAddParams{URL: "ftp://x"}); err == nil {
		t.Fatal("non-HTTP URL accepted")
	}
	startWebhooks(t, s)

	if err := s.store.putBox(api.Box{ID: "new", Worker: "w1", State: api.BoxRunning, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "created", func() bool { return len(allHits()) == 1 })
	if err := s.store.putBox(api.Box{ID: "new", Worker: "w1", State: api.BoxAsleep, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "asleep", func() bool { return len(allHits()) == 2 })
	s.events.send(api.Event{Type: api.EventAlert, Thread: &api.Thread{Box: "new", N: 1, Agent: "claude", State: api.ThreadWaiting}})
	s.events.send(api.Event{Type: api.EventFinished, Thread: &api.Thread{Box: "new", N: 1, Agent: "claude"}, Finished: &api.Finished{Verify: api.VerifyNone}})
	waitFor(t, "attention and finished", func() bool { return len(allHits()) == 3 && len(removedHits()) == 1 })
	if err := s.store.deleteBox("new", "test"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "removed", func() bool { return len(allHits()) == 4 && len(removedHits()) == 2 })
	time.Sleep(100 * time.Millisecond) // nothing else arrives: finished not to all, nor old's state

	got := allHits()
	if len(got) != 4 {
		t.Fatalf("all: %d deliveries", len(got))
	}
	for i, want := range []struct{ event, typ, state string }{
		{"created", "box", "running"}, {"asleep", "box", "asleep"}, {"attention", "attention", ""}, {"removed", "removed", ""},
	} {
		h := got[i]
		checkSignature(t, a.Secret, h)
		var se api.StableEvent
		if err := json.Unmarshal(h.body, &se); err != nil {
			t.Fatal(err)
		}
		if h.event != want.event || se.V != 1 || se.Type != want.typ || se.Box != "new" || se.State != want.state {
			t.Fatalf("delivery %d: %s %s, want %+v", i, h.event, h.body, want)
		}
	}
	rh := removedHits()
	for i, want := range []string{"finished", "removed"} {
		checkSignature(t, "mine", rh[i])
		if rh[i].event != want {
			t.Fatalf("finished and removed endpoint got %q, want %q", rh[i].event, want)
		}
	}

	hooks, err := s.webhookList(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hooks.([]api.Webhook) {
		if h.LastAt == nil || h.LastError != "" || h.LastStatus/100 != 2 {
			t.Fatalf("last delivery not recorded: %+v", h)
		}
	}
}

// An event that comes as another webhook is added or removed still goes out.
func TestWebhookChangesLoseNoEvent(t *testing.T) {
	s := newTestServer(t)
	hook, hits := webhookReceiver(t, func(int) int { return http.StatusOK })
	if _, err := s.addWebhook(api.WebhookAddParams{URL: hook.URL}); err != nil {
		t.Fatal(err)
	}
	startWebhooks(t, s)
	const events = 50
	for range events {
		s.webhooksAltered()
		s.events.send(api.Event{Type: api.EventAlert, Thread: &api.Thread{Box: "b", N: 1, Agent: "claude", State: api.ThreadExited}})
	}
	waitFor(t, "every event", func() bool { return len(hits()) >= events })
}

// A failing endpoint is tried again until it takes the delivery; one that
// never does is given up on, with the failure recorded.
func TestWebhookRetries(t *testing.T) {
	s := newTestServer(t)
	s.webhookBackoff = 5 * time.Millisecond
	flaky, flakyHits := webhookReceiver(t, func(n int) int {
		if n < 3 {
			return http.StatusInternalServerError
		}
		return http.StatusOK
	})
	dead, deadHits := webhookReceiver(t, func(int) int { return http.StatusBadGateway })
	f, err := s.addWebhook(api.WebhookAddParams{URL: flaky.URL})
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.addWebhook(api.WebhookAddParams{URL: dead.URL, Events: []string{"attention"}})
	if err != nil {
		t.Fatal(err)
	}
	startWebhooks(t, s)
	s.events.send(api.Event{Type: api.EventAlert, Thread: &api.Thread{Box: "b", N: 1, Agent: "claude", State: api.ThreadExited}})

	last := func(id string) api.Webhook {
		hooks, _ := s.webhookList(t.Context(), nil, nil)
		for _, h := range hooks.([]api.Webhook) {
			if h.ID == id {
				return h
			}
		}
		t.Fatalf("no webhook %s", id)
		return api.Webhook{}
	}
	waitFor(t, "the flaky endpoint to take it", func() bool { return last(f.Webhook.ID).LastStatus == http.StatusOK })
	if hits := flakyHits(); len(hits) != 3 || string(hits[0].body) != string(hits[2].body) {
		t.Fatalf("flaky: %+v", hits)
	} else {
		checkSignature(t, f.Secret, hits[2])
	}
	waitFor(t, "the dead endpoint to be given up on", func() bool {
		return strings.Contains(last(d.Webhook.ID).LastError, "gave up after 5 attempts")
	})
	if h := last(d.Webhook.ID); h.LastStatus != http.StatusBadGateway || len(deadHits()) != 5 {
		t.Fatalf("dead: %+v, %d hits", h, len(deadHits()))
	}
}

// Only an admin token for every box manages webhooks; the secret is shown
// when added and never listed; test sends one delivery and records it.
func TestHTTPWebhooksAdminOnly(t *testing.T) {
	s := newTestServer(t)
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	recv, hits := webhookReceiver(t, func(int) int { return http.StatusOK })
	admin, err := s.createToken(api.TokenCreateParams{Name: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := s.createToken(api.TokenCreateParams{Name: "events", Scopes: []string{"events", "boxes:read", "boxes:write"}})
	if err != nil {
		t.Fatal(err)
	}
	boxAdmin, err := s.createToken(api.TokenCreateParams{Name: "box admin", Boxes: []string{"alpha"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{"", reader.Secret, boxAdmin.Secret} {
		for _, c := range []struct{ method, path string }{
			{http.MethodGet, "/v1/webhooks"}, {http.MethodPost, "/v1/webhooks"}, {http.MethodDelete, "/v1/webhooks/x"}, {http.MethodPost, "/v1/webhooks/x/test"},
		} {
			resp := doHTTPJSON(t, c.method, ts.URL+c.path, tok, api.WebhookAddParams{URL: recv.URL})
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s %s with %q: %d", c.method, c.path, tok, resp.StatusCode)
			}
		}
	}

	resp := doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/webhooks", admin.Secret, api.WebhookAddParams{URL: recv.URL, Events: []string{"finished"}})
	var added api.WebhookAddResult
	if err := json.NewDecoder(resp.Body).Decode(&added); err != nil || resp.StatusCode != http.StatusCreated || added.Secret == "" {
		t.Fatalf("add: %d %+v %v", resp.StatusCode, added, err)
	}
	resp.Body.Close()

	resp = doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/webhooks/"+added.Webhook.ID+"/test", admin.Secret, nil)
	var tested api.Webhook
	if err := json.NewDecoder(resp.Body).Decode(&tested); err != nil || resp.StatusCode != http.StatusOK || tested.LastStatus != http.StatusOK || tested.LastError != "" {
		t.Fatalf("test: %d %+v %v", resp.StatusCode, tested, err)
	}
	resp.Body.Close()
	if h := hits(); len(h) != 1 || h[0].event != "test" {
		t.Fatalf("test delivery: %+v", h)
	} else {
		checkSignature(t, added.Secret, h[0])
	}

	resp = doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/webhooks", admin.Secret, nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), added.Secret) || !strings.Contains(string(body), `"last_status":200`) {
		t.Fatalf("list: %d %s", resp.StatusCode, body)
	}

	resp = doHTTPJSON(t, http.MethodDelete, ts.URL+"/v1/webhooks/"+added.Webhook.ID, admin.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	resp = doHTTPJSON(t, http.MethodDelete, ts.URL+"/v1/webhooks/"+added.Webhook.ID, admin.Secret, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete again: %d", resp.StatusCode)
	}
}
