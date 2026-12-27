package server

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
)

// An idempotency key makes a retried create or fork return the first call's
// result instead of making a second box. Keys belong to the token that sent
// them and the operation, are kept in the lead's store (so a restarted or
// handed-over lead still has them) and are forgotten after idempotencyTTL.
const (
	idempotencyTTL    = 24 * time.Hour
	maxIdempotencyKey = 255
	// idempotencyKeyHeader is the header /v1 create and fork read the key from.
	idempotencyKeyHeader = "Idempotency-Key"
	// idempotentReplayHeader marks a response that repeats an earlier one.
	idempotentReplayHeader = "Idempotent-Replayed"
)

// The operations a key is kept for. A fork's source box is part of its request.
const (
	idemCreateBox    = "create_box"
	idemForkBox      = "fork_box"
	idemSaveSnapshot = "save_snapshot"
	idemCreateBoxes  = "create_boxes"
)

// errIdempotencyMismatch is a key reused with a different request; /v1 answers it with 422.
var errIdempotencyMismatch = errors.New("idempotency key was already used with a different request")

// idemLocks serializes calls that share a key, so a retry that arrives while
// the first call is still running waits for its result instead of racing it.
type idemLocks struct {
	mu    sync.Mutex
	locks map[string]*idemLock
}

type idemLock struct {
	sync.Mutex
	users int
}

func (l *idemLocks) lock(name string) func() {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = map[string]*idemLock{}
	}
	k := l.locks[name]
	if k == nil {
		k = &idemLock{}
		l.locks[name] = k
	}
	k.users++
	l.mu.Unlock()
	k.Lock()
	return func() {
		k.Unlock()
		l.mu.Lock()
		if k.users--; k.users == 0 {
			delete(l.locks, name)
		}
		l.mu.Unlock()
	}
}

// validIdempotencyKey checks a key from a header or a tool argument; empty means none.
func validIdempotencyKey(key string) error {
	if len(key) > maxIdempotencyKey {
		return errors.New("idempotency key is longer than 255 characters")
	}
	for _, r := range key {
		if r < 0x21 || r > 0x7e {
			return errors.New("idempotency key must be printable ASCII without spaces")
		}
	}
	return nil
}

// idempotent runs do once for tok, op and key: a later call with the same
// request gets the stored result back with replayed set, and one with a
// different request gets errIdempotencyMismatch. Only a successful result is
// kept, so a call that failed can be retried with its key. With no key it
// just runs do.
func idempotent[T any](s *Server, tok *api.APIToken, op, key string, req any, do func() (T, int, error)) (res T, status int, replayed bool, err error) {
	return idempotentKept(s, tok, op, key, req, func(func(T)) (T, int, error) { return do() })
}

// idempotentKept is idempotent for work done in parts: what do hands to keep is
// what a later call gets if hutchd stops before do returns.
func idempotentKept[T any](s *Server, tok *api.APIToken, op, key string, req any, do func(keep func(T)) (T, int, error)) (res T, status int, replayed bool, err error) {
	if key == "" {
		res, status, err = do(func(T) {})
		return res, status, false, err
	}
	if err := validIdempotencyKey(key); err != nil {
		return res, http.StatusBadRequest, false, err
	}
	raw, err := json.Marshal(struct {
		Op  string `json:"op"`
		Req any    `json:"req"`
	}{op, req})
	if err != nil {
		return res, 0, false, err
	}
	sum := sha256.Sum256(raw)
	fingerprint := hex.EncodeToString(sum[:])
	owner := ""
	if tok != nil {
		owner = tok.ID
	}

	unlock := s.idem.lock(owner + "\x00" + op + "\x00" + key)
	defer unlock()

	stored, result, found, err := s.store.idempotencyKey(owner, op, key)
	if err != nil {
		return res, 0, false, err
	}
	if found {
		if stored != fingerprint {
			return res, http.StatusUnprocessableEntity, false, errIdempotencyMismatch
		}
		if err := json.Unmarshal([]byte(result), &res); err != nil {
			return res, 0, false, err
		}
		return res, 0, true, nil
	}
	// The box exists whether or not its key is kept: report the box.
	keep := func(v T) {
		if out, err := json.Marshal(v); err == nil {
			_ = s.store.putIdempotencyKey(owner, op, key, fingerprint, string(out))
		}
	}
	res, status, err = do(keep)
	if err != nil {
		return res, status, false, err
	}
	keep(res)
	return res, status, false, nil
}

// idempotencyKey returns the request fingerprint and result kept for a key
// used within idempotencyTTL.
func (s *store) idempotencyKey(token, op, key string) (fingerprint, result string, ok bool, err error) {
	err = s.readDB.QueryRow(`SELECT fingerprint, result FROM idempotency_keys
		WHERE token = ? AND op = ? AND key = ? AND created >= ?`,
		token, op, key, time.Now().UTC().Add(-idempotencyTTL)).Scan(&fingerprint, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	return fingerprint, result, err == nil, err
}

// putIdempotencyKey keeps a key's result and forgets keys past idempotencyTTL.
func (s *store) putIdempotencyKey(token, op, key, fingerprint, result string) error {
	now := time.Now().UTC()
	if _, err := s.exec(`INSERT INTO idempotency_keys (token, op, key, fingerprint, result, created)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(token, op, key) DO UPDATE SET fingerprint = excluded.fingerprint,
			result = excluded.result, created = excluded.created`,
		token, op, key, fingerprint, result, now); err != nil {
		return err
	}
	_, err := s.exec(`DELETE FROM idempotency_keys WHERE created < ?`, now.Add(-idempotencyTTL))
	return err
}

// idempotencyKeyFromHeader reads the Idempotency-Key header, trimmed.
func idempotencyKeyFromHeader(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get(idempotencyKeyHeader))
}

// idempotencyKeyParam documents the header in /v1/openapi.json.
var idempotencyKeyParam = map[string]any{
	"name": idempotencyKeyHeader, "in": "header", "required": false,
	"schema": map[string]any{"type": "string", "maxLength": maxIdempotencyKey},
	"description": "Makes a retry safe: a repeat with the same key and body within 24 hours returns the first result " +
		"(with Idempotent-Replayed: true) instead of making another box; the same key with a different body gets 422. " +
		"Keys belong to the token that sent them.",
}
