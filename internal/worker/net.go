//go:build linux

package worker

import (
	"bytes"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/mouizahmed/hutch/internal/keys"
)

// Every box sees the same guest network; only the netns and veth addresses differ per slot.
const (
	guestIP  = "169.254.0.22"
	tapIP    = "169.254.0.21"
	guestMAC = "02:FC:00:00:00:05"
	// The same in every netns: a restored guest still has the gateway's MAC from its
	// snapshot in its ARP cache, and a new one would cut it off until that entry expires.
	tapMAC    = "02:FC:00:00:00:01"
	bootIPArg = "ip=" + guestIP + "::" + tapIP + ":255.255.255.252::eth0:off"
	maxSlot   = 32766
)

// Ranges a box must never reach: the worker's LAN, other private networks, link-local
// (including cloud metadata at 169.254.169.254), the slot networks themselves, and
// Azure's WireServer, a public address that hands a VM its secrets.
var blocked = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16", "168.63.129.16/32"}

type slot int

const netnsDir = "/var/run/netns"

func (s slot) netns() string    { return fmt.Sprintf("hutch%d", s) }
func (s slot) vethHost() string { return fmt.Sprintf("hv%d", s) }
func (s slot) vethPeer() string { return fmt.Sprintf("hp%d", s) }
func (s slot) hostIP() string   { return fmt.Sprintf("10.12.%d.%d", int(s)*2/256, int(s)*2%256) }
func (s slot) peerIP() string   { return fmt.Sprintf("10.12.%d.%d", (int(s)*2+1)/256, (int(s)*2+1)%256) }

// ReachIP is the worker-local address that is DNATed to the box's guest.
func (s slot) ReachIP() string { return fmt.Sprintf("10.11.%d.%d", int(s)/256, int(s)%256) }

// forwardDrop stops anything but the worker itself from opening connections into
// a box, as a neighbour that routes box addresses to the worker would.
func (s slot) forwardDrop() []string {
	return []string{"FORWARD", "-o", s.vethHost(), "-m", "conntrack", "--ctstate", "NEW", "-j", "DROP"}
}

// inputDrop stops a box from opening connections to the worker itself.
func (s slot) inputDrop() []string {
	return []string{"INPUT", "-i", s.vethHost(), "-m", "conntrack", "--ctstate", "NEW", "-j", "DROP"}
}

func (s slot) netnsPath() string { return netnsDir + "/" + s.netns() }

// A gVisor box's sandbox sits in its own netns behind the slot's: gVisor's network
// stack takes over every interface in its netns, so the slot's veth, NAT, and
// rules can't share one with it. The box netns holds only eth0, at the guest address.
func (s slot) boxNetns() string     { return s.netns() + "b" }
func (s slot) boxNetnsPath() string { return netnsDir + "/" + s.boxNetns() }

func run(name string, args ...string) error {
	return runInput("", name, args...)
}

func uplink() (string, error) {
	out, err := exec.Command("ip", "-o", "route", "show", "default").Output()
	if err != nil {
		return "", err
	}
	f := strings.Fields(string(out))
	for i := 0; i+1 < len(f); i++ {
		if f[i] == "dev" {
			return f[i+1], nil
		}
	}
	return "", fmt.Errorf("no default route")
}

func hostNAT() error {
	up, err := uplink()
	if err != nil {
		return err
	}
	if err := run("sysctl", "-qw", "net.ipv4.ip_forward=1"); err != nil {
		return err
	}
	rule := []string{"POSTROUTING", "-s", "10.12.0.0/16", "-o", up, "-j", "MASQUERADE"}
	if run("iptables", append([]string{"-t", "nat", "-C"}, rule...)...) == nil {
		return nil
	}
	return run("iptables", append([]string{"-t", "nat", "-A"}, rule...)...)
}

func runInput(input, name string, args ...string) error {
	var stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stdin = strings.NewReader(input)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, bytes.TrimSpace(stderr.Bytes()))
	}
	return nil
}

// Allowed targets can never be the slot networks (other boxes), link-local or WireServer.
var neverAllowed = []netip.Prefix{
	netip.MustParsePrefix("10.11.0.0/16"),
	netip.MustParsePrefix("10.12.0.0/16"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("168.63.129.16/32"),
}

func hostIPs() map[netip.Addr]bool {
	out := map[netip.Addr]bool{}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return out
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip4 := ip.To4(); ip4 != nil {
			if addr, ok := netip.AddrFromSlice(ip4); ok {
				out[addr] = true
			}
		}
	}
	return out
}

// allowRules resolves host:port targets to ACCEPT rules; targets that don't resolve
// or fall in neverAllowed are skipped with a log line, and the box starts anyway.
func allowRules(allow []string) string {
	var rules strings.Builder
	localIPs := hostIPs()
	for _, target := range allow {
		host, port, err := net.SplitHostPort(target)
		if err != nil {
			log.Printf("network.allow %q: %v", target, err)
			continue
		}
		portNum, err := strconv.Atoi(port)
		if err != nil || portNum < 1 || portNum > 65535 {
			log.Printf("network.allow %q: invalid port %q", target, port)
			continue
		}
		ips, err := net.LookupIP(host)
		if err != nil {
			log.Printf("network.allow %q: %v", target, err)
			continue
		}
		for _, ip := range ips {
			ip4 := ip.To4()
			if ip4 == nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(ip4)
			if !ok || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
				addr.IsUnspecified() || addr.IsMulticast() || inRanges(addr, neverAllowed) || localIPs[addr] {
				continue
			}
			fmt.Fprintf(&rules, "-A FORWARD -i tap0 -d %s/32 -p tcp --dport %d -j ACCEPT\n", addr, portNum)
			fmt.Fprintf(&rules, "-A FORWARD ! -i tap0 -s %s/32 -p tcp --sport %d -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j ACCEPT\n", addr, portNum)
		}
	}
	return rules.String()
}

func inRanges(addr netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// buildFilterRules renders the *filter table rules for a box's netns.
// In "allowlist" mode, all direct FORWARD egress from tap0 (other than explicit
// network.allow targets) is dropped so outbound traffic must traverse keys.Proxy
// on 169.254.0.21:3128, where domain allowlisting is enforced.
func buildFilterRules(allow []string, egress keys.EgressMode) string {
	var b strings.Builder
	b.WriteString("*filter\n")
	b.WriteString(allowRules(allow))
	// A connection the box opened is judged per packet, both ways, so a tighter policy reaches it.
	if egress.Restricted() {
		b.WriteString("-A FORWARD ! -i tap0 -m conntrack --ctstate ESTABLISHED --ctdir REPLY -j DROP\n")
	}
	b.WriteString("-A FORWARD ! -i tap0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT\n")
	b.WriteString("-A FORWARD -i tap0 -m conntrack --ctstate ESTABLISHED,RELATED --ctdir REPLY -j ACCEPT\n")
	if egress.Restricted() {
		b.WriteString("-A FORWARD -i tap0 -j DROP\n")
	} else {
		for _, cidr := range blocked {
			fmt.Fprintf(&b, "-A FORWARD -i tap0 -d %s -j DROP\n", cidr)
		}
	}
	b.WriteString("COMMIT\n")
	return b.String()
}

// setup creates the slot's netns, with tap0 for a Firecracker VM, or with tap0 a
// veth to the box netns of a gVisor sandbox.
func (s slot) setup(tapUID int, allow []string, egress keys.EgressMode, gvisor bool) error {
	if _, err := os.Stat(s.netnsPath()); err == nil {
		s.teardown()
	}
	ns := s.netns()

	hostLinks := fmt.Sprintf(`netns add %[1]s
link add %[2]s type veth peer name %[3]s
link set %[3]s netns %[1]s
addr add %[4]s/31 dev %[2]s
link set %[2]s up
`, ns, s.vethHost(), s.vethPeer(), s.hostIP())

	tap := fmt.Sprintf("tuntap add dev tap0 mode tap user %d", tapUID)
	if gvisor {
		hostLinks += "netns add " + s.boxNetns() + "\n"
		tap = "link add tap0 type veth peer name eth0 netns " + s.boxNetns()
	}
	nsLinks := fmt.Sprintf(`link set lo up
%s
link set tap0 address %s
addr add %s/30 dev tap0
link set tap0 up
addr add %s/31 dev %s
link set %s up
route add default via %s
`, tap, tapMAC, tapIP, s.peerIP(), s.vethPeer(), s.vethPeer(), s.hostIP())
	boxLinks := fmt.Sprintf(`link set lo up
link set eth0 address %s
addr add %s/30 dev eth0
link set eth0 up
route add default via %s
`, guestMAC, guestIP, tapIP)

	// What reaches the box comes from the gateway it shares a subnet with, so its
	// replies come back even when it routes everything else into a VPN.
	nsRules := fmt.Sprintf(`*nat
-A POSTROUTING -o %s -s %s -j SNAT --to %s
-A POSTROUTING -o tap0 -j SNAT --to %s
-A PREROUTING -i %s -d %s -j DNAT --to %s
COMMIT
`, s.vethPeer(), guestIP, s.peerIP(), tapIP, s.vethPeer(), s.ReachIP(), guestIP)
	nsRules += buildFilterRules(allow, egress)

	// Each -I goes above the one before it.
	hostRules := fmt.Sprintf("*filter\n-I FORWARD -i %[1]s -j ACCEPT\n-I FORWARD -o %[1]s -j ACCEPT\n-I %s\n-I %s\nCOMMIT\n",
		s.vethHost(), strings.Join(s.forwardDrop(), " "), strings.Join(s.inputDrop(), " "))

	steps := []func() error{
		func() error { return runInput(hostLinks, "ip", "-batch", "-") },
		func() error { return runInput(nsLinks, "ip", "-n", ns, "-batch", "-") },
		func() error {
			if !gvisor {
				return nil
			}
			return runInput(boxLinks, "ip", "-n", s.boxNetns(), "-batch", "-")
		},
		func() error {
			return runInput(nsRules, "ip", "netns", "exec", ns, "sh", "-c", "sysctl -qw net.ipv4.ip_forward=1 && iptables-restore --noflush")
		},
		func() error { return run("ip", "route", "add", s.ReachIP()+"/32", "via", s.peerIP()) },
		func() error { return runInput(hostRules, "iptables-restore", "--noflush") },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			s.teardown()
			return err
		}
	}
	return nil
}

// reloadFilter replaces only the *filter table inside an active box's netns so
// egress mode changes ("open", "allowlist", "deny") apply live without tearing
// down tap0, NAT rules, or active sessions.
func (s slot) reloadFilter(allow []string, egress keys.EgressMode) error {
	rules := buildFilterRules(allow, egress)
	return runInput(rules, "ip", "netns", "exec", s.netns(), "iptables-restore", "--table", "filter")
}

func (s slot) teardown() {
	rules := fmt.Sprintf("*filter\n-D FORWARD -i %[1]s -j ACCEPT\n-D FORWARD -o %[1]s -j ACCEPT\n-D %s\n-D %s\nCOMMIT\n",
		s.vethHost(), strings.Join(s.forwardDrop(), " "), strings.Join(s.inputDrop(), " "))
	if runInput(rules, "iptables-restore", "--noflush") != nil {
		run("iptables", "-D", "FORWARD", "-i", s.vethHost(), "-j", "ACCEPT")
		run("iptables", "-D", "FORWARD", "-o", s.vethHost(), "-j", "ACCEPT")
		run("iptables", append([]string{"-D"}, s.forwardDrop()...)...)
		run("iptables", append([]string{"-D"}, s.inputDrop()...)...)
	}
	runInput(fmt.Sprintf("route del %s/32\nlink del %s\nnetns del %s\nnetns del %s\n", s.ReachIP(), s.vethHost(), s.netns(), s.boxNetns()), "ip", "-force", "-batch", "-")
}
