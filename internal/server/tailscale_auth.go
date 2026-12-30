package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/net/tsaddr"

	"github.com/mouizahmed/hutch/internal/api"
)

// Tailscale identity sign-in (api.tailscale_allow). A request over the tailnet,
// through the lead's own node or from a Tailscale address on api.listen, is
// checked with Tailscale's WhoIs against the allowlist. A caller outside it is
// refused, whatever token it brings, and so is one Tailscale can't identify. An
// allowed caller with no token is the operator; one with a token keeps that
// token's scopes. The lead's own machine is never signed in this way: any
// process there can call from its address, whoever runs it. With the allowlist
// empty, none of this applies.

type tailscaleIdentity struct {
	Login string   `json:"login,omitempty" doc:"The user's Tailscale login; empty for a tagged node, which belongs to no user"`
	Node  string   `json:"node" doc:"The calling device's Tailscale name"`
	Tags  []string `json:"tags,omitempty" doc:"The calling device's tags, like tag:ops"`
}

func (t *tailscaleIdentity) String() string {
	if len(t.Tags) > 0 {
		return fmt.Sprintf("%s (%s)", t.Node, strings.Join(t.Tags, ", "))
	}
	return t.Login
}

type whoIsFunc func(ctx context.Context, viaNode bool, remoteAddr string) (*apitype.WhoIsResponse, error)

type tailscaleCallerKey struct{}

func tailscaleCaller(r *http.Request) *tailscaleIdentity {
	id, _ := r.Context().Value(tailscaleCallerKey{}).(*tailscaleIdentity)
	return id
}

func tailnetPeer(r *http.Request) (viaNode, ok bool) {
	if viaTailnet(r) {
		return true, true
	}
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	return false, err == nil && tsaddr.IsTailscaleIP(ap.Addr())
}

func (s *Server) whoIs(ctx context.Context, viaNode bool, remoteAddr string) (*apitype.WhoIsResponse, bool, error) {
	from, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return nil, false, err
	}
	ip := from.Addr().Unmap()
	key := fmt.Sprint(viaNode, " ", ip) // the caller, not its ephemeral port
	s.whoIsMu.Lock()
	cached, ok := s.whoIsCache[key]
	s.whoIsMu.Unlock()
	if ok && time.Since(cached.at) < whoIsTTL {
		return cached.who, cached.own, nil
	}
	who, err := s.whoIsFn(ctx, viaNode, remoteAddr)
	if err != nil {
		return nil, false, err
	}
	own, err := s.ownAddrsFn(ctx, viaNode)
	if err != nil {
		log.Printf("tailscale: can't tell whether %s is this machine, so it needs a token: %v", ip, err)
		return who, true, nil
	}
	e := whoIsEntry{who: who, own: slices.Contains(own, ip), at: time.Now()}
	s.whoIsMu.Lock()
	if s.whoIsCache == nil || len(s.whoIsCache) > 1024 {
		s.whoIsCache = map[string]whoIsEntry{}
	}
	s.whoIsCache[key] = e
	s.whoIsMu.Unlock()
	return e.who, e.own, nil
}

// whoIsTTL is how long a caller's Tailscale identity is reused: every console
// request is checked, and asking tailscaled each time costs about 0.1 s.
const whoIsTTL = 30 * time.Second

type whoIsEntry struct {
	who *apitype.WhoIsResponse
	own bool // the lead's own machine
	at  time.Time
}

func (s *Server) lookupWhoIs(ctx context.Context, viaNode bool, remoteAddr string) (*apitype.WhoIsResponse, error) {
	lc := &local.Client{}
	if viaNode {
		s.tailnetMu.Lock()
		n := s.tailnetNode
		s.tailnetMu.Unlock()
		if n == nil {
			return nil, errors.New("the lead's tailnet node isn't running")
		}
		var err error
		if lc, err = n.srv.LocalClient(); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	who, err := lc.WhoIs(ctx, remoteAddr)
	if err == nil && (who.Node == nil || who.UserProfile == nil) {
		err = errors.New("WhoIs answered with no node or user")
	}
	return who, err
}

// ownAddrs is every address a process on the lead's machine can call from: the
// machine's own, and through the lead's node also that node's and those of the
// machine's tailscaled, which has no interface when it runs in userspace.
func (s *Server) ownAddrs(ctx context.Context, viaNode bool) ([]netip.Addr, error) {
	ifs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var own []netip.Addr
	for _, a := range ifs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			own = append(own, p.Addr())
		}
	}
	if !viaNode {
		return own, nil
	}
	s.tailnetMu.Lock()
	n := s.tailnetNode
	s.tailnetMu.Unlock()
	if n == nil {
		return nil, errors.New("the lead's tailnet node isn't running")
	}
	ip4, ip6 := n.srv.TailscaleIPs()
	own = append(own, ip4, ip6)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st, err := (&local.Client{}).StatusWithoutPeers(ctx)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return own, nil // the machine has no tailscaled
	}
	if err != nil {
		return nil, err
	}
	return append(own, st.TailscaleIPs...), nil
}

// matchTailscale is the caller's identity and whether allow lets it in. A
// tagged node matches only tag: entries and an untagged one only logins, so
// neither passes for the other.
func matchTailscale(allow []string, who *apitype.WhoIsResponse) (tailscaleIdentity, bool) {
	n := who.Node
	id := tailscaleIdentity{Node: cmp.Or(n.ComputedName, strings.TrimSuffix(n.Name, "."))}
	if n.IsTagged() {
		id.Tags = slices.Clone(n.Tags)
	} else {
		id.Login = who.UserProfile.LoginName
	}
	for _, a := range allow {
		if strings.HasPrefix(a, "tag:") {
			if slices.Contains(id.Tags, a) {
				return id, true
			}
		} else if id.Login != "" && strings.EqualFold(a, id.Login) {
			return id, true
		}
	}
	return id, false
}

// accessRefusal is why tailnetAccess kept a caller out. final is a definite
// no, not a failure to find out.
type accessRefusal struct {
	status    int
	code, msg string
	final     bool
}

func (e *accessRefusal) Error() string { return e.msg }

// tailnetAccess is whether api.tailscale_allow lets a tailnet caller in. id is
// nil when the allowlist is empty.
func (s *Server) tailnetAccess(ctx context.Context, viaNode bool, remoteAddr string) (id *tailscaleIdentity, own bool, no *accessRefusal) {
	cfg, err := s.settings()
	if err != nil {
		return nil, false, &accessRefusal{status: http.StatusServiceUnavailable, msg: "can't read api.tailscale_allow: " + err.Error()}
	}
	allow := cfg.List("api.tailscale_allow")
	if len(allow) == 0 {
		return nil, false, nil
	}
	who, own, err := s.whoIs(ctx, viaNode, remoteAddr)
	if err != nil {
		return nil, false, &accessRefusal{http.StatusForbidden, "tailscale_unverified",
			"Tailscale can't say who is calling, and api.tailscale_allow refuses callers it can't identify: " + err.Error(),
			errors.Is(err, local.ErrPeerNotFound)}
	}
	match, ok := matchTailscale(allow, who)
	if !ok {
		return nil, false, &accessRefusal{http.StatusForbidden, "tailscale_forbidden",
			fmt.Sprintf("%s isn't in api.tailscale_allow", match.String()), true}
	}
	return &match, own, nil
}

func (s *Server) tailscaleGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		viaNode, peer := tailnetPeer(r)
		if !peer {
			next.ServeHTTP(w, r)
			return
		}
		// Watched from before the check, so a change during it is seen (signIn).
		r = r.WithContext(context.WithValue(r.Context(), accessSinceKey{}, s.store.accessWatch()))
		id, own, no := s.tailnetAccess(r.Context(), viaNode, r.RemoteAddr)
		if no != nil {
			writeJSONErrorCode(w, no.status, no.code, no.msg)
			return
		}
		if id != nil && !own {
			r = r.WithContext(context.WithValue(r.Context(), tailscaleCallerKey{}, id))
		}
		next.ServeHTTP(w, r)
	})
}

// tailscaleTokenPrefix starts the ID of the token an allowed Tailscale caller
// with no token of its own acts as. It's never stored.
const tailscaleTokenPrefix = "tailscale:"

func (t *tailscaleIdentity) token() *api.APIToken {
	return &api.APIToken{ID: tailscaleTokenPrefix + t.String(), Name: "Tailscale: " + t.String(), Scopes: []string{"admin"}, Created: time.Now().UTC()}
}

// sameSiteBrowserRequest reports whether r could only have come from this
// origin, or not from a browser at all: what a SameSite=Strict cookie gives
// the console's session, for requests Tailscale identity signs in.
func sameSiteBrowserRequest(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return sameOriginAllowed(r)
	}
	return false
}
