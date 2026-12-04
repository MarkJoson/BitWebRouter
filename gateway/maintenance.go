package main

import (
	"context"
	"errors"
	"net/netip"
	"regexp"
	"time"
)

// The group's egress MAC stays stable across changes of login device.
const maintenanceOwner = "maintenance"

type maintenanceDevice struct {
	MAC    string     `json:"mac"`
	IP     netip.Addr `json:"ip"`
	Login  bool       `json:"login"`
	Valid  bool       `json:"valid"`
	Online bool       `json:"online,omitempty"`
}

func (st *store) maintenanceDevices() (map[string]maintenanceDevice, error) {
	rows, err := st.db.Query("SELECT mac,ip,login,valid FROM maintenance")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	devices := map[string]maintenanceDevice{}
	for rows.Next() {
		var m maintenanceDevice
		var ip string
		if err := rows.Scan(&m.MAC, &ip, &m.Login, &m.Valid); err != nil {
			return nil, err
		}
		m.IP, err = netip.ParseAddr(ip)
		if err != nil {
			return nil, err
		}
		devices[m.MAC] = m
	}
	return devices, rows.Err()
}

func (s *service) maintenanceLogin(d device) bool {
	m, ok := s.maintenance[d.MAC]
	return ok && m.Valid && m.IP == d.IP && m.Login
}

func (s *service) mayLogin(d device, w *runtimeWAN, now time.Time) bool {
	if w.WAN.Owner == maintenanceOwner {
		return s.maintenanceLogin(d)
	}
	return w.Initiator == d && s.owner(d) == w.WAN.Owner && w.Attempt != "" && now.Before(w.Deadline)
}

var arpReplyMAC = regexp.MustCompile(`\[([[:xdigit:]]{2}(?::[[:xdigit:]]{2}){5})\]`)

func (s *service) resolveMaintenanceIP(ctx context.Context, ip netip.Addr) (string, error) {
	output, err := command(ctx, "arping", "-b", "-I", s.cfg.UsersBridge, "-c", "2", "-w", "2", ip.String())
	if err != nil {
		return "", errors.New("MAC_REQUIRED")
	}
	var found string
	for _, reply := range arpReplyMAC.FindAllStringSubmatch(string(output), -1) {
		mac, ok := macAddress(reply[1])
		if !ok || (found != "" && mac != found) {
			return "", errors.New("PAIR_CONFLICT")
		}
		found = mac
	}
	if found == "" {
		return "", errors.New("MAC_REQUIRED")
	}
	return found, nil
}

func (s *service) maintenanceAddress(ip netip.Addr) bool {
	if !ip.Is4() || !s.cfg.Users.Contains(ip) || ip == s.cfg.Users.Addr() || ip == s.cfg.Users.Masked().Addr() {
		return false
	}
	return s.cfg.Users.Contains(ip.Next()) // exclude the broadcast address
}

func (s *service) editMaintenance(ctx context.Context, action string, r request) error {
	if !s.cfg.sharedLAN() {
		return errors.New("SHARED_LAN_REQUIRED")
	}
	m := maintenanceDevice{IP: r.IP, Login: r.Login, Valid: true}
	mac, ok := macAddress(r.Value)
	if action == "maintenance_set" {
		if !s.maintenanceAddress(m.IP) {
			return errors.New("INVALID_LAN_IP")
		}
		if r.Value == "" {
			var err error
			mac, err = s.resolveMaintenanceIP(ctx, m.IP)
			if err != nil {
				return err
			}
			ok = true
		}
	}
	if !ok {
		return errors.New("INVALID_MAC")
	}
	m.MAC = mac
	previous, exists := s.maintenance[mac]
	if action == "maintenance_set" {
		if s.hasMembers(mac) || s.bindings[mac].Valid {
			return errors.New("DEVICE_ALREADY_BOUND")
		}
		if other, online := s.current(m.IP); online && other.MAC != mac {
			return errors.New("PAIR_CONFLICT")
		}
		for other, entry := range s.maintenance {
			if other != mac && entry.IP == m.IP {
				return errors.New("PAIR_CONFLICT")
			}
		}
		// An identical request may be retried while the device is online.
		if exists && previous == m {
			return nil
		}
	} else if !exists {
		return nil
	}

	if err := s.refreshWithout(ctx, time.Now(), mac); err != nil {
		return err
	}
	// A prior IP can still be awaiting conntrack cleanup after the device went offline.
	for d := range map[device]bool{s.last[mac]: true, s.obs.Online[mac]: true} {
		if !d.IP.IsValid() {
			continue
		}
		if err := s.backend.revoke(ctx, d); err != nil {
			return err
		}
		delete(s.ndsGrants, d)
	}
	tx, err := s.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if action == "maintenance_set" {
		if m.Login {
			if _, err = tx.Exec("UPDATE maintenance SET login=0 WHERE login=1"); err != nil {
				return err
			}
		}
		if _, err = tx.Exec("INSERT INTO maintenance(mac,ip,login,valid) VALUES(?,?,?,1) ON CONFLICT(mac) DO UPDATE SET ip=excluded.ip,login=excluded.login,valid=1", mac, m.IP.String(), m.Login); err != nil {
			return err
		}
		if _, err = tx.Exec("DELETE FROM wanted WHERE mac=?", mac); err != nil {
			return err
		}
	} else if _, err = tx.Exec("DELETE FROM maintenance WHERE mac=?", mac); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	delete(s.obs.Online, mac)
	delete(s.last, mac)
	if action == "maintenance_set" {
		if m.Login {
			for key, entry := range s.maintenance {
				entry.Login = false
				s.maintenance[key] = entry
			}
		}
		s.maintenance[mac] = m
		delete(s.wanted, mac)
		if w := s.wans[mac]; w != nil {
			w.Status = "RELEASING"
		}
		for id, cl := range s.claims {
			if cl.Owner == mac || cl.Target.MAC == mac {
				delete(s.claims, id)
			}
		}
	} else {
		delete(s.maintenance, mac)
	}
	if system, ok := s.backend.(linux); ok && system.lan != nil {
		delete(system.lan.probes, mac)
	}
	s.store.audit(action, "ok")
	return s.refresh(ctx, time.Now())
}
