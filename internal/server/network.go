package server

import (
	"cmp"
	"context"
	"net"
	"slices"
	"strconv"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/keys"
	"github.com/mouizahmed/hutch/internal/rpc"
)

// noAdminKey marks a request whose API token lacks admin: it can't give a box
// a looser network than it has or would get on its own.
type noAdminKey struct{}

var errLooserNetwork = rpc.Errorf(rpc.Forbidden, "forbidden: a token without admin can only make a box's network stricter, not looser")

// copyNetwork gives p, a box made from box src, its network policy. Unasked,
// that's src's, and no looser than its environment e (zero outside one) asks
// now, network.allow included; with settings, no looser than a new box of e
// would be either, your settings' policy too. A
// request may name another mode or other domains; one of the two it leaves out
// stays.
func (s *Server) copyNetwork(ctx context.Context, src api.Box, e api.Environment, settings bool, p *api.ForkParams) error {
	egress, domains, inbound := s.store.boxNetwork(src.ID)
	if egress == "" {
		return noNetworkRecord(src.ID)
	}
	have := keys.EgressPolicy{Mode: egress, Domains: domains}
	allow := s.store.boxAllow(src.ID)
	if e.ID != "" {
		now, allowed, err := s.environmentNetwork(e)
		if err != nil {
			return err
		}
		if settings {
			if now, _, err = s.newNetwork(ctx, e, "", nil); err != nil {
				return err
			}
		}
		if now.Mode != "" {
			have = stricter(have, now)
		}
		allow = slices.DeleteFunc(allow, func(a string) bool { return !slices.Contains(allowed, a) })
	}
	want, err := askedNetwork(ctx, have, p.Egress, p.Domains)
	if err != nil {
		return err
	}
	p.Egress, p.Domains = want.Mode, want.Domains
	p.Allow, p.Inbound = allow, inbound
	return nil
}

// newNetwork is the policy and network.allow of a new box of environment e
// (zero outside one) that isn't a copy of a box: settledNetwork's, as far as
// egress and domains, what the request asks for, don't change it.
func (s *Server) newNetwork(ctx context.Context, e api.Environment, egress keys.EgressMode, domains []string) (keys.EgressPolicy, []string, error) {
	var text []byte
	if e.ID != "" {
		var err error
		if text, err = s.environmentTOML(e); err != nil {
			return keys.EgressPolicy{}, nil, err
		}
	}
	have, allow, _, err := s.settledNetwork(e, text)
	if err != nil {
		return keys.EgressPolicy{}, nil, err
	}
	want, err := askedNetwork(ctx, have, egress, domains)
	return want, allow, err
}

// settledNetwork is what a new box of environment e (zero outside one) reaches
// unasked: what e's hutch.toml text asks for, as far as your settings and grants
// allow, and else your settings'. An isolated environment's box is denied
// unless text says otherwise. named says text picks the mode. Other settings a
// box takes from these files can be resolved here too.
func (s *Server) settledNetwork(e api.Environment, text []byte) (p keys.EgressPolicy, allow []string, named bool, err error) {
	base, err := s.settings()
	if err != nil {
		return p, nil, false, err
	}
	docs := []*config.Doc{base.Doc(config.Machine), base.Doc(config.User)}
	if len(text) > 0 {
		doc, err := config.Parse(config.Environment, "hutch.toml", text)
		if err != nil {
			return p, nil, false, err
		}
		docs = append(docs, doc)
	}
	cfg := config.New(docs...)
	if e.ID != "" {
		cfg.EnvironmentID = grantsID(e)
	}
	set, err := cfg.Get("network.egress")
	if err != nil {
		return p, nil, false, err
	}
	named = set.Layer == config.Environment
	p.Mode = keys.EgressMode(cfg.String("network.egress"))
	if e.Isolated && !named {
		p.Mode = keys.EgressDeny
	}
	if p.Mode == keys.EgressAllowlist {
		p.Domains = cfg.List("network.domains")
	}
	allow = cfg.List("network.allow")
	return p, allow, named, checkAllow(allow)
}

// checkAllow checks network.allow entries are host:port.
func checkAllow(allow []string) error {
	for _, a := range allow {
		host, port, err := net.SplitHostPort(a)
		if n, perr := strconv.Atoi(port); err != nil || host == "" || perr != nil || n < 1 || n > 65535 {
			return rpc.Errorf(rpc.Invalid, "network.allow %q: want host:port", a)
		}
	}
	return nil
}

// askedNetwork is have as a request for egress or domains changes it. One of
// the two it leaves out stays. A token without admin can only be stricter.
func askedNetwork(ctx context.Context, have keys.EgressPolicy, egress keys.EgressMode, domains []string) (keys.EgressPolicy, error) {
	if egress == "" && len(domains) == 0 {
		return have, nil
	}
	want := keys.EgressPolicy{Mode: cmp.Or(egress, have.Mode), Domains: domains}
	if len(want.Domains) == 0 && want.Mode == keys.EgressAllowlist && have.Mode == keys.EgressAllowlist {
		want.Domains = have.Domains
	}
	var err error
	if want.Mode, want.Domains, err = validateEgressRequest(string(want.Mode), want.Domains); err != nil {
		return want, rpc.Errorf(rpc.Invalid, "%v", err)
	}
	if want.Mode != keys.EgressAllowlist && len(want.Domains) > 0 {
		return want, rpc.Errorf(rpc.Invalid, "domains limit a box only with egress \"allowlist\", and this one would be %q", want.Mode)
	}
	return want, mayChange(ctx, have, want)
}

// mayChange refuses a request without admin that makes a policy looser.
func mayChange(ctx context.Context, have, want keys.EgressPolicy) error {
	if limited, _ := ctx.Value(noAdminKey{}).(bool); limited && !within(want, have) {
		return errLooserNetwork
	}
	return nil
}

// environmentNetwork is what environment e asks of its boxes now: the policy,
// with a zero mode when it asks none (which an isolated one never does), and
// the network.allow it and your grants give them.
func (s *Server) environmentNetwork(e api.Environment) (keys.EgressPolicy, []string, error) {
	text, err := s.environmentTOML(e)
	if err != nil {
		return keys.EgressPolicy{}, nil, err
	}
	p, allow, named, err := s.settledNetwork(e, text)
	if !named && !e.Isolated {
		p = keys.EgressPolicy{}
	}
	return p, allow, err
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
