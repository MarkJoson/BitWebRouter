package main

import (
	"net/netip"
	"testing"
	"time"
)

func TestGroupRetentionClock(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   string
		elapsed time.Duration
		release bool
	}{
		{"ten minutes", "ACTIVE", idleGrace, false},
		{"uncertain uplink", "DEGRADED", retainPeriod - time.Second, false},
		{"deadline", "ACTIVE", retainPeriod, true},
		{"signed out", "AUTH_REQUIRED", time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, k, a, _, _ := fixture(t)
			now := time.Now().Truncate(time.Second)
			w := connected(t, s, a, now)
			if err := s.groupSettings(t.Context(), a, "retention-on", "", now); err != nil {
				t.Fatal(err)
			}
			deadline := now.Add(retainPeriod).Unix()
			delete(k.o.Online, a.MAC)
			k.o.Absent = map[string]bool{a.MAC: true}
			w.Status = tc.state
			w.NextProbe = now.Add(retainPeriod + time.Hour)
			s.reconcile(t.Context(), now.Add(tc.elapsed))
			if (s.wans[a.MAC] == nil) != tc.release {
				t.Fatalf("unexpected release, status %s", tc.state)
			}
			if !tc.release && s.retention[a.MAC] != deadline {
				t.Fatal("empty group refreshed deadline")
			}
			reloaded, err := newService(s.cfg, s.store, k, s.provider)
			if err != nil {
				t.Fatal(err)
			}
			reloaded.reconcile(t.Context(), now.Add(tc.elapsed))
			if (reloaded.wans[a.MAC] == nil) != tc.release {
				t.Fatal("reboot changed hold")
			}
			if fresh := reloaded.wans[a.MAC]; fresh != nil && fresh.WAN.MAC != w.WAN.MAC {
				t.Fatal("reboot changed exit identity")
			}
		})
	}
}

func TestRotateAndMembershipControls(t *testing.T) {
	s, _, a, b, h := fixture(t)
	now := time.Now()
	aw := connected(t, s, a, now)
	bw := connected(t, s, b, now)
	if err := s.claimDevice(t.Context(), a, h.MAC, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.changeProxy(t.Context(), a, "proxy-enable", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.groupSettings(t.Context(), a, "retention-on", "", now); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"rotate", "retention-on", "retention-off"} {
		if s.groupSettings(t.Context(), h, action, aw.WAN.MAC, now) == nil {
			t.Fatalf("member allowed %s", action)
		}
	}
	if err := s.groupSettings(t.Context(), a, "rotate", aw.WAN.MAC, now); err != nil {
		t.Fatal(err)
	}
	s.reconcile(t.Context(), now.Add(time.Second))
	newWAN := s.wans[a.MAC]
	if newWAN == nil || newWAN.WAN.MAC == aw.WAN.MAC || !s.profiles[a.MAC].Enabled || s.owner(h) != a.MAC || s.retention[a.MAC] == 0 || s.wans[b.MAC] != bw {
		t.Fatal("rotation did not preserve group settings or isolate the other WAN")
	}
	if s.groupSettings(t.Context(), a, "rotate", aw.WAN.MAC, now) == nil {
		t.Fatal("stale request rotated twice")
	}
	newWAN.Status = "AUTH_REQUIRED"
	s.reconcile(t.Context(), now.Add(2*time.Second))
	if s.wans[a.MAC] != newWAN || !s.mayLogin(h, newWAN) {
		t.Fatal("online member lost its official login path")
	}
}

func TestRetentionRenewsWithVerifiedMemberOnly(t *testing.T) {
	s, k, a, _, member := fixture(t)
	now := time.Now().Truncate(time.Second)
	w := connected(t, s, a, now)
	if err := s.claimDevice(t.Context(), a, member.MAC, now); err != nil {
		t.Fatal(err)
	}
	if err := s.groupSettings(t.Context(), a, "retention-on", "", now); err != nil {
		t.Fatal(err)
	}
	delete(k.o.Online, a.MAC)
	s.reconcile(t.Context(), now.Add(time.Second))
	results := make(chan authState)
	s.provider = fakeProvider{results}
	verify := func(at time.Time) {
		s.mu.Lock()
		s.probe(t.Context(), w, at)
		s.mu.Unlock()
		results <- verified
		for end := time.Now().Add(time.Second); time.Now().Before(end); {
			s.mu.Lock()
			done := !w.Probing
			s.mu.Unlock()
			if done {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("probe did not finish")
	}
	verify(now.Add(time.Minute))
	want := now.Add(time.Minute + retainPeriod).Unix()
	if s.retention[a.MAC] != want {
		t.Fatal("online member did not renew")
	}
	delete(k.o.Online, member.MAC)
	k.o.Absent = map[string]bool{member.MAC: true, a.MAC: true}
	w.NextProbe = now.Add(time.Hour)
	s.reconcile(t.Context(), now.Add(2*time.Minute))
	verify(now.Add(3 * time.Minute))
	if s.retention[a.MAC] != want {
		t.Fatal("router probe extended empty group's hold")
	}
}

func TestDeviceNamesFollowMAC(t *testing.T) {
	s, _, a, b, member := fixture(t)
	now := time.Now()
	connected(t, s, a, now)
	if err := s.claimDevice(t.Context(), a, member.MAC, now); err != nil {
		t.Fatal(err)
	}
	o := observations{Leases: map[string]netip.Addr{}}
	raw := "0 " + a.MAC + " " + a.IP.String() + " ThinkPad *\n0 " + member.MAC + " " + member.IP.String() + " * *\n0 " + b.MAC + " " + b.IP.String() + " another-computer *\n"
	o.readLeases([]byte(raw), netip.MustParsePrefix("192.168.20.1/24"), now)
	s.obs.Hostnames = o.Hostnames
	group := s.groupDevices(a.MAC)
	if len(group) != 2 {
		t.Fatalf("unexpected group: %+v", group)
	}
	for _, d := range group {
		if d.MAC == a.MAC && d.Hostname != "ThinkPad" || d.MAC == member.MAC && d.Hostname != "" || d.MAC == b.MAC {
			t.Fatalf("incorrect hostname: %+v", d)
		}
	}
	o = observations{Leases: map[string]netip.Addr{}}
	o.readLeases([]byte(raw+"0 "+b.MAC+" "+a.IP.String()+" wrong-name *\n"), netip.MustParsePrefix("192.168.20.1/24"), now)
	if o.Hostnames[a.MAC] != "" || o.Hostnames[b.MAC] != "" {
		t.Fatal("conflicting lease leaked a name")
	}
}
