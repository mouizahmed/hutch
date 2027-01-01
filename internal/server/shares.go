package server

import (
	"database/sql"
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

// A share is a revocable link to one box port, at its preview's address. Opening
// it gives the browser a grant: a cookie for that box and port alone, kept (as
// its hash) in the lead's database beside the share, so revoking the share,
// its expiry or removing the box refuses the next request, across restarts and
// lead handovers.
const (
	shareCookiePrefix = "hutch_share_"
	shareDefaultTTL   = 24 * time.Hour
	shareMaxTTL       = 30 * 24 * time.Hour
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

// createShare makes a share for a box port, linked to as r's caller reaches it.
func (s *Server) createShare(p api.ShareCreateParams, r *http.Request) (api.ShareCreateResult, error) {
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
	} else if b.Kind == api.BoxSnapshot {
		return api.ShareCreateResult{}, notVersion(b)
	}
	if _, _, inbound := s.store.boxNetwork(b.ID); inbound == api.InboundLocked {
		return api.ShareCreateResult{}, errInboundLocked(b.ID)
	}
	scheme, host, err := s.previewHost(r)
	if err != nil {
		return api.ShareCreateResult{}, err
	}
	if host == "" {
		return api.ShareCreateResult{}, rpc.Errorf(rpc.Unavailable, "sharing needs the preview listener: enable the HTTP API (api.listen), or set api.preview_listen")
	}
	port, note, err := s.previewPort(boxPort{b.ID, p.Port}, s.node())
	if err != nil {
		return api.ShareCreateResult{}, err
	}
	origin := scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port))
	if loopbackHost(host) {
		note = strings.TrimSpace(fmt.Sprintf("%s\nOnly the machine itself can open %s. To share the link, point a tunnel or proxy at port %d there, put its address in the link instead, and add its name to api.hosts.", note, origin, port))
	}
	now := time.Now().UTC().Truncate(time.Second)
	sh := api.PortShare{ID: "sh_" + randomHex(6), Box: b.ID, Port: p.Port, Created: now, Expires: now.Add(ttl), MachinePort: port}
	key := "hs_" + randomHex(16)
	if err := s.store.createShare(sh, hashSecret(key)); err != nil {
		return api.ShareCreateResult{}, err
	}
	path := "/_hutch_share?key=" + url.QueryEscape(key)
	return api.ShareCreateResult{Share: sh, URL: origin + path, Path: path, Note: note}, nil
}

func (s *Server) listShares(box string) ([]api.PortShare, error) {
	if _, err := s.store.box(box); err != nil {
		return nil, err
	}
	out, err := s.store.listShares(box, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	node := s.node()
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	ports, _, err := s.store.previewPorts()
	if err != nil {
		return nil, err
	}
	for i := range out {
		sh := &out[i]
		if sh.MachinePort = ports[boxPort{sh.Box, sh.Port}]; sh.MachinePort == 0 {
			continue // the box has just been removed
		}
		if err := s.openBoxPort(sh.MachinePort, node); err != nil {
			sh.Problem = fmt.Sprintf("port %d can't be listened on, so this link doesn't open until it's free: %v", sh.MachinePort, err)
		}
	}
	if out == nil {
		out = []api.PortShare{}
	}
	return out, nil
}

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
		res, err := s.createShare(api.ShareCreateParams{Box: id, Port: port, ExpiresIn: body.ExpiresIn}, r)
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

func shareRefused(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, msg, status)
}

// httpShareExchange opens a share link: it gives this browser a grant for the
// share's box port, and sends it there. The key leaves the address bar with the
// redirect.
func (s *Server) httpShareExchange(w http.ResponseWriter, r *http.Request, at boxPort) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	now := time.Now().UTC()
	sh, err := s.store.shareByHash(hashSecret(key), now)
	if err != nil {
		shareRefused(w, http.StatusUnauthorized, errShareEnded.Error())
		return
	}
	if _, _, inbound := s.store.boxNetwork(sh.Box); inbound == api.InboundLocked {
		shareRefused(w, http.StatusForbidden, "this box's ports are locked")
		return
	}
	if own := (boxPort{sh.Box, sh.Port}); at != own {
		ports, _, err := s.store.previewPorts()
		if err != nil {
			writeErr(w, err)
			return
		}
		shareRefused(w, http.StatusNotFound, fmt.Sprintf("This link's app is at port %d of this machine, not at this address. If you share it through a tunnel or proxy, point that at port %[1]d.", ports[own]))
		return
	}
	grant := "sg_" + randomHex(16)
	if err := s.store.addShareGrant(sh.ID, hashSecret(grant), now); err != nil {
		shareRefused(w, http.StatusInternalServerError, "could not open the share link")
		return
	}
	s.store.touchShare(sh, now)
	http.SetCookie(w, &http.Cookie{
		Name:     shareCookie(r, at) + sh.ID,
		Value:    grant,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secureRequest(r),
		Expires:  sh.Expires,
	})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/", http.StatusFound)
}

// shareCookie is the start of the name; the share's ID ends it, as one browser
// may open several of a port's.
func shareCookie(r *http.Request, at boxPort) string {
	return cookieName(fmt.Sprintf("%s%s_%d_", shareCookiePrefix, at.box, at.port), r)
}

func (s *store) createShare(sh api.PortShare, hash string) error {
	if _, err := s.exec(`DELETE FROM port_shares WHERE box_id = ? AND expires <= ?`, sh.Box, sh.Created); err != nil {
		return err
	}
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

func (s *store) listShares(box string, now time.Time) ([]api.PortShare, error) {
	return queryAll(s.readDB, shareSelect+` WHERE s.box_id = ? AND s.expires > ? ORDER BY s.created, s.id`, func(rows *sql.Rows) (api.PortShare, error) {
		return scanShare(rows)
	}, box, now)
}

func (s *store) shared(at boxPort, now time.Time) (yes bool, err error) {
	err = s.readDB.QueryRow(`SELECT EXISTS (SELECT 1 FROM port_shares WHERE box_id = ? AND port = ? AND expires > ?)`, at.box, at.port, now).Scan(&yes)
	return yes, err
}

func (s *store) deleteShare(box, id string) error {
	res, err := s.execOnDisk(`DELETE FROM port_shares WHERE id = ? AND box_id = ?`, id, box)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return rpc.Errorf(rpc.NotFound, "no share %q on box %q", id, box)
	}
	s.accessChanged()
	return nil
}

var (
	errNoShare    = errors.New("no live share")
	errShareEnded = errors.New("this share link was revoked or has expired; ask for a new one")
)

// shareByHash is the live share whose key has this hash. Keys are random, so
// looking one up by its hash says nothing about any other.
func (s *store) shareByHash(hash string, now time.Time) (api.PortShare, error) {
	sh, err := scanShare(s.readDB.QueryRow(shareSelect+` WHERE s.hash = ? AND s.expires > ?`, hash, now))
	if errors.Is(err, sql.ErrNoRows) {
		return sh, errNoShare
	}
	return sh, err
}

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

func (s *store) touchShare(sh api.PortShare, now time.Time) {
	if sh.LastUsed != nil && now.Sub(*sh.LastUsed) < shareTouchEvery {
		return
	}
	go func() {
		_, _ = s.writeDB.Exec(`UPDATE port_shares SET last_used = ? WHERE id = ? AND (last_used IS NULL OR last_used <= ?)`,
			now, sh.ID, now.Add(-shareTouchEvery))
	}()
}
