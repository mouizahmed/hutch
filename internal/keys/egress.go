package keys

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
)

// EgressMode is how far a box may reach outward. Stored policies leave it empty
// for the default, open.
type EgressMode string

const (
	EgressOpen EgressMode = "open"
	// EgressAllowlist: only Domains, granted logins' hosts, and network.allow.
	EgressAllowlist EgressMode = "allowlist"
	// EgressDeny: only granted logins' hosts and network.allow.
	EgressDeny EgressMode = "deny"
)

// ParseEgressMode reads a mode as a person writes it: any case, and empty for open.
func ParseEgressMode(s string) (EgressMode, error) {
	switch m := EgressMode(strings.ToLower(strings.TrimSpace(s))); m {
	case "":
		return EgressOpen, nil
	case EgressOpen, EgressAllowlist, EgressDeny:
		return m, nil
	}
	return "", fmt.Errorf("invalid egress mode %q (want \"open\", \"deny\", or \"allowlist\")", s)
}

// Restricted reports whether direct outbound traffic is blocked at the netns,
// leaving only what the proxy lets through.
func (m EgressMode) Restricted() bool { return m == EgressAllowlist || m == EgressDeny }

type EgressPolicy struct {
	Mode    EgressMode `json:"mode,omitempty"`
	Domains []string   `json:"domains,omitempty"`
}

// NormalizeDomain normalizes a domain allowlist entry (lowercased, trimmed,
// trailing dot stripped, optional leading "*." preserved).
func NormalizeDomain(d string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(d))
	s = strings.TrimSuffix(s, ".")
	if s == "" {
		return "", fmt.Errorf("empty domain")
	}
	if s == "*" || s == "*." {
		return "", fmt.Errorf("wildcard %q is not allowed in network.domains; use network.egress = \"open\" instead", d)
	}
	bare := strings.TrimPrefix(s, "*.")
	if bare == "" || strings.ContainsAny(bare, "/*: \t\r\n") {
		return "", fmt.Errorf("invalid domain %q", d)
	}
	if net.ParseIP(bare) != nil {
		return "", fmt.Errorf("network.domains expects DNS names, not IP %q (use network.allow for host:port)", d)
	}
	if strings.HasPrefix(bare, ".") || strings.Contains(bare, "..") {
		return "", fmt.Errorf("invalid domain %q", d)
	}
	return s, nil
}

// AllowsHost reports whether host:port is permitted by the allowlist policy,
// given the box's explicit network.allow host:port targets and whether the host
// matches a login granted to this box.
func (p EgressPolicy) AllowsHost(host, port string, allow []string, hasGrantedLogin bool) bool {
	if !p.Mode.Restricted() {
		return true
	}
	if hasGrantedLogin {
		return true
	}
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return false
	}
	// Explicit network.allow host:port entries are permitted even in restricted modes.
	for _, target := range allow {
		ah, ap, err := net.SplitHostPort(strings.TrimSpace(target))
		if err != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSuffix(ah, "."), host) && ap == port {
			return true
		}
	}
	if p.Mode == EgressDeny {
		return false
	}
	// Raw IP literals cannot match DNS domain rules.
	if net.ParseIP(host) != nil {
		return false
	}
	for _, raw := range p.Domains {
		norm, err := NormalizeDomain(raw)
		if err != nil {
			continue
		}
		if matchDomainPattern(host, norm) {
			return true
		}
	}
	return false
}

// matchDomainPattern matches host against pattern:
//   - "example.com" matches "example.com" and any subdomain "a.example.com"
//   - "*.example.com" matches any subdomain "a.example.com" (and "example.com" itself)
func matchDomainPattern(host, pattern string) bool {
	base := strings.TrimPrefix(pattern, "*.")
	return host == base || strings.HasSuffix(host, "."+base)
}

// tunnelName is the name a tunnel to host:port must be for, empty if any will
// do: only one let through by Domains is held to it, not network.allow's.
func (p EgressPolicy) tunnelName(host, port string, allow []string) string {
	if p.Mode != EgressAllowlist || (EgressPolicy{Mode: EgressDeny}).AllowsHost(host, port, allow, false) {
		return ""
	}
	return strings.TrimSuffix(host, ".")
}

// namedFor reads conn's opening bytes and returns it whole if they are SSH's, or
// a TLS handshake that asks for name. A server that fronts many sites would
// otherwise serve any of them over a tunnel opened for one.
func namedFor(conn net.Conn, name string) (io.Reader, error) {
	var seen bytes.Buffer
	in := io.TeeReader(conn, &seen)
	first := make([]byte, 4)
	if _, err := io.ReadFull(in, first); err != nil {
		return nil, err
	}
	if string(first) != "SSH-" {
		parsed := errors.New("parsed")
		var asked string
		err := tls.Server(helloConn{conn, io.MultiReader(bytes.NewReader(first), in)}, &tls.Config{
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				asked = hello.ServerName
				return nil, parsed
			},
		}).Handshake()
		if !errors.Is(err, parsed) {
			return nil, fmt.Errorf("neither TLS nor SSH: %w", err)
		}
		if !strings.EqualFold(asked, name) {
			return nil, fmt.Errorf("TLS for %q", asked)
		}
	}
	return io.MultiReader(&seen, conn), nil
}

// helloConn reads a handshake from r and answers nothing.
type helloConn struct {
	net.Conn
	r io.Reader
}

func (c helloConn) Read(b []byte) (int, error) { return c.r.Read(b) }
func (c helloConn) Write([]byte) (int, error)  { return 0, io.ErrClosedPipe }
