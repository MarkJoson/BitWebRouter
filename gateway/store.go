package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

type binding struct {
	Owner string     `json:"owner,omitempty"`
	MAC   string     `json:"mac"`
	IP    netip.Addr `json:"ip"`
	Port  string     `json:"-"`
	Valid bool       `json:"valid"`
}

type store struct{ db *sql.DB }

func openStore(dir string) (*store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "gateway.sqlite")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0600)
	if err != nil {
		return nil, err
	}
	f.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version > 5 {
		db.Close()
		return nil, fmt.Errorf("unsupported or unreadable SQLite schema %d: %v", version, err)
	}
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA busy_timeout=3000;`); err != nil {
		db.Close()
		return nil, err
	}
	if version == 0 {
		if _, err := db.Exec(`BEGIN;
		CREATE TABLE bindings (mac TEXT PRIMARY KEY, owner TEXT NOT NULL, ip TEXT NOT NULL, port TEXT NOT NULL, valid INTEGER NOT NULL CHECK(valid IN (0,1)), CHECK (mac <> owner));
		CREATE TABLE wanted (mac TEXT PRIMARY KEY, port TEXT NOT NULL);
		CREATE TABLE wan_macs (owner TEXT PRIMARY KEY, mac TEXT NOT NULL UNIQUE);
		CREATE TABLE audit (id INTEGER PRIMARY KEY, ts INTEGER NOT NULL DEFAULT(unixepoch()), action TEXT NOT NULL, result TEXT NOT NULL);
		PRAGMA user_version=1; COMMIT;`); err != nil {
			db.Close()
			return nil, err
		}
	}
	if version < 2 {
		if _, err := db.Exec(`BEGIN; CREATE TABLE proxy_profiles (owner TEXT PRIMARY KEY, enabled INTEGER NOT NULL, config TEXT NOT NULL); PRAGMA user_version=2; COMMIT;`); err != nil {
			db.Close()
			return nil, err
		}
	}
	if version < 3 {
		if _, err := db.Exec(`BEGIN; CREATE TABLE maintenance(mac TEXT PRIMARY KEY, ip TEXT NOT NULL UNIQUE, login INTEGER NOT NULL, valid INTEGER NOT NULL);
        CREATE UNIQUE INDEX maintenance_login ON maintenance(login) WHERE login=1;
        PRAGMA user_version=3; COMMIT;`); err != nil {
			db.Close()
			return nil, err
		}
	}
	if version < 4 {
		if _, err := db.Exec(`BEGIN; ALTER TABLE proxy_profiles ADD COLUMN selections TEXT NOT NULL DEFAULT ''; PRAGMA user_version=4; COMMIT;`); err != nil {
			db.Close()
			return nil, err
		}
	}
	if version < 5 {
		// The IP is now the last verified address, not a unique membership key.
		if _, err := db.Exec(`BEGIN;
		ALTER TABLE maintenance RENAME TO previous_maintenance;
		CREATE TABLE maintenance(mac TEXT PRIMARY KEY, ip TEXT NOT NULL, login INTEGER NOT NULL, valid INTEGER NOT NULL);
		INSERT INTO maintenance SELECT * FROM previous_maintenance;
		DROP TABLE previous_maintenance;
		CREATE UNIQUE INDEX maintenance_login ON maintenance(login) WHERE login=1;
		CREATE TABLE wan_retention(owner TEXT PRIMARY KEY, deadline INTEGER NOT NULL);
		PRAGMA user_version=5; COMMIT;`); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &store{db}, nil
}

func (s *store) load() (map[string]binding, error) {
	rows, err := s.db.Query("SELECT mac,owner,ip,port,valid FROM bindings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bindings := map[string]binding{}
	for rows.Next() {
		var b binding
		var ip string
		if err := rows.Scan(&b.MAC, &b.Owner, &ip, &b.Port, &b.Valid); err != nil {
			return nil, err
		}
		b.IP, err = netip.ParseAddr(ip)
		if err != nil {
			return nil, err
		}
		bindings[b.MAC] = b
	}
	return bindings, rows.Err()
}

func (s *store) save(b binding) error {
	_, err := s.db.Exec("INSERT INTO bindings (mac,owner,ip,port,valid) VALUES (?,?,?,?,?) ON CONFLICT(mac) DO UPDATE SET owner=excluded.owner,ip=excluded.ip,port=excluded.port,valid=excluded.valid",
		b.MAC, b.Owner, b.IP.String(), b.Port, b.Valid)
	return err
}

func (s *store) remove(mac string) error {
	_, err := s.db.Exec("DELETE FROM bindings WHERE mac=?", mac)
	return err
}

func (s *store) wanMAC(owner string) (string, error) {
	var mac string
	err := s.db.QueryRow("SELECT mac FROM wan_macs WHERE owner=?", owner).Scan(&mac)
	if err == nil {
		return mac, nil
	}
	if err != sql.ErrNoRows {
		return "", err
	}
	for range 4 {
		mac = randomWANMAC()
		r, err := s.db.Exec("INSERT OR IGNORE INTO wan_macs VALUES (?,?)", owner, mac)
		if err != nil {
			return "", err
		}
		if n, _ := r.RowsAffected(); n == 1 {
			return mac, nil
		}
	}
	return "", fmt.Errorf("could not choose a unique WAN address")
}

func (s *store) audit(action, result string) {
	_, _ = s.db.Exec("INSERT INTO audit(action,result) VALUES(?,?)", action, result)
}

func randomWANMAC() string {
	var b [6]byte
	rand.Read(b[:])
	b[0] = b[0]&0xfe | 2
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4], b[5])
}

func randomID() string {
	var b [24]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *store) wants() (map[string]string, error) {
	rows, err := s.db.Query("SELECT mac,port FROM wanted")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]string{}
	for rows.Next() {
		var mac, port string
		if err := rows.Scan(&mac, &port); err != nil {
			return nil, err
		}
		result[mac] = port
	}
	return result, rows.Err()
}

func (s *store) want(mac, port string) error {
	_, err := s.db.Exec("INSERT INTO wanted VALUES(?,?) ON CONFLICT(mac) DO UPDATE SET port=excluded.port", mac, port)
	return err
}

func (s *store) adopt(b binding) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO bindings (mac,owner,ip,port,valid) VALUES (?,?,?,?,1) ON CONFLICT(mac) DO UPDATE SET owner=excluded.owner,ip=excluded.ip,port=excluded.port,valid=1",
		b.MAC, b.Owner, b.IP.String(), b.Port); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM wanted WHERE mac=?", b.MAC); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM wan_retention WHERE owner=?", b.MAC); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) proxyProfiles() (map[string]proxyProfile, error) {
	rows, err := s.db.Query("SELECT owner,enabled,config,selections FROM proxy_profiles")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]proxyProfile{}
	for rows.Next() {
		var owner string
		var p proxyProfile
		if err := rows.Scan(&owner, &p.Enabled, &p.Config, &p.Selections); err != nil {
			return nil, err
		}
		out[owner] = p
	}
	return out, rows.Err()
}
