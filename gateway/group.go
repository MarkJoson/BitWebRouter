package main

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"time"
)

const retainPeriod = 30 * 24 * time.Hour

func (s *service) groupDevices(owner string) []groupDevice {
	devices := map[string]groupDevice{}
	add := func(mac string, last netip.Addr) {
		member := groupDevice{MAC: mac, Hostname: s.obs.Hostnames[mac]}
		if d, ok := s.obs.Online[mac]; ok && s.owner(d) == owner {
			member.Online = true
			last = d.IP
		}
		if last.IsValid() {
			member.IP = last.String()
		}
		devices[mac] = member
	}
	if owner == maintenanceOwner {
		for mac, m := range s.maintenance {
			if m.Valid {
				add(mac, m.IP)
			}
		}
	} else {
		add(owner, s.obs.Leases[owner])
		for _, b := range s.bindings {
			if b.Valid && b.Owner == owner {
				add(b.MAC, b.IP)
			}
		}
	}
	out := make([]groupDevice, 0, len(devices))
	for _, mac := range slices.Sorted(maps.Keys(devices)) {
		out = append(out, devices[mac])
	}
	return out
}

func (st *store) retentionSettings() (map[string]int64, error) {
	rows, err := st.db.Query("SELECT owner,deadline FROM wan_retention")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var owner string
		var deadline int64
		if err := rows.Scan(&owner, &deadline); err != nil {
			return nil, err
		}
		out[owner] = deadline
	}
	return out, rows.Err()
}

func (s *service) setDeadline(owner string, until int64) error {
	_, err := s.store.db.Exec("INSERT INTO wan_retention(owner,deadline) VALUES(?,?) ON CONFLICT(owner) DO UPDATE SET deadline=excluded.deadline", owner, until)
	if err == nil {
		s.retention[owner] = until
	}
	return err
}

func (s *service) groupSettings(ctx context.Context, d device, action, value string, now time.Time) error {
	if s.owner(d) != d.MAC {
		return errors.New("ACCESS_DENIED")
	}
	w := s.wans[d.MAC]
	switch action {
	case "retention-off":
		if _, err := s.store.db.Exec("DELETE FROM wan_retention WHERE owner=?", d.MAC); err != nil {
			return err
		}
		delete(s.retention, d.MAC)
	case "retention-on":
		if _, ok := s.retention[d.MAC]; ok {
			return nil
		}
		if w == nil {
			return errors.New("WAN_NOT_READY")
		}
		var until int64
		if w.Status == "ACTIVE" && w.Unknown == 0 {
			until = now.Add(retainPeriod).Unix()
		}
		return s.setDeadline(d.MAC, until)
	case "rotate":
		if w == nil || w.WAN.MAC != value || w.Status == "RELEASING" {
			return errors.New("WAN_CHANGED")
		}
		// Commit the replacement identity before retiring the old generation.
		// Startup cleanup discards old kernel state if power fails between steps.
		next := randomWANMAC()
		for next == value {
			next = randomWANMAC()
		}
		r, err := s.store.db.Exec("UPDATE wan_macs SET mac=? WHERE owner=? AND mac=?", next, d.MAC, value)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n != 1 {
			return errors.New("WAN_CHANGED")
		}
		w.Status = "RELEASING"
		if err := s.refresh(ctx, now); err != nil {
			return err
		}
		s.retire(ctx, d.MAC, w)
	}
	return nil
}
