package server

import (
	"cmp"
	"context"
	"slices"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// noAdminKey marks a request whose API token lacks admin: it can't give a box
// a looser network than it would get on its own.
type noAdminKey struct{}

var errLooserNetwork = rpc.Errorf(rpc.Forbidden, "forbidden: a token without admin can ask for a stricter network than the copy would get, not a looser one")

// copyNetwork gives p, a copy of box src, its network policy. Unasked, that's
// src's, and no looser than its environment e (zero outside one) is now. A
// request may name another mode or other domains; one of the two it leaves out
// stays.
func (s *Server) copyNetwork(ctx context.Context, src api.Box, e api.Environment, p *api.ForkParams) error {
	egress, domains, inbound := s.store.boxNetwork(src.ID)
	if egress == "" {
		return noNetworkRecord(src.ID)
	}
	have := keys.EgressPolicy{Mode: egress, Domains: domains}
	if e.ID != "" {
		now, err := s.environmentNetwork(e)
		if err != nil {
			return err
		}
		if now.Mode != "" {
			have = stricter(have, now)
		}
	}
	want := have
	if p.Egress != "" || len(p.Domains) > 0 {
		want = keys.EgressPolicy{Mode: cmp.Or(p.Egress, have.Mode), Domains: p.Domains}
		if len(want.Domains) == 0 && want.Mode == keys.EgressAllowlist && have.Mode == keys.EgressAllowlist {
			want.Domains = have.Domains
		}
		var err error
		if want.Mode, want.Domains, err = validateEgressRequest(string(want.Mode), want.Domains); err != nil {
			return rpc.Errorf(rpc.Invalid, "%v", err)
		}
		if limited, _ := ctx.Value(noAdminKey{}).(bool); limited && !within(want, have) {
			return errLooserNetwork
		}
	}
	p.Egress, p.Domains = want.Mode, want.Domains
	p.Allow, p.Inbound = s.store.boxAllow(src.ID), inbound
	return nil
}

// environmentNetwork is the policy environment e asks of its boxes now; a zero
// mode when it asks none. An isolated one asks deny unless it says otherwise.
func (s *Server) environmentNetwork(e api.Environment) (p keys.EgressPolicy, err error) {
	if e.Isolated {
		p.Mode, p.Domains, err = s.isolatedNetwork(e)
		return p, err
	}
	text, err := s.environmentTOML(e)
	if err == nil {
		p.Mode, p.Domains, err = s.environmentEgress(e, text)
	}
	return p, err
}

// egressRank places a mode among network.egress's values, strictest first.
func egressRank(m keys.EgressMode) int {
	return slices.Index(config.Lookup([]string{"network", "egress"}).Enum, string(m))
}

// within reports whether policy a allows nothing that b doesn't.
func within(a, b keys.EgressPolicy) bool {
	if ra, rb := egressRank(a.Mode), egressRank(b.Mode); ra != rb {
		return ra < rb
	}
	return a.Mode != keys.EgressAllowlist || !slices.ContainsFunc(a.Domains, func(d string) bool { return !covers(b, d) })
}

// covers reports whether allowlist p reaches domain d and its subdomains.
func covers(p keys.EgressPolicy, d string) bool {
	return slices.ContainsFunc(p.Domains, func(domain string) bool { return config.UnderDomain(d, domain) })
}

// stricter is what both a and b allow.
func stricter(a, b keys.EgressPolicy) keys.EgressPolicy {
	if ra, rb := egressRank(a.Mode), egressRank(b.Mode); ra < rb {
		return a
	} else if rb < ra {
		return b
	}
	if a.Mode != keys.EgressAllowlist {
		return a
	}
	both := keys.EgressPolicy{Mode: a.Mode}
	for _, pair := range [][2]keys.EgressPolicy{{a, b}, {b, a}} {
		for _, d := range pair[0].Domains {
			if covers(pair[1], d) && !slices.Contains(both.Domains, d) {
				both.Domains = append(both.Domains, d)
			}
		}
	}
	return both
}
