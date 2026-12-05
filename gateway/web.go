package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type webSession struct {
	Device  device
	CSRF    string
	Expires time.Time
}

type request struct {
	Action  string
	IP      netip.Addr
	Session string
	CSRF    string
	Value   string
	FAS     string
	Login   bool
	Auto    bool
}

type reply struct {
	Detail            string              `json:"detail,omitempty"`
	Data              response            `json:"data"`
	Error             string              `json:"error,omitempty"`
	Session           string              `json:"session,omitempty"`
	CSRF              string              `json:"csrf,omitempty"`
	Maintenance       []maintenanceDevice `json:"maintenance,omitempty"`
	MaintenanceStatus string              `json:"maintenance_status,omitempty"`
	LAN               string              `json:"lan,omitempty"`
	Claims            []claim             `json:"claims,omitempty"`
}

type control struct {
	service *service
	linux   linux
	ctx     context.Context
}

func (c *control) handle(r request, admin bool) reply {
	s := c.service
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	fail := func(err error) reply {
		code := err.Error()
		if strings.ContainsFunc(code, func(r rune) bool { return r != '_' && (r < 'A' || r > 'Z') }) {
			log.Printf("control action %s failed: %v", r.Action, err)
			code = "SERVICE_UNAVAILABLE"
		}
		return reply{Error: code}
	}
	if admin {
		switch r.Action {
		case "status":
			h := s.snapshot()
			out := reply{Data: response{Status: "ADMIN", Health: &h}}
			for _, cl := range s.claims {
				if cl.Approval == "admin" {
					out.Claims = append(out.Claims, cl)
				}
			}
			out.LAN = s.cfg.Users.Masked().String()
			out.MaintenanceStatus = "DISCONNECTED"
			for _, m := range s.maintenance {
				d, online := s.obs.Online[m.MAC]
				m.Online = online && m.IP == d.IP && m.Valid
				out.Maintenance = append(out.Maintenance, m)
			}
			for key, w := range s.wans {
				if key == maintenanceOwner {
					out.MaintenanceStatus = w.Status
					continue
				}
				d := s.obs.Online[key]
				out.Data.Members = append(out.Data.Members, binding{MAC: key, IP: d.IP, Valid: w.Status == "ACTIVE"})
			}
			return out
		case "maintenance_set", "maintenance_remove":
			if err := s.editMaintenance(c.ctx, r.Action, r); err != nil {
				return fail(err)
			}
		case "claim-accept", "claim-reject":
			if err := s.resolveClaim(c.ctx, device{}, r.Value, true, r.Action == "claim-accept", now); err != nil {
				return fail(err)
			}
		case "disconnect":
			mac, ok := macAddress(r.Value)
			if !ok || s.wans[mac] == nil {
				return reply{Error: "WAN_NOT_FOUND"}
			}
			if err := s.disconnect(c.ctx, mac); err != nil {
				return fail(err)
			}
		default:
			return reply{Error: "UNKNOWN_ACTION"}
		}
		return reply{Data: response{Status: "OK"}}
	}
	if !r.IP.Is4() || !s.cfg.Users.Contains(r.IP) {
		return reply{Error: "ACCESS_DENIED"}
	}
	session, hasSession := s.sessions[r.Session]
	d, ok := s.current(r.IP)
	if !ok {
		return reply{Error: "DEVICE_NOT_VERIFIED"}
	}
	hasSession = hasSession && now.Before(session.Expires) && session.Device == d
	if r.Action == "capport" {
		return reply{Data: s.status(d)}
	}
	if r.Action == "entry" {
		if r.FAS != "" && s.cfg.NDS && !c.validFAS(d, r.FAS) {
			return reply{Error: "INVALID_FAS_CONTEXT"}
		}
		id := ""
		if !hasSession {
			if len(s.sessions) >= 1024 {
				return reply{Error: "RATE_LIMITED"}
			}
			id, session = c.newSession(d, now, r.Session)
		}
		if _, reserved := s.maintenance[d.MAC]; r.Auto && !reserved && !s.cfg.sharedLAN() {
			if err := s.connect(c.ctx, d, now); err != nil {
				out := fail(err)
				out.Session, out.CSRF = id, session.CSRF
				return out
			}
		}
		return reply{Data: s.status(d), Session: id, CSRF: session.CSRF}
	}
	if !hasSession {
		return reply{Error: "SESSION_REQUIRED"}
	}
	if r.Action != "status" && !equalToken(r.CSRF, session.CSRF) {
		return reply{Error: "CSRF_FAILED"}
	}
	if _, reserved := s.maintenance[d.MAC]; reserved && r.Action != "status" {
		return reply{Error: "MAINTENANCE_DEVICE"}
	}
	switch r.Action {
	case "status":
	case "proxy-import", "proxy-remote", "proxy-enable", "proxy-disable", "proxy-forget":
		if r.Action == "proxy-import" || r.Action == "proxy-remote" {
			w := s.wans[d.MAC]
			if s.owner(d) != d.MAC || w == nil || !w.WAN.Lease.IP.IsValid() {
				return reply{Error: "WAN_NOT_READY"}
			}
			if r.Action == "proxy-remote" && (!w.WAN.proxyEnabled || w.Status != "ACTIVE") {
				return reply{Error: "WAN_NOT_READY"}
			}
			old := w.WAN
			s.mu.Unlock()
			value, detail := c.validateImport(r.Value, &old, r.Action == "proxy-remote")
			s.mu.Lock()
			deviceNow, ok := s.current(r.IP)
			if !ok || deviceNow != d || s.owner(d) != d.MAC || s.wans[d.MAC] != w || w.WAN.Generation != old.Generation || w.WAN.Lease.IP != old.Lease.IP || (r.Action == "proxy-remote" && (!w.WAN.proxyEnabled || w.Status != "ACTIVE")) || s.sessions[r.Session] != session || !time.Now().Before(session.Expires) {
				return reply{Error: "ACCESS_DENIED"}
			}
			if detail != "" {
				return reply{Error: "INVALID_PROFILE", Detail: detail}
			}
			r.Value = value
			r.Action = "proxy-import"
		}
		detail, err := s.changeProxy(c.ctx, d, r.Action, r.Value)
		if err != nil {
			out := fail(err)
			out.Detail = detail
			return out
		}
	case "retention-on", "retention-off", "rotate":
		if err := s.groupSettings(c.ctx, d, r.Action, r.Value, now); err != nil {
			return fail(err)
		}
	case "connect":
		if err := s.connect(c.ctx, d, now); err != nil {
			return fail(err)
		}
	case "check":
		w := s.wans[s.owner(d)]
		if w == nil || w.Attempt != r.Value || w.Attempt == "" || !s.mayLogin(d, w) {
			return reply{Error: "ATTEMPT_NOT_FOUND"}
		}
		if !w.Probing && now.Before(w.NextProbe.Add(-25*time.Second)) {
			return reply{Error: "RATE_LIMITED"}
		}
		s.probe(c.ctx, w, now)
	case "disconnect":
		if s.owner(d) != d.MAC {
			return reply{Error: "ACCESS_DENIED"}
		}
		if err := s.disconnect(c.ctx, d.MAC); err != nil {
			return fail(err)
		}
	case "claim":
		if err := s.claimDevice(c.ctx, d, r.Value, now); err != nil {
			return fail(err)
		}
	case "claim-accept", "claim-reject":
		if err := s.resolveClaim(c.ctx, d, r.Value, false, r.Action == "claim-accept", now); err != nil {
			return fail(err)
		}
	case "unbind":
		mac, ok := macAddress(r.Value)
		if !ok {
			return reply{Error: "DEVICE_NOT_FOUND"}
		}
		if err := s.unbind(c.ctx, d, mac, now); err != nil {
			return fail(err)
		}
	default:
		return reply{Error: "UNKNOWN_ACTION"}
	}
	return reply{Data: s.status(d), CSRF: session.CSRF}
}

func equalToken(a, b string) bool {
	return a != "" && b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (c *control) newSession(d device, now time.Time, old string) (string, webSession) {
	delete(c.service.sessions, old)
	id := randomID()
	ss := webSession{Device: d, CSRF: randomID(), Expires: now.Add(12 * time.Hour)}
	c.service.sessions[id] = ss
	return id, ss
}

func (c *control) validFAS(d device, encoded string) bool {
	if len(encoded) > 8192 {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	vals := map[string]string{}
	for _, pair := range strings.Split(string(decoded), ", ") {
		k, v, ok := strings.Cut(pair, "=")
		switch k {
		case "hid", "client_hid", "clientip", "clientmac":
			if !ok || vals[k] != "" || v == "" {
				return false
			}
			vals[k] = v
		}
	}
	if vals["clientip"] != d.IP.String() || !strings.EqualFold(vals["clientmac"], d.MAC) {
		return false
	}
	nds, err := c.linux.ndsClient(c.ctx, d.IP)
	if err != nil {
		return false
	}
	mac, _ := nds["mac"].(string)
	if !strings.EqualFold(mac, d.MAC) {
		return false
	}
	hid := vals["hid"]
	if hid == "" {
		hid = vals["client_hid"]
	}
	if live, ok := nds["hid"].(string); ok {
		return equalToken(hid, live)
	}
	if token, ok := nds["token"].(string); ok {
		hash := sha256.Sum256([]byte(token))
		return equalToken(hid, hex.EncodeToString(hash[:]))
	}
	return false
}

func socketPath(c config, admin bool) string {
	if admin {
		return filepath.Join(c.RunDir, "admin.sock")
	}
	return filepath.Join(c.RunDir, "portal.sock")
}

func (c *control) listen(admin bool, gid int) (net.Listener, error) {
	path := socketPath(c.service.cfg, admin)
	os.Remove(path)
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	mode := os.FileMode(0660)
	if admin {
		mode = 0600
	}
	if err = os.Chown(path, 0, gid); err == nil {
		err = os.Chmod(path, mode)
	}
	if err != nil {
		listener.Close()
		return nil, err
	}
	go func() {
		slots := make(chan struct{}, 32)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			select {
			case slots <- struct{}{}:
				go func() {
					defer conn.Close()
					defer func() { <-slots }()
					conn.SetDeadline(time.Now().Add(19 * time.Second))
					var req request
					if json.NewDecoder(io.LimitReader(conn, 8*maxProfile)).Decode(&req) != nil {
						return
					}
					json.NewEncoder(conn).Encode(c.handle(req, admin))
				}()
			default:
				conn.Close()
			}
		}
	}()
	return listener, nil
}

func call(ctx context.Context, path string, r request) (reply, error) {
	d := net.Dialer{Timeout: 2 * time.Second}
	s, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return reply{}, err
	}
	defer s.Close()
	s.SetDeadline(time.Now().Add(18 * time.Second))
	if err := json.NewEncoder(s).Encode(r); err != nil {
		return reply{}, err
	}
	var result reply
	err = json.NewDecoder(io.LimitReader(s, 1<<20)).Decode(&result)
	return result, err
}

func webHandler(cfg config) http.Handler {
	advertisedOrigin := cfg.portalOrigin(cfg.advertisedPortalHost())
	namedOrigin := cfg.portalOrigin(cfg.PortalHost)
	host := net.JoinHostPort(cfg.PortalHost, strconv.Itoa(int(cfg.PortalPort)))
	cookie := cfg.sessionCookie()
	actions := map[string]string{
		"POST /api/v1/device/retention": "retention-on", "DELETE /api/v1/device/retention": "retention-off",
		"POST /api/v1/device/proxy/remote": "proxy-remote",
		"POST /api/v1/device/rotate":       "rotate",
		"DELETE /api/v1/device/proxy":      "proxy-forget",
		"GET /api/v1/device/status":        "status", "POST /api/v1/device/session": "entry",
		"POST /api/v1/device/connect": "connect", "POST /api/v1/device/disconnect": "disconnect",
		"POST /api/v1/auth-attempts/check": "check", "POST /api/v1/device/claims": "claim",
		"POST /api/v1/device/claims/accept": "claim-accept", "POST /api/v1/device/claims/reject": "claim-reject",
		"POST /api/v1/device/proxy/import": "proxy-import", "POST /api/v1/device/proxy/enable": "proxy-enable", "POST /api/v1/device/proxy/disable": "proxy-disable",
		"DELETE /api/v1/device/members": "unbind",
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		origin := namedOrigin
		if cfg.PortalHTTP && "http://"+r.Host == advertisedOrigin {
			origin = advertisedOrigin
		} else if !strings.EqualFold(r.Host, host) {
			http.Error(w, "unknown host", 421)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/dashboard/") || strings.HasPrefix(r.URL.Path, "/clash/") {
			servePanel(w, r, cfg, origin)
			return
		}
		if r.URL.Path == "/portal" && r.Method == "POST" && r.URL.Query().Get("fas") == "" {
			// The local ndsctl path supplies authorization; AuthMon has no queued remote grants.
			if r.Header.Get("Origin") == "" && strings.HasPrefix(r.UserAgent(), "openNDS(authmon;") {
				w.Write([]byte("*"))
				return
			}
		}
		if r.Method == "GET" && (r.URL.Path == "/portal" || r.URL.Path == "/") {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, portalPage)
			return
		}
		if r.Method == "GET" && (r.URL.Path == "/ui.js" || r.URL.Path == "/ui.css") {
			if r.URL.Path == "/ui.js" {
				w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
				io.WriteString(w, portalJS)
			} else {
				w.Header().Set("Content-Type", "text/css; charset=utf-8")
				io.WriteString(w, portalCSS)
			}
			return
		}
		if r.Method == "GET" && r.URL.Path == "/capport" {
			ip, _, _ := net.SplitHostPort(r.RemoteAddr)
			addr, _ := netip.ParseAddr(ip)
			result, _ := call(r.Context(), socketPath(cfg, false), request{Action: "capport", IP: addr.Unmap()})
			portal := advertisedOrigin + "/portal?login=1"
			if result.Data.Portal != "" {
				portal = result.Data.Portal
			}
			w.Header().Set("Content-Type", "application/captive+json")
			json.NewEncoder(w).Encode(struct {
				Captive bool   `json:"captive"`
				URL     string `json:"user-portal-url"`
			}{result.Data.Status != "ACTIVE", portal})
			return
		}
		action, ok := actions[r.Method+" "+r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		ip, _, err := net.SplitHostPort(r.RemoteAddr)
		addr, parseErr := netip.ParseAddr(ip)
		if err != nil || parseErr != nil {
			http.Error(w, "invalid client", 400)
			return
		}
		req := request{IP: addr.Unmap(), Action: action, CSRF: r.Header.Get("X-CSRF-Token")}
		if session, err := r.Cookie(cookie); err == nil {
			req.Session = session.Value
		}
		if r.Method != "GET" {
			if r.Header.Get("Origin") != origin || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				http.Error(w, "request origin rejected", 403)
				return
			}
			var body struct {
				Value string
				FAS   string
				Auto  bool
			}
			limit := 256
			if action == "proxy-remote" {
				limit = 4096
			}
			bodyLimit := 12000
			if action == "proxy-import" {
				limit = maxProfile
				bodyLimit = 6*maxProfile + 128
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, int64(bodyLimit)))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&body) != nil || decoder.Decode(new(any)) != io.EOF || len(body.Value) > limit {
				http.Error(w, "invalid input", 400)
				return
			}
			req.Value, req.FAS, req.Auto = body.Value, body.FAS, body.Auto
		}
		result, err := call(r.Context(), socketPath(cfg, false), req)
		if err != nil {
			result.Error = "SERVICE_UNAVAILABLE"
		}
		if result.Session != "" {
			http.SetCookie(w, &http.Cookie{Name: cookie, Value: result.Session, Path: "/", HttpOnly: true, Secure: !cfg.PortalHTTP, SameSite: http.SameSiteStrictMode, MaxAge: 43200})
			result.Session = ""
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case result.Error == "SERVICE_UNAVAILABLE":
			w.WriteHeader(503)
		case result.Error == "SESSION_REQUIRED":
			w.WriteHeader(401)
		case result.Error == "RATE_LIMITED":
			w.WriteHeader(429)
		case result.Error != "":
			w.WriteHeader(409)
		case action == "connect" || action == "check":
			w.WriteHeader(202)
		}
		json.NewEncoder(w).Encode(result)
	})
}

func serveWeb(ctx context.Context, c config) error {
	if !c.Enabled {
		return errors.New("campus-gateway disabled")
	}
	addr, port := c.Users.Addr(), c.PortalPort
	s := http.Server{Addr: fmt.Sprintf("%s:%d", addr, port), Handler: webHandler(c), ReadHeaderTimeout: 4 * time.Second,
		ReadTimeout: 8 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 25 * time.Second, MaxHeaderBytes: 16384}
	// Release the listener when procd stops the controller, including on upgrades.
	stop := context.AfterFunc(ctx, func() { s.Close() })
	defer stop()
	var err error
	if c.PortalHTTP {
		err = s.ListenAndServe()
	} else {
		err = s.ListenAndServeTLS(c.TLSCert, c.TLSKey)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
