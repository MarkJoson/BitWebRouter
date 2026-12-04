package main

import (
	"context"
	"errors"
	"log"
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
	Initiator       device
	AttemptVerified bool
	Deadline        time.Time
	EmptySince      time.Time
	NextProbe       time.Time
	Probing         bool
	Unknown         int
	RetryAt         time.Time
	Revision        uint64
	Created         bool
	EverActive      bool
}

type claim struct {
	ID       string    `json:"id"`
	Owner    string    `json:"-"`
	Target   device    `json:"target"`
	Expires  time.Time `json:"expires"`
	Approval string    `json:"approval"`
}

type response struct {
	Maintenance  bool      `json:"maintenance,omitempty"`
	Proxy        string    `json:"proxy,omitempty"`
	Device       *device   `json:"device,omitempty"`
	Status       string    `json:"status"`
	Attempt      string    `json:"attempt,omitempty"`
	Portal       string    `json:"portal,omitempty"`
	LoginPending bool      `json:"login_pending,omitempty"`
	Shared       bool      `json:"shared"`
	Members      []binding `json:"members,omitempty"`
	Incoming     []claim   `json:"incoming,omitempty"`
	Pending      []claim   `json:"pending,omitempty"`
	Health       *health   `json:"health,omitempty"`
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
		for mac := range want {
			want[mac] = c.UsersBridge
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
	return &service{maintenance: maintenance, profiles: profiles, cfg: c, store: db, backend: system, provider: p, bindings: bs, wanted: want,
		ndsGrants: map[device]time.Time{}, ndsPending: map[device]bool{}, wans: map[string]*runtimeWAN{}, claims: map[string]claim{}, sessions: map[string]webSession{}, last: map[string]device{},
		obs: observations{Online: map[string]device{}, Leases: map[string]netip.Addr{}, Down: map[string]bool{}}}, nil
}

func (s *service) owner(d device) string {
	if m, ok := s.maintenance[d.MAC]; ok && m.Valid && m.IP == d.IP {
		return maintenanceOwner
	}
	if b, ok := s.bindings[d.MAC]; ok && b.Valid && b.IP == d.IP && b.Port == d.Port {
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
	result.Shared = owner != d.MAC
	result.Maintenance = owner == maintenanceOwner
	if b, ok := s.bindings[d.MAC]; ok && !b.Valid {
		result.Status = "CLAIM_REQUIRED"
	}
	if w := s.wans[owner]; w != nil {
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
			case !w.WAN.proxy.alive():
				result.Proxy = "waiting"
			default:
				if w.WAN.proxy.ready.Load() {
					result.Proxy = "running"
				} else {
					result.Proxy = "starting"
				}
			}

		}
		if w.Initiator == d && (w.Status == "ACTIVE" || s.mayLogin(d, w, time.Now())) {
			result.Attempt = w.Attempt
			if result.Status == "AUTH_REQUIRED" && result.Attempt != "" {
				result.Portal = s.provider.DiscoverPortal()
			}
		} else if !result.Maintenance && w.Status != "ACTIVE" {
			result.LoginPending = s.loginInProgress(w, time.Now())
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

func (s *service) loginInProgress(w *runtimeWAN, now time.Time) bool {
	return !w.AttemptVerified && s.obs.Online[w.Initiator.MAC] == w.Initiator &&
		s.mayLogin(w.Initiator, w, now)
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
	if _, wanted := s.wanted[owner]; !wanted && port != "" {
		if err := s.store.want(owner, port); err != nil {
			if w == nil {
				delete(s.wans, owner)
			}
			return err
		}
		s.wanted[owner] = port
	}
	w = s.wans[owner]
	if w.Status != "ACTIVE" && !s.loginInProgress(w, now) {
		w.Initiator = d
		w.Attempt = randomID()
		w.AttemptVerified = false
		w.Deadline = now.Add(attemptTTL)
	}
	if w.Status == "AUTH_REQUIRED" && w.Initiator == d {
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
		if w.Status == "ALLOCATING" || w.Status == "CHECKING" || (w.Status == "AUTH_REQUIRED" && w.Attempt != "") {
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
	w := &runtimeWAN{WAN: wan{proxyEnabled: s.profiles[owner].Enabled, Slot: slot, Owner: owner, Generation: randomID(), MAC: mac, Started: now}, Status: "ALLOCATING", Deadline: now.Add(attemptTTL)}
	s.wans[owner] = w
	return nil
}

func (s *service) disconnect(ctx context.Context, owner string) error {
	if err := s.store.want(owner, ""); err != nil {
		return err
	}
	delete(s.wanted, owner)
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
	if w := s.wans[target.MAC]; w != nil && w.Status != "RELEASING" {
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
		previous.Attempt = ""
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
		if m, ok := s.maintenance[d.MAC]; ok && (!m.Valid || m.IP != d.IP) {
			continue
		}
		if !ndsReady || d.MAC == withheldMAC {
			continue
		}
		if old, exists := s.last[d.MAC]; exists && old != d {
			continue
		}
		owner := s.owner(d)
		if owner == d.MAC && s.wanted[owner] != d.Port {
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
		} else if w.Status == "AUTH_REQUIRED" && s.mayLogin(d, w, now) {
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
	for mac, m := range s.maintenance {
		if m.Valid && (o.Conflicts[mac] || (o.Leases[mac].IsValid() && o.Leases[mac] != m.IP)) {
			delete(o.Online, mac)
			m.Valid = false
			if _, err := s.store.db.Exec("UPDATE maintenance SET valid=0 WHERE mac=?", mac); err != nil {
				log.Printf("persist maintenance conflict: %v", err)
				s.obs = observations{}
				s.refresh(ctx, now)
				return
			}
			s.maintenance[mac] = m
		}
		if d, ok := o.Online[mac]; ok && (!m.Valid || d.IP != m.IP) {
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
	byIP := map[netip.Addr]string{}
	for mac, ip := range o.Leases {
		byIP[ip] = mac
	}
	var invalid []binding
	for _, b := range s.bindings {
		d, online := o.Online[b.MAC]
		if b.Valid && (o.Conflicts[b.MAC] || (o.Leases[b.MAC].IsValid() && o.Leases[b.MAC] != b.IP) ||
			(byIP[b.IP] != "" && byIP[b.IP] != b.MAC) || (online && d.Port != b.Port)) {
			old := device{MAC: b.MAC, IP: b.IP, Port: b.Port}
			s.last[b.MAC] = old
			if d.IP.IsValid() {
				delete(s.obs.Online, b.MAC)
			}
			b.Valid = false
			invalid = append(invalid, b)
		}
	}
	var stale []device
	for mac, old := range s.last {
		d := o.Online[mac]
		if d != old {
			stale = append(stale, old)
			delete(s.ndsGrants, old)
			delete(s.obs.Online, mac)
		}
	}
	if len(invalid) > 0 || len(stale) > 0 {
		if err := s.refresh(ctx, now); err != nil {
			log.Printf("revoke stale policy: %v", err)
			return
		}
	}
	for _, b := range invalid {
		if err := s.store.save(b); err != nil {
			log.Printf("persist invalid binding: %v", err)
			continue
		}
		s.bindings[b.MAC] = b
		s.store.audit("lease-change", "binding invalidated")
	}
	for _, d := range stale {
		if err := s.backend.revoke(ctx, d); err == nil {
			delete(s.last, d.MAC)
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
	for owner, port := range s.wanted {
		if s.wans[owner] == nil && s.online(owner, port) {
			s.allocate(owner, now)
		}
	}
	for owner, w := range s.wans {
		if w.Status == "RELEASING" {
			if s.refresh(ctx, now) == nil {
				s.retire(ctx, owner, w)
			}
			continue
		}
		if s.online(owner, s.wanted[owner]) {
			w.EmptySince = time.Time{}
		} else if s.allOffline(owner) {
			if w.EmptySince.IsZero() {
				w.EmptySince = now
			}
			if !now.Before(w.EmptySince.Add(idleGrace)) {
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
	if s.wanted[owner] != "" && !offline(owner, s.wanted[owner]) {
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
	if w.Status != "ACTIVE" && w.Attempt != "" && !now.Before(w.Deadline) {
		w.Attempt = ""
		w.Deadline = time.Time{}
		if !w.EverActive && !s.hasMembers(owner) {
			if err := s.store.want(owner, ""); err == nil {
				delete(s.wanted, owner)
				w.Status = "RELEASING"
				return
			}
		}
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
			w.Status = "ACTIVE"
			w.EverActive = true
			w.AttemptVerified = true
			w.Unknown = 0
		case required:
			w.Status = "AUTH_REQUIRED"
			w.Unknown = 0
			if w.Attempt != "" && w.Deadline.IsZero() {
				w.Deadline = time.Now().Add(attemptTTL)
			}
		case unknown:
			w.Unknown++
			if w.Status == "ACTIVE" && w.Unknown < 3 {
				return
			}
			if w.Attempt != "" && time.Now().Before(w.Deadline) && w.Status != "ACTIVE" {
				w.Status = "AUTH_REQUIRED"
			} else {
				w.Status = "DEGRADED"
			}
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
