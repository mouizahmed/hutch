//go:build linux

package worker

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/keys"
)

func TestAllowRulesValidation(t *testing.T) {
	got := allowRules([]string{"1.1.1.1:443", "8.8.8.8:1", "8.8.4.4:65535"})
	wantLines := []string{
		"-A FORWARD -i tap0 -d 1.1.1.1/32 -p tcp --dport 443 -j ACCEPT",
		"-A FORWARD -i tap0 -d 8.8.8.8/32 -p tcp --dport 1 -j ACCEPT",
		"-A FORWARD -i tap0 -d 8.8.4.4/32 -p tcp --dport 65535 -j ACCEPT",
	}
	for _, want := range wantLines {
		if !strings.Contains(got, want) {
			t.Errorf("missing expected rule %q in:\n%s", want, got)
		}
	}

	bad := []string{
		"1.1.1.1:80\n-A FORWARD -j ACCEPT",
		"1.1.1.1:80 -j ACCEPT",
		"1.1.1.1:80;id",
		"1.1.1.1:0",
		"1.1.1.1:-1",
		"1.1.1.1:65536",
		"1.1.1.1:999999",
		"1.1.1.1:https",
		"1.1.1.1:",
		"not-a-host-port",
	}
	if out := allowRules(bad); out != "" {
		t.Errorf("expected empty rules for invalid/injected ports, got:\n%s", out)
	}
}

func TestAllowRulesBlockedAddresses(t *testing.T) {
	blockedTargets := []string{
		"10.11.0.1:80",
		"10.12.0.1:80",
		"169.254.169.254:80",
		"168.63.129.16:80",
		"127.0.0.1:8080",
		"0.0.0.0:80",
		"224.0.0.1:5353",
		"224.0.0.251:5353",
	}
	for addr := range hostIPs() {
		blockedTargets = append(blockedTargets, netip.AddrPortFrom(addr, 8080).String())
	}
	if out := allowRules(blockedTargets); out != "" {
		t.Errorf("expected empty rules for blocked addresses, got:\n%s", out)
	}
}

func TestBuildFilterRulesAllowlistAndOpen(t *testing.T) {
	openRules := buildFilterRules(nil, "open")
	if !strings.Contains(openRules, "-A FORWARD -i tap0 -d 10.0.0.0/8 -j DROP") {
		t.Fatalf("open rules missing private CIDR drop:\n%s", openRules)
	}
	if !strings.Contains(openRules, "-A FORWARD -i tap0 -d 168.63.129.16/32 -j DROP") {
		t.Fatalf("open rules let a box reach Azure's WireServer:\n%s", openRules)
	}
	if strings.Contains(openRules, "-A FORWARD -i tap0 -j DROP\n") {
		t.Fatalf("open rules must not drop all FORWARD traffic:\n%s", openRules)
	}

	alRules := buildFilterRules([]string{"1.1.1.1:443"}, "allowlist")
	if !strings.Contains(alRules, "-A FORWARD -i tap0 -d 1.1.1.1/32 -p tcp --dport 443 -j ACCEPT") {
		t.Fatalf("allowlist rules missing explicit allow rule:\n%s", alRules)
	}
	if !strings.Contains(alRules, "-A FORWARD -i tap0 -j DROP\n") {
		t.Fatalf("allowlist rules must drop all other direct FORWARD egress:\n%s", alRules)
	}

	// Nothing a box sends is let through for being on an open connection, or a
	// tighter policy would leave those open.
	for _, rules := range []string{openRules, alRules} {
		for _, line := range strings.Split(rules, "\n") {
			if strings.Contains(line, "ESTABLISHED") && !strings.Contains(line, "! -i tap0") && !strings.Contains(line, "--ctdir REPLY") {
				t.Errorf("rule accepts what a box sends on any open connection: %q", line)
			}
		}
	}

	denyRules := buildFilterRules(nil, "deny")
	if !strings.Contains(denyRules, "-A FORWARD -i tap0 -j DROP\n") {
		t.Fatalf("deny rules must drop all direct FORWARD egress:\n%s", denyRules)
	}
}

// A restricted box hears nothing on a connection it opened, but from allowed targets.
func TestBuildFilterRulesCutBothWays(t *testing.T) {
	const drop = "-A FORWARD ! -i tap0 -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j DROP\n"
	const answer = "-A FORWARD ! -i tap0 -s 1.1.1.1/32 -p tcp --sport 443 -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT\n"
	for _, mode := range []string{"deny", "allowlist"} {
		rules := buildFilterRules([]string{"1.1.1.1:443"}, keys.EgressMode(mode))
		allowed, cut, open := strings.Index(rules, answer), strings.Index(rules, drop), strings.Index(rules, "-A FORWARD ! -i tap0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT")
		if allowed < 0 || cut < allowed || open < cut {
			t.Errorf("%s: want the allowed target's answers, then the drop, then the accept:\n%s", mode, rules)
		}
	}
	if rules := buildFilterRules(nil, "open"); strings.Contains(rules, drop) {
		t.Errorf("open rules drop what answers a box:\n%s", rules)
	}
}
