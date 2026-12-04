package main

import (
	"fmt"
	"net/netip"
	"strings"
)

const proxyInputGuard = `iifname "cgp*" ct direction reply ct state established meta l4proto { tcp, udp } th sport 1053 accept
iifname "cgp*" drop
iifname "cgt*" drop
`

func proxyForwardGuard(chain string) string {
	var b strings.Builder
	for _, dir := range []string{"iifname", "oifname"} {
		for _, dev := range []string{"cgt*", "cgp*"} {
			fmt.Fprintf(&b, "%s %q jump %s\n%s %q drop\n", dir, dev, chain, dir, dev)
		}
	}
	return b.String()
}

func proxyPolicy(s *strings.Builder, c config, d device, w *wan, first bool) {
	// Router-local and official authentication probes use the original WAN routing table.
	fmt.Fprintf(s, "add rule inet %s selection iifname %q ether saddr %s ip saddr %s ip saddr @alive meta mark set (meta mark & %#x) | %#x\n", inetTable, c.UsersBridge, d.MAC, d.IP, ^markMask, w.ingressMark())
	if first {
		fmt.Fprintf(s, "add rule inet %s selection iifname %q ip saddr %s meta mark set %#x\n", inetTable, w.linkName(), w.proxyPeer(), w.mark())
	}
	for _, chain := range [][3]string{{inetTable, "guard_dynamic", "alive"}, {"fw4", "cg_forward", "cg_alive"}} {
		add := func(rule string) { fmt.Fprintf(s, "add rule inet %s %s %s\n", chain[0], chain[1], rule) }
		member := fmt.Sprintf("iifname %q oifname %q ether saddr %s ip saddr %s ip saddr @%s", c.UsersBridge, w.tunName(), d.MAC, d.IP, chain[2])
		if c.NDS {
			member += " meta mark & 0x00030000 == 0x00030000"
		}
		out := fmt.Sprintf("iifname %q oifname %q ip saddr %s meta mark == %#x", w.linkName(), w.name(), w.proxyPeer(), w.mark())
		prefixes := append([]netip.Prefix{c.Users, netip.MustParsePrefix("169.254.0.0/16")}, c.Protected...)
		if c.Management.IsValid() {
			prefixes = append(prefixes, c.Management)
		}
		for _, prefix := range prefixes {
			add(fmt.Sprintf("%s ip daddr %s drop", member, prefix.Masked()))
			if first {
				add(fmt.Sprintf("%s ip daddr %s drop", out, prefix.Masked()))
			}
		}
		if w.proxy.ready.Load() {
			add(fmt.Sprintf("%s meta l4proto { tcp, udp } ct mark set %#x accept", member, w.ingressMark()))
			add(fmt.Sprintf("iifname %q oifname %q ip daddr %s ip daddr @%s ct direction reply ct state established ct mark == %#x accept", w.tunName(), c.UsersBridge, d.IP, chain[2], w.ingressMark()))
		}
		if first {
			// The namespace may initiate provider or DNS requests only while this
			// WAN has an authorized member. Its heartbeat expires with the member gates.
			peer := w.proxyPeer()
			fmt.Fprintf(s, "add element inet %s %s { %s timeout %ds }\n", chain[0], chain[2], peer, int(gateTTL.Seconds()))
			add(fmt.Sprintf("%s ip saddr @%s ct mark set %#x accept", out, chain[2], w.mark()))
			add(fmt.Sprintf("iifname %q oifname %q ip daddr %s ip daddr @%s ct direction reply ct state { established, related } ct mark == %#x accept", w.name(), w.linkName(), peer, chain[2], w.mark()))
		}
	}
}
