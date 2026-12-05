package main

import (
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/miekg/dns"
)

func (s *service) dnsReply(out dns.ResponseWriter, req *dns.Msg) {
	answer := new(dns.Msg)
	answer.SetReply(req)
	answer.RecursionAvailable = true
	if len(req.Question) != 1 || req.Opcode != dns.OpcodeQuery || req.Question[0].Qclass != dns.ClassINET {
		answer.Rcode = dns.RcodeFormatError
		out.WriteMsg(answer)
		return
	}
	ip, _, _ := net.SplitHostPort(out.RemoteAddr().String())
	addr, _ := netip.ParseAddr(ip)
	q := req.Question[0]
	host := strings.TrimSuffix(strings.ToLower(q.Name), ".")
	s.mu.Lock()
	d, known := s.current(addr.Unmap())
	var route *wan
	var ips []netip.Addr
	local := host == strings.ToLower(s.cfg.PortalHost)
	if local {
		ips = []netip.Addr{s.cfg.Users.Addr()}
	} else if known && s.policyOK && time.Since(s.policyAt) < gateTTL {
		if w := s.wans[s.owner(d)]; w != nil && w.EmptySince.IsZero() && w.WAN.Lease.Expires.After(time.Now()) {
			switch w.Status {
			case "ACTIVE":
				if s.ndsGrant(d, time.Now()) {
					if w.WAN.proxyEnabled {
						ips = s.cfg.authRecords(host)
					}
					copy := w.WAN
					route = &copy
				}
			case "AUTH_REQUIRED", "DEGRADED":
				if s.mayLogin(d, w) {
					ips = s.cfg.authRecords(host)
				}
			}
		}
	}
	s.mu.Unlock()
	if len(ips) > 0 {
		if q.Qtype == dns.TypeA || q.Qtype == dns.TypeANY {
			for _, a := range ips {
				answer.Answer = append(answer.Answer, &dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 10}, A: net.IP(a.AsSlice())})
			}
		}
		out.WriteMsg(answer)
		return
	}
	if route != nil {
		// No cache, so answers and failures remain scoped to this WAN.
		tcp := out.RemoteAddr().Network() == "tcp"
		network := "udp"
		if tcp {
			network = "tcp"
		}
		dialer := wanDialer(route, !tcp)
		client := dns.Client{Net: network, Timeout: 3 * time.Second, Dialer: &dialer}
		servers := route.Lease.DNS
		port := "53"
		if route.proxyEnabled {
			servers = nil
			if route.proxy.alive() && route.proxy.ready.Load() {
				servers = []netip.Addr{netip.MustParseAddr(route.proxyPeer())}
				port = "1053"
				local := interfaceDialer(route.linkName(), netip.MustParseAddr(route.proxyHost()), 0, !tcp)
				client.Dialer = &local
			}
		}
		for _, server := range servers {
			if !route.proxyEnabled && s.cfg.protected(server) {
				continue
			}
			response, _, err := client.Exchange(req, net.JoinHostPort(server.String(), port))
			if err == nil {
				s.mu.Lock()
				current := s.wans[route.Owner]
				ok := current != nil && current.WAN.Generation == route.Generation && current.WAN.proxy == route.proxy && current.WAN.proxyEnabled == route.proxyEnabled && sameLease(current.WAN.Lease, route.Lease) && current.Status == "ACTIVE" && s.owner(d) == route.Owner && s.obs.Online[d.MAC] == d && s.policyOK && time.Since(s.policyAt) < gateTTL && current.EmptySince.IsZero() && current.WAN.Lease.Expires.After(time.Now()) && s.ndsGrant(d, time.Now())
				s.mu.Unlock()
				if !ok {
					break
				}
				out.WriteMsg(response)
				return
			}
		}
		answer.Rcode = dns.RcodeServerFailure
	} else {
		answer.Rcode = dns.RcodeRefused
	}
	out.WriteMsg(answer)
}
