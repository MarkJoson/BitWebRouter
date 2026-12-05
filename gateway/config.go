package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	configPath   = "/etc/campus-gateway/config.json"
	maxWANSlots  = 128
	proxyMarkBit = uint32(1 << 23)
	markMask     = uint32(0xff000000) | proxyMarkBit
	ndsMask      = uint32(0x00030000)
	idleGrace    = 10 * time.Minute
	gateTTL      = 15 * time.Second
	claimTTL     = 10 * time.Minute
)

var ifNamePattern = regexp.MustCompile(`^[[:alnum:]_.-]{1,15}$`)
var hostnamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]{0,252}$`)

type portalTarget struct {
	Host string     `json:"host"`
	IP   netip.Addr `json:"ip"`
	Port uint16     `json:"port"`
}

type config struct {
	Enabled     bool            `json:"enabled"`
	Mode        string          `json:"mode"`
	Uplink      string          `json:"uplink"`
	UsersBridge string          `json:"users_bridge"`
	UserPorts   map[string]bool `json:"user_ports"` // true permits direct adoption on this verified port.
	Users       netip.Prefix    `json:"users"`
	Management  netip.Prefix    `json:"management"`
	Protected   []netip.Prefix  `json:"protected_networks"`
	PortalHTTP  bool            `json:"portal_http,omitempty"`
	PortalHost  string          `json:"portal_host"`
	PortalPort  uint16          `json:"portal_port"`
	LuCIPort    uint16          `json:"luci_https_port"`
	TLSCert     string          `json:"tls_cert"`
	TLSKey      string          `json:"tls_key"`
	ProbeCA     string          `json:"probe_ca"`
	FASKey      string          `json:"fas_key_file"`
	Provider    string          `json:"provider"`
	PortalURL   string          `json:"portal_url"`
	Allowed     []portalTarget  `json:"portal_targets"`
	ProbeURL    string          `json:"probe_url"`
	ProbeIP     netip.Addr      `json:"probe_ip"`
	LeaseFile   string          `json:"lease_file"`
	StateDir    string          `json:"state_dir"`
	RunDir      string          `json:"run_dir"`
	MaxWANs     int             `json:"max_wans"`
	MaxPending  int             `json:"max_pending"`
	TableBase   int             `json:"table_base"`
	RuleBase    int             `json:"rule_base"`
	NDS         bool            `json:"opennds"`

	// Accept existing site files during upgrades. LuCI owns administrator authentication.
	LegacyAdminHost string `json:"admin_host"`
	LegacyAdminPort uint16 `json:"admin_port"`
	LegacyAdminHash string `json:"admin_hash"`
}

func defaults() config {
	return config{Mode: "trusted-lab-only", PortalPort: 8443, LuCIPort: 443,
		StateDir: "/etc/campus-gateway/state", RunDir: "/var/run/campus-gateway", LeaseFile: "/tmp/dhcp.leases",
		MaxWANs: maxWANSlots, MaxPending: 4, TableBase: 12000, RuleBase: 12000, NDS: true}
}

func loadConfig(path string) (config, error) {
	c := defaults()
	file, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&c); err != nil {
		return c, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return c, errors.New("unexpected data after configuration")
	}
	if !c.Enabled {
		return c, nil
	}
	return c, c.validate()
}

func validAddress(ip netip.Addr) bool {
	return ip.Is4() && ip.IsGlobalUnicast() && !ip.IsLinkLocalUnicast() && !ip.IsLoopback()
}

func (c config) sharedLAN() bool {
	return !c.Management.IsValid()
}

func (c config) protected(ip netip.Addr) bool {
	if c.Users.Contains(ip) || c.Management.Contains(ip) || !validAddress(ip) {
		return true
	}
	for _, p := range c.Protected {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func (c config) validate() error {
	if c.Mode != "trusted-lab-only" {
		return errors.New("only trusted-lab-only is supported")
	}
	if !ifNamePattern.MatchString(c.Uplink) || !ifNamePattern.MatchString(c.UsersBridge) || c.Uplink == c.UsersBridge ||
		strings.HasPrefix(c.Uplink, "cwan") || strings.HasPrefix(c.UsersBridge, "cwan") || (!c.sharedLAN() && len(c.UserPorts) == 0) {
		return errors.New("configure distinct uplink, users bridge and user ports")
	}
	for p := range c.UserPorts {
		if !ifNamePattern.MatchString(p) || p == c.Uplink || p == c.UsersBridge || strings.HasPrefix(p, "cwan") {
			return errors.New("invalid access port")
		}
	}
	if !validAddress(c.Users.Addr()) || c.Users.Bits() < 8 || c.Users.Bits() > 30 {
		return errors.New("configure the LAN IPv4 address and prefix")
	}
	if c.sharedLAN() && len(c.UserPorts) != 0 {
		return errors.New("shared LAN has no per-port claim settings")
	}
	if !c.sharedLAN() && (!validAddress(c.Management.Addr()) || c.Users.Overlaps(c.Management) ||
		c.Management.Bits() < 8 || c.Management.Bits() > 30) {
		return errors.New("configure nonoverlapping IPv4 user and management addresses with prefix")
	}
	for _, p := range c.Protected {
		if !p.Addr().Is4() {
			return errors.New("protected networks must be IPv4")
		}
	}
	if !hostnamePattern.MatchString(c.PortalHost) || c.PortalPort < 1024 || c.LuCIPort == 0 || c.LuCIPort == c.PortalPort || c.LuCIPort == 2050 || c.PortalPort == 2050 {
		return errors.New("configure a portal hostname and distinct portal, LuCI HTTPS and openNDS ports")
	}
	if c.MaxWANs < 1 || c.MaxWANs > maxWANSlots || c.MaxPending < 1 || c.MaxPending > c.MaxWANs ||
		c.TableBase < 256 || c.TableBase > 1<<30 || c.RuleBase < 10 || c.RuleBase+2*c.MaxWANs+3 >= 32766 {
		return errors.New("invalid WAN capacity or routing range")
	}
	paths := []string{c.StateDir, c.RunDir, c.LeaseFile, c.FASKey}
	if !c.PortalHTTP {
		paths = append(paths, c.TLSCert, c.TLSKey)
	}
	for _, path := range paths {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
			return errors.New("invalid configuration path")
		}
	}
	if c.Provider != "https" && c.Provider != "mock" && c.Provider != "bit-srun" {
		return errors.New("select a supported campus provider")
	}
	if !c.NDS && c.Provider != "mock" {
		return errors.New("openNDS is required for a non-mock provider")
	}
	if (c.ProbeCA != "" && !filepath.IsAbs(c.ProbeCA)) || c.protected(c.ProbeIP) {
		return errors.New("invalid upstream probe address or CA")
	}
	if _, err := httpsURL(c.ProbeURL); err != nil {
		return fmt.Errorf("probe: %w", err)
	}
	if c.Provider == "bit-srun" && (c.PortalURL != bitLoginURL || len(c.Allowed) != 1 || c.Allowed[0] != bitLoginTarget) {
		return errors.New("BIT SRun requires the single official 10.0.0.55:80 target")
	}
	if !c.allowedURL(c.PortalURL) {
		return errors.New("portal URL must be an approved target")
	}
	for _, t := range c.Allowed {
		if !hostnamePattern.MatchString(t.Host) || c.protected(t.IP) || t.Port == 0 || t.IP == c.ProbeIP {
			return errors.New("invalid authentication target")
		}
	}
	return nil
}

func httpsURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || !hostnamePattern.MatchString(u.Hostname()) ||
		u.User != nil || u.Opaque != "" || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return nil, errors.New("expected absolute HTTPS URL without credentials, query or fragment")
	}
	return u, nil
}

const bitLoginURL = "http://10.0.0.55/index_8.html"

var bitLoginTarget = portalTarget{Host: "10.0.0.55", IP: netip.MustParseAddr("10.0.0.55"), Port: 80}

func (c config) allowedURL(s string) bool {
	if c.Provider == "bit-srun" {
		return s == bitLoginURL
	}
	u, err := httpsURL(s)
	if err != nil {
		return false
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	for _, t := range c.Allowed {
		if strings.EqualFold(t.Host, u.Hostname()) && strconv.Itoa(int(t.Port)) == port && !c.protected(t.IP) {
			return true
		}
	}
	return false
}

func macAddress(s string) (string, bool) {
	mac, err := net.ParseMAC(s)
	if err != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() == "00:00:00:00:00:00" {
		return "", false
	}
	return mac.String(), true
}

// Advertise a literal LAN address for HTTP portals, including captive detection.
func (c config) advertisedPortalHost() string {
	if c.PortalHTTP {
		return c.Users.Addr().String()
	}
	return c.PortalHost
}

func (c config) portalOrigin(host string) string {
	scheme := "https://"
	if c.PortalHTTP {
		scheme = "http://"
	}
	return scheme + net.JoinHostPort(host, strconv.Itoa(int(c.PortalPort)))
}

func (c config) sessionCookie() string {
	if c.PortalHTTP {
		return "campus_lan_session"
	}
	return "__Host-campus"
}
