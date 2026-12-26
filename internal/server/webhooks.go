package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Webhooks send the stable events of hutch events --json to URLs, each signed
// with its endpoint's secret: the header Hutch-Signature is
// "t=<unix time>,v1=<hex HMAC-SHA256 of the time, a dot and the body>".
// Deliveries are retried in memory, so a restart drops the ones still waiting.

// webhookAttempts is how many times a delivery is tried; webhookBackoff, the
// wait before the second try, tripled for each one after, to webhookMaxWait:
// about seven minutes in all.
const (
	webhookAttempts = 5
	webhookBackoff  = 10 * time.Second
	webhookMaxWait  = 5 * time.Minute
)

var webhookClient = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// webhook is an endpoint with its secret, as the dispatcher holds it.
type webhook struct {
	api.Webhook
	secret string
}

func (h webhook) wants(event string) bool {
	return len(h.Events) == 0 || slices.Contains(h.Events, event)
}

func (s *Server) webhookAdd(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.WebhookAddParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.addWebhook(p)
}

func (s *Server) addWebhook(p api.WebhookAddParams) (api.WebhookAddResult, error) {
	u, err := url.Parse(strings.TrimSpace(p.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return api.WebhookAddResult{}, rpc.Errorf(rpc.Invalid, "webhook url must be an http or https URL, got %q", p.URL)
	}
	events := []string{}
	for _, e := range p.Events {
		e = strings.TrimSpace(e)
		if !slices.Contains(api.WebhookEvents, e) {
			return api.WebhookAddResult{}, rpc.Errorf(rpc.Invalid, "unknown webhook event %q (valid: %s)", e, strings.Join(api.WebhookEvents, ", "))
		}
		if !slices.Contains(events, e) {
			events = append(events, e)
		}
	}
	secret := p.Secret
	if secret == "" {
		secret = "whsec_" + randomHex(24)
	}
	h := api.Webhook{ID: "wh_" + randomHex(6), URL: u.String(), Events: events, Created: time.Now().UTC().Truncate(time.Second)}
	ev, _ := json.Marshal(events)
	if _, err := s.store.execOnDisk(`INSERT INTO webhooks (id, url, events, secret, created) VALUES (?, ?, ?, ?, ?)`,
		h.ID, h.URL, string(ev), s.store.userKey.Seal("webhook/"+h.ID, []byte(secret)), h.Created); err != nil {
		return api.WebhookAddResult{}, err
	}
	s.webhooksAltered()
	return api.WebhookAddResult{Webhook: h, Secret: secret}, nil
}

func (s *Server) webhookList(context.Context, json.RawMessage, *rpc.Out) (any, error) {
	hooks, err := s.store.webhooks()
	if err != nil {
		return nil, err
	}
	out := make([]api.Webhook, len(hooks))
	for i, h := range hooks {
		out[i] = h.Webhook
	}
	return out, nil
}

func (s *Server) webhookRm(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.IDParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return nil, s.removeWebhook(p.ID)
}

func (s *Server) removeWebhook(id string) error {
	res, err := s.store.execOnDisk(`DELETE FROM webhooks WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return rpc.Errorf(rpc.NotFound, "no webhook %q", id)
	}
	s.webhooksAltered()
	return nil
}

func (s *Server) webhookTest(ctx context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.IDParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.testWebhook(ctx, p.ID)
}

// testWebhook sends the endpoint one test event now, once, and returns it
// with how that went.
func (s *Server) testWebhook(ctx context.Context, id string) (api.Webhook, error) {
	hooks, err := s.store.webhooks()
	if err != nil {
		return api.Webhook{}, err
	}
	i := slices.IndexFunc(hooks, func(h webhook) bool { return h.ID == id })
	if i < 0 {
		return api.Webhook{}, rpc.Errorf(rpc.NotFound, "no webhook %q", id)
	}
	h := hooks[i]
	body, _ := json.Marshal(api.StableEvent{V: 1, Type: "test", Time: time.Now().UTC().Format(time.RFC3339)})
	status, err := postWebhook(ctx, h, "test", "whd_"+randomHex(8), body)
	h.Webhook = s.store.webhookTried(h.Webhook, status, err)
	return h.Webhook, nil
}

func (s *Server) webhooksAltered() {
	select {
	case s.webhooksChanged <- struct{}{}:
	default:
	}
}

// webhookLoop follows the events hub while any webhook exists, as /v1/events
// does, and sends each endpoint the events it asked for.
func (s *Server) webhookLoop(ctx context.Context) {
	var tr api.EventTranslator
	states := map[string]string{} // box -> state, as its stable events said
	synced := false
	for {
		hooks, err := s.store.webhooks()
		if err != nil {
			log.Printf("webhooks: %v", err)
		}
		if len(hooks) == 0 {
			// The next endpoint starts from the state as it is then.
			tr, states, synced = api.EventTranslator{}, map[string]string{}, false
			select {
			case <-s.webhooksChanged:
				continue
			case <-ctx.Done():
				return
			}
		}
		if s.events.isDirty() {
			_ = s.refreshEvents()
		}
		ch, start := s.events.subscribe()
		if s.events.isDirty() {
			s.changed()
		}
		handle := func(e api.Event) {
			for _, se := range tr.Translate(e, time.Now()) {
				event := webhookEvent(se, states)
				if se.Type == "synced" {
					synced = true
				}
				if !synced || event == "" {
					continue
				}
				body, _ := json.Marshal(se)
				delivery := "whd_" + randomHex(8)
				for _, h := range hooks {
					if h.wants(event) {
						go s.deliverWebhook(ctx, h, event, delivery, body)
					}
				}
			}
		}
		for _, e := range start {
			handle(e)
		}
	follow:
		for {
			select {
			case e, ok := <-ch:
				if !ok {
					break follow // fell behind: a new subscription starts from the state
				}
				handle(e)
			case <-s.webhooksChanged:
				now, err := s.store.webhooks()
				if err != nil {
					log.Printf("webhooks: %v", err)
					continue
				}
				if hooks = now; len(hooks) == 0 {
					s.events.unsubscribe(ch)
					break follow
				}
			case <-ctx.Done():
				s.events.unsubscribe(ch)
				return
			}
		}
	}
}

// webhookEvent is the webhook event a stable event is, if any, given each
// box's state before it; it keeps states up to date.
func webhookEvent(se api.StableEvent, states map[string]string) string {
	switch se.Type {
	case "box":
		prev, had := states[se.Box]
		states[se.Box] = se.State
		switch {
		case se.State == string(api.BoxFailed) || se.State == string(api.BoxCrashed):
			return "failed"
		case !had:
			return "created"
		case se.State == string(api.BoxAsleep):
			return "asleep"
		case se.State == string(api.BoxRunning) && prev == string(api.BoxAsleep):
			return "awake"
		}
	case "removed":
		if se.N == 0 {
			delete(states, se.Box)
			return "removed"
		}
	case "attention", "finished":
		return se.Type
	}
	return ""
}

// deliverWebhook posts body until the endpoint takes it or the attempts run
// out, recording each attempt; it stops if the endpoint is removed.
func (s *Server) deliverWebhook(ctx context.Context, h webhook, event, delivery string, body []byte) {
	wait := cmp.Or(s.webhookBackoff, webhookBackoff)
	for attempt := 1; ; attempt++ {
		status, err := postWebhook(ctx, h, event, delivery, body)
		if err != nil && attempt == webhookAttempts {
			err = fmt.Errorf("%w (gave up after %d attempts)", err, attempt)
		}
		if !s.store.webhookTriedID(h.ID, status, err) || err == nil || attempt == webhookAttempts {
			return
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
		wait = min(wait*3, webhookMaxWait)
	}
}

// postWebhook sends one signed delivery: the HTTP status, and an error unless
// the endpoint answered 2xx.
func postWebhook(ctx context.Context, h webhook, event, delivery string, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	t := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Hutch-Webhook")
	req.Header.Set("Hutch-Event", event)
	req.Header.Set("Hutch-Delivery", delivery)
	req.Header.Set("Hutch-Signature", "t="+t+",v1="+webhookSignature(h.secret, t, body))
	resp, err := webhookClient.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("endpoint answered %s", resp.Status)
	}
	return resp.StatusCode, nil
}

func webhookSignature(secret, t string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(t + "."))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func (s *store) webhooks() ([]webhook, error) {
	return queryAll(s.readDB, `SELECT id, url, events, secret, created, last_at, last_status, last_error FROM webhooks ORDER BY created, id`,
		func(rows *sql.Rows) (webhook, error) {
			var h webhook
			var events string
			var sealed []byte
			var last sql.NullTime
			if err := rows.Scan(&h.ID, &h.URL, &events, &sealed, &h.Created, &last, &h.LastStatus, &h.LastError); err != nil {
				return h, err
			}
			_ = json.Unmarshal([]byte(events), &h.Events)
			if last.Valid {
				t := last.Time.UTC()
				h.LastAt = &t
			}
			secret, err := s.userKey.Open("webhook/"+h.ID, sealed)
			if err != nil {
				return h, fmt.Errorf("webhook %s: %w", h.ID, err)
			}
			h.secret = string(secret)
			return h, nil
		})
}

// webhookTriedID records a delivery attempt, and reports whether the endpoint
// still exists. It writes past s.exec: an attempt isn't a change to send.
func (s *store) webhookTriedID(id string, status int, err error) bool {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	res, dbErr := s.writeDB.Exec(`UPDATE webhooks SET last_at = ?, last_status = ?, last_error = ? WHERE id = ?`,
		time.Now().UTC(), status, msg, id)
	if dbErr != nil {
		return true
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// webhookTried records a delivery attempt and returns h with it.
func (s *store) webhookTried(h api.Webhook, status int, err error) api.Webhook {
	s.webhookTriedID(h.ID, status, err)
	now := time.Now().UTC()
	h.LastAt, h.LastStatus, h.LastError = &now, status, ""
	if err != nil {
		h.LastError = err.Error()
	}
	return h
}

// adminForAllBoxes is the auth of the webhook routes: an admin token that
// isn't limited to boxes, since an endpoint gets every box's events.
func (s *Server) adminForAllBoxes(fn authedHandler) http.HandlerFunc {
	return s.withMachineAuth("admin", func(w http.ResponseWriter, r *http.Request, tok *api.APIToken) {
		if len(tok.Boxes) > 0 {
			writeJSONError(w, http.StatusForbidden, "a token limited to boxes can't manage webhooks")
			return
		}
		fn(w, r, tok)
	})
}

func (s *Server) registerWebhookRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/webhooks", s.adminForAllBoxes(func(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
		hooks, err := s.webhookList(r.Context(), nil, nil)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, hooks)
	}))
	mux.HandleFunc("POST /v1/webhooks", s.adminForAllBoxes(func(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
		p, err := decodeBody[api.WebhookAddParams](r, false)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		res, err := s.addWebhook(p)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, res)
	}))
	mux.HandleFunc("DELETE /v1/webhooks/{id}", s.adminForAllBoxes(func(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
		id := r.PathValue("id")
		if err := s.removeWebhook(id); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, deletedHTTPResponse{Deleted: true, ID: id})
	}))
	mux.HandleFunc("POST /v1/webhooks/{id}/test", s.adminForAllBoxes(func(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
		h, err := s.testWebhook(r.Context(), r.PathValue("id"))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, h)
	}))
}
