package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// A share is a revocable link to one box port on the preview listener. Opening
// it gives the browser a grant: a cookie for that box and port alone, kept (as
// its hash) in the lead's database beside the share, so revoking the share,
// its expiry or removing the box refuses the next request, across restarts and
// lead handovers.
const (
	shareCookieName = "hutch_share"
	shareDefaultTTL = 24 * time.Hour
	shareMaxTTL     = 30 * 24 * time.Hour
	// shareMaxGrants bounds the browsers one link can have open; opening it
	// again past that drops the oldest.
	shareMaxGrants = 100
	// shareTouchEvery is how stale last_used may get before a request updates it.
	shareTouchEvery = time.Minute
)

func parseShareTTL(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return shareDefaultTTL, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		if d, err = config.ParseDuration(raw); err != nil {
			return 0, rpc.Errorf(rpc.Invalid, "invalid expires_in %q: use a duration such as 1h, 24h or 7d", raw)
		}
	}
	if d <= 0 {
		return 0, rpc.Errorf(rpc.Invalid, "expires_in must be positive, got %q", raw)
	}
	if d > shareMaxTTL {
		return 0, rpc.Errorf(rpc.Invalid, "expires_in %q is longer than the most a share can last, 30d", raw)
	}
	return d, nil
}

func errInboundLocked(box string) error {
	return rpc.Errorf(rpc.Conflict, "inbound ports are locked for box %q: set its inbound to proxy to share a port", box)
}

// createShare makes a share for a box port. origin is the preview listener's
// origin as the caller reaches it, for the returned URL.
func (s *Server) createShare(p api.ShareCreateParams, origin func(listen string) string) (api.ShareCreateResult, error) {
	if p.Port < 1 || p.Port > 65535 {
		return api.ShareCreateResult{}, rpc.Errorf(rpc.Invalid, "invalid port %d", p.Port)
	}
	ttl, err := parseShareTTL(p.ExpiresIn)
	if err != nil {
		return api.ShareCreateResult{}, err
	}
	b, err := s.store.box(p.Box)
	if err != nil {
		return api.ShareCreateResult{}, err
	}
	if b.Kind == api.BoxVersion {
		return api.ShareCreateResult{}, rpc.Errorf(rpc.Invalid, "%q is a template version, not a box", b.ID)
	}
	if _, _, inbound := s.store.boxNetwork(b.ID); inbound == api.InboundLocked {
		return api.ShareCreateResult{}, errInboundLocked(b.ID)
	}
	listen := s.resolvePreviewListen()
	if listen == "" {
		return api.ShareCreateResult{}, rpc.Errorf(rpc.Unavailable, "sharing needs the preview listener: enable the HTTP API (api.listen), or set api.preview_listen")
	}
	now := time.Now().UTC().Truncate(time.Second)
	sh := api.PortShare{ID: "sh_" + randomHex(6), Box: b.ID, Port: p.Port, Created: now, Expires: now.Add(ttl)}
	key := "hs_" + randomHex(16)
	if err := s.store.createShare(sh, hashSecret(key)); err != nil {
		return api.ShareCreateResult{}, err
	}
	path := "/_hutch_share?key=" + url.QueryEscape(key)
	return api.ShareCreateResult{Share: sh, URL: origin(listen) + path, Path: path}, nil
}

// listenOrigin is the preview listener's origin from its own address, for a
// caller with no request to take a host name from (the CLI fills in its
// machine's name when the address doesn't name one).
func listenOrigin(listen string) string { return "http://" + listen }

// requestOrigin is the preview listener's origin as the browser that sent r
// reaches this machine: r's host name with the preview listener's port.
func requestOrigin(r *http.Request) func(listen string) string {
	return func(listen string) string {
		_, port, _ := net.SplitHostPort(listen)
		host := r.Host
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			host = h
		}
		// The tailnet node serves previews over HTTP only, also to a console
		// it serves over HTTPS.
		scheme := "http"
		if (r.TLS != nil && !viaTailnet(r)) || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		return fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(host, port))
	}
}

func (s *Server) listShares(box string) ([]api.PortShare, error) {
	if _, err := s.store.box(box); err != nil {
		return nil, err
	}
	out, err := s.store.listShares(box, time.Now().UTC())
	if out == nil {
		out = []api.PortShare{}
	}
	return out, err
}

func (s *Server) shareCreate(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ShareCreateParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.createShare(p, listenOrigin)
}

func (s *Server) shareList(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ShareListParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return s.listShares(p.Box)
}

func (s *Server) shareRm(_ context.Context, params json.RawMessage, _ *rpc.Out) (any, error) {
	var p api.ShareRmParams
	if err := rpc.Decode(params, &p); err != nil {
		return nil, err
	}
	return nil, s.store.deleteShare(p.Box, strings.TrimSpace(p.ID))
}

// ── /v1 ─────────────────────────────────────────────────────────────────────

type shareCreateHTTPRequest struct {
	ExpiresIn string `json:"expires_in,omitempty" doc:"How long the link works, such as 1h, 24h or 7d (default 24h, at most 30d)"`
}

func (s *Server) registerShareRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/boxes/{id}/ports/{port}/shares", s.withBoxAuth("boxes:write", func(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
		port, err := strconv.Atoi(r.PathValue("port"))
		if err != nil {
			writeJSONErrorCode(w, http.StatusBadRequest, "invalid", "invalid port")
			return
		}
		body, err := decodeBody[shareCreateHTTPRequest](r, true)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		id := r.PathValue("id")
		if _, _, inbound := s.store.boxNetwork(id); inbound == api.InboundLocked {
			writeJSONErrorCode(w, http.StatusForbidden, "inbound_locked", errInboundLocked(id).Error())
			return
		}
		res, err := s.createShare(api.ShareCreateParams{Box: id, Port: port, ExpiresIn: body.ExpiresIn}, requestOrigin(r))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, res)
	}))
	mux.HandleFunc("GET /v1/boxes/{id}/shares", s.withBoxAuth("boxes:read", func(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
		out, err := s.listShares(r.PathValue("id"))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}))
	mux.HandleFunc("DELETE /v1/boxes/{id}/shares/{share}", s.withBoxAuth("boxes:write", func(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
		id := r.PathValue("share")
		if err := s.store.deleteShare(r.PathValue("id"), id); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, deletedHTTPResponse{Deleted: true, ID: id})
	}))
}

// ── The preview listener ────────────────────────────────────────────────────

func shareRefused(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, msg, status)
}

// httpShareExchange opens a share link: it gives this browser a grant for the
// share's box port, and sends it there. The key leaves the address bar with the
// redirect.
func (s *Server) httpShareExchange(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	now := time.Now().UTC()
	sh, err := s.store.shareByHash(hashSecret(key), now)
	if err != nil {
		shareRefused(w, http.StatusUnauthorized, "this share link was revoked or has expired; ask for a new one")
		return
	}
	if _, _, inbound := s.store.boxNetwork(sh.Box); inbound == api.InboundLocked {
		shareRefused(w, http.StatusForbidden, "this box's ports are locked")
		return
	}
	grant := "sg_" + randomHex(16)
	if err := s.store.addShareGrant(sh.ID, hashSecret(grant), now); err != nil {
		shareRefused(w, http.StatusInternalServerError, "could not open the share link")
		return
	}
	s.store.touchShare(sh, now)
	base := fmt.Sprintf("/%s/%d", url.PathEscape(sh.Box), sh.Port)
	http.SetCookie(w, &http.Cookie{
		Name:     shareCookieName,
		Value:    grant,
		Path:     base,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		Expires:  sh.Expires,
	})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, base+"/", http.StatusFound)
}

// shareGranted reports whether r carries a live share grant for the box port
// in its path, and whether it carries one at all.
func (s *Server) shareGranted(r *http.Request) (ok, had bool) {
	now := time.Now().UTC()
	for _, c := range r.Cookies() {
		if c.Name != shareCookieName || c.Value == "" {
			continue
		}
		had = true
		sh, err := s.store.shareByGrant(hashSecret(c.Value), now)
		if err != nil {
			continue
		}
		if sh.Box == r.PathValue("id") && strconv.Itoa(sh.Port) == r.PathValue("port") {
			s.store.touchShare(sh, now)
			return true, true
		}
	}
	return false, had
}

// ── Store ───────────────────────────────────────────────────────────────────

func (s *store) createShare(sh api.PortShare, hash string) error {
	_, err := s.exec(`INSERT INTO port_shares (id, box_id, port, hash, created, expires) VALUES (?, ?, ?, ?, ?, ?)`,
		sh.ID, sh.Box, sh.Port, hash, sh.Created, sh.Expires)
	return err
}

const shareSelect = `SELECT s.id, s.box_id, s.port, s.created, s.expires, s.last_used FROM port_shares s`

func scanShare(row rowScanner) (api.PortShare, error) {
	var sh api.PortShare
	var lastUsed sql.NullTime
	if err := row.Scan(&sh.ID, &sh.Box, &sh.Port, &sh.Created, &sh.Expires, &lastUsed); err != nil {
		return sh, err
	}
	sh.Created, sh.Expires = sh.Created.UTC(), sh.Expires.UTC()
	if lastUsed.Valid {
		t := lastUsed.Time.UTC()
		sh.LastUsed = &t
	}
	return sh, nil
}

// listShares returns a box's live shares, forgetting its expired ones.
func (s *store) listShares(box string, now time.Time) ([]api.PortShare, error) {
	var expired bool
	if err := s.readDB.QueryRow(`SELECT EXISTS (SELECT 1 FROM port_shares WHERE box_id = ? AND expires <= ?)`, box, now).Scan(&expired); err != nil {
		return nil, err
	}
	if expired {
		if _, err := s.writeDB.Exec(`DELETE FROM port_shares WHERE box_id = ? AND expires <= ?`, box, now); err != nil {
			return nil, err
		}
	}
	return queryAll(s.readDB, shareSelect+` WHERE s.box_id = ? ORDER BY s.created, s.id`, func(rows *sql.Rows) (api.PortShare, error) {
		return scanShare(rows)
	}, box)
}

// deleteShare revokes a box's share, and with it every grant it made.
func (s *store) deleteShare(box, id string) error {
	res, err := s.secretExec(`DELETE FROM port_shares WHERE id = ? AND box_id = ?`, id, box)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return rpc.Errorf(rpc.NotFound, "no share %q on box %q", id, box)
	}
	return nil
}

var errNoShare = errors.New("no live share")

// shareByHash is the live share whose key has this hash. Keys are random, so
// looking one up by its hash says nothing about any other.
func (s *store) shareByHash(hash string, now time.Time) (api.PortShare, error) {
	sh, err := scanShare(s.readDB.QueryRow(shareSelect+` WHERE s.hash = ? AND s.expires > ?`, hash, now))
	if errors.Is(err, sql.ErrNoRows) {
		return sh, errNoShare
	}
	return sh, err
}

// shareByGrant is the live share a grant with this hash belongs to.
func (s *store) shareByGrant(hash string, now time.Time) (api.PortShare, error) {
	sh, err := scanShare(s.readDB.QueryRow(shareSelect+` JOIN share_grants g ON g.share_id = s.id WHERE g.hash = ? AND s.expires > ?`, hash, now))
	if errors.Is(err, sql.ErrNoRows) {
		return sh, errNoShare
	}
	return sh, err
}

// addShareGrant records a browser's grant for a share, keeping the share's
// newest shareMaxGrants.
func (s *store) addShareGrant(share, hash string, now time.Time) error {
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO share_grants (hash, share_id, created) VALUES (?, ?, ?)`, hash, share, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM share_grants WHERE share_id = ? AND hash NOT IN
		(SELECT hash FROM share_grants WHERE share_id = ? ORDER BY created DESC, rowid DESC LIMIT ?)`, share, share, shareMaxGrants); err != nil {
		return err
	}
	return tx.Commit()
}

// touchShare records that a share was used, at most once per shareTouchEvery.
// A preview's request doesn't wait for it.
func (s *store) touchShare(sh api.PortShare, now time.Time) {
	if sh.LastUsed != nil && now.Sub(*sh.LastUsed) < shareTouchEvery {
		return
	}
	go func() {
		_, _ = s.writeDB.Exec(`UPDATE port_shares SET last_used = ? WHERE id = ? AND (last_used IS NULL OR last_used <= ?)`,
			now, sh.ID, now.Add(-shareTouchEvery))
	}()
}
