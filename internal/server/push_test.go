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
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/rpc"
)

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := b64(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The example of RFC 8291 section 5, byte for byte.
func TestEncryptPushRFC8291Example(t *testing.T) {
	asPriv, err := ecdh.P256().NewPrivateKey(mustB64(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	uaPublic := mustB64(t, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")
	auth := mustB64(t, "BTBZMqHH6r4Tts7J_aSIgg")
	salt := mustB64(t, "DGv6ra1nlYgDCS1FRnbzlw")
	got, err := encryptPushWith(asPriv, salt, uaPublic, auth, []byte("When I grow up, I want to be a watermelon"))
	if err != nil {
		t.Fatal(err)
	}
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if g := base64.RawURLEncoding.EncodeToString(got); g != want {
		t.Fatalf("encrypted =\n%s\nwant\n%s", g, want)
	}
	plain, err := decryptPush(mustB64(t, "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"), auth, got)
	if err != nil || string(plain) != "When I grow up, I want to be a watermelon" {
		t.Fatalf("decrypted %q, %v", plain, err)
	}
}

// decryptPush is the browser's side of RFC 8291, for tests.
func decryptPush(uaPrivate, auth, body []byte) ([]byte, error) {
	ua, err := ecdh.P256().NewPrivateKey(uaPrivate)
	if err != nil {
		return nil, err
	}
	salt, rs, idlen := body[:16], binary.BigEndian.Uint32(body[16:20]), int(body[20])
	asPublic, ct := body[21:21+idlen], body[21+idlen:]
	if rs != pushRecordSize {
		return nil, io.ErrUnexpectedEOF
	}
	as, err := ecdh.P256().NewPublicKey(asPublic)
	if err != nil {
		return nil, err
	}
	shared, err := ua.ECDH(as)
	if err != nil {
		return nil, err
	}
	prkKey, _ := hkdf.Extract(sha256.New, shared, auth)
	ikm, _ := hkdf.Expand(sha256.New, prkKey, "WebPush: info\x00"+string(ua.PublicKey().Bytes())+string(asPublic), 32)
	prk, _ := hkdf.Extract(sha256.New, ikm, salt)
	cek, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, err
	}
	plain = bytes.TrimRight(plain, "\x00")
	if len(plain) == 0 || plain[len(plain)-1] != 2 {
		return nil, io.ErrUnexpectedEOF
	}
	return plain[:len(plain)-1], nil
}

// verifyVAPID checks an Authorization header of RFC 8292 for aud, and returns
// its public key.
func verifyVAPID(t *testing.T, header, aud string) []byte {
	t.Helper()
	rest, ok := strings.CutPrefix(header, "vapid t=")
	if !ok {
		t.Fatalf("Authorization = %q; want vapid t=..., k=...", header)
	}
	jwt, k, ok := strings.Cut(rest, ", k=")
	if !ok {
		t.Fatalf("Authorization = %q; no k=", header)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT %q has %d parts", jwt, len(parts))
	}
	var hdr map[string]string
	if err := json.Unmarshal(mustB64(t, parts[0]), &hdr); err != nil || hdr["alg"] != "ES256" || hdr["typ"] != "JWT" {
		t.Fatalf("JWT header %v, %v", hdr, err)
	}
	var claims struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(mustB64(t, parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Aud != aud || claims.Sub != pushVAPIDSubject {
		t.Fatalf("claims = %+v; want aud %s", claims, aud)
	}
	if exp := time.Unix(claims.Exp, 0); exp.Before(time.Now()) || exp.After(time.Now().Add(24*time.Hour)) {
		t.Fatalf("exp %s is not within 24 hours", exp)
	}
	pubRaw := mustB64(t, k)
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pubRaw)
	if err != nil {
		t.Fatal(err)
	}
	sig := mustB64(t, parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatalf("JWT signature doesn't verify with k")
	}
	return pubRaw
}

func TestVAPIDAuthVerifies(t *testing.T) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	h, err := vapidAuth(k, "https://push.example.com", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := k.PublicKey.Bytes()
	if got := verifyVAPID(t, h, "https://push.example.com"); !bytes.Equal(got, pub) {
		t.Fatalf("k = %x; want the key's public key", got)
	}
}

// pushBrowser is a browser's subscription keys.
type pushBrowser struct {
	priv *ecdh.PrivateKey
	auth []byte
}

func newPushBrowser(t *testing.T) pushBrowser {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	rand.Read(auth)
	return pushBrowser{k, auth}
}

func (b pushBrowser) sub(endpoint, name string) api.PushSubscribeParams {
	return api.PushSubscribeParams{Name: name, Endpoint: endpoint, Keys: api.PushKeys{
		P256DH: base64.RawURLEncoding.EncodeToString(b.priv.PublicKey().Bytes()),
		Auth:   base64.URLEncoding.EncodeToString(b.auth), // padded, as some browsers send it
	}}
}

// fakePushService is a push service at https://push.example.com: it decrypts
// what it's sent for the browsers it knows and answers each path's status.
type fakePushService struct {
	t        *testing.T
	ts       *httptest.Server
	mu       sync.Mutex
	browsers map[string]pushBrowser // path -> keys
	status   map[string]int
	got      map[string][]pushMessage
	vapidKey []byte
}

func newFakePushService(t *testing.T, s *Server) *fakePushService {
	f := &fakePushService{t: t, browsers: map[string]pushBrowser{}, status: map[string]int{}, got: map[string][]pushMessage{}}
	f.ts = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		b, ok := f.browsers[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if st := f.status[r.URL.Path]; st != 0 {
			w.WriteHeader(st)
			return
		}
		if r.Header.Get("Content-Encoding") != "aes128gcm" || r.Header.Get("TTL") == "" {
			t.Errorf("push headers = %v", r.Header)
		}
		f.vapidKey = verifyVAPID(t, r.Header.Get("Authorization"), "https://push.example.com")
		body, _ := io.ReadAll(r.Body)
		plain, err := decryptPush(b.priv.Bytes(), b.auth, body)
		if err != nil {
			t.Errorf("decrypt push: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var m pushMessage
		if err := json.Unmarshal(plain, &m); err != nil {
			t.Errorf("push payload %q: %v", plain, err)
		}
		f.got[r.URL.Path] = append(f.got[r.URL.Path], m)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(f.ts.Close)
	// Every push service name dials the test server, whose certificate is
	// for example.com.
	tr := f.ts.Client().Transport.(*http.Transport).Clone()
	addr := f.ts.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	tr.DialTLSContext = nil
	tr.TLSClientConfig = &tls.Config{RootCAs: tr.TLSClientConfig.RootCAs, ServerName: "example.com"}
	s.pushClient = &http.Client{Transport: tr, Timeout: 5 * time.Second}
	return f
}

func (f *fakePushService) device(path string) (pushBrowser, string) {
	b := newPushBrowser(f.t)
	f.mu.Lock()
	f.browsers[path] = b
	f.mu.Unlock()
	return b, "https://push.example.com" + path
}

func (f *fakePushService) received(path string) []pushMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pushMessage(nil), f.got[path]...)
}

func pushTokens(t *testing.T, s *Server) (admin, reader string) {
	t.Helper()
	token := func(scopes ...string) string {
		raw, _ := json.Marshal(api.TokenCreateParams{Name: strings.Join(scopes, "-"), Scopes: scopes})
		res, err := s.tokenCreate(t.Context(), raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.(api.TokenCreateResult).Secret
	}
	return token("admin"), token("boxes:read", "boxes:write")
}

// Devices subscribe, are listed without their keys or endpoint, and
// unsubscribe; the VAPID key is made once and kept sealed; only admin tokens
// get in; endpoints that aren't public https URLs are refused.
func TestHTTPPushDevices(t *testing.T) {
	s := newTestServer(t)
	admin, reader := pushTokens(t, s)
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()

	var info api.PushInfo
	if err := json.Unmarshal(wantStatus(t, doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/push", admin, nil), http.StatusOK, "push info"), &info); err != nil {
		t.Fatal(err)
	}
	pub := mustB64(t, info.PublicKey)
	if _, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pub); err != nil || len(info.Devices) != 0 {
		t.Fatalf("info = %+v (%v); want a P-256 public key and no devices", info, err)
	}
	var sealed []byte
	if err := s.store.readDB.QueryRow(`SELECT key FROM push_vapid`).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	k, _ := s.store.vapidKey()
	raw, _ := k.Bytes()
	if bytes.Contains(sealed, raw) {
		t.Fatal("the VAPID private key is stored in the clear")
	}

	b := newPushBrowser(t)
	endpoint := "https://fcm.googleapis.com/fcm/send/abc123"
	var dev api.PushDevice
	if err := json.Unmarshal(wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/push/devices", admin, b.sub(endpoint, "Pixel")), http.StatusOK, "subscribe"), &dev); err != nil {
		t.Fatal(err)
	}
	if dev.ID != pushDeviceID(endpoint) || dev.Name != "Pixel" || dev.Service != "fcm.googleapis.com" {
		t.Fatalf("device = %+v", dev)
	}
	// The same endpoint again updates it, under the same ID.
	wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/push/devices", admin, b.sub(endpoint, "Pixel 9")), http.StatusOK, "resubscribe")

	body := wantStatus(t, doHTTPJSON(t, http.MethodGet, ts.URL+"/v1/push", admin, nil), http.StatusOK, "push info")
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatal(err)
	}
	if len(info.Devices) != 1 || info.Devices[0].ID != dev.ID || info.Devices[0].Name != "Pixel 9" || !bytes.Equal(mustB64(t, info.PublicKey), pub) {
		t.Fatalf("info = %+v; want the one device renamed and the same key", info)
	}
	for _, secret := range []string{"abc123", b.sub(endpoint, "").Keys.P256DH, base64.RawURLEncoding.EncodeToString(b.auth)} {
		if strings.Contains(string(body), secret) {
			t.Fatalf("GET /v1/push returns %q: %s", secret, body)
		}
	}
	var stored []byte
	if err := s.store.readDB.QueryRow(`SELECT sub FROM push_devices`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte("abc123")) || bytes.Contains(stored, b.auth) {
		t.Fatal("the subscription is stored in the clear")
	}

	// Refused: non-admin tokens, and endpoints or keys that aren't right.
	for _, r := range []struct{ method, path string }{{http.MethodGet, "/v1/push"}, {http.MethodPost, "/v1/push/devices"}, {http.MethodDelete, "/v1/push/devices/" + dev.ID}, {http.MethodPost, "/v1/notify/test"}} {
		wantStatus(t, doHTTPJSON(t, r.method, ts.URL+r.path, reader, b.sub(endpoint, "")), http.StatusForbidden, "non-admin "+r.path)
	}
	bad := []api.PushSubscribeParams{
		b.sub("http://fcm.googleapis.com/x", ""),
		b.sub("https://127.0.0.1/x", ""),
		b.sub("https://10.1.2.3/x", ""),
		b.sub("https://169.254.169.254/latest", ""),
		b.sub("https://[::1]:443/x", ""),
		b.sub("https://localhost:8443/x", ""),
		b.sub("https://user:pw@push.example.com/x", ""),
		{Endpoint: endpoint, Keys: api.PushKeys{P256DH: "AAAA", Auth: base64.RawURLEncoding.EncodeToString(b.auth)}},
		{Endpoint: endpoint, Keys: api.PushKeys{P256DH: b.sub(endpoint, "").Keys.P256DH, Auth: "AAAA"}},
	}
	for _, p := range bad {
		wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/push/devices", admin, p), http.StatusBadRequest, "subscribe "+p.Endpoint)
	}

	var del deletedHTTPResponse
	if err := json.Unmarshal(wantStatus(t, doHTTPJSON(t, http.MethodDelete, ts.URL+"/v1/push/devices/"+dev.ID, admin, nil), http.StatusOK, "unsubscribe"), &del); err != nil || !del.Deleted || del.ID != dev.ID {
		t.Fatalf("unsubscribe = %+v, %v", del, err)
	}
	wantStatus(t, doHTTPJSON(t, http.MethodDelete, ts.URL+"/v1/push/devices/"+dev.ID, admin, nil), http.StatusNotFound, "unsubscribe again")
	if devs, _ := s.store.pushDevices(); len(devs) != 0 {
		t.Fatalf("devices after unsubscribe = %+v", devs)
	}
}

// An alert reaches every device with notify.command unset, encrypted for it
// and signed with the machine's VAPID key; a device whose subscription is gone
// (404 or 410) is dropped, and another failure is recorded on the device.
func TestPushAlertFanOutAndDrop(t *testing.T) {
	s := newTestServer(t)
	f := newFakePushService(t, s)
	for _, name := range []string{"phone", "laptop", "gone", "broken"} {
		b, ep := f.device("/" + name)
		if _, err := s.pushSubscribe(b.sub(ep, name)); err != nil {
			t.Fatal(err)
		}
	}
	f.status["/gone"] = http.StatusGone
	f.status["/broken"] = http.StatusInternalServerError

	s.alert(api.Thread{Box: "b1", N: 2, Title: "claude", State: api.ThreadWaiting})
	eventually(t, "the alert on both devices", func() bool {
		return len(f.received("/phone")) == 1 && len(f.received("/laptop")) == 1
	})
	want := pushMessage{Title: "Agent wants you", Body: "b1/2: claude", Tag: "hutch-b1-2", URL: "/boxes/b1"}
	if got := f.received("/phone")[0]; got != want {
		t.Fatalf("push = %+v; want %+v", got, want)
	}
	info, err := s.pushInfo()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(f.vapidKey, mustB64(t, info.PublicKey)) {
		t.Fatal("pushes aren't signed with the machine's VAPID key")
	}
	eventually(t, "the gone device dropped and the failure recorded", func() bool {
		devs, _ := s.store.pushDevices()
		var ids []string
		broken := ""
		for _, d := range devs {
			ids = append(ids, d.Name)
			if d.Name == "broken" {
				broken = d.LastError
			}
		}
		return len(devs) == 3 && !strings.Contains(strings.Join(ids, ","), "gone") && strings.Contains(broken, "500")
	})

	// A finished agent too.
	s.alert(api.Thread{Box: "b1", N: 2, Title: "claude", State: api.ThreadExited})
	eventually(t, "the exit alert", func() bool { return len(f.received("/phone")) == 2 })
	if got := f.received("/phone")[1]; got.Title != "Agent exited" || got.URL != "/boxes/b1" {
		t.Fatalf("exit push = %+v", got)
	}

	// A 404 drops a device too.
	f.mu.Lock()
	f.status["/laptop"] = http.StatusNotFound
	f.mu.Unlock()
	res := s.pushAll(t.Context(), pushMessage{Title: "x"})
	if res.Devices != 3 || res.Sent != 1 || res.Dropped != 1 || len(res.Errors) != 1 {
		t.Fatalf("pushAll = %+v; want 1 sent, 1 dropped, 1 error", res)
	}
}

// POST /v1/notify/test pushes to every device, with notify.command unset and
// with it set, and refuses only when neither is there.
func TestHTTPNotifyTestPushes(t *testing.T) {
	s := newTestServer(t)
	admin, _ := pushTokens(t, s)
	ts := httptest.NewServer(s.HTTPHandler())
	defer ts.Close()
	f := newFakePushService(t, s)

	wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/notify/test", admin, nil), http.StatusBadRequest, "nothing to notify")

	b, ep := f.device("/phone")
	if _, err := s.pushSubscribe(b.sub(ep, "phone")); err != nil {
		t.Fatal(err)
	}
	var res api.NotifyTestResult
	if err := json.Unmarshal(wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/notify/test", admin, nil), http.StatusOK, "push only"), &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Command || res.Push.Devices != 1 || res.Push.Sent != 1 {
		t.Fatalf("push-only test = %+v", res)
	}
	if got := f.received("/phone"); len(got) != 1 || got[0].Tag != "hutch-test" || got[0].Body != "Notifications from your machine work." {
		t.Fatalf("pushes = %+v", got)
	}

	out := filepath.Join(t.TempDir(), "ran")
	if _, _, err := s.store.putConfig("user", 0, "version = 1\nnotify.command = 'echo ran >> "+out+"'\n"); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(wantStatus(t, doHTTPJSON(t, http.MethodPost, ts.URL+"/v1/notify/test", admin, nil), http.StatusOK, "both"), &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || !res.Command || res.Push.Sent != 1 || len(f.received("/phone")) != 2 {
		t.Fatalf("command and push test = %+v", res)
	}
	if b, err := os.ReadFile(out); err != nil || strings.TrimSpace(string(b)) != "ran" {
		t.Fatalf("notify.command ran %q, %v; want once", b, err)
	}

	// A push that fails makes the test fail, with the reason.
	f.mu.Lock()
	f.status["/phone"] = http.StatusBadRequest
	f.mu.Unlock()
	raw, err := s.notifyTest(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res := raw.(api.NotifyTestResult); res.OK || len(res.Push.Errors) != 1 || !strings.Contains(res.Push.Errors[0], "400") {
		t.Fatalf("failing push test = %+v", res)
	}
	if _, _, err := s.store.putConfig("user", 1, "version = 1\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.deletePushDevice(pushDeviceID(ep)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.notifyTest(t.Context(), nil, nil); rpc.KindOf(err) != rpc.Invalid {
		t.Fatalf("notifyTest with nothing to notify: %v; want invalid", err)
	}
}

// The push client never dials the machine or a private network, whatever a
// name resolves to.
func TestPushClientRefusesPrivateAddresses(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) }))
	defer ts.Close()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	b := newPushBrowser(t)
	_, port, _ := net.SplitHostPort(ts.Listener.Addr().String())
	// validPushEndpoint would refuse this name; sendPush's own check does too.
	if _, err := sendPush(t.Context(), pushHTTPClient(), k, pushSub{Endpoint: "https://127.0.0.1:" + port + "/x", P256DH: b.priv.PublicKey().Bytes(), Auth: b.auth}, []byte("{}")); err == nil {
		t.Fatal("pushed to a loopback endpoint")
	}
	// A public-looking name that resolves to loopback is refused at the dial.
	resp, err := pushHTTPClient().Get(ts.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("the push client dialed loopback")
	}
	if !strings.Contains(err.Error(), "not reachable") {
		t.Fatalf("err = %v; want the dial refused", err)
	}
}
