package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A TUN fd created on the router receives only this WAN's authorized LAN
// packets. The application's outbound sockets live in a separate namespace.
type proxyProcess struct {
	ready       atomic.Bool
	cmd         *exec.Cmd
	done        chan struct{}
	startupDone chan struct{}
	dir         string
}

func (w *wan) tunName() string  { return fmt.Sprintf("cgt%03d", w.Slot) }
func (w *wan) linkName() string { return fmt.Sprintf("cgp%03d%.8s", w.Slot, w.Generation) }

// Allocate one /30 per slot from 169.254.240.0/23.
func (w *wan) proxyAddress(host int) string {
	offset := (w.Slot-1)*4 + host
	return fmt.Sprintf("169.254.%d.%d", 240+offset/256, offset%256)
}
func (w *wan) proxyPeer() string          { return w.proxyAddress(2) }
func (w *wan) proxyHost() string          { return w.proxyAddress(1) }
func (w *wan) ingressMark() uint32        { return w.mark() | proxyMarkBit }
func (w *wan) proxyTable(c config) string { return strconv.Itoa(c.TableBase + maxWANSlots + w.Slot) }
func (w *wan) proxyRule(c config, op string) []string {
	return []string{"-4", "rule", op, "pref", strconv.Itoa(c.RuleBase + 2*w.Slot), "fwmark", fmt.Sprintf("%#x/%#x", w.ingressMark(), markMask), "lookup", w.proxyTable(c)}
}
func proxyDir(c config, w *wan) string { return filepath.Join(c.RunDir, "proxy-"+w.Generation) }
func (p *proxyProcess) alive() bool {
	if p == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func openProxyTun(name string) (*os.File, error) {
	f, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	req, err := unix.NewIfreq(name)
	if err == nil {
		req.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
		err = unix.IoctlIfreq(int(f.Fd()), unix.TUNSETIFF, req)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func launchProxy(ctx context.Context, c config, w *wan, profile proxyProfile) (proc *proxyProcess, err error) {
	data, err := runtimeProfile(profile.Config, w)
	if err != nil {
		return nil, err
	}
	if _, err = os.Stat(proxyBinary); err != nil {
		return nil, err
	}
	dir := proxyDir(c, w)
	if err = os.Mkdir(dir, 0700); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			unix.Unmount(dir+"/data", unix.MNT_DETACH)
			os.RemoveAll(dir)
		}
	}()
	if err = prepareProxyDirectory(dir, data); err != nil {
		return nil, err
	}
	if err = unix.Mount("tmpfs", dir+"/data", "tmpfs", unix.MS_NODEV|unix.MS_NOEXEC|unix.MS_NOSUID, "size=64m,mode=0700,uid=65534,gid=65534"); err != nil {
		return nil, err
	}
	tun, err := openProxyTun(w.tunName())
	if err != nil {
		return nil, err
	}
	defer tun.Close()
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	ready, signal, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer ready.Close()
	defer func() {
		if err != nil {
			signal.Close()
		}
	}()
	cmd := exec.Command(exe, "proxy-worker", dir, w.proxyHost(), w.proxyPeer())
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNET | unix.CLONE_NEWNS | unix.CLONE_NEWPID, Pdeathsig: syscall.SIGKILL}
	cmd.Stdin = ready
	cmd.ExtraFiles = []*os.File{tun}
	// Only launcher diagnostics reach syslog. Kernel output can contain secrets.
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	p := &proxyProcess{cmd: cmd, done: make(chan struct{}), startupDone: make(chan struct{}), dir: dir}
	go func() { cmd.Wait(); signal.Close(); close(p.done) }()
	defer func() {
		if err != nil {
			cmd.Process.Kill()
			<-p.done
		}
	}()
	peer := "eth0"
	if _, err = command(ctx, "ip", "link", "add", w.linkName(), "type", "veth", "peer", "name", peer, "netns", strconv.Itoa(cmd.Process.Pid)); err != nil {
		return nil, err
	}
	for _, args := range [][]string{
		{"link", "set", w.linkName(), "alias", "campus-gateway:" + w.Generation},
		{"addr", "add", w.proxyHost() + "/30", "dev", w.linkName()},
		{"link", "set", w.linkName(), "up"}, {"link", "set", w.tunName(), "up", "mtu", "1500"},
		{"-4", "route", "add", "table", w.proxyTable(c), "default", "dev", w.tunName()},
		w.proxyRule(c, "add"),
	} {
		if _, err = command(ctx, "ip", args...); err != nil {
			return nil, err
		}
	}
	if _, err = signal.Write([]byte{1}); err != nil {
		command(ctx, "ip", w.proxyRule(c, "del")...)
		return nil, err
	}
	go p.waitForProviders(profile)
	return p, nil
}

func stopProxy(ctx context.Context, c config, w *wan) {
	p := w.proxy
	if p != nil {
		p.cmd.Process.Kill()
		<-p.done
		<-p.startupDone
		w.proxy = nil
	}
	dir := proxyDir(c, w)
	if _, err := os.Stat(dir); err != nil {
		return
	}
	command(ctx, "ip", w.proxyRule(c, "del")...)
	alias, _ := os.ReadFile("/sys/class/net/" + w.linkName() + "/ifalias")
	if strings.TrimSpace(string(alias)) == "campus-gateway:"+w.Generation {
		command(ctx, "ip", "link", "del", w.linkName())
	}
	unix.Unmount(dir+"/data", unix.MNT_DETACH)
	os.RemoveAll(dir)
}

// Entered by a child already in private network and mount namespaces.
func runProxyWorker(args []string) error {
	runtime.LockOSThread()
	if len(args) != 3 {
		return errors.New("invalid worker arguments")
	}
	dir, host, peer := args[0], args[1], args[2]
	parent := os.Getppid()
	signal := make([]byte, 1)
	if _, err := io.ReadFull(os.Stdin, signal); err != nil {
		return err
	}
	for _, args := range [][]string{{"link", "set", "lo", "up"}, {"addr", "add", peer + "/30", "dev", "eth0"}, {"link", "set", "eth0", "up"}, {"route", "add", "default", "via", host, "dev", "eth0"}} {
		if _, err := command(context.Background(), "ip", args...); err != nil {
			return err
		}
	}
	return execIsolatedCore(dir, parent, false)
}

func execIsolatedCore(dir string, parent int, check bool) error {
	if err := unix.Mount("", "/", "", unix.MS_PRIVATE|unix.MS_REC, ""); err != nil {
		return err
	}
	// Keep the API socket and cache visible to the supervisor, while exposing
	// only the executable, system trust roots and this profile to the kernel.
	root := dir + "/root"
	for _, path := range []string{root, root + "/data", root + "/etc/ssl/certs"} {
		if err := os.MkdirAll(path, 0755); err != nil {
			return err
		}
	}
	for target, src := range map[string]string{"/core": proxyBinary, "/config.json": dir + "/config.json", "/etc/ssl/certs/ca-certificates.crt": "/etc/ssl/certs/ca-certificates.crt", "/data": dir + "/data"} {
		if target != "/data" {
			if err := os.WriteFile(root+target, nil, 0555); err != nil {
				return err
			}
		}
		if err := unix.Mount(src, root+target, "", unix.MS_BIND, ""); err != nil {
			return err
		}
	}
	null, err := os.OpenFile("/dev/null", os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := unix.Chroot(root); err != nil {
		return err
	}
	if err := os.Chdir("/data"); err != nil {
		return err
	}
	if err := unix.Setgroups([]int{}); err != nil {
		return err
	}
	if err := unix.Setgid(65534); err != nil {
		return err
	}
	if err := unix.Setuid(65534); err != nil {
		return err
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	if err := unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(syscall.SIGKILL), 0, 0, 0); err != nil {
		return err
	}
	// Changing uid clears PDEATHSIG. The parent holds the pipe writer until
	// this process exits, including when PID namespace isolation hides its PID.
	poll := []unix.PollFd{{Fd: 0, Events: unix.POLLHUP}}
	if _, err := unix.Poll(poll, 0); err != nil {
		return err
	}
	if poll[0].Revents&(unix.POLLHUP|unix.POLLERR) != 0 || os.Getppid() != parent || parent == 1 {
		return errors.New("supervisor exited")
	}
	for _, fd := range []int{0, 1, 2} {
		if err := unix.Dup2(int(null.Fd()), fd); err != nil {
			return err
		}
	}
	args := []string{"mihomo", "-d", "/data", "-f", "/config.json"}
	if check {
		args = append(args, "-t")
	}
	return syscall.Exec("/core", args, []string{"HOME=/data", "GOMEMLIMIT=96MiB", "GOMAXPROCS=2", "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt", "SAFE_PATHS=/config.json"})
}

func (s *service) reconcileProxy(ctx context.Context, w *runtimeWAN, now time.Time) {
	if !w.WAN.proxyEnabled || w.Status != "ACTIVE" || !w.EmptySince.IsZero() {
		return
	}
	if w.WAN.proxy.alive() || now.Before(w.proxyRetry) {
		return
	}
	stopProxy(ctx, s.cfg, &w.WAN)
	w.proxyRetry = now.Add(30 * time.Second)
	p, err := launchProxy(ctx, s.cfg, &w.WAN, s.profiles[w.WAN.Owner])
	if err != nil {
		log.Printf("WAN %d proxy start failed: %v", w.WAN.Slot, err)
	}
	w.WAN.proxy = p
}

func prepareProxyDirectory(dir string, data []byte) error {
	if err := os.Mkdir(dir+"/data", 0700); err != nil {
		return err
	}
	if err := os.Chown(dir+"/data", 65534, 65534); err != nil {
		return err
	}
	if err := os.WriteFile(dir+"/config.json", data, 0444); err != nil {
		return err
	}
	return os.Chmod(dir+"/config.json", 0444)
}

// Validate using the shipped kernel with no external interface. The last
// accepted profile stays live when parsing or semantic validation fails.
func checkWithKernel(ctx context.Context, c config, profile string, w *wan) error {
	raw, err := runtimeProfile(profile, w)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(c.RunDir, "check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := prepareProxyDirectory(dir, raw); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "proxy-check", dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNET | unix.CLONE_NEWNS | unix.CLONE_NEWPID, Pdeathsig: syscall.SIGKILL}
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer writer.Close()
	cmd.Stdin = reader
	return cmd.Run()
}

// An empty HTTP provider can otherwise expose the kernel's compatibility
// fallback while subscription nodes are still loading.
func (p *proxyProcess) waitForProviders(profile proxyProfile) {
	defer close(p.startupDone)
	var cfg struct {
		Providers map[string]json.RawMessage `json:"proxy-providers"`
	}
	choices, err := profile.selectedNodes()
	if err != nil || json.Unmarshal([]byte(profile.Config), &cfg) != nil {
		return
	}
	client := http.Client{Transport: unixTransport(p.dir + "/data/api.sock"), Timeout: 2 * time.Second}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
		}
		resp, err := client.Get("http://mihomo/providers/proxies")
		if err != nil {
			continue
		}
		var data struct {
			Providers map[string]struct{ Proxies []struct{} }
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&data)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || data.Providers == nil {
			continue
		}
		ready := true
		for name := range cfg.Providers {
			if len(data.Providers[name].Proxies) == 0 {
				ready = false
				break
			}
		}
		if ready && p.restoreNodes(&client, choices) {
			p.ready.Store(true)
			return
		}
	}
}

// Providers may drop a node between visits. Keep Mihomo's current default
// for missing choices and restore every choice still offered by its group.
func (p *proxyProcess) restoreNodes(client *http.Client, choices map[string]string) bool {
	if len(choices) == 0 {
		return true
	}
	resp, err := client.Get("http://mihomo/proxies")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var data struct {
		Proxies map[string]struct{ All []string }
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&data) != nil || data.Proxies == nil {
		return false
	}
	for group, node := range choices {
		if !p.alive() {
			return false
		}
		if !slices.Contains(data.Proxies[group].All, node) {
			continue
		}
		status, err := setProxyNode(context.Background(), client, group, node)
		if err != nil || status < 200 || status >= 300 {
			return false
		}
	}
	return true
}
