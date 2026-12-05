package main

import (
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestBITPortalConfiguration(t *testing.T) {
	c, err := loadConfig("../openwrt/config.example.json")
	if err != nil {
		t.Fatal(err)
	}
	c.Provider = "bit-srun"
	c.Allowed = []portalTarget{bitLoginTarget}
	c.PortalURL = bitLoginURL
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"http://10.0.0.55:81/index_8.html", "http://10.0.0.56/index_8.html", bitLoginURL + "?redirect=elsewhere", "http://10.0.0.55/other"} {
		if c.allowedURL(invalid) {
			t.Fatalf("accepted %q", invalid)
		}
	}
	c.Allowed = append(c.Allowed, portalTarget{Host: "elsewhere", IP: netip.MustParseAddr("10.0.0.54"), Port: 80})
	if c.validate() == nil {
		t.Fatal("accepted additional preauth target")
	}
	c.Provider = "https"
	if c.allowedURL(bitLoginURL) {
		t.Fatal("HTTP unexpectedly allowed for default provider")
	}
}

func TestPlainLANPortalOrigins(t *testing.T) {
	c := defaults()
	c.Users = netip.MustParsePrefix("192.168.20.1/24")
	c.PortalHost = "bitwebrouter.lan"
	c.PortalHTTP = true
	c.PortalPort = 8080
	c.RunDir = t.TempDir()
	ip, name := "192.168.20.1:8080", "bitwebrouter.lan:8080"
	check := func(method, host, path, origin string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader("{}"))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		webHandler(c).ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s%s origin %q: got %d, want %d", method, host, path, origin, w.Code, want)
		}
		return w.Body.String()
	}
	for _, host := range []string{name, ip} {
		for _, path := range []string{"/portal?fas=test", "/ui.js", "/ui.css"} {
			check("GET", host, path, "", 200)
			check("GET", "unrelated.lan:8080", path, "", 421)
		}
		if !strings.Contains(check("GET", host, "/capport", "", 200), "http://"+ip+"/portal?login=1") {
			t.Fatal("CAPPORT fallback requires DNS")
		}
		check("POST", host, "/api/v1/device/session", "http://"+host, 503) // Reached the unavailable test socket.
	}
	check("POST", ip, "/api/v1/device/session", "http://"+name, 403)
	check("PUT", ip, "/clash/configs", "http://"+name, 403)
	check("POST", name, "/api/v1/device/session", "http://"+ip, 403)
	c.PortalHTTP = false
	check("GET", ip, "/portal", "", 421)
	if c.advertisedPortalHost() != c.PortalHost || c.sessionCookie() != "__Host-campus" {
		t.Fatal("HTTPS defaults lost")
	}
}
