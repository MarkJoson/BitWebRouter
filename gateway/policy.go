package main

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

const inetTable = "campus_gateway"
const bridgeTable = "campus_gateway_l2"

type firewallFiles struct{ Table, Forward, Input, Output string }

func firewall(c config) firewallFiles {
	lanTCP := fmt.Sprintf("53, 2050, %d", c.PortalPort)
	adminGuard := ""
	if c.sharedLAN() {
		lanTCP += fmt.Sprintf(", %d", c.LuCIPort)
		adminGuard = fmt.Sprintf("iifname != %q ip daddr %s tcp dport %d drop\n", c.UsersBridge, c.Users.Addr(), c.LuCIPort)
	}
	return firewallFiles{
		Table:   "set cg_alive { type ipv4_addr; flags timeout; }\nchain cg_forward { }\n",
		Forward: proxyForwardGuard("cg_forward") + fmt.Sprintf("iifname %q jump cg_forward\noifname %q jump cg_forward\niifname %q drop\noifname %q drop\niifname \"cwan*\" drop\noifname \"cwan*\" drop\n", c.UsersBridge, c.UsersBridge, c.UsersBridge, c.UsersBridge),
		Input: proxyInputGuard + adminGuard + fmt.Sprintf(`iifname %[1]q udp sport 68 udp dport 67 accept
iifname %[1]q ip daddr %[2]s udp dport 53 accept
iifname %[1]q ip daddr %[2]s tcp dport { %[3]s } accept
iifname %[1]q drop
iifname "cwan*" udp sport 67 udp dport 68 accept
iifname "cwan*" ct state { established, related } accept
iifname "cwan*" drop
`, c.UsersBridge, c.Users.Addr(), lanTCP),
		Output: fmt.Sprintf("meta mark & %#x != 0 oifname != \"cwan*\" drop\n", markMask),
	}
}

func validateManualBaseline(ctx context.Context, c config) error {
	data, err := command(ctx, "nft", "list", "chain", "inet", "fw4", "forward")
	if err != nil {
		return err
	}
	t := string(data)
	jump := strings.Index(t, "jump cg_forward")
	drop := strings.Index(t, fmt.Sprintf("iifname %q drop", c.UsersBridge))
	established := strings.Index(t, "established")
	if jump < 0 || drop < jump || (established >= 0 && drop > established) {
		return fmt.Errorf("fw4 campus guard must precede established acceptance")
	}
	data, err = command(ctx, "nft", "list", "chain", "inet", "fw4", "input")
	if err != nil || !strings.Contains(string(data), fmt.Sprintf("iifname %q drop", c.UsersBridge)) || !strings.Contains(string(data), `iifname "cgp*" drop`) {
		return fmt.Errorf("fw4 campus users input guard is missing")
	}
	if _, err := command(ctx, "nft", "list", "set", "inet", "fw4", "cg_alive"); err != nil {
		return err
	}
	data, err = command(ctx, "nft", "list", "ruleset")
	if err != nil {
		return err
	}
	if strings.Contains(string(data), "flow offload") || strings.Contains(string(data), "flow add") {
		return fmt.Errorf("flow offload must be disabled")
	}
	return nil
}

func (l linux) initPolicy(ctx context.Context) error {
	var ports []string
	for p := range l.c.UserPorts {
		ports = append(ports, fmt.Sprintf("%q", p))
	}
	slices.Sort(ports)
	portSet := "{ " + strings.Join(ports, ", ") + " }"
	for family, table := range map[string]string{"inet": inetTable, "bridge": bridgeTable} {
		command(ctx, "nft", "delete", "table", family, table)
	}
	script := fmt.Sprintf(`table inet %[1]s {
 set alive { type ipv4_addr; flags timeout; }
 chain selection { type filter hook prerouting priority -90; policy accept; }
 chain guard_dynamic { }
 chain guard {
  type filter hook forward priority -10; policy accept;
  %[3]s
  iifname %[2]q jump guard_dynamic
  oifname %[2]q jump guard_dynamic
  iifname %[2]q drop
  oifname %[2]q drop
  iifname "cwan*" drop
  oifname "cwan*" drop
 }
 chain translate { type nat hook postrouting priority 95; policy accept; }
}
`, inetTable, l.c.UsersBridge, proxyForwardGuard("guard_dynamic"))
	if l.c.Provider == "bit-srun" {
		script += fmt.Sprintf("add chain inet %s school_login { type nat hook prerouting priority -110; policy accept; }\n", inetTable)
	}
	if l.c.sharedLAN() {
		script += fmt.Sprintf(`table inet %s {
 set observed { type ether_addr . ipv4_addr; flags timeout; }
 chain validate_lan {
  type filter hook prerouting priority -300; policy accept;
  iifname %[2]q udp sport 68 udp dport 67 accept
  iifname %[2]q ip saddr %[3]s ip daddr %[4]s tcp dport { 53, %[5]d } accept
  iifname %[2]q ip saddr %[3]s ip daddr %[4]s udp dport 53 accept
  iifname %[2]q ether saddr . ip saddr @observed accept
  iifname %[2]q drop
 }
}
`, inetTable, l.c.UsersBridge, l.c.Users.Masked(), l.c.Users.Addr(), l.c.LuCIPort)
		return nft(ctx, script)
	}
	script += fmt.Sprintf(`table bridge %[1]s {
 set observed { type ifname . ether_addr . ipv4_addr; flags timeout; }
 chain validate_source {
  type filter hook prerouting priority -300; policy accept;
  iifname %[2]s ether type ip udp sport 68 udp dport 67 accept
  iifname %[2]s ether type ip iifname . ether saddr . ip saddr @observed accept
  iifname %[2]s ether type arp arp operation request arp saddr ip 0.0.0.0 accept
  iifname %[2]s ether type arp arp saddr ether != 00:00:00:00:00:00 iifname . arp saddr ether . arp saddr ip @observed accept
  iifname %[2]s drop
 }
 chain isolate {
  type filter hook forward priority -300; policy accept;
  iifname %[2]s drop
  oifname %[2]s drop
 }
}
`, bridgeTable, portSet)
	return nft(ctx, script)
}

func (l linux) policy(ctx context.Context, devices []device, rules []access) error {
	var s strings.Builder
	for _, entry := range [][4]string{
		{"chain", "inet", inetTable, "selection"}, {"chain", "inet", inetTable, "guard_dynamic"},
		{"chain", "inet", inetTable, "translate"}, {"set", "inet", inetTable, "alive"},
		{"chain", "inet", "fw4", "cg_forward"}, {"set", "inet", "fw4", "cg_alive"},
	} {
		fmt.Fprintf(&s, "flush %s %s %s %s\n", entry[0], entry[1], entry[2], entry[3])
	}
	if l.c.Provider == "bit-srun" {
		fmt.Fprintf(&s, "flush chain inet %s school_login\n", inetTable)
	}
	family, table := "bridge", bridgeTable
	if l.c.sharedLAN() {
		family, table = "inet", inetTable
	}
	fmt.Fprintf(&s, "flush set %s %s observed\n", family, table)
	for _, d := range devices {
		if l.c.sharedLAN() {
			fmt.Fprintf(&s, "add element inet %s observed { %s . %s timeout %ds }\n", inetTable, d.MAC, d.IP, int(gateTTL.Seconds()))
			continue
		}
		fmt.Fprintf(&s, "add element bridge %s observed { %q . %s . %s timeout %ds }\n",
			bridgeTable, d.Port, d.MAC, d.IP, int(gateTTL.Seconds()))
	}
	nat := map[int]bool{}
	for _, r := range rules {
		d, w := r.Device, r.WAN
		ttl := int(gateTTL.Seconds())
		fmt.Fprintf(&s, "add element inet %s alive { %s timeout %ds }\nadd element inet fw4 cg_alive { %s timeout %ds }\n", inetTable, d.IP, ttl, d.IP, ttl)
		match := fmt.Sprintf("iifname %q ether saddr %s ip saddr %s ip saddr @alive", l.c.UsersBridge, d.MAC, d.IP)
		if l.c.Provider == "bit-srun" && !r.Active {
			// Record the original destination before openNDS captures generic HTTP.
			// Both forward chains still enforce the per-device, per-WAN login policy.
			fmt.Fprintf(&s, "add rule inet %s school_login %s ip daddr %s tcp dport 80 dnat ip to %s\n", inetTable, match, bitLoginTarget.IP, bitLoginTarget.IP)
		}
		if r.Active && w.proxyEnabled {
			if w.proxy.alive() {
				proxyPolicy(&s, l.c, d, w, !nat[w.Slot])
			}
			// The official campus login remains reachable even if the proxy is down.
			for _, target := range l.c.Allowed {
				fmt.Fprintf(&s, "add rule inet %s selection %s ip daddr %s tcp dport %d meta mark set (meta mark & %#x) | %#x\n", inetTable, match, target.IP, target.Port, ^markMask, w.mark())
			}
			r.Active = false // Only the authentication allowlist can use the direct forwarding rules below.
		} else {
			fmt.Fprintf(&s, "add rule inet %s selection %s meta mark set (meta mark & %#x) | %#x\n", inetTable, match, ^markMask, w.mark())
		}
		if !nat[w.Slot] {
			fmt.Fprintf(&s, "add rule inet %s translate oifname %q ct mark & %#x == %#x snat ip to %s\n", inetTable, w.name(), markMask, w.mark(), w.Lease.IP)
			nat[w.Slot] = true
		}
		protected := append([]netip.Prefix{l.c.Users}, l.c.Protected...)
		if !l.c.sharedLAN() {
			protected = append(protected, l.c.Management)
		}
		for _, chain := range [][3]string{{inetTable, "guard_dynamic", "alive"}, {"fw4", "cg_forward", "cg_alive"}} {
			table, name, alive := chain[0], chain[1], chain[2]
			from := fmt.Sprintf("iifname %q oifname %q ether saddr %s ip saddr %s ip saddr @%s meta mark & %#x == %#x", l.c.UsersBridge, w.name(), d.MAC, d.IP, alive, markMask, w.mark())
			to := fmt.Sprintf("iifname %q oifname %q ip daddr %s ip daddr @%s ct direction reply ct state { established, related } ct mark & %#x == %#x", w.name(), l.c.UsersBridge, d.IP, alive, markMask, w.mark())
			for _, p := range protected {
				fmt.Fprintf(&s, "add rule inet %s %s %s ip daddr %s drop\n", table, name, from, p.Masked())
			}
			if r.Active {
				if l.c.NDS {
					from += " meta mark & 0x00030000 == 0x00030000"
				}
				fmt.Fprintf(&s, "add rule inet %s %s %s ct mark set (ct mark & %#x) | %#x counter accept\n", table, name, from, ^markMask, w.mark())
				fmt.Fprintf(&s, "add rule inet %s %s %s counter accept\n", table, name, to)
			} else {
				for _, target := range l.c.Allowed {
					fmt.Fprintf(&s, "add rule inet %s %s %s ip daddr %s tcp dport %d ct mark set (ct mark & %#x) | %#x counter accept\n", table, name, from, target.IP, target.Port, ^markMask, w.mark())
					fmt.Fprintf(&s, "add rule inet %s %s %s ip saddr %s tcp sport %d counter accept\n", table, name, to, target.IP, target.Port)
				}
			}
		}
	}
	if err := nft(ctx, s.String()); err != nil {
		// One independent closed gate is sufficient if fw4 was concurrently replaced.
		nft(ctx, "flush set inet "+inetTable+" alive\n")
		nft(ctx, "flush set inet fw4 cg_alive\n")
		return err
	}
	return nil
}
