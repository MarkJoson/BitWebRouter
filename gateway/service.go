package main

import (
	"context"
	"errors"
	"log"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

type runtimeWAN struct {
	proxyRetry      time.Time
	proxyTransition bool
	WAN             wan
	Status          string
	Attempt         string
	EmptySince      time.Time
	NextProbe       time.Time
	Probing         bool
	Unknown         int
	RetryAt         time.Time
	Revision        uint64
	Created         bool
}

type claim struct {
	ID       string    `json:"id"`
	Owner    string    `json:"-"`
	Target   device    `json:"target"`
	Expires  time.Time `json:"expires"`
	Approval string    `json:"approval"`
}

type groupDevice struct {
	Hostname string `json:"hostname,omitempty"`
	MAC      string `json:"mac"`
	IP       string `json:"ip,omitempty"`
	Online   bool   `json:"online"`
}

type response struct {
	Devices      []groupDevice `json:"devices,omitempty"`
	ExitMAC      string        `json:"exit_mac,omitempty"`
	ExitIP       string        `json:"exit_ip,omitempty"`
	ProbeUnknown bool          `json:"probe_unknown,omitempty"`
	ProxyEnabled bool          `json:"proxy_enabled"`
	Retained     bool          `json:"retained"`
	Deadline     int64         `json:"retain_until,omitempty"`

	Maintenance bool      `json:"maintenance,omitempty"`
	Proxy       string    `json:"proxy,omitempty"`
	Device      *device   `json:"device,omitempty"`
	Status      string    `json:"status"`
	Attempt     string    `json:"attempt,omitempty"`
	Portal      string    `json:"portal,omitempty"`
	Shared      bool      `json:"shared"`
	Members     []binding `json:"members,omitempty"`
	Incoming    []claim   `json:"incoming,omitempty"`
	Pending     []claim   `json:"pending,omitempty"`
	Health      *health   `json:"health,omitempty"`
}

type health struct {
	WANs              map[string]int `json:"wans"`
	Devices           int            `json:"devices"`
	Bindings          int            `json:"bindings"`
	PolicyReady       bool           `json:"policy_ready"`
	DHCPFailures      int            `json:"dhcp_failures"`
	ReconcileFailures int            `json:"reconcile_failures"`
	ReleaseFailures   int            `json:"release_failures"`
	LogoutUnsupported int            `json:"logout_unsupported"`
}

type service struct {
	retention   map[string]int64
	maintenance map[string]maintenanceDevice
	profiles    map[string]proxyProfile
	ndsInode    uint64
	ndsGrants   map[device]time.Time
	ndsPending  map[device]bool
	mu          sync.Mutex
	cfg         config
	store       *store
	backend     backend
	provider    campusProvider
	obs         observations
	bindings    map[string]binding
	wanted      map[string]string
	wans        map[string]*runtimeWAN
	claims      map[string]claim
	sessions    map[string]webSession
	last        map[string]device
	policyOK    bool
	policyAt    time.Time
	health      health
}

func newService(c config, db *store, system backend, p campusProvider) (*service, error) {
	bs, err := db.load()
	if err != nil {
		return nil, err
	}
	want, err := db.wants()
	if err != nil {
		return nil, err
	}
	// Stored ports from earlier installations identify the old wiring. On a
	// shared LAN, all devices arrive through the same local interface.
	if c.sharedLAN() {
		for mac, b := range bs {
			b.Port = c.UsersBridge
			bs[mac] = b
		}
		for mac, port := range want {
			if port != "" {
				want[mac] = c.UsersBridge
			}
		}
	}
	profiles, err := db.proxyProfiles()
	if err != nil {
		return nil, err
	}
	maintenance, err := db.maintenanceDevices()
	if err != nil {
		return nil, err
	}
	if sys, ok := system.(linux); ok && sys.lan != nil {
		sys.lan.maintenance = maintenance
	}
	holds, err := db.retentionSettings()
	if err != nil {
		return nil, err
	}
	return &service{retention: holds, maintenance: maintenance, profiles: profiles, cfg: c, store: db, backend: system, provider: p, bindings: bs, wanted: want,
		ndsGrants: map[device]time.Time{}, ndsPending: map[device]bool{}, wans: map[string]*runtimeWAN{}, claims: map[string]claim{}, sessions: map[string]webSession{}, last: map[string]device{},
		obs: observations{Online: map[string]device{}, Leases: map[string]netip.Addr{}, Down: map[string]bool{}}}, nil
}

func (s *service) owner(d device) string {
	if m, ok := s.maintenance[d.MAC]; ok && m.Valid {
		return maintenanceOwner
	}
	if b, ok := s.bindings[d.MAC]; ok && b.Valid {
		return b.Owner
	}
	return d.MAC
}

func (s *service) current(ip netip.Addr) (device, bool) {
	for _, d := range s.obs.Online {
		if d.IP == ip {
			return d, true
		}
	}
	return device{}, false
}

func (s *service) status(d device) response {
	result := response{Device: &d, Status: "DISCONNECTED"}
	owner := s.owner(d)
	if _, remembered := s.wanted[owner]; !remembered && s.cfg.sharedLAN() && s.cfg.UsersBridge == d.Port {
		result.Status = "WAITING"
	}
	result.Deadline, result.Retained = s.retention[owner]
	result.Devices = s.groupDevices(owner)
	result.Shared = owner != d.MAC
	result.ProxyEnabled = s.profiles[owner].Enabled
	if result.Status == "WAITING" && len(s.wans) >= s.cfg.MaxWANs {
		result.Status = "CAPACITY_FULL"
	}
	result.Maintenance = owner == maintenanceOwner
	if b, ok := s.bindings[d.MAC]; ok && !b.Valid {
		result.Status = "CLAIM_REQUIRED"
	}
	if w := s.wans[owner]; w != nil {
		result.ProbeUnknown = w.Unknown > 0
		result.ExitMAC = w.WAN.MAC
		if w.WAN.Lease.IP.IsValid() {
			result.ExitIP = w.WAN.Lease.IP.String()
		}
		result.Status = w.Status
		if result.Status == "ACTIVE" && !s.ndsGrant(d, time.Now()) {
			result.Status = "CHECKING"
		}
		if !s.policyOK && (w.Status == "ACTIVE" || w.Status == "AUTH_REQUIRED") {
			result.Status = "DEGRADED"
		}
		if s.cfg.NDS && s.ndsInode == 0 {
			if _, real := s.backend.(linux); real && result.Status == "AUTH_REQUIRED" {
				result.Status = "CHECKING"
			}
		}
		if !result.Shared {
			switch {
			case !w.WAN.proxyEnabled:
				if s.profiles[owner].Config != "" {
					result.Proxy = "saved"
				} else {
					result.Proxy = "off"
				}
			case w.Status != "ACTIVE":
				result.Proxy = "waiting"
			case !w.WAN.proxy.alive() && !w.proxyRetry.IsZero():
				result.Proxy = "error"
			case !w.WAN.proxy.alive():
				result.Proxy = "starting"
			default:
				if w.WAN.proxy.ready.Load() {
					result.Proxy = "running"
				} else {
					result.Proxy = "starting"
				}
			}

		}
		if s.mayLogin(d, w) {
			result.Attempt = w.Attempt
			if (w.Status == "AUTH_REQUIRED" || w.Status == "DEGRADED") && s.policyOK && result.Status == w.Status {
				result.Portal = s.provider.DiscoverPortal()
			}
		}
	}
	for _, b := range s.bindings {
		if b.Owner == d.MAC {
			b.Owner = ""
			result.Members = append(result.Members, b)
		}
	}
	for _, cl := range s.claims {
		if cl.Owner == d.MAC {
			result.Pending = append(result.Pending, cl)
		}
		if cl.Approval == "target" && cl.Target == d {
			result.Incoming = append(result.Incoming, cl)
		}
	}
	return result
}

func (s *service) connect(ctx context.Context, d device, now time.Time) error {
	if _, reserved := s.maintenance[d.MAC]; reserved {
		return errors.New("MAINTENANCE_DEVICE")
	}
	owner := s.owner(d)
	port := s.wanted[owner]
	if d.MAC == owner {
		if port != "" && port != d.Port {
			return errors.New("ACCESS_IDENTITY_CHANGED")
		}
		port = d.Port
	} else if port == "" {
		if s.cfg.sharedLAN() {
			port = s.cfg.UsersBridge
		}
		if observed, ok := s.obs.Online[owner]; ok {
			port = observed.Port
		}
	}
	w := s.wans[owner]
	if w != nil && (w.Status == "ERROR" || w.Status == "RELEASING") {
		return errors.New("WAN_NOT_READY")
	}
	if w == nil {
		if err := s.allocate(owner, now); err != nil {
			return err
		}
	}
	if port != "" && s.wanted[owner] != port {
		if err := s.store.want(owner, port); err != nil {
			if w == nil {
				delete(s.wans, owner)
			}
			return err
		}
		s.wanted[owner] = port
	}
	w = s.wans[owner]
	if w.Status == "AUTH_REQUIRED" || w.Status == "DEGRADED" {
		// Publish the login path before the browser follows the official link.
		return s.refresh(ctx, now)
	}
	return nil
}

func (s *service) allocate(owner string, now time.Time) error {
	if len(s.wans) >= s.cfg.MaxWANs {
		return errors.New("WAN_CAPACITY_EXCEEDED")
	}
	pending := 0
	used := map[int]bool{}
	for _, w := range s.wans {
		used[w.WAN.Slot] = true
		if w.Status == "ALLOCATING" || w.Status == "CHECKING" {
			pending++
		}
	}
	if pending >= s.cfg.MaxPending {
		return errors.New("WAN_PENDING_CAPACITY_EXCEEDED")
	}
	slot := 1
	for used[slot] {
		slot++
	}
	mac, err := s.store.wanMAC(owner)
	if err != nil {
		return err
	}
	w := &runtimeWAN{WAN: wan{proxyEnabled: s.profiles[owner].Enabled, Slot: slot, Owner: owner, Generation: randomID(), MAC: mac, Started: now}, Status: "ALLOCATING", Attempt: randomID()}
	s.wans[owner] = w
	return nil
}

func (s *service) disconnect(ctx context.Context, owner string) error {
	if _, keep := s.retention[owner]; keep {
		if err := s.setDeadline(owner, 0); err != nil {
			return err
		}
	}
	if err := s.store.want(owner, ""); err != nil {
		return err
	}
	s.wanted[owner] = "" // Keep an explicit disconnect in effect while the group remains online.
	if w := s.wans[owner]; w != nil {
		w.Status = "RELEASING"
		if err := s.refresh(ctx, time.Now()); err != nil {
			return err
		}
		s.retire(ctx, owner, w)
	}
	return nil
}

func (s *service) claimDevice(ctx context.Context, from device, selector string, now time.Time) error {
	if s.owner(from) != from.MAC || s.wans[from.MAC] == nil {
		return errors.New("WAN_NOT_READY")
	}
	var target device
	mac, isMAC := macAddress(strings.TrimSpace(selector))
	if isMAC {
		target = s.obs.Online[mac]
	} else if ip, err := netip.ParseAddr(strings.TrimSpace(selector)); err == nil {
		target, _ = s.current(ip)
	}
	if _, reserved := s.maintenance[target.MAC]; reserved {
		return errors.New("MAINTENANCE_DEVICE")
	}
	if !target.IP.IsValid() || target.MAC == from.MAC {
		return errors.New("DEVICE_NOT_AVAILABLE")
	}
	if s.owner(target) != target.MAC {
		if s.owner(target) == from.MAC {
			return nil
		}
		return errors.New("DEVICE_ALREADY_BOUND")
	}
	if s.hasMembers(target.MAC) {
		return errors.New("TARGET_HAS_MEMBERS")
	}
	for _, cl := range s.claims {
		if cl.Target == target && now.Before(cl.Expires) {
			if cl.Owner == from.MAC {
				return nil
			}
			return errors.New("CLAIM_ALREADY_PENDING")
		}
	}
	count := 0
	for _, b := range s.bindings {
		if b.Valid && b.Owner == from.MAC {
			count++
		}
	}
	for _, cl := range s.claims {
		if cl.Owner == from.MAC {
			count++
		}
	}
	if count >= 16 {
		return errors.New("DEVICE_CAPACITY_EXCEEDED")
	}
	cl := claim{ID: randomID(), Owner: from.MAC, Target: target, Expires: now.Add(claimTTL)}
	if w := s.wans[target.MAC]; w != nil && w.Status != "RELEASING" &&
		(!s.cfg.sharedLAN() || s.wanted[target.MAC] != "" || w.Status == "ACTIVE" || s.profiles[target.MAC].Config != "") {
		cl.Approval = "target"
	} else if !s.cfg.sharedLAN() && !s.cfg.UserPorts[target.Port] {
		cl.Approval = "admin"
	} else {
		return s.adopt(ctx, cl, now)
	}
	s.claims[cl.ID] = cl
	s.store.audit("claim", "pending")
	return nil
}

func (s *service) hasMembers(owner string) bool {
	for _, b := range s.bindings {
		if b.Owner == owner && b.Valid {
			return true
		}
	}
	return false
}

func (s *service) resolveClaim(ctx context.Context, actor device, id string, admin, accept bool, now time.Time) error {
	cl, ok := s.claims[id]
	if !ok || !now.Before(cl.Expires) || (!admin && (cl.Approval != "target" || cl.Target != actor)) || (admin && cl.Approval != "admin") {
		return errors.New("CLAIM_NOT_FOUND")
	}
	if !accept {
		delete(s.claims, id)
		s.store.audit("claim", "rejected")
		return nil
	}
	if err := s.adopt(ctx, cl, now); err != nil {
		return err
	}
	delete(s.claims, id)
	return nil
}

func (s *service) adopt(ctx context.Context, cl claim, now time.Time) error {
	t := cl.Target
	if s.obs.Online[t.MAC] != t || s.owner(t) != t.MAC || s.hasMembers(t.MAC) || s.wans[cl.Owner] == nil {
		return errors.New("CLAIM_PROOF_REQUIRED")
	}
	previous := s.wans[t.MAC]
	if previous != nil {
		previous.EmptySince = now
		previous.RetryAt = time.Time{}
	}
	// Remove the old device permission before committing or installing its new one.
	if err := s.refreshWithout(ctx, now, t.MAC); err != nil {
		return err
	}
	delete(s.ndsGrants, t)
	if err := s.backend.revoke(ctx, t); err != nil {
		return err
	}
	b := binding{Owner: cl.Owner, MAC: t.MAC, IP: t.IP, Port: t.Port, Valid: true}
	if err := s.store.adopt(b); err != nil {
		return err
	}
	s.bindings[t.MAC] = b
	delete(s.wanted, t.MAC)
	delete(s.retention, t.MAC)
	s.store.audit("claim", "accepted")
	return nil
}

func (s *service) unbind(ctx context.Context, actor device, mac string, now time.Time) error {
	b, ok := s.bindings[mac]
	if !ok || (b.Owner != actor.MAC && b.MAC != actor.MAC) {
		return errors.New("DEVICE_NOT_FOUND")
	}
	if err := s.refreshWithout(ctx, now, mac); err != nil {
		return err
	}
	delete(s.ndsGrants, device{MAC: b.MAC, IP: b.IP, Port: b.Port})
	if err := s.backend.revoke(ctx, device{MAC: b.MAC, IP: b.IP, Port: b.Port}); err != nil {
		return err
	}
	if err := s.store.remove(mac); err != nil {
		return err
	}
	delete(s.bindings, mac)
	s.store.audit("unbind", "accepted")
	return nil
}

func (s *service) refresh(ctx context.Context, now time.Time) error {
	return s.refreshWithout(ctx, now, "")
}

func (s *service) refreshWithout(ctx context.Context, now time.Time, withheldMAC string) error {
	var devices []device
	var accessRules []access
	ndsReady := true
	if system, ok := s.backend.(linux); ok && s.cfg.NDS {
		inode := system.ndsIdentity()
		ndsReady = inode != 0 && inode == s.ndsInode
	}
	for _, d := range s.obs.Online {
		// An old pair awaiting conntrack cleanup may reach the portal but cannot be forwarded.
		devices = append(devices, d)
		if m, ok := s.maintenance[d.MAC]; ok && !m.Valid {
			continue
		}
		if !ndsReady || d.MAC == withheldMAC {
			continue
		}
		if old, exists := s.last[d.MAC]; exists && old != d {
			continue
		}
		owner := s.owner(d)
		if owner == d.MAC && s.ownerPort(owner) != d.Port {
			continue
		}
		w := s.wans[owner]
		if w == nil || !w.WAN.Lease.Expires.After(now) || !w.EmptySince.IsZero() {
			continue
		}
		if w.Status == "ACTIVE" {
			if !s.ndsGrant(d, now.Add(6*time.Second)) {
				s.checkNDS(ctx, d, w)
			}
			if s.ndsGrant(d, now) {
				accessRules = append(accessRules, access{d, &w.WAN, true})
			}
		} else if (w.Status == "AUTH_REQUIRED" || w.Status == "DEGRADED") && s.mayLogin(d, w) {
			accessRules = append(accessRules, access{d, &w.WAN, false})
		}
	}
	if err := s.backend.policy(ctx, devices, accessRules); err != nil {
		s.policyOK = false
		s.health.ReconcileFailures++
		return err
	}
	s.policyOK = true
	s.policyAt = now
	return nil
}

func (s *service) reconcile(ctx context.Context, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, err := s.backend.observe(ctx)
	if err != nil {
		// Unknown presence blocks forwarding but cannot start idle reclamation.
		s.obs = observations{}
		for _, w := range s.wans {
			w.EmptySince = time.Time{}
		}
		s.refresh(ctx, now)
		return
	}
	s.obs = o
	for mac := range o.Conflicts {
		if o.Conflicts[mac] {
			delete(o.Online, mac)
		}
	}
	if system, ok := s.backend.(linux); ok && s.cfg.NDS {
		inode := system.ndsIdentity()
		if inode != s.ndsInode {
			s.ndsInode = inode
			clear(s.ndsGrants)
			for _, w := range s.wans {
				if w.Status == "ACTIVE" || w.Status == "AUTH_REQUIRED" || w.Status == "DEGRADED" {
					w.Status = "CHECKING"
					w.Revision++
					w.Probing = false
					w.NextProbe = time.Time{}
				}
			}
		}
	}
	// Withdraw both sides of an address move before clearing the old conntrack tuple.
	var stale []device
	for mac, old := range s.last {
		if o.Online[mac] != old {
			stale = append(stale, old)
			delete(s.ndsGrants, old)
		}
	}
	if len(stale) != 0 {
		withdraw := map[netip.Addr]bool{}
		for _, old := range stale {
			delete(o.Online, old.MAC)
			withdraw[old.IP] = true
		}
		for mac, d := range o.Online {
			if withdraw[d.IP] {
				delete(o.Online, mac)
			}
		}
		if err := s.refresh(ctx, now); err != nil {
			return
		}
		for _, old := range stale {
			if err := s.backend.revoke(ctx, old); err == nil {
				delete(s.last, old.MAC)
			}
		}
	}
	for mac, d := range o.Online {
		if b, ok := s.bindings[mac]; ok && b.Valid && (b.IP != d.IP || b.Port != d.Port) {
			b.IP, b.Port = d.IP, d.Port
			if err := s.store.save(b); err != nil {
				delete(o.Online, mac)
				continue
			}
			s.bindings[mac] = b
		}
		if m, ok := s.maintenance[mac]; ok && m.Valid && m.IP != d.IP {
			if _, err := s.store.db.Exec("UPDATE maintenance SET ip=? WHERE mac=?", d.IP.String(), mac); err != nil {
				delete(o.Online, mac)
				continue
			}
			m.IP = d.IP
			s.maintenance[mac] = m
		}
	}
	for _, d := range s.obs.Online {
		s.last[d.MAC] = d
	}
	for id, cl := range s.claims {
		if !now.Before(cl.Expires) {
			delete(s.claims, id)
		}
	}
	for id, ss := range s.sessions {
		if !now.Before(ss.Expires) {
			delete(s.sessions, id)
		}
	}
	if s.wans[maintenanceOwner] == nil && s.online(maintenanceOwner, "") {
		s.allocate(maintenanceOwner, now)
	}
	for owner, until := range s.retention {
		if s.wans[owner] == nil && until > now.Unix() {
			s.allocate(owner, now)
		}
	}
	for owner, port := range s.wanted {
		if port == "" {
			if !s.obs.NoLeaseFile && s.allOffline(owner) {
				if _, err := s.store.db.Exec("DELETE FROM wanted WHERE mac=?", owner); err == nil {
					delete(s.wanted, owner)
				}
			}
			continue
		}
		if s.wans[owner] == nil && s.online(owner, port) {
			s.allocate(owner, now)
		}
	}
	// Prepare a new personal WAN from verified DHCP presence, without a portal session.
	if s.cfg.sharedLAN() {
		for _, mac := range slices.Sorted(maps.Keys(s.obs.Online)) {
			d := s.obs.Online[mac]
			if d.Port != s.cfg.UsersBridge || s.obs.Leases[mac] != d.IP || s.obs.Conflicts[mac] {
				continue
			}
			owner := s.owner(d)
			if _, registered := s.wanted[owner]; registered || owner == maintenanceOwner || s.wans[owner] != nil {
				continue
			}
			if err := s.allocate(owner, now); err != nil {
				if err.Error() != "WAN_PENDING_CAPACITY_EXCEEDED" && err.Error() != "WAN_CAPACITY_EXCEEDED" {
					log.Printf("prepare DHCP WAN: %v", err)
					continue
				}
				break
			}
		}
	}
	for owner, w := range s.wans {
		if w.Status == "RELEASING" {
			if s.refresh(ctx, now) == nil {
				s.retire(ctx, owner, w)
			}
			continue
		}
		if s.online(owner, s.ownerPort(owner)) {
			w.EmptySince = time.Time{}
		} else if s.allOffline(owner) {
			if w.EmptySince.IsZero() {
				w.EmptySince = now
			}
			deadline, retained := s.retention[owner]
			release := !now.Before(w.EmptySince.Add(idleGrace))
			if retained && deadline > 0 {
				release = now.Unix() >= deadline
			}
			if retained && w.Status == "AUTH_REQUIRED" {
				release = true
			}
			if release {
				if retained && deadline != 0 {
					if err := s.setDeadline(owner, 0); err != nil {
						continue
					}
				}
				w.Status = "RELEASING"
				if s.refresh(ctx, now) == nil {
					s.retire(ctx, owner, w)
				}
				continue
			}
		} else {
			w.EmptySince = time.Time{}
		}
		s.reconcileWAN(ctx, owner, w, now)
		if w.proxyTransition {
			s.finishProxyChange(ctx, w)
		} else {
			s.reconcileProxy(ctx, w, now)
		}
	}
	if err := s.refresh(ctx, now); err != nil {
		log.Printf("policy reconcile: %v", err)
	}
}

func (s *service) ownerPort(owner string) string {
	if port, known := s.wanted[owner]; known {
		return port
	}
	if s.cfg.sharedLAN() {
		return s.cfg.UsersBridge
	}
	return ""
}

func (s *service) online(owner, port string) bool {
	for _, d := range s.obs.Online {
		if s.owner(d) == owner && (d.MAC != owner || d.Port == port) {
			return true
		}
	}
	return false
}

func (s *service) allOffline(owner string) bool {
	offline := func(mac, port string) bool {
		if s.obs.Absent != nil {
			absent, probed := s.obs.Absent[mac]
			return absent || (!probed && !s.obs.Leases[mac].IsValid())
		}
		return s.obs.Down[port]
	}
	if owner == maintenanceOwner {
		for mac, m := range s.maintenance {
			if m.Valid && !offline(mac, s.cfg.UsersBridge) {
				return false
			}
		}
		return true
	}
	if s.obs.NoLeaseFile {
		return false
	}
	port := s.wanted[owner]
	if s.cfg.sharedLAN() && !s.bindings[owner].Valid {
		if _, maintained := s.maintenance[owner]; !maintained {
			port = s.cfg.UsersBridge
		}
	}
	if port != "" && !offline(owner, port) {
		return false
	}
	for _, b := range s.bindings {
		if b.Owner == owner && b.Valid && !offline(b.MAC, b.Port) {
			return false
		}
	}
	return true
}

func sameLease(a, b lease) bool {
	return a.IP == b.IP && a.Subnet == b.Subnet && a.Gateway == b.Gateway && slices.Equal(a.DNS, b.DNS)
}

func (s *service) reconcileWAN(ctx context.Context, owner string, w *runtimeWAN, now time.Time) {
	if w.Status == "ERROR" {
		if now.Before(w.RetryAt) {
			return
		}
		w.Status = "RELEASING"
		return
	}
	if !w.Created && w.Status == "ALLOCATING" {
		if err := s.backend.create(ctx, &w.WAN); err != nil {
			s.failed(w, now, err)
			return
		}
		w.Created = true
	}
	ls, err := s.backend.readLease(&w.WAN)
	if err != nil {
		if w.WAN.Lease.IP.IsValid() || now.Sub(w.WAN.Started) >= 20*time.Second {
			s.failed(w, now, err)
		}
		return
	}
	if !sameLease(ls, w.WAN.Lease) {
		w.Status = "CHECKING"
		w.Probing = false
		w.NextProbe = time.Time{}
		w.Unknown = 0
		if s.refresh(ctx, now) != nil {
			return
		}
		if w.WAN.Lease.IP.IsValid() {
			if err := removeConnectionsForWAN(ctx, s.backend, &w.WAN); err != nil {
				s.failed(w, now, err)
				return
			}
		}
		if w.WAN.proxy != nil {
			stopProxy(ctx, s.cfg, &w.WAN)
			w.proxyRetry = time.Time{}
		}
		if err := s.backend.route(ctx, &w.WAN, ls); err != nil {
			s.failed(w, now, err)
			return
		}
		w.Revision++
	}
	w.WAN.Lease = ls
	if !s.backend.valid(ctx, &w.WAN) {
		s.failed(w, now, errors.New("WAN path is invalid"))
		return
	}
	if !w.Probing && !now.Before(w.NextProbe) {
		s.probe(ctx, w, now)
	}
}

func removeConnectionsForWAN(ctx context.Context, backend backend, w *wan) error {
	if _, ok := backend.(linux); ok {
		return removeConnections(ctx, "--reply-dst", w.Lease.IP)
	}
	return nil
}

func (s *service) failed(w *runtimeWAN, now time.Time, err error) {
	log.Printf("WAN %d: %v", w.WAN.Slot, err)
	w.Status = "ERROR"
	w.RetryAt = now.Add(10 * time.Second)
	s.health.DHCPFailures++
}

func (s *service) probe(ctx context.Context, w *runtimeWAN, now time.Time) {
	if w.Probing || !w.WAN.Lease.IP.IsValid() || w.Status == "ERROR" || w.Status == "RELEASING" {
		return
	}
	w.Probing = true
	w.NextProbe = now.Add(30 * time.Second)
	candidate := w.WAN
	revision := w.Revision
	go func() {
		result := s.provider.Probe(ctx, &candidate)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.wans[candidate.Owner] != w || w.Revision != revision || !sameLease(candidate.Lease, w.WAN.Lease) || w.Status == "RELEASING" || w.Status == "ERROR" {
			return
		}
		w.Probing = false
		previousStatus := w.Status
		switch result {
		case verified:
			if _, keep := s.retention[candidate.Owner]; keep && s.online(candidate.Owner, s.ownerPort(candidate.Owner)) {
				if err := s.setDeadline(candidate.Owner, now.Add(retainPeriod).Unix()); err != nil {
					log.Printf("save WAN retention: %v", err)
				}
			}
			// An authenticated personal WAN keeps its claim protection across later
			// probe failures and restarts, even if nobody opened the local portal.
			if _, remembered := s.wanted[candidate.Owner]; !remembered && s.cfg.sharedLAN() && candidate.Owner != maintenanceOwner && w.EmptySince.IsZero() {
				if err := s.store.want(candidate.Owner, s.cfg.UsersBridge); err != nil {
					log.Printf("save authenticated group: %v", err)
					return
				}
				s.wanted[candidate.Owner] = s.cfg.UsersBridge
			}
			w.Status = "ACTIVE"
			w.Unknown = 0
		case required:
			w.Status = "AUTH_REQUIRED"
			w.Unknown = 0
		case unknown:
			w.Unknown++
			if w.Status == "ACTIVE" && w.Unknown < 3 {
				return
			}
			w.Status = "DEGRADED"
		}
		if w.Status != previousStatus {
			s.refresh(ctx, time.Now())
		}
	}()
}

func (s *service) retire(ctx context.Context, owner string, w *runtimeWAN) {
	if w.WAN.Lease.IP.IsValid() {
		if errors.Is(s.provider.Logout(ctx, &w.WAN), errLogoutUnsupported) {
			s.health.LogoutUnsupported++
		}
	}
	if err := s.backend.release(ctx, &w.WAN); err != nil {
		s.health.ReleaseFailures++
		log.Printf("release WAN %d: %v", w.WAN.Slot, err)
		return
	}
	delete(s.wans, owner)
	s.store.audit("wan-release", "complete")
}

func (s *service) snapshot() health {
	h := s.health
	h.PolicyReady = s.policyOK && time.Since(s.policyAt) < gateTTL
	h.Devices = len(s.obs.Online)
	h.Bindings = len(s.bindings)
	h.WANs = map[string]int{}
	for _, w := range s.wans {
		if !w.EmptySince.IsZero() && w.Status == "ACTIVE" {
			h.WANs["IDLE"]++
		} else {
			h.WANs[w.Status]++
		}
	}
	return h
}

func (s *service) stop(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.backend.policy(ctx, nil, nil)
	for _, w := range s.wans {
		s.backend.release(ctx, &w.WAN)
	}
}

func (s *service) ndsGrant(d device, now time.Time) bool {
	_, real := s.backend.(linux)
	return !real || !s.cfg.NDS || s.ndsGrants[d].After(now)
}

func (s *service) checkNDS(ctx context.Context, d device, w *runtimeWAN) {
	if s.ndsPending[d] {
		return
	}
	s.ndsPending[d] = true
	revision, inode := w.Revision, s.ndsInode
	go func() {
		ok := s.backend.authenticated(ctx, d)
		if !ok && s.backend.auth(ctx, d, true) == nil {
			ok = s.backend.authenticated(ctx, d)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.ndsPending, d)
		owner := s.owner(d)
		if s.wans[owner] != w || s.obs.Online[d.MAC] != d || w.Revision != revision || s.ndsInode != inode || w.Status != "ACTIVE" {
			return
		}
		if !ok {
			delete(s.ndsGrants, d)
			return
		}
		// The regular policy refresh publishes grants for all devices together.
		s.ndsGrants[d] = time.Now().Add(gateTTL)
	}()
}
