package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const ndsConfig = "/etc/config/opennds"
const siteBackupName = "previous-opennds"

var secretPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{32,128}$`)

func siteFiles(c config) map[string]string {
	fw := firewall(c)
	return map[string]string{
		"/usr/share/nftables.d/table-pre/90-campus-gateway.nft":         fw.Table,
		"/usr/share/nftables.d/chain-pre/forward/90-campus-gateway.nft": fw.Forward,
		"/usr/share/nftables.d/chain-pre/input/90-campus-gateway.nft":   fw.Input,
		"/usr/share/nftables.d/chain-pre/output/90-campus-gateway.nft":  fw.Output,
	}
}

func site(ctx context.Context, c config, apply, rollback bool) error {
	backup := filepath.Join(c.StateDir, siteBackupName)
	if rollback {
		if _, err := os.Stat(backup); err != nil {
			return errors.New("site backup does not exist")
		}
		if _, err := command(ctx, "/etc/init.d/campus-gateway", "stop"); err != nil {
			return err
		}
		if err := restoreSite(c, backup); err != nil {
			return err
		}
		if _, err := command(ctx, "/etc/init.d/firewall", "reload"); err != nil {
			return err
		}
		if err := nft(ctx, "destroy table inet "+inetTable+"\ndestroy table bridge "+bridgeTable+"\n"); err != nil {
			return err
		}
		return os.Remove(backup)
	}
	if !c.Enabled {
		return errors.New("fill the site configuration and set enabled before preflight")
	}
	if err := preflight(ctx, c); err != nil {
		return err
	}
	if _, err := command(ctx, "fw4", "check"); err != nil {
		return err
	}
	if !apply {
		for path := range siteFiles(c) {
			fmt.Println(path)
		}
		if c.NDS {
			fmt.Println(ndsConfig)
		}
		fmt.Println("Preflight passed. Site apply installs user guards and configures openNDS; start the service separately.")
		return nil
	}
	if err := os.MkdirAll(c.StateDir, 0700); err != nil {
		return err
	}
	if _, err := os.Stat(backup); err == nil {
		return errors.New("site already applied; roll back before reapplying")
	}
	for path := range siteFiles(c) {
		if _, err := os.Stat(path); err == nil {
			return errors.New("existing firewall include collision")
		}
	}
	prior, err := os.ReadFile(ndsConfig)
	if err != nil {
		return err
	}
	if err := os.WriteFile(backup, prior, 0600); err != nil {
		return err
	}
	complete := false
	defer func() {
		if !complete {
			if restoreSite(c, backup) == nil {
				if _, err := command(ctx, "/etc/init.d/firewall", "reload"); err == nil {
					os.Remove(backup)
				}
			}
		}
	}()
	for path, content := range siteFiles(c) {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			return err
		}
	}
	if _, err := command(ctx, "fw4", "check"); err != nil {
		return err
	}
	if _, err := command(ctx, "/etc/init.d/firewall", "reload"); err != nil {
		return err
	}
	if err := validateManualBaseline(ctx, c); err != nil {
		return err
	}
	if c.NDS {
		key, _ := os.ReadFile(c.FASKey)
		secret := strings.TrimSpace(string(key))
		if !secretPattern.MatchString(secret) {
			return errors.New("invalid FAS secret format")
		}
		leaseFile := c.LeaseFile
		if c.sharedLAN() {
			leaseFile = filepath.Join(c.RunDir, "nds-pairs")
		}
		if _, err := command(ctx, "uci", "-q", "set", "opennds.@opennds[0].dhcp_leases_file="+leaseFile); err != nil {
			return errors.New("could not set the openNDS DHCP lease file")
		}
		fasLevel := 4
		fasName := fmt.Sprintf("set opennds.@opennds[0].fasremotefqdn='%s'", c.PortalHost)
		if c.PortalHTTP {
			fasLevel = 1
			fasName = "delete opennds.@opennds[0].fasremotefqdn"
		}
		batch := fmt.Sprintf(`set opennds.@opennds[0].gatewayinterface='%s'
set opennds.@opennds[0].gatewayport='2050'
set opennds.@opennds[0].auto_run='1'
set opennds.@opennds[0].fasport='%d'
set opennds.@opennds[0].fasremoteip='%s'
%s
set opennds.@opennds[0].faspath='/portal'
set opennds.@opennds[0].fas_secure_enabled='%d'
set opennds.@opennds[0].faskey='%s'
set opennds.@opennds[0].allow_preemptive_authentication='1'
set opennds.@opennds[0].login_option_enabled='0'
set opennds.@opennds[0].checkinterval='300'
set opennds.@opennds[0].fw_mark_authenticated='30000'
set opennds.@opennds[0].fw_mark_trusted='20000'
set opennds.@opennds[0].binauth='/usr/libexec/campus-gateway/binauth'
delete opennds.@opennds[0].users_to_router
add_list opennds.@opennds[0].users_to_router='allow udp port 53'
add_list opennds.@opennds[0].users_to_router='allow tcp port 53'
add_list opennds.@opennds[0].users_to_router='allow udp port 67'
add_list opennds.@opennds[0].users_to_router='allow tcp port 2050'
add_list opennds.@opennds[0].users_to_router='allow tcp port %d'
delete opennds.@opennds[0].preemptivemac
delete opennds.@opennds[0].trustedmac
delete opennds.@opennds[0].preauthenticated_users
delete opennds.@opennds[0].walledgarden_fqdn_list
delete opennds.@opennds[0].walledgarden_port_list
`, c.UsersBridge, c.PortalPort, c.Users.Addr(), fasName, fasLevel, secret, c.PortalPort)
		if c.sharedLAN() {
			batch += fmt.Sprintf("add_list opennds.@opennds[0].users_to_router='allow tcp port %d'\n", c.LuCIPort)
		}
		for _, t := range c.Allowed {
			batch += fmt.Sprintf("add_list opennds.@opennds[0].preauthenticated_users='allow tcp port %d to %s'\n", t.Port, t.IP)
		}
		batch += "commit opennds\n"
		cmd := exec.CommandContext(ctx, "uci", "-q", "batch")
		cmd.Stdin = strings.NewReader(batch)
		if err := cmd.Run(); err != nil {
			return errors.New("could not configure openNDS")
		}
		if err := os.Chmod(ndsConfig, 0600); err != nil {
			return err
		}
	}
	complete = true
	return nil
}

func restoreSite(c config, backup string) error {
	data, err := os.ReadFile(backup)
	if err != nil {
		return err
	}
	if err := os.WriteFile(ndsConfig, data, 0600); err != nil {
		return err
	}
	for path := range siteFiles(c) {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
