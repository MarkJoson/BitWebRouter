package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// A broadcast ARP request reaches idle devices behind the same switch.
// A response establishes presence only for the current DHCP pair.
type lanProbe struct {
	ip                netip.Addr
	first, sent, seen time.Time
	conflict          time.Time
}

type lanPresence struct {
	subnet      netip.Prefix
	staticHints map[string]netip.Addr
	fd          int
	link        *net.Interface
	ip          netip.Addr
	maintenance map[string]maintenanceDevice
	probes      map[string]*lanProbe
}

func openLAN(c config) (*lanPresence, error) {
	link, err := net.InterfaceByName(c.UsersBridge)
	if err != nil {
		return nil, err
	}
	if len(link.HardwareAddr) != 6 {
		return nil, errors.New("LAN must support Ethernet ARP")
	}
	proto := binary.NativeEndian.Uint16([]byte{8, 6})
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, int(proto))
	if err != nil {
		return nil, err
	}
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Ifindex: link.Index, Protocol: proto}); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return &lanPresence{subnet: c.Users, staticHints: map[string]netip.Addr{}, fd: fd, link: link, ip: c.Users.Addr(), probes: map[string]*lanProbe{}}, nil
}

func (l *lanPresence) close() { unix.Close(l.fd) }

func (l *lanPresence) observe(o *observations, badIPs map[netip.Addr]bool, now time.Time) error {
	const interval = 5 * time.Second
	const timeout = 3 * interval
	o.Absent = map[string]bool{}
	if o.Conflicts == nil {
		o.Conflicts = map[string]bool{}
	}
	expected := make(map[netip.Addr]string, len(o.Leases))
	for mac, ip := range o.Leases {
		expected[ip] = mac
	}
	// Two registered static devices can remember the same last IP after a
	// readdressing. Verify each candidate independently against actual replies.
	type outstanding struct {
		mac   string
		probe *lanProbe
	}
	pending := make(map[netip.Addr][]outstanding)
	for mac, probe := range l.probes {
		if !probe.sent.IsZero() && now.Sub(probe.sent) < timeout {
			pending[probe.ip] = append(pending[probe.ip], outstanding{mac, probe})
		}
	}
	var data [64]byte
	for i := 0; i < 4096; i++ {
		n, src, err := unix.Recvfrom(l.fd, data[:], unix.MSG_DONTWAIT)
		if errors.Is(err, unix.EAGAIN) {
			break
		}
		if err != nil {
			return err
		}
		from, ok := src.(*unix.SockaddrLinklayer)
		if !ok || n < 28 || !bytes.Equal(data[:6], []byte{0, 1, 8, 0, 6, 4}) || !bytes.Equal(from.Addr[:6], data[8:14]) {
			continue
		}
		op := binary.BigEndian.Uint16(data[6:8])
		if op != 1 && op != 2 {
			continue
		}
		mac := net.HardwareAddr(data[8:14]).String()
		ip := netip.AddrFrom4([4]byte(data[14:18]))
		// Static maintenance devices may announce a new IP. Treat it only as a
		// probe target until a reply confirms the registered MAC on this LAN.
		if m, enrolled := l.maintenance[mac]; enrolled && m.Valid && !o.Leases[mac].IsValid() &&
			l.subnet.Contains(ip) && ip != l.ip && ip != l.subnet.Masked().Addr() && l.subnet.Contains(ip.Next()) {
			l.staticHints[mac] = ip
		}
		if op != 2 || !bytes.Equal(data[18:24], l.link.HardwareAddr) || !bytes.Equal(data[24:28], l.ip.AsSlice()) {
			continue
		}
		for _, target := range pending[ip] {
			if target.mac == mac {
				target.probe.seen = now
			} else {
				target.probe.conflict = now
			}
		}
	}
	for mac, m := range l.maintenance {
		if !m.Valid || o.Conflicts[mac] || o.Leases[mac].IsValid() {
			continue
		}
		ip := l.staticHints[mac]
		if !ip.IsValid() {
			ip = m.IP
		}
		if badIPs[ip] || (expected[ip] != "" && expected[ip] != mac) {
			continue
		}
		o.Leases[mac] = ip
	}
	for mac, ip := range o.Leases {
		if p := l.probes[mac]; p == nil || p.ip != ip {
			l.probes[mac] = &lanProbe{ip: ip, first: now}
		}
	}
	carrier, err := os.ReadFile(filepath.Join("/sys/class/net", l.link.Name, "carrier"))
	if err != nil {
		return err
	}
	if string(bytes.TrimSpace(carrier)) == "0" {
		for mac := range l.probes {
			o.Absent[mac] = true
		}
		clear(l.probes)
		return nil
	}
	request := []byte{0, 1, 8, 0, 6, 4, 0, 1}
	request = append(request, l.link.HardwareAddr...)
	request = append(request, l.ip.AsSlice()...)
	request = append(request, make([]byte, 10)...)
	dst := &unix.SockaddrLinklayer{Ifindex: l.link.Index, Protocol: binary.NativeEndian.Uint16([]byte{8, 6}), Halen: 6, Addr: [8]uint8{255, 255, 255, 255, 255, 255}}
	for mac, p := range l.probes {
		ip := p.ip
		o.Absent[mac] = false
		if now.Sub(p.sent) >= interval {
			copy(request[24:], ip.AsSlice())
			if err := unix.Sendto(l.fd, request, 0, dst); err != nil {
				return err
			}
			p.sent = now
		}
		if !p.conflict.IsZero() && now.Sub(p.conflict) < timeout {
			o.Conflicts[mac] = true
		} else if !p.seen.IsZero() && now.Sub(p.seen) < timeout {
			if o.Leases[mac] == ip {
				o.Online[mac] = device{MAC: mac, IP: ip, Port: l.link.Name}
			}
		} else if now.Sub(p.first) >= timeout {
			o.Absent[mac] = true
			if !o.Leases[mac].IsValid() {
				delete(l.probes, mac)
			}
		}
	}
	return nil
}

// openNDS checks this dnsmasq-format file for preemptive authentication.
// The underlying DHCP lease file remains owned exclusively by dnsmasq.
func writeNDSPairs(path string, o observations) error {
	pairs := make([]string, 0, len(o.Online))
	for mac, d := range o.Online {
		if !o.Conflicts[mac] {
			pairs = append(pairs, fmt.Sprintf("0 %s %s * *\n", mac, d.IP))
		}
	}
	slices.Sort(pairs)
	contents := strings.Join(pairs, "")
	if prior, err := os.ReadFile(path); err == nil && string(prior) == contents {
		return nil
	}
	temp := path + ".new"
	if err := os.WriteFile(temp, []byte(contents), 0600); err != nil {
		return err
	}
	return os.Rename(temp, path)
}
