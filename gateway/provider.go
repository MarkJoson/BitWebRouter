package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type authState string

const (
	required authState = "AUTH_REQUIRED"
	verified authState = "VERIFIED"
	unknown  authState = "UNKNOWN"
)

type campusProvider interface {
	DiscoverPortal() string
	Probe(context.Context, *wan) authState
	Logout(context.Context, *wan) error
}

var errLogoutUnsupported = errors.New("upstream logout unsupported")

type httpsProvider struct {
	c     config
	roots *x509.CertPool
}

func newProvider(c config) (httpsProvider, error) {
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if c.ProbeCA != "" {
		pem, err := os.ReadFile(c.ProbeCA)
		if err != nil {
			return httpsProvider{}, err
		}
		if !roots.AppendCertsFromPEM(pem) {
			return httpsProvider{}, errors.New("invalid upstream CA")
		}
	}
	return httpsProvider{c, roots}, nil
}

func (p httpsProvider) DiscoverPortal() string             { return p.c.PortalURL }
func (p httpsProvider) Logout(context.Context, *wan) error { return errLogoutUnsupported }

func wanDialer(w *wan, udp bool) net.Dialer {
	return interfaceDialer(w.name(), w.Lease.IP, w.mark(), udp)
}

func interfaceDialer(iface string, ip netip.Addr, mark uint32, udp bool) net.Dialer {
	local := net.IP(ip.AsSlice())
	var addr net.Addr = &net.TCPAddr{IP: local}
	if udp {
		addr = &net.UDPAddr{IP: local}
	}
	return net.Dialer{Timeout: 3 * time.Second, LocalAddr: addr, Control: func(_, _ string, conn syscall.RawConn) error {
		var sockErr error
		err := conn.Control(func(fd uintptr) {
			sockErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, iface)
			if sockErr == nil && mark != 0 {
				sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, int(mark))
			}
		})
		return errors.Join(err, sockErr)
	}}
}

func (p httpsProvider) Probe(ctx context.Context, w *wan) authState {
	state := p.probeURL(ctx, w, false)
	if state == unknown && p.c.Provider == "bit-srun" {
		return p.probeURL(ctx, w, true)
	}
	return state
}

// An HTTP redirect can identify a captive WAN. Only a verified TLS 204 can open it.
func (p httpsProvider) probeURL(ctx context.Context, w *wan, discovery bool) authState {
	dialer := wanDialer(w, false)
	target, _ := httpsURL(p.c.ProbeURL)
	if discovery {
		target.Scheme = "http"
		target.Host = target.Hostname()
	}
	port := target.Port()
	if port == "" {
		port = "443"
		if discovery {
			port = "80"
		}
	}
	transport := &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: p.roots},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", net.JoinHostPort(p.c.ProbeIP.String(), port))
		},
	}
	client := http.Client{Transport: transport, Timeout: 4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return unknown
	}
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := client.Do(req)
	if err != nil {
		return unknown
	}
	defer resp.Body.Close()
	if !discovery && resp.StatusCode == http.StatusNoContent {
		return verified
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		location, err := resp.Location()
		if err == nil {
			location.RawQuery = ""
			location.ForceQuery = false
			if p.c.allowedURL(location.String()) {
				return required
			}
		}
	}
	return unknown
}

func (c config) authRecords(host string) []netip.Addr {
	var ips []netip.Addr
	for _, target := range c.Allowed {
		if strings.EqualFold(target.Host, host) {
			ips = append(ips, target.IP)
		}
	}
	return ips
}
