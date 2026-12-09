package keys

import (
	"fmt"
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

// EgressPolicy controls which outbound hosts a box may reach through the proxy.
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
