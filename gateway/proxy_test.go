package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestImportedProfileBoundaries(t *testing.T) {
	for _, input := range []string{"external-controller: 0.0.0.0:9090", "tun: {enable: true}", "proxy-providers: {x: {type: file, path: /etc/passwd}}", "rules: []\n---\nrules: []", "proxies: &x []\nproxy-groups: *x", "http://example.com/nodes"} {
		if _, err := importProfile(input); err == nil {
			t.Fatalf("accepted an unsupported profile: %s", input)
		}
	}
	cfg, err := importProfile("proxy-providers:\n  nodes: {type: http, url: 'https://example.com/sub', path: /etc/foo}\nrules: ['MATCH,DIRECT']")
	if err != nil || strings.Contains(cfg, "/etc/foo") {
		t.Fatal("provider cache path was not isolated", err)
	}
	w := wan{Slot: 1, Lease: lease{DNS: []netip.Addr{address("192.0.2.1")}}}
	generated, err := runtimeProfile(cfg, &w)
	if err != nil || !strings.Contains(string(generated), "/data/api.sock") {
		t.Fatal("runtime config", err)
	}
}

func TestProxySessionAndPersistentOwnership(t *testing.T) {
	s, _, a, b, h := fixture(t)
	s.cfg.Users = netip.MustParsePrefix("192.168.20.1/24")
	s.cfg.RunDir = t.TempDir()
	ctrl := control{service: s, ctx: t.Context()}
	now := time.Now()
	connected(t, s, a, now)
	ss := ctrl.handle(request{IP: a.IP, Action: "entry"}, false)
	r := request{IP: a.IP, Session: ss.Session, CSRF: ss.CSRF, Action: "proxy-import", Value: "https://example.com/nodes?token=private"}
	if out := ctrl.handle(r, false); out.Error != "" {
		t.Fatal(out)
	}
	r.Action = "proxy-enable"
	r.CSRF = ""
	if out := ctrl.handle(r, false); out.Error != "CSRF_FAILED" {
		t.Fatal(out)
	}
	r.CSRF = ss.CSRF
	if out := ctrl.handle(r, false); out.Error != "" {
		t.Fatal(out)
	}
	r.Action = "proxy-import"
	r.Value = "external-controller: localhost"
	if out := ctrl.handle(r, false); out.Error != "INVALID_PROFILE" {
		t.Fatal(out)
	}
	if err := s.claimDevice(t.Context(), a, h.MAC, now); err != nil {
		t.Fatal(err)
	}
	member := ctrl.handle(request{IP: h.IP, Action: "entry"}, false)
	if out := ctrl.handle(request{IP: h.IP, Action: "proxy-disable", Session: member.Session, CSRF: member.CSRF}, false); out.Error != "ACCESS_DENIED" {
		t.Fatal(out)
	}
	status, _ := json.Marshal(s.status(a))
	if strings.Contains(string(status), "private") || s.status(h).Proxy != "" {
		t.Fatal("profile exposed")
	}
	if err := s.disconnect(t.Context(), a.MAC); err != nil {
		t.Fatal(err)
	}
	next := connected(t, s, b, now)
	if next.WAN.proxyEnabled || next.WAN.Slot != 1 {
		t.Fatal("slot inherited former owner's profile")
	}
	restored, err := newService(s.cfg, s.store, s.backend, s.provider)
	if err != nil || !restored.profiles[a.MAC].Enabled || restored.profiles[b.MAC].Enabled {
		t.Fatal("profile restore", err)
	}
}

func TestPrivatePanelMethods(t *testing.T) {
	for _, p := range []string{"/restart", "/configs", "/proxies/../configs", "/upgrade", "/providers/proxies/shared"} {
		if panelMethod("PUT", p) {
			t.Fatal(p)
		}
	}
	if !panelMethod("PUT", "/proxies/我的节点") || !panelMethod("GET", "/connections") {
		t.Fatal("missing dashboard operations")
	}
}

func TestUpgradeExistingProxyProfile(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "gateway.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE proxy_profiles(owner TEXT PRIMARY KEY, enabled INTEGER NOT NULL, config TEXT NOT NULL);
		CREATE TABLE maintenance(mac TEXT PRIMARY KEY, ip TEXT NOT NULL UNIQUE, login INTEGER NOT NULL, valid INTEGER NOT NULL);
		CREATE UNIQUE INDEX maintenance_login ON maintenance(login) WHERE login=1;
		INSERT INTO maintenance VALUES('test','192.168.20.8',1,1);
		INSERT INTO proxy_profiles VALUES ('owner', 1, 'example'); PRAGMA user_version=3;`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()
	got, err := store.proxyProfiles()
	if err != nil || got["owner"] != (proxyProfile{Config: "example", Enabled: true}) {
		t.Fatal("upgrade lost a pre-existing profile", err)
	}
}

type selectorTransport func(*http.Request) (*http.Response, error)

func (f selectorTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRestoreOnlyAvailableSelectorChoices(t *testing.T) {
	applied := 0
	fail := false
	client := &http.Client{Transport: selectorTransport(func(r *http.Request) (*http.Response, error) {
		body := ""
		status := 200
		switch r.Method {
		case "GET":
			body = `{"proxies":{"工作 组":{"all":["DIRECT","东京"]},"expired":{"all":["new"]}}}`
		case "PUT":
			if r.URL.Path != "/proxies/工作 组" {
				t.Fatal("restored a removed selector or node", r.URL)
			}
			var v struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&v); err != nil || v.Name != "东京" {
				t.Fatal("incorrect saved node", v, err)
			}
			applied++
			if fail {
				status = 503
			}
		default:
			t.Fatal(r.Method)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	p := proxyProcess{done: make(chan struct{})}
	choices := map[string]string{"工作 组": "东京", "expired": "old", "missing": "missing"}
	if !p.restoreNodes(client, choices) || applied != 1 {
		t.Fatal("selection restore did not complete")
	}
	fail = true
	if p.restoreNodes(client, choices) {
		t.Fatal("temporary controller error marked proxy ready")
	}
}

func TestSelectionsFollowSavedConfig(t *testing.T) {
	s, _, owner, _, _ := fixture(t)
	s.cfg.RunDir = t.TempDir()
	connected(t, s, owner, time.Now())
	ctx := t.Context()
	cfg := `{"rules":["MATCH,DIRECT"]}`
	for _, step := range []struct{ action, value string }{{"proxy-import", cfg}, {"proxy-enable", ""}} {
		if _, err := s.changeProxy(ctx, owner, step.action, step.value); err != nil {
			t.Fatal(err)
		}
	}
	p := s.profiles[owner.MAC]
	p.Selections = `{"group":"DIRECT"}`
	if _, err := s.store.db.Exec("UPDATE proxy_profiles SET selections=? WHERE owner=?", p.Selections, owner.MAC); err != nil {
		t.Fatal(err)
	}
	s.profiles[owner.MAC] = p
	for _, step := range []struct{ action, value, want string }{
		{"proxy-disable", "", p.Selections}, {"proxy-import", cfg, p.Selections}, {"proxy-enable", "", p.Selections},
		{"proxy-import", `{"rules":["MATCH,REJECT"]}`, ""}, {"proxy-forget", "", ""},
	} {
		if _, err := s.changeProxy(ctx, owner, step.action, step.value); err != nil {
			t.Fatal(err)
		}
		stored, err := s.store.proxyProfiles()
		if err != nil || stored[owner.MAC].Selections != step.want || stored[owner.MAC] != s.profiles[owner.MAC] {
			t.Fatal("incorrect stored selection after", step.action, err)
		}
		if _, exists := stored[owner.MAC]; step.action == "proxy-forget" && exists {
			t.Fatal("forgotten profile remains in database")
		}
	}
}

func Test128WANSlots(t *testing.T) {
	c, err := loadConfig("../openwrt/config.example.json")
	if err != nil || c.MaxWANs != 128 {
		t.Fatalf("128-WAN config: %v", err)
	}
	s, _, _, _, _ := fixture(t)
	s.cfg = c
	marks := map[uint32]bool{}
	tables := map[int]bool{}
	networks := map[netip.Prefix]bool{}
	pool := netip.MustParsePrefix("169.254.240.0/23")
	now := time.Now()
	for slot := 1; slot <= 128; slot++ {
		owner := fmt.Sprintf("02:00:00:01:00:%02x", slot)
		if err := s.allocate(owner, now); err != nil {
			t.Fatal(err)
		}
		r := s.wans[owner]
		w := r.WAN
		if w.Slot != slot {
			t.Fatalf("expected slot %d, got %d", slot, w.Slot)
		}
		r.Status = "ACTIVE"
		for _, mark := range []uint32{w.mark(), w.ingressMark()} {
			if mark == 0 || mark&markMask != mark || mark&ndsMask != 0 || marks[mark] {
				t.Fatalf("slot %d: invalid or duplicate mark %#x", slot, mark)
			}
			marks[mark] = true
		}
		proxyTable, err := strconv.Atoi(w.proxyTable(c))
		if err != nil {
			t.Fatal(err)
		}
		for _, table := range []int{c.TableBase + slot, proxyTable} {
			if tables[table] {
				t.Fatalf("duplicate routing table %d", table)
			}
			tables[table] = true
		}
		host := netip.MustParseAddr(w.proxyHost())
		peer := netip.MustParseAddr(w.proxyPeer())
		subnet := netip.PrefixFrom(host, 30).Masked()
		if networks[subnet] || !pool.Contains(host) || subnet.Addr().Next() != host || host.Next() != peer || !subnet.Contains(peer) {
			t.Fatalf("slot %d: invalid proxy link %s %s", slot, host, peer)
		}
		networks[subnet] = true
	}
	held := s.wans["02:00:00:01:00:01"]
	held.EmptySince = now.Add(-idleGrace)
	if err := s.setDeadline(held.WAN.Owner, now.Add(retainPeriod).Unix()); err != nil {
		t.Fatal(err)
	}
	candidate := device{MAC: "02:11:00:00:00:01", Port: c.UsersBridge}
	if err := s.allocate(candidate.MAC, now); err == nil || err.Error() != "WAN_CAPACITY_EXCEEDED" {
		t.Fatal("allocated slot 129", err)
	}
	if len(s.wans) != 128 || s.wans[held.WAN.Owner] != held || s.status(candidate).Status != "CAPACITY_FULL" {
		t.Fatal("capacity status or retained slot lost")
	}
}
