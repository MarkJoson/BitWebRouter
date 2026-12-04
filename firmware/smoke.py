import argparse
import os
import shlex
import shutil
import tempfile
from pathlib import Path

import pexpect

from build import ARTIFACTS, BUILD, PROFILES, VERSION, run


GUEST_CHECK = r'''
set -ex
test -d /sys/firmware/efi
test "$(uname -m)" = x86_64
test "$(cat /sys/class/block/sda2/size)" = 4194304
awk '$2 == "/" && $3 == "ext4" { found=1 } END { exit !found }' /proc/mounts
ubus call system board
lspci -nnk
test "$(basename "$(readlink -f /sys/class/net/eth0/device/driver)")" = vmxnet3
dmesg | grep -i 'vmw_pvscsi'
apk list --installed opennds firewall4 nftables-json kmod-macvlan
ip -br address
test "$(uci get system.@system[0].hostname)" = CampusWrt
test "$(uci get opennds.@opennds[0].auto_run)" = 0
test "$(uci get luci.main.lang)" = zh_cn
test "$(uci get luci.main.mediaurlbase)" = /luci-static/material
test -s /www/luci-static/material/cascade.css
for catalog in base firewall package-manager statistics nlbwmon vnstat2 lldpd wol sqm; do
    test -s "/usr/lib/lua/luci/i18n/$catalog.zh-cn.lmo"
done
test "$(uci get dhcp.lan.ignore)" = 1
test "$(uci get dhcp.lan.ra)" = disabled
test "$(uci get firewall.@defaults[0].forward)" = REJECT
test "$(uci get firewall.@defaults[0].flow_offloading)" = 0
test "$(uci get firewall.@defaults[0].flow_offloading_hw)" = 0
if uci -q get firewall.@forwarding[0]; then exit 1; fi
test -z "$(ip -4 route show default)"
test -z "$(ip -6 route show default)"
for wan in wan wan6; do
    if uci -q get "network.$wan" >/dev/null; then
        test "$(uci get "network.$wan.auto")" = 0
    fi
done
for service in opennds uhttpd dropbear collectd luci_statistics lldpd sqm nlbwmon vnstat irqbalance prometheus-node-exporter-lua etherwake socat; do
    if [ -x "/etc/init.d/$service" ]; then
        if "/etc/init.d/$service" enabled; then exit 1; fi
    fi
done
if pidof opennds uhttpd dropbear collectd lldpd nlbwmon vnstatd irqbalance socat; then exit 1; fi
fw4 check
nft list table inet fw4 >/dev/null
'''


NETWORK_CHECK = r'''
set -ex
cp /etc/config/network /tmp/network-before-smoke
cp /etc/config/firewall /tmp/firewall-before-smoke
ip netns add admin
ip netns add upstream
ip link add veth-admin type veth peer name admin-peer netns admin
ip link add veth-upstream type veth peer name upstream-peer netns upstream
ip link set veth-admin master br-lan
ip link set veth-admin up
ip link set veth-upstream up
ip -n admin link set admin-peer up
ip -n upstream link set upstream-peer up
ip -n admin addr add 192.168.30.3/24 dev admin-peer
ip -n upstream addr add 192.0.2.2/24 dev upstream-peer
ip -6 addr add 2001:db8:1::1/64 dev br-lan nodad
ip -n admin -6 addr add 2001:db8:1::2/64 dev admin-peer nodad
ip -n upstream -6 addr add 2001:db8:2::2/64 dev upstream-peer nodad
ip -n admin route add 192.0.2.0/24 via 192.168.30.2
ip -n admin -6 route add 2001:db8:2::/64 via 2001:db8:1::1
ip -n upstream route add 192.168.30.0/24 via 192.0.2.1
ip -n upstream -6 route add 2001:db8:1::/64 via 2001:db8:2::1
uci set network.wan=interface
uci set network.wan.device=veth-upstream
uci set network.wan.proto=static
uci set network.wan.ipaddr=192.0.2.1/24
uci set network.wan.ip6addr=2001:db8:2::1/64
uci set network.wan.auto=0
uci commit network
ubus call network reload
ifup wan
sleep 4
sysctl -w net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1
ip netns exec admin ping -c 1 -W 2 192.168.30.2
/etc/init.d/uhttpd start
status=$(ip netns exec admin curl -ksSL --retry 5 --retry-connrefused --max-time 6 \
    https://192.168.30.2/cgi-bin/luci/ -D /tmp/luci.headers -o /tmp/luci.html -w '%{http_code}')
test "$status" = 403
grep -qi '^X-LuCI-Login-Required: yes' /tmp/luci.headers
grep -q 'luci_password' /tmp/luci.html
grep -q '/luci-static/material/cascade.css' /tmp/luci.html
ping -c 1 -W 2 192.0.2.2
ping -6 -c 1 -W 2 2001:db8:2::2
if ip netns exec admin ping -c 1 -W 2 192.0.2.2; then exit 1; fi
if ip netns exec admin ping -6 -c 1 -W 2 2001:db8:2::2; then exit 1; fi

# Validate the endpoints and routes with temporary lab-only forwarding.
uci set firewall.smoke_forward=forwarding
uci set firewall.smoke_forward.src=lan
uci set firewall.smoke_forward.dest=wan
uci commit firewall
/etc/init.d/firewall reload
ip netns exec admin ping -c 1 -W 2 192.0.2.2
ip netns exec admin ping -6 -c 1 -W 2 2001:db8:2::2
cp /tmp/network-before-smoke /etc/config/network
cp /tmp/firewall-before-smoke /etc/config/firewall
touch /etc/campuswrt-smoke-marker
sync
'''


def wait_for_console(guest):
    guest.expect_exact('Please press Enter to activate this console.', timeout=180)
    guest.sendline('')
    guest.expect(r'root@[^\r\n]+# ', timeout=25)
    guest.sendline('until [ ! -e /etc/uci-defaults/99-campuswrt-bootstrap ] && '
                   'nft list table inet fw4 >/dev/null 2>&1 && '
                   'ip -4 addr show dev br-lan 2>/dev/null | grep -Fq 192.168.30.2/24; '
                   'do sleep 1; done; echo CAMPUSWRT_READY')
    guest.expect(r'\r*\nCAMPUSWRT_READY\r*\n', timeout=60)
    guest.expect(r'root@CampusWrt:[^\r\n]+# ', timeout=25)


def check_guest(guest, script, label):
    guest.sendline(': > /tmp/campus-smoke.sh')
    guest.expect(r'root@CampusWrt:[^\r\n]+# ', timeout=20)
    for line in script.splitlines():
        guest.sendline(f"printf '%s\\n' {shlex.quote(line)} >> /tmp/campus-smoke.sh")
        guest.expect(r'root@CampusWrt:[^\r\n]+# ', timeout=20)
    guest.sendline(f'test "$(wc -c < /tmp/campus-smoke.sh)" -eq {len(script.encode())} && '
                   f'sh /tmp/campus-smoke.sh; printf "\\n{label}=%s\\n" "$?"')
    guest.expect(r'\r*\n' + label + r'=(\d+)', timeout=150)
    if guest.match.group(1) != '0':
        raise SystemExit(f'{label} failed, see build/logs/uefi-smoke.log')
    guest.expect(r'root@CampusWrt:[^\r\n]+# ', timeout=20)


def main():
    parser = argparse.ArgumentParser(description='Verify a CampusWrt UEFI Developer image in QEMU')
    parser.add_argument('--profile', choices=PROFILES, default='developer')
    args = parser.parse_args()
    if args.profile != 'developer':
        parser.error('The isolated network smoke test uses the Developer profile tools')
    prefix = f'campuswrt-{VERSION}-{args.profile}-bootstrap-x86-64-uefi'
    source = ARTIFACTS / prefix / f'{prefix}.vmdk'
    if not source.is_file():
        parser.error(f'Firmware missing at {source}')

    local_qemu = BUILD / 'qemu/root/usr/bin/qemu-system-x86_64'
    qemu = os.environ.get('QEMU') or shutil.which('qemu-system-x86_64') or str(local_qemu)
    local_ovmf = BUILD / 'qemu/jammy/usr/share/OVMF'
    ovmf = Path(os.environ.get('OVMF_DIR', local_ovmf if local_ovmf.is_dir() else '/usr/share/OVMF'))
    log_path = BUILD / 'logs/uefi-smoke.log'
    log_path.parent.mkdir(exist_ok=True)
    print(f'QEMU serial log at {log_path}', flush=True)
    with tempfile.TemporaryDirectory(prefix='smoke-', dir=BUILD) as directory:
        work = Path(directory)
        disk = work / 'test.qcow2'
        vars_disk = work / 'vars.fd'
        run(['qemu-img', 'create', '-q', '-f', 'qcow2', '-F', 'vmdk', '-b', source, disk])
        shutil.copyfile(ovmf / 'OVMF_VARS_4M.fd', vars_disk)
        command = [
            '-machine', 'q35,accel=tcg', '-cpu', 'max', '-smp', '4', '-m', '2048',
            '-display', 'none', '-monitor', 'none', '-serial', 'stdio',
            '-drive', f'if=pflash,format=raw,readonly=on,file={ovmf / "OVMF_CODE_4M.fd"}',
            '-drive', f'if=pflash,format=raw,file={vars_disk}',
            '-device', 'pvscsi,id=scsi', '-drive', f'if=none,format=qcow2,file={disk},id=disk',
            '-device', 'scsi-hd,bus=scsi.0,drive=disk,bootindex=1',
            '-netdev', 'hubport,id=lan,hubid=0', '-device', 'vmxnet3,netdev=lan,romfile=',
        ]
        local_roms = BUILD / 'qemu/root/usr/share/seabios'
        if qemu == str(local_qemu) and local_roms.is_dir():
            command[:0] = ['-L', str(local_roms)]
        with log_path.open('w') as log:
            boots = (
                ((GUEST_CHECK, 'FACTORY_STATE'), (NETWORK_CHECK, 'NETWORK_ISOLATION')),
                ((GUEST_CHECK + '\ntest -f /etc/campuswrt-smoke-marker\n', 'POWER_CYCLE_STATE'),),
            )
            for checks in boots:
                guest = pexpect.spawn(qemu, command, encoding='utf-8', codec_errors='replace', logfile=log)
                try:
                    wait_for_console(guest)
                    for script, label in checks:
                        check_guest(guest, script, label)
                    guest.sendline('poweroff')
                    guest.expect(pexpect.EOF, timeout=45)
                    guest.close()
                    if guest.exitstatus != 0:
                        raise SystemExit(f'QEMU did not shut down cleanly, see {log_path}')
                finally:
                    guest.close(force=True)
    print('UEFI boot, VMware device drivers, management access, IPv4/IPv6 isolation and power cycle passed')


if __name__ == '__main__':
    main()
