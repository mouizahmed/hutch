package keys

import (
	"fmt"
	"net"
	"strings"
)

const (
	EgressOpen      = "open"
	EgressAllowlist = "allowlist"
	EgressDeny      = "deny"
)

// EgressPolicy controls which outbound hosts a box may reach through the proxy.
// When Mode is "allowlist", only domains matching Domains (plus hosts belonging
// to logins granted to the box and explicit network.allow targets) are permitted.
// When Mode is "deny", only hosts belonging to granted logins and explicit
// network.allow targets are permitted.
type EgressPolicy struct {
	Mode    string   `json:"mode,omitempty"`
	Domains []string `json:"domains,omitempty"`
}

// Allowlist reports whether this policy restricts outbound egress to an allowlist.
func (p EgressPolicy) Allowlist() bool {
	return strings.EqualFold(strings.TrimSpace(p.Mode), EgressAllowlist)
}

// Deny reports whether this policy denies all outbound egress except granted
// login hosts and explicit network.allow targets.
func (p EgressPolicy) Deny() bool {
	return strings.EqualFold(strings.TrimSpace(p.Mode), EgressDeny)
}

// Restricted reports whether direct outbound egress must be blocked at the
// netns level (either allowlist or deny mode).
func (p EgressPolicy) Restricted() bool {
	return p.Allowlist() || p.Deny()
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
	if !p.Restricted() {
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
	if p.Deny() {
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
