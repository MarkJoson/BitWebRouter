package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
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

func TestPlainLANPortalRedirect(t *testing.T) {
	c := defaults()
	c.Users = netip.MustParsePrefix("192.168.20.1/24")
	c.PortalHost = "bitwebrouter.lan"
	c.PortalHTTP = true
	c.PortalPort = 8080
	if c.sessionCookie() == "__Host-campus" {
		t.Fatal("secure cookie prefix on HTTP")
	}
	for host, want := range map[string]int{"bitwebrouter.lan:8080": 200, "192.168.20.1:8080": 302, "unrelated.lan:8080": 421} {
		w := httptest.NewRecorder()
		webHandler(c).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://"+host+"/portal", nil))
		if w.Code != want || (want == 302 && w.Header().Get("Location") != "http://bitwebrouter.lan:8080/portal") {
			t.Fatalf("%s: %d, %q", host, w.Code, w.Header().Get("Location"))
		}
	}
	c.PortalHTTP = false
	if c.portalOrigin() != "https://bitwebrouter.lan:8080" || c.sessionCookie() != "__Host-campus" {
		t.Fatal("HTTPS defaults lost")
	}
}
