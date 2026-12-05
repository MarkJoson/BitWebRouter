package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

type device struct {
	MAC  string     `json:"mac"`
	IP   netip.Addr `json:"ip"`
	Port string     `json:"-"`
}

type observations struct {
	Hostnames   map[string]string // Optional DHCP display names, keyed by MAC.
	NoLeaseFile bool
	Online      map[string]device
	Leases      map[string]netip.Addr
	Down        map[string]bool
	Conflicts   map[string]bool
	Absent      map[string]bool // Per-device ARP evidence on a shared LAN.
}

type lease struct {
	IP      netip.Addr
	Subnet  netip.Prefix
	Gateway netip.Addr
	DNS     []netip.Addr
	Expires time.Time
}

type wan struct {
	proxyEnabled bool
	proxy        *proxyProcess
	Slot         int
	Owner        string
	Generation   string
	MAC          string
	Lease        lease
	Started      time.Time
	Cmd          *exec.Cmd
	Done         chan struct{}
}

func (w *wan) name() string { return fmt.Sprintf("cwan%03d", w.Slot) }
func (w *wan) mark() uint32 { return uint32(w.Slot) << 24 }

type access struct {
	Device device
	WAN    *wan
	Active bool
}

type backend interface {
	observe(context.Context) (observations, error)
	create(context.Context, *wan) error
	readLease(*wan) (lease, error)
	route(context.Context, *wan, lease) error
	valid(context.Context, *wan) bool
	release(context.Context, *wan) error
	policy(context.Context, []device, []access) error
	auth(context.Context, device, bool) error
	authenticated(context.Context, device) bool
	revoke(context.Context, device) error
}

type linux struct {
	c   config
	lan *lanPresence
}

func command(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	result, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return result, fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(result)))
	}
	return result, nil
}

func nft(ctx context.Context, script string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("nft transaction: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func decodeCommand[T any](ctx context.Context, name string, args ...string) (T, error) {
	var out T
	result, err := command(ctx, name, args...)
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(result, &out)
	return out, err
}

func (l linux) observe(ctx context.Context) (observations, error) {
	o := observations{Online: map[string]device{}, Leases: map[string]netip.Addr{}, Down: map[string]bool{}}
	content, err := os.ReadFile(l.c.LeaseFile)
	o.NoLeaseFile = errors.Is(err, os.ErrNotExist)
	if err != nil && !o.NoLeaseFile {
		return o, err
	}
	badIPs := o.readLeases(content, l.c.Users, time.Now())
	if l.lan != nil {
		err := l.lan.observe(&o, badIPs, time.Now())
		if err == nil && l.c.NDS {
			err = writeNDSPairs(filepath.Join(l.c.RunDir, "nds-pairs"), o)
		}
		return o, err
	}
	type fdbEntry struct {
		MAC   string   `json:"mac"`
		Dev   string   `json:"ifname"`
		Flags []string `json:"flags"`
		State string   `json:"state"`
	}
	fdb, err := decodeCommand[[]fdbEntry](ctx, "bridge", "-j", "fdb", "show", "br", l.c.UsersBridge)
	if err != nil {
		return o, err
	}
	for p := range l.c.UserPorts {
		attached, err := os.Readlink(filepath.Join("/sys/class/net", p, "master"))
		carrier, _ := os.ReadFile(filepath.Join("/sys/class/net", p, "carrier"))
		o.Down[p] = err != nil || filepath.Base(attached) != l.c.UsersBridge || strings.TrimSpace(string(carrier)) != "1"
	}
	duplicates := map[string]bool{}
	for _, entry := range fdb {
		mac, ok := macAddress(entry.MAC)
		ip, known := o.Leases[mac]
		_, portValid := l.c.UserPorts[entry.Dev]
		if !ok || !known || !portValid || o.Down[entry.Dev] || entry.State == "permanent" || slices.Contains(entry.Flags, "self") {
			continue
		}
		if previous, seen := o.Online[mac]; seen && previous.Port != entry.Dev {
			duplicates[mac] = true
		}
		o.Online[mac] = device{MAC: mac, IP: ip, Port: entry.Dev}
	}
	for mac := range duplicates {
		delete(o.Online, mac)
	}
	return o, nil
}

func (o *observations) readLeases(content []byte, users netip.Prefix, now time.Time) map[netip.Addr]bool {
	o.Hostnames = map[string]string{}
	byIP := map[netip.Addr]string{}
	badIPs := map[netip.Addr]bool{}
	badMACs := map[string]bool{}
	for line := range strings.SplitSeq(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		expiry, expiryErr := strconv.ParseInt(fields[0], 10, 64)
		mac, valid := macAddress(fields[1])
		ip, err := netip.ParseAddr(fields[2])
		if !valid || err != nil || expiryErr != nil || (expiry != 0 && expiry <= now.Unix()) || !users.Contains(ip) || ip == users.Addr() {
			continue
		}
		if old, found := byIP[ip]; found && old != mac {
			badIPs[ip] = true
			badMACs[old] = true
			badMACs[mac] = true
			continue
		}
		if old, found := o.Leases[mac]; found && old != ip {
			badMACs[mac] = true
			badIPs[ip], badIPs[old] = true, true
			continue
		}
		o.Leases[mac] = ip
		byIP[ip] = mac
		if len(fields) >= 4 && fields[3] != "*" && len(fields[3]) <= 253 && utf8.ValidString(fields[3]) {
			name := fields[3]
			if !strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
				o.Hostnames[mac] = name
			}
		}
	}
	o.Conflicts = badMACs
	for mac, ip := range o.Leases {
		if badIPs[ip] || badMACs[mac] {
			delete(o.Leases, mac)
			delete(o.Hostnames, mac)
		}
	}
	return badIPs
}

func (l linux) leasePath(w *wan) string {
	return filepath.Join(l.c.RunDir, "lease-"+w.Generation+".json")
}

func (l linux) create(ctx context.Context, w *wan) error {
	if _, err := net.InterfaceByName(w.name()); err == nil {
		return errors.New("WAN interface collision")
	}
	if _, err := command(ctx, "ip", "link", "add", "link", l.c.Uplink, "name", w.name(), "address", w.MAC, "type", "macvlan", "mode", "private"); err != nil {
		return err
	}
	if _, err := command(ctx, "ip", "link", "set", "dev", w.name(), "alias", "campus-gateway:"+w.Generation); err != nil {
		command(ctx, "ip", "link", "del", "dev", w.name())
		return err
	}
	if err := os.WriteFile(filepath.Join(l.c.RunDir, w.name()+".owner"), []byte(w.Generation+"\n"), 0600); err != nil {
		return err
	}
	for path, value := range map[string]string{
		"/proc/sys/net/ipv4/conf/%s/rp_filter": "2", "/proc/sys/net/ipv4/conf/%s/arp_ignore": "1",
		"/proc/sys/net/ipv4/conf/%s/arp_announce": "2", "/proc/sys/net/ipv6/conf/%s/disable_ipv6": "1",
	} {
		if err := os.WriteFile(fmt.Sprintf(path, w.name()), []byte(value), 0600); err != nil {
			return err
		}
	}
	if _, err := command(ctx, "ip", "link", "set", "dev", w.name(), "up"); err != nil {
		return err
	}
	handler := "/usr/libexec/campus-gateway/lease-hook"
	if p := os.Getenv("CAMPUS_LEASE_HOOK"); p != "" {
		handler = p
	}
	w.Cmd = exec.Command("udhcpc", "-f", "-R", "-i", w.name(), "-t", "4", "-T", "3", "-s", handler)
	w.Cmd.Env = append(os.Environ(), "CAMPUS_LEASE_FILE="+l.leasePath(w))
	w.Cmd.Stdout = os.Stderr
	w.Cmd.Stderr = os.Stderr
	w.Cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	if err := w.Cmd.Start(); err != nil {
		return err
	}
	w.Done = make(chan struct{})
	go func() { w.Cmd.Wait(); close(w.Done) }()
	return nil
}

func (l linux) readLease(w *wan) (lease, error) {
	if w.Done != nil {
		select {
		case <-w.Done:
			return lease{}, errors.New("DHCP process exited")
		default:
		}
	}
	data, err := os.ReadFile(l.leasePath(w))
	if err != nil {
		return lease{}, err
	}
	var ls lease
	if err := json.Unmarshal(data, &ls); err != nil {
		return ls, err
	}
	if !ls.Expires.After(time.Now()) || !ls.Subnet.Contains(ls.IP) || !ls.Subnet.Contains(ls.Gateway) || ls.Gateway == ls.IP {
		return ls, errors.New("WAN lease is missing or expired")
	}
	return ls, nil
}

func leaseEvent(event string) error {
	path := os.Getenv("CAMPUS_LEASE_FILE")
	if !filepath.IsAbs(path) || !strings.HasPrefix(filepath.Base(path), "lease-") {
		return errors.New("invalid lease event path")
	}
	switch event {
	case "deconfig", "nak", "leasefail":
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	case "bound", "renew":
	default:
		return nil
	}
	ip, err := netip.ParseAddr(os.Getenv("ip"))
	if err != nil {
		return err
	}
	mask := net.ParseIP(os.Getenv("subnet")).To4()
	if mask == nil {
		return errors.New("missing DHCP subnet")
	}
	bits, total := net.IPMask(mask).Size()
	if total != 32 || bits < 1 || bits > 30 {
		return errors.New("invalid DHCP netmask")
	}
	gateways := strings.Fields(os.Getenv("router"))
	if len(gateways) != 1 {
		return errors.New("expected one DHCP gateway")
	}
	gateway, err := netip.ParseAddr(gateways[0])
	if err != nil {
		return err
	}
	seconds, err := strconv.ParseUint(os.Getenv("lease"), 10, 32)
	if err != nil || seconds == 0 {
		return errors.New("invalid DHCP expiry")
	}
	ls := lease{IP: ip, Subnet: netip.PrefixFrom(ip, bits).Masked(), Gateway: gateway, Expires: time.Now().Add(time.Duration(seconds) * time.Second)}
	for _, s := range strings.Fields(os.Getenv("dns")) {
		a, err := netip.ParseAddr(s)
		if err == nil && validAddress(a) {
			ls.DNS = append(ls.DNS, a)
		}
	}
	data, err := json.Marshal(ls)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "lease-tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), path)
}

func (l linux) route(ctx context.Context, w *wan, ls lease) error {
	if l.c.protected(ls.IP) || l.c.Users.Overlaps(ls.Subnet) || l.c.Management.Overlaps(ls.Subnet) {
		return errors.New("WAN lease overlaps a local network")
	}
	for _, p := range l.c.Protected {
		if p.Overlaps(ls.Subnet) {
			return errors.New("WAN lease overlaps a protected network")
		}
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	for _, iface := range interfaces {
		if iface.Name != w.name() && iface.HardwareAddr.String() == w.MAC {
			return errors.New("WAN MAC conflict")
		}
		addresses, err := iface.Addrs()
		if err != nil {
			return err
		}
		for _, a := range addresses {
			p, err := netip.ParsePrefix(a.String())
			if err == nil && p.Addr() == ls.IP && iface.Name != w.name() {
				return errors.New("WAN IP conflict")
			}
		}
	}
	if w.Lease.IP != ls.IP {
		if _, err := command(ctx, "arping", "-D", "-I", w.name(), "-c", "2", "-w", "2", ls.IP.String()); err != nil {
			return errors.New("WAN duplicate-address probe failed")
		}
	}
	table := strconv.Itoa(l.c.TableBase + w.Slot)
	pref := l.c.RuleBase + 2*w.Slot
	mark := fmt.Sprintf("%#x/%#x", w.mark(), markMask)
	args := [][]string{
		{"-4", "address", "flush", "dev", w.name(), "scope", "global"},
		{"-4", "route", "flush", "table", table},
		{"-4", "address", "add", netip.PrefixFrom(ls.IP, ls.Subnet.Bits()).String(), "dev", w.name(), "noprefixroute"},
		{"-4", "route", "add", "table", table, ls.Subnet.String(), "dev", w.name(), "src", ls.IP.String(), "scope", "link"},
		{"-4", "route", "add", "table", table, "default", "via", ls.Gateway.String(), "dev", w.name(), "src", ls.IP.String()},
	}
	for i, a := range args {
		if _, err := command(ctx, "ip", a...); err != nil && i != 1 {
			return err
		}
	}
	if !w.Lease.IP.IsValid() {
		for _, a := range [][]string{
			{"-4", "rule", "add", "pref", strconv.Itoa(pref + 1), "fwmark", mark, "type", "unreachable"},
			{"-4", "rule", "add", "pref", strconv.Itoa(pref), "fwmark", mark, "lookup", table},
		} {
			if _, err := command(ctx, "ip", a...); err != nil {
				return err
			}
		}
	}
	return nil
}

func (l linux) valid(ctx context.Context, w *wan) bool {
	alias, err := os.ReadFile(filepath.Join("/sys/class/net", w.name(), "ifalias"))
	if err != nil || strings.TrimSpace(string(alias)) != "campus-gateway:"+w.Generation {
		return false
	}
	carrier, _ := os.ReadFile(filepath.Join("/sys/class/net", w.name(), "carrier"))
	if strings.TrimSpace(string(carrier)) != "1" {
		return false
	}
	route, err := command(ctx, "ip", "-4", "route", "get", l.c.ProbeIP.String(), "from", w.Lease.IP.String(), "mark", fmt.Sprintf("%#x", w.mark()))
	return err == nil && slices.Contains(strings.Fields(string(route)), w.name())
}

func (l linux) release(ctx context.Context, w *wan) error {
	stopProxy(ctx, l.c, w)
	if w.Done != nil {
		w.Cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-w.Done:
		case <-time.After(time.Second):
			w.Cmd.Process.Kill()
		}
	}
	os.Remove(l.leasePath(w))
	alias, err := os.ReadFile(filepath.Join("/sys/class/net", w.name(), "ifalias"))
	if err == nil && strings.TrimSpace(string(alias)) != "campus-gateway:"+w.Generation {
		return errors.New("refusing to remove an unowned WAN")
	}
	if w.Lease.IP.IsValid() {
		if err := removeConnections(ctx, "--reply-dst", w.Lease.IP); err != nil {
			return err
		}
	}
	pref := l.c.RuleBase + 2*w.Slot
	mark := fmt.Sprintf("%#x/%#x", w.mark(), markMask)
	table := strconv.Itoa(l.c.TableBase + w.Slot)
	command(ctx, "ip", "-4", "rule", "del", "pref", strconv.Itoa(pref), "fwmark", mark, "lookup", table)
	command(ctx, "ip", "-4", "rule", "del", "pref", strconv.Itoa(pref+1), "fwmark", mark, "type", "unreachable")
	command(ctx, "ip", "-4", "route", "flush", "table", table)
	if err == nil {
		if _, err := command(ctx, "ip", "link", "del", "dev", w.name()); err != nil {
			return err
		}
	}
	rules, err := command(ctx, "ip", "-4", "rule", "show")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(rules), "\n") {
		if strings.HasPrefix(line, fmt.Sprintf("%d:", pref)) || strings.HasPrefix(line, fmt.Sprintf("%d:", pref+1)) {
			return errors.New("WAN routing rule cleanup incomplete")
		}
	}
	os.Remove(filepath.Join(l.c.RunDir, w.name()+".owner"))
	return nil
}

func removeConnections(ctx context.Context, selector string, ip netip.Addr) error {
	result, err := command(ctx, "conntrack", "-D", "-f", "ipv4", selector, ip.String())
	if err != nil && !bytes.Contains(result, []byte("0 flow entries have been deleted")) {
		return err
	}
	return nil
}

func (l linux) revoke(ctx context.Context, d device) error {
	l.auth(ctx, d, false)
	return removeConnections(ctx, "--orig-src", d.IP)
}

func (l linux) auth(ctx context.Context, d device, on bool) error {
	if !l.c.NDS {
		return nil
	}
	action := "deauth"
	if on {
		action = "auth"
		if result, err := command(ctx, "ip", "-4", "neigh", "show", "to", d.IP.String(), "dev", l.c.UsersBridge); err != nil || !strings.Contains(string(result), "lladdr "+d.MAC) {
			command(ctx, "ping", "-I", l.c.UsersBridge, "-c", "1", "-W", "1", d.IP.String())
		}
	}
	_, err := command(ctx, "ndsctl", action, d.IP.String())
	return err
}

func (l linux) ndsClient(ctx context.Context, ip netip.Addr) (map[string]any, error) {
	return decodeCommand[map[string]any](ctx, "ndsctl", "json", ip.String())
}

func (l linux) authenticated(ctx context.Context, d device) bool {
	if !l.c.NDS {
		return true
	}
	status, err := l.ndsClient(ctx, d.IP)
	if err != nil {
		return false
	}
	mac, _ := status["mac"].(string)
	return strings.EqualFold(mac, d.MAC) && status["state"] == "Authenticated"
}

func (l linux) ndsIdentity() uint64 {
	info, err := os.Stat("/tmp/ndsctl.sock")
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return 0
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return stat.Ino
	}
	return 0
}
