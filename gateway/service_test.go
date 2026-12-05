package main

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"
)

type fakeBackend struct {
	local    []device
	o        observations
	rules    []access
	released int
	revoked  []device
}

func (b *fakeBackend) observe(context.Context) (observations, error) {
	result := observations{Online: map[string]device{}, Leases: b.o.Leases, Down: b.o.Down, Absent: b.o.Absent, Hostnames: b.o.Hostnames, Conflicts: b.o.Conflicts}
	for mac, d := range b.o.Online {
		result.Online[mac] = d
	}
	return result, nil
}
func (b *fakeBackend) create(context.Context, *wan) error       { return nil }
func (b *fakeBackend) readLease(w *wan) (lease, error)          { return w.Lease, nil }
func (b *fakeBackend) route(context.Context, *wan, lease) error { return nil }
func (b *fakeBackend) valid(context.Context, *wan) bool         { return true }
func (b *fakeBackend) release(context.Context, *wan) error      { b.released++; return nil }
func (b *fakeBackend) policy(_ context.Context, d []device, r []access) error {
	b.local = d
	b.rules = r
	return nil
}
func (b *fakeBackend) auth(context.Context, device, bool) error   { return nil }
func (b *fakeBackend) authenticated(context.Context, device) bool { return true }
func (b *fakeBackend) revoke(_ context.Context, d device) error {
	for _, p := range b.rules {
		if p.Device.IP == d.IP {
			return errors.New("policy still open at revoke")
		}
	}
	b.revoked = append(b.revoked, d)
	return nil
}

type fakeProvider struct{ result chan authState }

func (p fakeProvider) DiscoverPortal() string { return "https://login.example.com" }
func (p fakeProvider) Probe(ctx context.Context, _ *wan) authState {
	select {
	case r := <-p.result:
		return r
	case <-ctx.Done():
		return unknown
	}
}
func (p fakeProvider) Logout(context.Context, *wan) error { return errLogoutUnsupported }

func address(s string) netip.Addr { return netip.MustParseAddr(s) }

func fixture(t *testing.T) (*service, *fakeBackend, device, device, device) {
	t.Helper()
	a := device{"02:00:00:00:00:01", address("192.168.20.11"), "a"}
	b := device{"02:00:00:00:00:02", address("192.168.20.12"), "b"}
	h := device{"02:00:00:00:00:03", address("192.168.20.13"), "h"}
	db, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.db.Close() })
	conf := defaults()
	conf.UserPorts = map[string]bool{"a": true, "b": true, "h": true}
	mock := &fakeBackend{o: observations{Online: map[string]device{a.MAC: a, b.MAC: b, h.MAC: h}, Leases: map[string]netip.Addr{a.MAC: a.IP, b.MAC: b.IP, h.MAC: h.IP}, Down: map[string]bool{}}}
	s, err := newService(conf, db, mock, fakeProvider{make(chan authState)})
	if err != nil {
		t.Fatal(err)
	}
	s.obs, _ = mock.observe(context.Background())
	return s, mock, a, b, h
}

func connected(t *testing.T, s *service, d device, now time.Time) *runtimeWAN {
	t.Helper()
	if err := s.connect(t.Context(), d, now); err != nil {
		t.Fatal(err)
	}
	w := s.wans[d.MAC]
	w.Status = "ACTIVE"
	w.WAN.Lease = lease{IP: address("192.0.2.1").Next(), Expires: now.Add(time.Hour)}
	w.Created = true
	w.NextProbe = now.Add(time.Hour)
	return w
}

func TestClaimSwitchAndAddressChange(t *testing.T) {
	ctx := t.Context()
	s, kernel, a, b, h := fixture(t)
	now := time.Now()
	aWAN, bWAN := connected(t, s, a, now), connected(t, s, b, now)
	if aWAN.WAN.Slot == bWAN.WAN.Slot {
		t.Fatal("shared default slot")
	}
	if err := s.claimDevice(ctx, a, h.IP.String(), now); err != nil {
		t.Fatal(err)
	}
	s.reconcile(ctx, now)
	if s.owner(h) != a.MAC {
		t.Fatal("headless was not directly adopted")
	}
	if err := s.claimDevice(ctx, a, b.MAC, now); err != nil {
		t.Fatal(err)
	}
	if s.owner(b) != b.MAC || len(s.claims) != 1 {
		t.Fatal("target switched without approval")
	}
	var id string
	for key := range s.claims {
		id = key
	}
	if err := s.resolveClaim(ctx, h, id, false, true, now); err == nil {
		t.Fatal("claimed by wrong device")
	}
	if err := s.resolveClaim(ctx, b, id, false, true, now); err != nil {
		t.Fatal(err)
	}
	s.reconcile(ctx, now)
	if !slices.Contains(kernel.local, b) {
		t.Fatal("switch cut the device off from its local portal")
	}
	if s.owner(b) != a.MAC || bWAN.EmptySince.IsZero() {
		t.Fatal("approved device not switched or previous WAN not idle")
	}
	if err := s.resolveClaim(ctx, b, id, false, true, now); err == nil {
		t.Fatal("claim accepted twice")
	}
	h.IP = address("192.168.20.200")
	kernel.o.Leases[h.MAC] = h.IP
	kernel.o.Online[h.MAC] = h
	s.reconcile(ctx, now.Add(time.Second))
	s.reconcile(ctx, now.Add(2*time.Second))
	stored, err := s.store.load()
	if err != nil || !stored[h.MAC].Valid || stored[h.MAC].IP != h.IP || s.owner(h) != a.MAC {
		t.Fatalf("MAC membership did not follow the new address: %+v %v", stored[h.MAC], err)
	}
}

func TestEmptyWANGrace(t *testing.T) {
	for _, mode := range []string{"shared LAN", "legacy ports"} {
		t.Run(mode, func(t *testing.T) { checkEmptyWANGrace(t, mode == "shared LAN") })
	}
}

func checkEmptyWANGrace(t *testing.T, shared bool) {
	s, k, a, _, h := fixture(t)
	ctx := t.Context()
	now := time.Now()
	absence := k.o.Down
	ownerKey, memberKey := a.Port, h.Port
	if shared {
		a.Port, h.Port = "lan0", "lan0"
		k.o.Online[a.MAC], k.o.Online[h.MAC] = a, h
		k.o.Absent = map[string]bool{}
		absence, ownerKey, memberKey = k.o.Absent, a.MAC, h.MAC
	} else {
		s.cfg.Management = netip.MustParsePrefix("192.168.1.1/24")
	}
	s.obs, _ = k.observe(ctx)
	group := connected(t, s, a, now)
	if err := s.claimDevice(ctx, a, h.MAC, now); err != nil {
		t.Fatal(err)
	}
	delete(k.o.Online, a.MAC)
	absence[ownerKey] = true
	s.reconcile(ctx, now.Add(15*time.Minute))
	if !group.EmptySince.IsZero() {
		t.Fatal("headless member did not hold WAN")
	}
	delete(k.o.Online, h.MAC)
	absence[memberKey] = true
	first := now.Add(16 * time.Minute)
	s.reconcile(ctx, first)
	s.reconcile(ctx, first.Add(idleGrace-time.Second))
	if k.released != 0 {
		t.Fatal("released before 10 minutes")
	}
	absence[memberKey] = false
	k.o.Online[h.MAC] = h
	s.reconcile(ctx, first.Add(idleGrace-500*time.Millisecond))
	if !group.EmptySince.IsZero() {
		t.Fatal("rejoin did not cancel grace")
	}
	delete(k.o.Online, h.MAC)
	absence[memberKey] = true
	second := first.Add(idleGrace)
	s.reconcile(ctx, second)
	s.reconcile(ctx, second.Add(idleGrace))
	if k.released != 1 || s.wans[a.MAC] != nil || !s.bindings[h.MAC].Valid {
		t.Fatal("WAN not reclaimed or persistent binding lost")
	}
}

func TestConcurrentCapacityAndRepeatedRelease(t *testing.T) {
	s, k, a, b, _ := fixture(t)
	s.cfg.MaxWANs = 1
	now := time.Now()
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := s.connect(t.Context(), a, now); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := s.connect(t.Context(), b, now); err == nil || len(s.wans) != 1 {
		t.Fatal("capacity or idempotence failure")
	}
	for cycle := range 100 {
		if err := s.disconnect(t.Context(), a.MAC); err != nil {
			t.Fatal(err)
		}
		if err := s.connect(t.Context(), a, now); err != nil {
			t.Fatal(err)
		}
		if s.wans[a.MAC].WAN.Slot != 1 {
			t.Fatalf("slot leaked on cycle %d", cycle)
		}
	}
	if k.released != 100 {
		t.Fatal(k.released)
	}
}

func TestControlScopeAndCSRF(t *testing.T) {
	s, _, a, b, _ := fixture(t)
	s.cfg.Users = netip.MustParsePrefix("192.168.20.1/24")
	s.cfg.Management = netip.MustParsePrefix("192.168.10.1/24")
	ctrl := control{service: s, ctx: t.Context()}
	issued := ctrl.handle(request{Action: "entry", IP: a.IP}, false)
	if issued.Session == "" || issued.CSRF == "" {
		t.Fatalf("session not issued: %+v", issued)
	}
	for _, r := range []request{
		{Action: "connect", Session: issued.Session, IP: a.IP},
		{Action: "connect", Session: issued.Session, CSRF: issued.CSRF, IP: b.IP},
		{Action: "connect", Session: issued.Session, CSRF: issued.CSRF, IP: address("192.168.10.2")},
	} {
		if result := ctrl.handle(r, false); result.Error == "" {
			t.Fatal("unscoped action was accepted")
		}
	}
	if got := ctrl.handle(request{Action: "connect", Session: issued.Session, CSRF: issued.CSRF, IP: a.IP}, false); got.Error != "" {
		t.Fatal(got.Error)
	}
}

func TestIPReassignmentAndLateProbe(t *testing.T) {
	s, k, a, b, h := fixture(t)
	now := time.Now()
	w := connected(t, s, a, now)
	if err := s.claimDevice(t.Context(), a, h.MAC, now); err != nil {
		t.Fatal(err)
	}
	s.reconcile(t.Context(), now)
	delete(k.o.Leases, h.MAC)
	delete(k.o.Online, h.MAC)
	b.IP = h.IP
	k.o.Leases[b.MAC] = b.IP
	k.o.Online[b.MAC] = b
	s.reconcile(t.Context(), now.Add(time.Second))
	if !s.bindings[h.MAC].Valid || s.owner(b) != b.MAC {
		t.Fatal("IP reassignment retained its old entitlement")
	}

	probes := make(chan authState)
	s.provider = fakeProvider{probes}
	s.mu.Lock()
	s.probe(t.Context(), w, now)
	w.Revision++
	w.Probing = false
	w.Status = "CHECKING"
	s.mu.Unlock()
	probes <- verified
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		isStillChecking := w.Status == "CHECKING"
		s.mu.Unlock()
		if !isStillChecking {
			t.Fatal("the superseded probe opened the gate")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWaitingOnlineWANPreservesLoginAndFreesPreparationCapacity(t *testing.T) {
	s, kernel, a, b, _ := fixture(t)
	now := time.Now()
	w := connected(t, s, a, now)
	w.Status = "AUTH_REQUIRED"
	s.cfg.MaxPending = 1
	s.reconcile(t.Context(), now.Add(20*time.Minute))
	if kernel.released != 0 || s.wans[a.MAC] != w || len(kernel.rules) != 1 || kernel.rules[0].Active || kernel.rules[0].Device != a || s.status(a).Portal == "" {
		t.Fatal("online device lost its login path or gained Internet access")
	}
	if err := s.connect(t.Context(), b, now); err != nil {
		t.Fatal("an already prepared WAN blocked the next allocation", err)
	}
}

func TestSingleLANExample(t *testing.T) {
	c, err := loadConfig("../openwrt/config.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	if !c.sharedLAN() || c.LuCIPort != 443 {
		t.Fatal("sample must allow LuCI HTTPS on the shared LAN")
	}
	c.LuCIPort = c.PortalPort
	if c.validate() == nil {
		t.Fatal("same-address listener port collision accepted")
	}
}

func TestRestoreBindingsOnSharedLAN(t *testing.T) {
	s, backend, a, _, member := fixture(t)
	connected(t, s, a, time.Now())
	if err := s.claimDevice(t.Context(), a, member.MAC, time.Now()); err != nil {
		t.Fatal(err)
	}
	c := s.cfg
	c.UsersBridge = "br-lan"
	restarted, err := newService(c, s.store, backend, s.provider)
	if err != nil {
		t.Fatal(err)
	}
	member.Port = c.UsersBridge
	if restarted.wanted[a.MAC] != c.UsersBridge || restarted.owner(member) != a.MAC {
		t.Fatal("saved devices did not follow the configured LAN")
	}
	member.IP = member.IP.Next()
	if restarted.owner(member) != a.MAC {
		t.Fatal("new IP lost the MAC binding")
	}
}

func TestMemberRestoresGroupAfterIdleReleaseAndRestart(t *testing.T) {
	s, kernel, owner, b, h := fixture(t)
	ctx := t.Context()
	now := time.Now()
	s.cfg.Users = netip.MustParsePrefix("192.168.20.1/24")
	s.cfg.UsersBridge = "lan0"
	owner.Port, b.Port, h.Port = "lan0", "lan0", "lan0"
	for _, d := range []device{owner, b, h} {
		kernel.o.Online[d.MAC] = d
	}
	s.obs, _ = kernel.observe(ctx)
	w := connected(t, s, owner, now)
	for _, member := range []device{b, h} {
		if err := s.claimDevice(ctx, owner, member.MAC, now); err != nil {
			t.Fatal(err)
		}
	}
	original := proxyProfile{Enabled: true, Config: `{"rules":["MATCH,DIRECT"]}`, Selections: `{"work":"DIRECT"}`}
	if _, err := s.store.db.Exec("INSERT INTO proxy_profiles(owner,enabled,config,selections) VALUES(?,?,?,?)", owner.MAC, original.Enabled, original.Config, original.Selections); err != nil {
		t.Fatal(err)
	}
	clear(kernel.o.Online)
	kernel.o.Absent = map[string]bool{}
	for _, d := range []device{owner, b, h} {
		kernel.o.Absent[d.MAC] = true
	}
	s.reconcile(ctx, now)
	s.reconcile(ctx, now.Add(idleGrace))
	if kernel.released != 1 || len(s.wans) != 0 {
		t.Fatal("WAN still allocated")
	}

	restored, err := newService(s.cfg, s.store, kernel, s.provider)
	if err != nil {
		t.Fatal(err)
	}
	ctrl := control{service: restored, ctx: ctx}
	for _, d := range []device{b, h} {
		kernel.o.Online[d.MAC] = d
		delete(kernel.o.Absent, d.MAC)
	}
	restored.reconcile(ctx, now)
	member := ctrl.handle(request{IP: b.IP, Action: "entry", Auto: true}, false)
	fresh := restored.wans[owner.MAC]
	if fresh == nil || fresh.WAN.MAC != w.WAN.MAC || fresh.WAN.Generation == w.WAN.Generation ||
		!fresh.WAN.proxyEnabled || restored.profiles[owner.MAC] != original || len(restored.wans) != 1 {
		t.Fatal("failed to restore the original group on first member return")
	}
	fresh.WAN.Lease = w.WAN.Lease
	fresh.Status = "AUTH_REQUIRED"
	other := ctrl.handle(request{IP: h.IP, Action: "entry", Auto: true}, false)
	if member.Error != "" || member.Data.Attempt == "" || !member.Data.Shared || other.Data.Attempt != member.Data.Attempt || other.Data.Portal == "" ||
		restored.status(b).Portal == "" || restored.status(b).Proxy != "" {
		t.Fatal("group members did not receive the shared login path", member, other)
	}
	if err := restored.refresh(ctx, now.Add(12*time.Minute)); err != nil || len(kernel.rules) != 2 {
		t.Fatal("expected both members to keep their login path", err, kernel.rules)
	}
	for _, rule := range kernel.rules {
		if rule.Active || rule.WAN != &fresh.WAN || (rule.Device != b && rule.Device != h) {
			t.Fatal("unexpected pre-authentication access", rule)
		}
	}
	check := request{IP: h.IP, Session: other.Session, CSRF: other.CSRF, Action: "check", Value: w.Attempt}
	if got := ctrl.handle(check, false); got.Error != "ATTEMPT_NOT_FOUND" {
		t.Fatal("accepted a check for a recycled WAN", got)
	}
	check.Value = member.Data.Attempt
	if got := ctrl.handle(check, false); got.Error != "" {
		t.Fatal("another member could not check this WAN", got)
	}
	delete(restored.obs.Online, b.MAC)
	if !restored.mayLogin(h, fresh) || restored.mayLogin(b, fresh) {
		t.Fatal("only current members should retain login access")
	}
	h.IP = h.IP.Next()
	kernel.o.Leases[h.MAC] = h.IP
	kernel.o.Online[h.MAC] = h
	restored.reconcile(ctx, now)
	restored.reconcile(ctx, now.Add(time.Second))
	if !restored.bindings[h.MAC].Valid || !restored.mayLogin(h, fresh) || restored.owner(h) != owner.MAC {
		t.Fatal("changing the IP lost the remembered group")
	}
}

func TestPortalWorkerExitsOnControllerStop(t *testing.T) {
	c := defaults()
	c.Enabled, c.PortalHTTP = true, true
	c.Users, c.PortalPort = netip.MustParsePrefix("127.0.0.1/32"), 0
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serveWeb(ctx, c) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("portal worker ignored controller shutdown")
	}
}

func TestDHCPAutoAllocationAndExplicitDisconnect(t *testing.T) {
	s, kernel, a, b, stale := fixture(t)
	s.cfg.UsersBridge = "br-lan"
	s.cfg.Users = netip.MustParsePrefix("192.168.20.1/24")
	s.cfg.MaxPending = 1
	for _, client := range []device{a, b} {
		client.Port = s.cfg.UsersBridge
		kernel.o.Online[client.MAC] = client
	}
	delete(kernel.o.Online, stale.MAC) // A lease alone is not proof of presence.
	now := time.Now()
	s.reconcile(t.Context(), now)
	first := s.wans[a.MAC]
	if len(s.wans) != 1 || first == nil || !first.Created {
		t.Fatal("verified DHCP device did not automatically obtain the first slot")
	}
	first.Status = "AUTH_REQUIRED"
	first.NextProbe = now.Add(time.Hour)
	first.WAN.Lease = lease{IP: address("192.0.2.8"), Expires: now.Add(time.Hour)}
	s.reconcile(t.Context(), now.Add(time.Second))
	if s.wans[b.MAC] == nil || s.wans[a.MAC] != first || s.wans[stale.MAC] != nil || len(kernel.rules) != 1 || kernel.rules[0].Device.MAC != a.MAC || kernel.rules[0].Active {
		t.Fatal("pending capacity, DHCP identity or pre-login forwarding incorrect")
	}
	if err := s.disconnect(t.Context(), a.MAC); err != nil {
		t.Fatal(err)
	}
	restored, err := newService(s.cfg, s.store, kernel, s.provider)
	if err != nil {
		t.Fatal(err)
	}
	restored.reconcile(t.Context(), now.Add(2*time.Second))
	if restored.wans[a.MAC] != nil {
		t.Fatal("explicit disconnect lost on restart")
	}
	ctrl := control{service: restored, ctx: t.Context()}
	if reply := ctrl.handle(request{Action: "entry", IP: a.IP, Auto: true}, false); reply.Error != "" || restored.wans[a.MAC] != nil {
		t.Fatal("opening portal overrode disconnect", reply)
	}
	delete(kernel.o.Online, a.MAC)
	kernel.o.Absent = map[string]bool{a.MAC: true}
	restored.reconcile(t.Context(), now.Add(3*time.Second))
	if _, ok := restored.wanted[a.MAC]; ok {
		t.Fatal("offline group still paused")
	}
	a.Port = s.cfg.UsersBridge
	kernel.o.Online[a.MAC] = a
	restored.cfg.MaxPending = 2
	restored.reconcile(t.Context(), now.Add(4*time.Second))
	if w := restored.wans[a.MAC]; w == nil || w.WAN.MAC != first.WAN.MAC {
		t.Fatal("returning DHCP device lost its WAN identity")
	}
}

func TestClaimDHCPDeviceBeforeFirstProbe(t *testing.T) {
	s, k, owner, target, _ := fixture(t)
	s.cfg.UsersBridge = "br-lan"
	owner.Port, target.Port = "br-lan", "br-lan"
	k.o.Online[owner.MAC], k.o.Online[target.MAC] = owner, target
	now := time.Now()
	s.reconcile(t.Context(), now)
	if s.wans[target.MAC] == nil || s.wans[target.MAC].Status != "ALLOCATING" {
		t.Fatal("expected automatically preparing target")
	}
	if err := s.claimDevice(t.Context(), owner, target.MAC, now); err != nil {
		t.Fatal(err)
	}
	if s.owner(target) != owner.MAC || len(s.claims) != 0 {
		t.Fatal("automatic reservation alone required target consent")
	}
}
