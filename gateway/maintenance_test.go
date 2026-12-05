package main

import (
	"net/netip"
	"testing"
	"time"
)

func TestMaintenanceMembershipAndRecovery(t *testing.T) {
	s, k, a, b, h := fixture(t)
	s.cfg.Users = netip.MustParsePrefix("192.168.20.1/24")
	ctx := t.Context()
	now := time.Now()
	apply := func(d device, login bool) {
		t.Helper()
		if err := s.editMaintenance(ctx, "maintenance_set", request{IP: d.IP, Value: d.MAC, Login: login}); err != nil {
			t.Fatal(err)
		}
	}
	apply(a, true)
	apply(b, false)
	s.reconcile(ctx, now)
	w := s.wans[maintenanceOwner]
	if w == nil || len(s.wans) != 1 || !s.mayLogin(a, w) || s.mayLogin(b, w) {
		t.Fatal("expected one shared WAN and one login device")
	}
	apply(b, true)
	s.reconcile(ctx, now)
	if s.mayLogin(a, w) || !s.mayLogin(b, w) {
		t.Fatal("login responsibility did not transfer")
	}
	for _, ip := range []string{"192.168.20.0", "192.168.20.1", "192.168.20.255", "192.168.21.5"} {
		if err := s.editMaintenance(ctx, "maintenance_set", request{IP: address(ip), Value: h.MAC}); err == nil {
			t.Errorf("accepted reserved IP %s", ip)
		}
	}
	if err := s.editMaintenance(ctx, "maintenance_set", request{IP: a.IP, Value: h.MAC}); err == nil {
		t.Fatal("two MACs enrolled for one IP")
	}
	if err := s.connect(t.Context(), b, now); err == nil {
		t.Fatal("personal connect overrode maintenance group")
	}
	changed := a
	changed.IP = address("192.168.20.21")
	k.o.Online[a.MAC] = changed
	k.o.Leases[a.MAC] = changed.IP
	s.reconcile(ctx, now)
	s.reconcile(ctx, now.Add(time.Second))
	reloaded, err := newService(s.cfg, s.store, k, s.provider)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.maintenance[a.MAC].Valid || reloaded.maintenance[a.MAC].IP != changed.IP || !reloaded.maintenance[b.MAC].Login {
		t.Fatal("invalidation or login selection lost on restart")
	}
	k.o.Online[a.MAC] = a
	k.o.Leases[a.MAC] = a.IP
	s.reconcile(ctx, now)
	s.reconcile(ctx, now.Add(time.Second))
	if _, ok := s.current(a.IP); !ok {
		t.Fatal("original MAC did not retain registration")
	}
	apply(a, false)
	s.reconcile(ctx, now)
	if s.owner(a) != maintenanceOwner {
		t.Fatal("administrator could not re-confirm pair")
	}
	w.Created = true
	w.Status = "ACTIVE"
	w.WAN.Lease = lease{IP: address("192.0.2.51"), Expires: now.Add(time.Hour)}
	w.NextProbe = now.Add(time.Hour)
	k.o.Absent = map[string]bool{a.MAC: false, b.MAC: true}
	delete(k.o.Online, b.MAC)
	s.reconcile(ctx, now)
	if !w.EmptySince.IsZero() {
		t.Fatal("offline login device started the grace period while a member was online")
	}
	delete(k.o.Online, a.MAC)
	k.o.Absent[a.MAC] = true
	s.reconcile(ctx, now)
	s.reconcile(ctx, now.Add(idleGrace-time.Second))
	if s.wans[maintenanceOwner] != w {
		t.Fatal("shared WAN released early")
	}
	if !s.allOffline(maintenanceOwner) {
		t.Fatal("offline group still marked online")
	}
	s.reconcile(ctx, now.Add(idleGrace))
	if s.wans[maintenanceOwner] != nil || len(s.maintenance) != 2 {
		t.Fatal("idle group release dropped registration or kept WAN")
	}
}

func TestOfflineMaintenanceAddressCanBeReassigned(t *testing.T) {
	s, _, old, newDevice, _ := fixture(t)
	s.cfg.Users = netip.MustParsePrefix("192.168.20.1/24")
	if err := s.editMaintenance(t.Context(), "maintenance_set", request{IP: old.IP, Value: old.MAC, Login: true}); err != nil {
		t.Fatal(err)
	}
	delete(s.obs.Online, old.MAC)
	newDevice.IP = old.IP
	s.obs.Online[newDevice.MAC] = newDevice
	if s.owner(newDevice) == maintenanceOwner || s.maintenanceLogin(newDevice) {
		t.Fatal("old IP transferred the role")
	}
	if err := s.editMaintenance(t.Context(), "maintenance_set", request{IP: old.IP, Value: newDevice.MAC}); err != nil {
		t.Fatal(err)
	}
	if !s.maintenance[old.MAC].Login || s.maintenance[newDevice.MAC].Login {
		t.Fatal("enrolling a reused IP transferred the login role")
	}
}
