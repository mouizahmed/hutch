package server

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// Web Push: hutchd sends the console's subscribed devices (an installed PWA on
// a phone, a desktop browser) a notification when an agent wants you or
// finishes. Payloads are encrypted for the browser (RFC 8291, aes128gcm) and
// the request is signed with the machine's VAPID key (RFC 8292), both on the
// standard library. The VAPID private key and every subscription are sealed in
// the database, so they move with the lead.

const (
	// pushVAPIDSubject is the contact the push services are given.
	pushVAPIDSubject = "https://usehutch.dev"
	// pushTTL is how long a push service holds a notification for a device
	// that's offline.
	pushTTL = 12 * time.Hour
	// pushMaxDevices bounds the subscriptions one machine keeps.
	pushMaxDevices = 100
	// pushRecordSize is the aes128gcm record size: one record holds a payload.
	pushRecordSize = 4096
	// pushMaxBody bounds a notification's text, leaving the payload well
	// within the 4 KiB push services take.
	pushMaxBody = 1500
)

// pushHTTPClient reaches only public addresses (a subscription's endpoint is
// whatever a browser said) and follows no redirects.
func pushHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DialContext: keys.PublicDial, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// pushMessage is what the service worker shows (web/public/sw.js).
type pushMessage struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Tag   string `json:"tag,omitempty"`
	URL   string `json:"url"`
}

// pushSub is a device's subscription, as kept sealed.
type pushSub struct {
	Endpoint string `json:"endpoint"`
	P256DH   []byte `json:"p256dh"`
	Auth     []byte `json:"auth"`
}

type pushDevice struct {
	api.PushDevice
	sub pushSub
}

func pushDeviceID(endpoint string) string {
	sum := sha256.Sum256([]byte(endpoint))
	return "push_" + hex.EncodeToString(sum[:8])
}

// vapidKey is the machine's VAPID key, made on first use.
func (s *store) vapidKey() (*ecdsa.PrivateKey, error) {
	read := func() (*ecdsa.PrivateKey, error) {
		var sealed []byte
		err := s.readDB.QueryRow(`SELECT key FROM push_vapid WHERE id = 1`).Scan(&sealed)
		if err != nil {
			return nil, err
		}
		raw, err := s.userKey.Open("push/vapid", sealed)
		if err != nil {
			return nil, err
		}
		return ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	}
	k, err := read()
	if !errors.Is(err, sql.ErrNoRows) {
		return k, err
	}
	nk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	raw, err := nk.Bytes()
	if err != nil {
		return nil, err
	}
	// Two first uses at once keep whichever was stored first.
	if _, err := s.execOnDisk(`INSERT OR IGNORE INTO push_vapid (id, key) VALUES (1, ?)`, s.userKey.Seal("push/vapid", raw)); err != nil {
		return nil, err
	}
	return read()
}

func (s *store) pushDevices() ([]pushDevice, error) {
	rows, err := s.readDB.Query(`SELECT id, name, service, sub, created, last_at, last_error FROM push_devices ORDER BY created, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pushDevice
	for rows.Next() {
		var d pushDevice
		var sealed []byte
		var last sql.NullTime
		if err := rows.Scan(&d.ID, &d.Name, &d.Service, &sealed, &d.Created, &last, &d.LastError); err != nil {
			return nil, err
		}
		if last.Valid {
			t := last.Time.UTC()
			d.LastAt = &t
		}
		d.Created = d.Created.UTC()
		raw, err := s.userKey.Open("push/"+d.ID, sealed)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &d.sub); err != nil {
			return nil, fmt.Errorf("push device %s: %w", d.ID, err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *store) pushTried(id string, at time.Time, errText string) {
	if _, err := s.writeDB.Exec(`UPDATE push_devices SET last_at = ?, last_error = ? WHERE id = ?`, at, errText, id); err != nil {
		log.Printf("push: record delivery to %s: %v", id, err)
	}
}

func (s *store) deletePushDevice(id string) (bool, error) {
	res, err := s.execOnDisk(`DELETE FROM push_devices WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// b64 decodes base64url with or without padding, as browsers send it.
func b64(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(s), "="))
}

// validPushEndpoint refuses an endpoint that isn't https, or that names this
// machine or a private address outright. The client dials only public
// addresses as well, so a name that resolves to one is refused when sending.
func validPushEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || len(raw) > 2048 {
		return nil, rpc.Errorf(rpc.Invalid, "endpoint must be the push service's https URL")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip := net.ParseIP(host); ip != nil && (keys.Blocked(ip) || keys.NeverAllowed(ip)) {
		return nil, rpc.Errorf(rpc.Invalid, "endpoint %s is not a public address", host)
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return nil, rpc.Errorf(rpc.Invalid, "endpoint %s is not a public address", host)
	}
	return u, nil
}

// pushSubscribe stores a device's subscription; the same endpoint again
// replaces its keys and name.
func (s *Server) pushSubscribe(p api.PushSubscribeParams) (api.PushDevice, error) {
	u, err := validPushEndpoint(strings.TrimSpace(p.Endpoint))
	if err != nil {
		return api.PushDevice{}, err
	}
	ua, err := b64(p.Keys.P256DH)
	if err != nil {
		return api.PushDevice{}, rpc.Errorf(rpc.Invalid, "keys.p256dh isn't base64url")
	}
	if _, err := ecdh.P256().NewPublicKey(ua); err != nil {
		return api.PushDevice{}, rpc.Errorf(rpc.Invalid, "keys.p256dh isn't a P-256 public key")
	}
	auth, err := b64(p.Keys.Auth)
	if err != nil || len(auth) != 16 {
		return api.PushDevice{}, rpc.Errorf(rpc.Invalid, "keys.auth must be 16 bytes, base64url")
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = "Browser"
	}
	if utf8.RuneCountInString(name) > 80 {
		name = string([]rune(name)[:80])
	}
	endpoint := u.String()
	d := api.PushDevice{ID: pushDeviceID(endpoint), Name: name, Service: u.Hostname(), Created: time.Now().UTC().Truncate(time.Second)}
	raw, _ := json.Marshal(pushSub{Endpoint: endpoint, P256DH: ua, Auth: auth})
	var n int
	if err := s.store.readDB.QueryRow(`SELECT COUNT(*) FROM push_devices WHERE id != ?`, d.ID).Scan(&n); err != nil {
		return api.PushDevice{}, err
	}
	if n >= pushMaxDevices {
		return api.PushDevice{}, rpc.Errorf(rpc.Conflict, "%d devices are subscribed already; remove one first", n)
	}
	if _, err := s.store.execOnDisk(`INSERT INTO push_devices (id, name, service, sub, created) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET name = excluded.name, sub = excluded.sub, last_error = ''`,
		d.ID, d.Name, d.Service, s.store.userKey.Seal("push/"+d.ID, raw), d.Created); err != nil {
		return api.PushDevice{}, err
	}
	devs, err := s.store.pushDevices()
	if err != nil {
		return api.PushDevice{}, err
	}
	for _, x := range devs {
		if x.ID == d.ID {
			return x.PushDevice, nil
		}
	}
	return d, nil
}

func (s *Server) pushInfo() (api.PushInfo, error) {
	k, err := s.store.vapidKey()
	if err != nil {
		return api.PushInfo{}, err
	}
	pub, err := k.PublicKey.Bytes()
	if err != nil {
		return api.PushInfo{}, err
	}
	devs, err := s.store.pushDevices()
	if err != nil {
		return api.PushInfo{}, err
	}
	info := api.PushInfo{PublicKey: base64.RawURLEncoding.EncodeToString(pub), Devices: []api.PushDevice{}}
	for _, d := range devs {
		info.Devices = append(info.Devices, d.PushDevice)
	}
	return info, nil
}

// pushAll sends msg to every subscribed device, at once, and drops the ones
// whose subscription the push service says is gone.
func (s *Server) pushAll(ctx context.Context, msg pushMessage) api.NotifyPushResult {
	var res api.NotifyPushResult
	devs, err := s.store.pushDevices()
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return res
	}
	if len(devs) == 0 {
		return res
	}
	res.Devices = len(devs)
	k, err := s.store.vapidKey()
	if err != nil {
		res.Errors = append(res.Errors, "VAPID key: "+err.Error())
		return res
	}
	if len(msg.Body) > pushMaxBody {
		cut := pushMaxBody
		for cut > 0 && !utf8.RuneStart(msg.Body[cut]) {
			cut--
		}
		msg.Body = msg.Body[:cut] + "…"
	}
	payload, _ := json.Marshal(msg)
	client := s.pushClient
	if client == nil {
		client = pushHTTPClient()
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, d := range devs {
		wg.Go(func() {
			status, err := sendPush(ctx, client, k, d.sub, payload)
			now := time.Now().UTC()
			mu.Lock()
			defer mu.Unlock()
			switch {
			case status == http.StatusNotFound || status == http.StatusGone:
				if _, err := s.store.deletePushDevice(d.ID); err != nil {
					log.Printf("push: drop %s: %v", d.ID, err)
				}
				s.store.event("", "push", fmt.Sprintf("dropped push device %s (%s): its subscription expired", d.Name, d.ID))
				res.Dropped++
			case err != nil:
				s.store.pushTried(d.ID, now, err.Error())
				res.Errors = append(res.Errors, fmt.Sprintf("%s (%s): %v", d.Name, d.ID, err))
			default:
				s.store.pushTried(d.ID, now, "")
				res.Sent++
			}
		})
	}
	wg.Wait()
	return res
}

// pushAlert pushes an alert to every device, in the background.
func (s *Server) pushAlert(msg pushMessage) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if res := s.pushAll(ctx, msg); len(res.Errors) > 0 {
			log.Printf("push %s: %s", msg.Tag, strings.Join(res.Errors, "; "))
		}
	}()
}

// sendPush posts one encrypted notification and returns the push service's
// status; err is set for anything but a 2xx.
func sendPush(ctx context.Context, client *http.Client, k *ecdsa.PrivateKey, sub pushSub, payload []byte) (int, error) {
	u, err := validPushEndpoint(sub.Endpoint)
	if err != nil {
		return 0, err
	}
	body, err := encryptPush(sub.P256DH, sub.Auth, payload)
	if err != nil {
		return 0, err
	}
	auth, err := vapidAuth(k, u.Scheme+"://"+u.Host, time.Now())
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", fmt.Sprint(int(pushTTL.Seconds())))
	req.Header.Set("Urgency", "high")
	req.Header.Set("Authorization", auth)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode/100 == 2 {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, fmt.Errorf("push service answered %s: %s", resp.Status, strings.TrimSpace(string(msg)))
}

// vapidAuth is the Authorization header of RFC 8292: a JWT for the push
// service's origin, signed with ES256, and the public key.
func vapidAuth(k *ecdsa.PrivateKey, aud string, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, _ := json.Marshal(map[string]any{"aud": aud, "exp": now.Add(12 * time.Hour).Unix(), "sub": pushVAPIDSubject})
	signing := header + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	r, sg, err := ecdsa.Sign(rand.Reader, k, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	sg.FillBytes(sig[32:])
	pub, err := k.PublicKey.Bytes()
	if err != nil {
		return "", err
	}
	return "vapid t=" + signing + "." + enc.EncodeToString(sig) + ", k=" + enc.EncodeToString(pub), nil
}

// encryptPush encrypts payload for a browser's subscription keys (RFC 8291).
func encryptPush(uaPublic, authSecret, payload []byte) ([]byte, error) {
	as, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	return encryptPushWith(as, salt, uaPublic, authSecret, payload)
}

func encryptPushWith(as *ecdh.PrivateKey, salt, uaPublic, authSecret, payload []byte) ([]byte, error) {
	ua, err := ecdh.P256().NewPublicKey(uaPublic)
	if err != nil {
		return nil, fmt.Errorf("subscription key: %w", err)
	}
	shared, err := as.ECDH(ua)
	if err != nil {
		return nil, err
	}
	asPublic := as.PublicKey().Bytes()
	// IKM = HKDF(auth_secret, ecdh_secret, "WebPush: info" || 0x00 || ua_public || as_public, 32)
	prkKey, err := hkdf.Extract(sha256.New, shared, authSecret)
	if err != nil {
		return nil, err
	}
	ikm, err := hkdf.Expand(sha256.New, prkKey, "WebPush: info\x00"+string(uaPublic)+string(asPublic), 32)
	if err != nil {
		return nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	// One record: the payload and the last-record delimiter, 0x02.
	plain := append(append([]byte{}, payload...), 2)
	if len(plain)+gcm.Overhead() > pushRecordSize {
		return nil, errors.New("push payload too large")
	}
	out := make([]byte, 0, 21+len(asPublic)+len(plain)+gcm.Overhead())
	out = append(out, salt...)
	out = binary.BigEndian.AppendUint32(out, pushRecordSize)
	out = append(out, byte(len(asPublic)))
	out = append(out, asPublic...)
	return gcm.Seal(out, nonce, plain, nil), nil
}

func (s *Server) httpPushGet(w http.ResponseWriter, _ *http.Request, _ *api.APIToken) {
	info, err := s.pushInfo()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) httpPushSubscribe(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	p, err := decodeBody[api.PushSubscribeParams](r, false)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	d, err := s.pushSubscribe(p)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) httpPushUnsubscribe(w http.ResponseWriter, r *http.Request, _ *api.APIToken) {
	id := r.PathValue("id")
	ok, err := s.store.deletePushDevice(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !ok {
		writeErr(w, rpc.Errorf(rpc.NotFound, "no push device %q", id))
		return
	}
	writeJSON(w, http.StatusOK, deletedHTTPResponse{Deleted: true, ID: id})
}
