package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Called under the service lock after the device session and CSRF checks.
func (s *service) changeProxy(ctx context.Context, d device, action, value string) (string, error) {
	w := s.wans[d.MAC]
	if s.owner(d) != d.MAC || w == nil {
		return "", errors.New("ACCESS_DENIED")
	}
	p := s.profiles[d.MAC]
	switch action {
	case "proxy-import":
		if p.Config != value {
			p.Config = value
			p.Selections = ""
		}
	case "proxy-enable":
		if p.Config == "" {
			p.Config = `{"rules":["MATCH,DIRECT"]}`
		}
		p.Enabled = true
	case "proxy-forget":
		p = proxyProfile{}
	case "proxy-disable":
		p.Enabled = false
	}
	if p == s.profiles[d.MAC] {
		return "", nil
	}
	var err error
	if p.Config == "" {
		_, err = s.store.db.Exec("DELETE FROM proxy_profiles WHERE owner=?", d.MAC)
	} else {
		_, err = s.store.db.Exec("INSERT INTO proxy_profiles(owner,enabled,config,selections) VALUES(?,?,?,?) ON CONFLICT(owner) DO UPDATE SET enabled=excluded.enabled,config=excluded.config,selections=excluded.selections", d.MAC, p.Enabled, p.Config, p.Selections)
	}
	if err != nil {
		return "", err
	}
	wasEnabled := s.profiles[d.MAC].Enabled
	if p.Config == "" {
		delete(s.profiles, d.MAC)
	} else {
		s.profiles[d.MAC] = p
	}
	if !p.Enabled && !wasEnabled && !w.proxyTransition {
		return "", nil
	}
	// Withdraw the previous data path and clear tracked NAT before publishing
	// the new one. If either step fails the desired profile remains persisted.
	w.WAN.proxyEnabled = true
	stopProxy(ctx, s.cfg, &w.WAN)
	w.proxyRetry = time.Time{}
	w.proxyTransition = true
	if err := s.finishProxyChange(ctx, w); err != nil {
		return "", err
	}
	return "", nil
}

var profileChecks = make(chan struct{}, 2)

func (c *control) validateImport(value string, w *wan, remote bool) (string, string) {
	select {
	case profileChecks <- struct{}{}:
		defer func() { <-profileChecks }()
	default:
		return "", "配置检查繁忙，请稍后重试"
	}
	sourceURL := value
	if remote {
		data, err := fetchRemoteProfile(c.ctx, c.service.cfg, w, value)
		if err != nil {
			return "", err.Error()
		}
		value = data
	}
	if !remote {
		sourceURL = ""
	}
	config, err := parseProfile(value, sourceURL)
	if err != nil {
		return "", err.Error()
	}
	if _, real := c.service.backend.(linux); real {
		if err := checkWithKernel(c.ctx, c.service.cfg, config, w); err != nil {
			return "", "Mihomo 配置检查失败，请核对节点、策略组、规则及其引用"
		}
	}
	return config, ""
}

func (s *service) finishProxyChange(ctx context.Context, w *runtimeWAN) error {
	if err := s.refresh(ctx, time.Now()); err != nil {
		return err
	}
	if err := removeConnectionsForWAN(ctx, s.backend, &w.WAN); err != nil {
		return err
	}
	w.WAN.proxyEnabled = s.profiles[w.WAN.Owner].Enabled
	w.proxyTransition = false
	return s.refresh(ctx, time.Now())
}

func (c *control) panelTarget(ip netip.Addr, cookie string) *proxyProcess {
	s := c.service
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.panelTargetLocked(ip, cookie)
}

func (s *service) panelTargetLocked(ip netip.Addr, cookie string) *proxyProcess {
	d, ok := s.current(ip)
	ss, exists := s.sessions[cookie]
	w := s.wans[d.MAC]
	now := time.Now()
	if !ok || !exists || ss.Device != d || !now.Before(ss.Expires) || s.owner(d) != d.MAC || w == nil || w.Status != "ACTIVE" || !w.WAN.proxyEnabled || !w.WAN.proxy.alive() || !w.WAN.Lease.Expires.After(now) || !s.policyOK || now.Sub(s.policyAt) >= gateTTL || !s.ndsGrant(d, now) {
		return nil
	}
	return w.WAN.proxy
}

func unixTransport(path string) *http.Transport {
	return &http.Transport{DisableKeepAlives: true, ResponseHeaderTimeout: 8 * time.Second, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}
}

func panelMethod(method, path string) bool {
	if strings.Contains(path, "..") || strings.ContainsAny(path, "\\\x00") {
		return false
	}
	if method == "GET" {
		switch path {
		case "/", "/version", "/configs", "/rules", "/proxies", "/connections", "/traffic", "/memory", "/providers/proxies", "/providers/rules", "/group":
			return true
		}
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) == 2 && parts[0] == "proxies" && parts[1] != "" {
		return method == "GET" || method == "PUT"
	}
	return false
}

func (c *control) panelHandler(w http.ResponseWriter, r *http.Request) {
	ip, _ := netip.ParseAddr(r.Header.Get("X-Campus-IP"))
	cookie, err := r.Cookie(c.service.cfg.sessionCookie())
	if err != nil {
		http.Error(w, "SESSION_REQUIRED", 401)
		return
	}
	p := c.panelTarget(ip, cookie.Value)
	if p == nil {
		http.Error(w, "ACCESS_DENIED", 403)
		return
	}
	if !panelMethod(r.Method, r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodPut {
		c.selectNode(w, r, ip, cookie.Value, p)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-p.done:
				cancel()
				return
			case <-t.C:
				if c.panelTarget(ip, cookie.Value) != p {
					cancel()
					return
				}
			}
		}
	}()
	proxy := httputil.ReverseProxy{Transport: unixTransport(p.dir + "/data/api.sock"), Rewrite: func(q *httputil.ProxyRequest) {
		q.Out.URL.Scheme = "http"
		q.Out.URL.Host = "mihomo"
		q.Out.Host = "mihomo"
		q.Out.Header.Del("Cookie")
		q.Out.Header.Del("Authorization")
		q.Out.Header.Del("X-Campus-IP")
		q.Out.Header.Del("Origin")
	}}
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

// setProxyNode uses the same API for dashboard changes and startup restoration.
func setProxyNode(ctx context.Context, client *http.Client, group, node string) (int, error) {
	body, err := json.Marshal(map[string]string{"name": node})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://mihomo/proxies/"+url.PathEscape(group), bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	res.Body.Close()
	return res.StatusCode, nil
}

func (c *control) selectNode(w http.ResponseWriter, r *http.Request, ip netip.Addr, cookie string, target *proxyProcess) {
	var selection struct{ Name string }
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil || json.Unmarshal(body, &selection) != nil || selection.Name == "" {
		http.Error(w, "INVALID_SELECTION", http.StatusBadRequest)
		return
	}
	group := strings.TrimPrefix(r.URL.Path, "/proxies/")
	s := c.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.panelTargetLocked(ip, cookie) != target {
		http.Error(w, "ACCESS_DENIED", http.StatusForbidden)
		return
	}
	if !target.ready.Load() {
		http.Error(w, "PROXY_STARTING", http.StatusServiceUnavailable)
		return
	}
	owner := s.sessions[cookie].Device.MAC
	profile := s.profiles[owner]
	choices, err := profile.selectedNodes()
	if err != nil {
		http.Error(w, "INVALID_SAVED_SELECTIONS", http.StatusInternalServerError)
		return
	}
	choices[group] = selection.Name
	saved, err := json.Marshal(choices)
	if err != nil {
		http.Error(w, "INVALID_SELECTION", http.StatusBadRequest)
		return
	}
	// Stage the choice before changing the running kernel. A rejected choice
	// rolls back, and a crash before commit restores the last acknowledged choice.
	tx, err := s.store.db.Begin()
	if err == nil {
		defer tx.Rollback()
		_, err = tx.Exec("UPDATE proxy_profiles SET selections=? WHERE owner=?", string(saved), owner)
	}
	if err != nil {
		http.Error(w, "SAVE_FAILED", http.StatusInternalServerError)
		return
	}
	client := &http.Client{Transport: unixTransport(target.dir + "/data/api.sock"), Timeout: 2 * time.Second}
	status, err := setProxyNode(c.ctx, client, group, selection.Name)
	if err == nil && status >= 200 && status < 300 {
		if err = tx.Commit(); err == nil {
			profile.Selections = string(saved)
			s.profiles[owner] = profile
			w.WriteHeader(http.StatusNoContent)
			return
		}
	} else if err == nil {
		http.Error(w, "SELECTION_REJECTED", status)
		return
	}
	// An interrupted local call or failed commit leaves the live choice
	// uncertain. Recreate the instance from the last committed profile.
	stopProxy(c.ctx, s.cfg, &s.wans[owner].WAN)
	s.wans[owner].proxyRetry = time.Time{}
	http.Error(w, "SELECTION_FAILED", http.StatusServiceUnavailable)
}

func (c *control) listenPanel(cfg config, gid int) (net.Listener, error) {
	path := filepath.Join(cfg.RunDir, "panel.sock")
	os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err = os.Chown(path, 0, gid); err == nil {
		err = os.Chmod(path, 0660)
	}
	if err != nil {
		l.Close()
		return nil, err
	}
	srv := http.Server{Handler: http.HandlerFunc(c.panelHandler), ReadHeaderTimeout: 4 * time.Second}
	go srv.Serve(l)
	return l, nil
}

func servePanel(w http.ResponseWriter, r *http.Request, cfg config, origin string) {
	if strings.HasPrefix(r.URL.Path, "/dashboard/") {
		if r.Method != "GET" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; connect-src 'self'; worker-src 'none'; object-src 'none'; frame-ancestors 'none'; base-uri 'self'")
		if r.URL.Path == "/dashboard/" {
			content, err := os.ReadFile(panelAssets + "/index.html")
			if err != nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, strings.Replace(string(content), `defaultBackendURL:""`, `defaultBackendURL:location.origin+"/clash"`, 1))
			return
		}
		http.StripPrefix("/dashboard/", http.FileServer(http.Dir(panelAssets))).ServeHTTP(w, r)
		return
	}
	if r.Method != "GET" || r.Header.Get("Upgrade") != "" {
		if r.Header.Get("Origin") != origin {
			http.Error(w, "invalid origin", 403)
			return
		}
	}
	if r.Method == "PUT" && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "expected JSON", 415)
		return
	}
	if !panelMethod(r.Method, strings.TrimPrefix(r.URL.Path, "/clash")) {
		http.NotFound(w, r)
		return
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	proxy := httputil.ReverseProxy{Transport: unixTransport(filepath.Join(cfg.RunDir, "panel.sock")), Rewrite: func(q *httputil.ProxyRequest) {
		q.Out.URL.Scheme = "http"
		q.Out.URL.Host = "panel"
		q.Out.URL.Path = strings.TrimPrefix(q.Out.URL.Path, "/clash")
		q.Out.URL.RawPath = ""
		q.Out.Header.Set("X-Campus-IP", ip)
	}}
	proxy.ServeHTTP(w, r)
}
