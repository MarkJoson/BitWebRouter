package main

import (
	"fmt"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"
)

// This test requires a disposable network namespace with CAP_NET_ADMIN.
func TestKernelPolicy(t *testing.T) {
	if os.Getenv("CAMPUS_KERNEL_TEST") != "1" {
		t.Skip("requires the isolated kernel-policy test target")
	}
	ctx := t.Context()
	c := defaults()
	c.UsersBridge = "br-users"
	c.UserPorts = map[string]bool{"port-a": true, "port-b": true}
	c.Users = netip.MustParsePrefix("192.168.20.1/24")
	c.Management = netip.MustParsePrefix("192.168.1.1/24")
	c.Uplink = "parent"
	c.Allowed = []portalTarget{{Host: "login.example", IP: address("198.51.100.10"), Port: 443}}
	fw := firewall(c)
	init := fmt.Sprintf(`table inet fw4 {
	%s
	chain forward { type filter hook forward priority 0; policy drop;
	%s }
	chain input { type filter hook input priority 0; policy drop;
	%s }
	chain output { type filter hook output priority 0; policy accept;
	%s }
}`, fw.Table, fw.Forward, fw.Input, fw.Output)
	if err := nft(ctx, init); err != nil {
		t.Fatal(err)
	}
	l := linux{c: c}
	if err := l.initPolicy(ctx); err != nil {
		t.Fatal(err)
	}
	a := device{"02:00:00:00:00:01", address("192.168.20.51"), "port-a"}
	b := device{"02:00:00:00:00:02", address("192.168.20.52"), "port-b"}
	w1 := wan{Slot: 1, Lease: lease{IP: address("192.0.2.51"), Expires: time.Now().Add(time.Minute)}}
	w2 := wan{Slot: 2, Lease: lease{IP: address("192.0.2.52"), Expires: time.Now().Add(time.Minute)}}
	if err := l.policy(ctx, []device{a, b}, []access{{a, &w1, false}, {b, &w2, true}}); err != nil {
		t.Fatal(err)
	}
	// Commit a full policy at the supported capacity, including the first slot
	// in the second proxy subnet and the formerly colliding mark at slot 128.
	var devices []device
	var rules []access
	for slot := 1; slot <= maxWANSlots; slot++ {
		ip := netip.AddrFrom4([4]byte{192, 168, 20, byte(slot + 1)})
		d := device{fmt.Sprintf("02:00:00:01:00:%02x", slot), ip, "port-a"}
		w := &wan{Slot: slot, Generation: "12345678", Lease: lease{IP: netip.AddrFrom4([4]byte{192, 0, 2, byte(slot + 1)})},
			proxyEnabled: true, proxy: &proxyProcess{done: make(chan struct{})}}
		w.proxy.ready.Store(true)
		devices = append(devices, d)
		rules = append(rules, access{d, w, true})
	}
	if err := l.policy(ctx, devices, rules); err != nil {
		t.Fatalf("128 WAN policy: %v", err)
	}
	if err := l.policy(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
}

// The QEMU fixture runs this after stopping the controller, with its upstream DHCP still online.
func TestKernelWANStress(t *testing.T) {
	if os.Getenv("CAMPUS_WAN_STRESS") != "1" {
		t.Skip("requires the isolated OpenWrt VM stress fixture")
	}
	c, err := loadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	c.RunDir = t.TempDir()
	l := linux{c: c}
	for cycle := 1; cycle <= 100; cycle++ {
		w := wan{Slot: 1, Owner: "stress-device", MAC: "02:00:00:cf:01:01", Generation: randomID()}
		if err := l.create(t.Context(), &w); err != nil {
			t.Fatalf("cycle %d create: %v", cycle, err)
		}
		expiry := time.Now().Add(20 * time.Second)
		for time.Now().Before(expiry) {
			w.Lease, err = l.readLease(&w)
			if err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil {
			l.release(t.Context(), &w)
			t.Fatalf("cycle %d DHCP: %v", cycle, err)
		}
		ls := w.Lease
		w.Lease = lease{}
		if err := l.route(t.Context(), &w, ls); err != nil {
			l.release(t.Context(), &w)
			t.Fatalf("cycle %d route: %v", cycle, err)
		}
		w.Lease = ls
		if !l.valid(t.Context(), &w) {
			l.release(t.Context(), &w)
			t.Fatalf("cycle %d has no selected WAN route", cycle)
		}
		if err := l.release(t.Context(), &w); err != nil {
			t.Fatalf("cycle %d release: %v", cycle, err)
		}
		if _, err := os.Stat("/sys/class/net/" + w.name()); !os.IsNotExist(err) {
			t.Fatalf("cycle %d leaked %s", cycle, w.name())
		}
		if files, err := os.ReadDir(c.RunDir); err != nil || len(files) > 0 {
			t.Fatalf("cycle %d left DHCP events or ownership files: %v %v", cycle, files, err)
		}
		if cycle%10 == 0 {
			t.Logf("%d WAN allocations and clean releases", cycle)
		}
	}
}

// Run only against the disposable VM's isolated campus DHCP server.
func TestKernelWANCapacity(t *testing.T) {
	if os.Getenv("CAMPUS_WAN_CAPACITY") != "1" {
		t.Skip("requires isolated capacity fixture")
	}
	c, err := loadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	c.RunDir = t.TempDir()
	l := linux{c: c}
	ctx := t.Context()
	var live []*wan
	defer func() {
		for _, w := range live {
			if err := l.release(ctx, w); err != nil {
				t.Errorf("release %s: %v", w.name(), err)
			}
		}
	}()
	seen := map[netip.Addr]bool{}
	for start := 1; start <= maxWANSlots; start += 4 {
		var group sync.WaitGroup
		for slot := start; slot < start+4; slot++ {
			w := &wan{Slot: slot, Owner: fmt.Sprintf("capacity-%d", slot), MAC: fmt.Sprintf("02:00:ca:00:00:%02x", slot), Generation: randomID()}
			live = append(live, w)
			group.Go(func() {
				if err := l.create(ctx, w); err != nil {
					t.Errorf("create %d: %v", w.Slot, err)
					return
				}
				for until := time.Now().Add(50 * time.Second); time.Now().Before(until); {
					ls, err := l.readLease(w)
					if err == nil {
						if err = l.route(ctx, w, ls); err != nil {
							t.Errorf("route %d: %v", w.Slot, err)
							return
						}
						w.Lease = ls
						return
					}
					time.Sleep(200 * time.Millisecond)
				}
				t.Errorf("no DHCP lease for %s", w.name())
			})
		}
		group.Wait()
		if t.Failed() {
			return
		}
	}
	for _, w := range live {
		if seen[w.Lease.IP] || !l.valid(ctx, w) {
			t.Fatalf("duplicate address or wrong policy route: slot %d", w.Slot)
		}
		seen[w.Lease.IP] = true
	}
	t.Logf("%d simultaneous macvlan DHCP leases with distinct working policy routes", len(seen))
}
