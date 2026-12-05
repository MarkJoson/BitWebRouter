package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/sys/unix"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "opennds-worker" {
		runtime.LockOSThread()
		// Route the packaged watchdog's init-script restarts to the same
		// supervisor that owns the foreground process. Only this worker and
		// its helpers see the replacement init script.
		if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
			log.Fatal(err)
		}
		if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
			log.Fatal(err)
		}
		if err := unix.Mount("/usr/libexec/campus-gateway/restart-nds", "/etc/init.d/opennds", "", unix.MS_BIND, ""); err != nil {
			log.Fatal(err)
		}
		os.Setenv("CAMPUS_OPENNDS_PID", strconv.Itoa(os.Getpid()))
		log.Fatal(unix.Exec("/usr/bin/opennds", []string{"opennds", "-f"}, os.Environ()))
	}
	if len(os.Args) == 3 && os.Args[1] == "proxy-check" {
		runtime.LockOSThread()
		if err := execIsolatedCore(os.Args[2], os.Getppid(), true); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "proxy-worker" {
		if err := runProxyWorker(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) > 2 && os.Args[1] == "lease-event" {
		if err := leaseEvent(os.Args[2]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "rpc" {
		if err := runRPC(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) < 2 {
		log.Fatal("usage: campus-gatewayd {serve|site|doctor|web}")
	}
	flags := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	file := flags.String("config", configPath, "configuration file")
	apply := flags.Bool("apply", false, "apply validated OpenWrt site")
	rollback := flags.Bool("rollback", false, "restore site configuration from backup")
	flags.Parse(os.Args[2:])
	c, err := loadConfig(*file)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	switch os.Args[1] {
	case "serve":
		err = serve(ctx, c, *file)
	case "web":
		c.TLSCert = filepath.Join(c.RunDir, "portal.crt")
		c.TLSKey = filepath.Join(c.RunDir, "portal.key")
		err = serveWeb(ctx, c)
	case "doctor":
		err = doctor(ctx, c)
	case "site":
		if *apply && *rollback {
			log.Fatal("choose either --apply or --rollback")
		}
		err = site(ctx, c, *apply, *rollback)
	default:
		err = errors.New("unknown command")
	}
	if err != nil {
		log.Fatal(err)
	}
}

func provisionListener(c config) (*syscall.Credential, error) {
	name := "campus-portal"
	file := "portal"
	u, err := user.Lookup(name)
	if err != nil {
		return nil, err
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, err
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil || uid == 0 || gid == 0 {
		return nil, errors.New("invalid unprivileged service account")
	}
	cred := &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: []uint32{uint32(gid)}}
	if c.PortalHTTP {
		return cred, nil
	}
	for suffix, source := range map[string]string{".crt": c.TLSCert, ".key": c.TLSKey} {
		data, err := os.ReadFile(source)
		if err != nil {
			return nil, err
		}
		dest := filepath.Join(c.RunDir, file+suffix)
		if err := os.WriteFile(dest, data, 0640); err != nil {
			return nil, err
		}
		if err := os.Chown(dest, 0, int(gid)); err != nil {
			return nil, err
		}
	}
	return cred, nil
}

func serve(ctx context.Context, c config, configFile string) error {
	if !c.Enabled {
		return nil
	}
	if os.Geteuid() != 0 {
		return errors.New("the network controller requires root")
	}
	if err := os.MkdirAll(c.RunDir, 0755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(c.RunDir, "controller.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return errors.New("controller already running")
	}
	wake := make(chan os.Signal, 1)
	signal.Notify(wake, syscall.SIGHUP)
	defer signal.Stop(wake)
	pidFile := filepath.Join(c.RunDir, "controller.pid")
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())+"\n"), 0644); err != nil {
		return err
	}
	defer os.Remove(pidFile)
	if err := preflight(ctx, c); err != nil {
		return err
	}
	if err := validateManualBaseline(ctx, c); err != nil {
		return err
	}
	if err := nft(ctx, "flush set inet fw4 cg_alive\n"); err != nil {
		return err
	}
	system := linux{c: c}
	if c.sharedLAN() {
		system.lan, err = openLAN(c)
		if err != nil {
			return err
		}
		defer system.lan.close()
		if c.NDS {
			if err := writeNDSPairs(filepath.Join(c.RunDir, "nds-pairs"), observations{}); err != nil {
				return err
			}
		}
	}
	if err := system.recover(ctx); err != nil {
		return err
	}
	if err := system.initPolicy(ctx); err != nil {
		return err
	}
	db, err := openStore(c.StateDir)
	if err != nil {
		return err
	}
	defer db.db.Close()
	provider, err := newProvider(c)
	if err != nil {
		return err
	}
	s, err := newService(c, db, system, provider)
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s.stop(cleanup)
	}()
	ctrl := control{service: s, linux: system, ctx: ctx}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	failures := make(chan error, 5)
	cred, err := provisionListener(c)
	if err != nil {
		return err
	}
	portal, err := ctrl.listen(false, int(cred.Gid))
	if err != nil {
		return err
	}
	defer portal.Close()
	panel, err := ctrl.listenPanel(c, int(cred.Gid))
	if err != nil {
		return err
	}
	defer panel.Close()
	admin, err := ctrl.listen(true, 0)
	if err != nil {
		return err
	}
	defer admin.Close()
	child := exec.Command(executable, "web", "-config", configFile)
	child.SysProcAttr = &syscall.SysProcAttr{Credential: cred, Pdeathsig: syscall.SIGTERM}
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		return err
	}
	defer child.Process.Signal(syscall.SIGTERM)
	go func() { failures <- fmt.Errorf("portal worker exited: %v", child.Wait()) }()
	var nds *exec.Cmd
	defer func() {
		if nds != nil {
			nds.Process.Signal(syscall.SIGTERM)
		}
	}()
	dnsAddr := net.JoinHostPort(c.Users.Addr().String(), "53")
	dnsTCP, err := net.Listen("tcp4", dnsAddr)
	if err != nil {
		return err
	}
	defer dnsTCP.Close()
	dnsUDP, err := net.ListenPacket("udp4", dnsAddr)
	if err != nil {
		return err
	}
	defer dnsUDP.Close()
	for _, dnsServer := range []*dns.Server{
		{Listener: dnsTCP, Handler: dns.HandlerFunc(s.dnsReply), ReadTimeout: 4 * time.Second, WriteTimeout: 4 * time.Second},
		{PacketConn: dnsUDP, Handler: dns.HandlerFunc(s.dnsReply), ReadTimeout: 4 * time.Second, WriteTimeout: 4 * time.Second},
	} {
		defer dnsServer.Shutdown()
		go func() { failures <- dnsServer.ActivateAndServe() }()
	}
	ndsExited := make(chan error, 1)
	var retryNDS <-chan time.Time
	startNDS := func() error {
		if _, err := command(ctx, "pidof", "opennds"); err == nil {
			return errors.New("an unmanaged openNDS service is already running")
		}
		// The packaged daemon treats a recent heartbeat as a running instance,
		// even when its process and socket have already exited.
		for _, path := range []string{"/tmp/ndsctl.sock", "/tmp/ndscids/heartbeat"} {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		child := exec.Command(executable, "opennds-worker")
		child.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			return err
		}
		nds = child
		go func() { ndsExited <- child.Wait() }()
		return nil
	}
	if c.NDS {
		if err := startNDS(); err != nil {
			return err
		}
	}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		s.reconcile(ctx, time.Now())
		select {
		case <-ctx.Done():
			return nil
		case err := <-failures:
			return err
		case err := <-ndsExited:
			log.Printf("openNDS worker exited; restarting: %v", err)
			nds = nil
			os.Remove("/tmp/ndsctl.sock")
			retryNDS = time.After(3 * time.Second)
		case <-retryNDS:
			retryNDS = nil
			if err := startNDS(); err != nil {
				log.Printf("openNDS restart failed: %v", err)
				retryNDS = time.After(5 * time.Second)
			}
		case <-wake:
		case <-tick.C:
		}
	}
}

func preflight(ctx context.Context, c config) error {
	for _, cmd := range []string{"ip", "bridge", "conntrack", "nft", "udhcpc", "arping"} {
		if _, err := exec.LookPath(cmd); err != nil {
			return err
		}
	}
	if _, err := net.InterfaceByName(c.Uplink); err != nil {
		return err
	}
	if !c.sharedLAN() {
		entries, err := os.ReadDir(filepath.Join("/sys/class/net", c.UsersBridge, "brif"))
		if err != nil {
			return err
		}
		if len(entries) != len(c.UserPorts) {
			return errors.New("every user bridge port must be present in user_ports")
		}
		for _, entry := range entries {
			if _, ok := c.UserPorts[entry.Name()]; !ok {
				return errors.New("an undeclared bridge port was found")
			}
		}
	}
	if !c.PortalHTTP {
		if _, err := tls.LoadX509KeyPair(c.TLSCert, c.TLSKey); err != nil {
			return err
		}
	}
	if c.NDS {
		if !offloadDisabled() {
			return errors.New("boot with module_blacklist=nft_flow_offload before enabling openNDS")
		}
		if _, err := exec.LookPath("ndsctl"); err != nil {
			return err
		}
		secret, err := os.ReadFile(c.FASKey)
		if err != nil || len(strings.TrimSpace(string(secret))) < 32 {
			return errors.New("configure an openNDS FAS secret of at least 32 characters")
		}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	users, admin := false, c.sharedLAN()
	for _, i := range ifaces {
		addresses, _ := i.Addrs()
		for _, a := range addresses {
			if a.String() == c.Users.String() && i.Name == c.UsersBridge {
				users = true
			}
			if a.String() == c.Management.String() && i.Name != c.UsersBridge && i.Name != c.Uplink {
				admin = true
			}
		}
	}
	if !users || !admin {
		return errors.New("configured local IPv4 addresses must already be assigned to the selected interfaces")
	}
	return nil
}

func (l linux) recover(ctx context.Context) error {
	for i := 1; i <= l.c.MaxWANs; i++ {
		w := wan{Slot: i}
		alias, err := os.ReadFile(filepath.Join("/sys/class/net", w.name(), "ifalias"))
		path := filepath.Join(l.c.RunDir, w.name()+".owner")
		marker, markerErr := os.ReadFile(path)
		if err == nil {
			generation, owned := strings.CutPrefix(strings.TrimSpace(string(alias)), "campus-gateway:")
			if !owned || strings.TrimSpace(string(marker)) != generation {
				return errors.New("reserved WAN interface collision")
			}
			w.Generation = generation
		} else if markerErr == nil {
			w.Generation = strings.TrimSpace(string(marker))
		}
		if w.Generation != "" {
			if ls, err := l.readLease(&w); err == nil {
				w.Lease = ls
			}
			if err := l.release(ctx, &w); err != nil {
				return err
			}
		}
		table := strconv.Itoa(l.c.TableBase + i)
		routes, err := command(ctx, "ip", "-4", "route", "show", "table", table)
		if err == nil && len(strings.TrimSpace(string(routes))) > 0 {
			return errors.New("reserved route table collision")
		}
	}
	rules, err := command(ctx, "ip", "-4", "rule", "show")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(rules), "\n") {
		p, _, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		priority, _ := strconv.Atoi(p)
		if priority >= l.c.RuleBase+2 && priority <= l.c.RuleBase+2*l.c.MaxWANs+1 {
			return errors.New("reserved route priority collision")
		}
		if _, part, ok := strings.Cut(line, "fwmark "); ok {
			fields := strings.Fields(part)
			if len(fields) == 0 {
				continue
			}
			value, mask, hasMask := strings.Cut(fields[0], "/")
			number, _ := strconv.ParseUint(value, 0, 32)
			m, _ := strconv.ParseUint(mask, 0, 32)
			if (!hasMask && number&uint64(markMask) != 0) || m&uint64(markMask) != 0 {
				return errors.New("reserved firewall mark collision")
			}
		}
	}
	return nil
}

func doctor(ctx context.Context, c config) error {
	out := map[string]any{"enabled": c.Enabled, "mode": c.Mode, "campus_validated": false}
	if c.Enabled {
		out["preflight_ok"] = preflight(ctx, c) == nil
		out["fw4_guard_ok"] = validateManualBaseline(ctx, c) == nil
		_, err := command(ctx, "nft", "list", "table", "inet", inetTable)
		out["dynamic_table_ready"] = err == nil
		if c.NDS {
			_, err := command(ctx, "ndsctl", "status")
			out["opennds_running"] = err == nil
		}
		out["wan_capacity"] = c.MaxWANs
		out["empty_wan_grace_seconds"] = int(idleGrace.Seconds())
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}

func offloadDisabled() bool {
	if _, err := os.Stat("/sys/module/nft_flow_offload"); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	line, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		return false
	}
	for _, arg := range strings.Fields(string(line)) {
		if value, ok := strings.CutPrefix(arg, "module_blacklist="); ok {
			for _, name := range strings.Split(value, ",") {
				if name == "nft_flow_offload" {
					return true
				}
			}
		}
	}
	return false
}
