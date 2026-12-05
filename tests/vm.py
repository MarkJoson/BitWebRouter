"""Run the product integration fixture on a throwaway QEMU disk overlay."""
import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

import pexpect

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / 'firmware'))
from build import ARTIFACTS, BUILD, VERSION, run
from smoke import wait_for_console


def check(guest, command, label, timeout=120):
    guest.sendline(f'{command}; outcome=$?; printf "\\n{label}=%s\\n" "$outcome"')
    guest.expect(r'\r*\n' + label + r'=(\d+)', timeout=timeout)
    if guest.match.group(1) != '0':
        guest.expect(r'root@CampusWrt:[^\r\n]+# ', timeout=30)
        guest.sendline("logread -e opennds; logread -e campus-gateway; "
                       "ip -br addr; ip -4 rule; ndsctl json; nft list table inet campus_gateway; "
                       "nft list set inet campus_gateway observed; ip -4 neigh show dev lan0; cat /tmp/cg-users.leases /tmp/campus-mock.log 2>/dev/null")
        guest.expect(r'root@CampusWrt:[^\r\n]+# ', timeout=30)
        raise RuntimeError(f'{label} failed, see QEMU serial log')
    guest.expect(r'root@CampusWrt:[^\r\n]+# ', timeout=30)


def prepare_media(work):
    fixture = work / 'fixture'
    fixture.mkdir()
    if os.environ.get('CAMPUS_BRIDGED_LAN') == '1':
        (fixture / 'bridge.mode').touch()
    for name in ('vm-setup.sh', 'vm-check.sh'):
        shutil.copyfile(ROOT / 'tests' / name, fixture / name)
    shutil.copyfile(BUILD / 'gateway/mock-campus', fixture / 'mock-campus')
    if os.environ.get('CAMPUS_CAPACITY') == '1':
        (fixture / 'capacity.mode').touch()
    if os.environ.get('CAMPUS_STRESS') == '1' or os.environ.get('CAMPUS_CAPACITY') == '1':
        shutil.copyfile(BUILD / 'gateway/stress.test', fixture / 'stress.test')
    shutil.copyfile(ARTIFACTS / 'gateway/campus-gateway-0.5.0-r3.apk', fixture / 'gateway.apk')
    shutil.copyfile(ARTIFACTS / 'gateway/luci-app-campus-gateway-0.5.0-r3.apk', fixture / 'luci.apk')
    shutil.copyfile(ARTIFACTS / 'gateway/campus-gateway-lab.pem', fixture / 'package-key.pem')
    run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '2',
         '-subj', '/CN=Campus Gateway integration fixture',
         '-addext', 'subjectAltName=DNS:gateway.test,DNS:login.campus.test,'
                    'DNS:probe.campus.test,DNS:internet.campus.test',
         '-keyout', fixture / 'tls.key', '-out', fixture / 'tls.crt'],
        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    iso = work / 'fixture.img'
    with iso.open('wb') as disk:
        disk.truncate(128 * 1024 * 1024)
    run(['mke2fs', '-q', '-t', 'ext4', '-F', '-L', 'CG_FIXTURE', '-d', fixture, iso],
        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    return iso


def main():
    prefix = f'campuswrt-{VERSION}-developer-gateway-lab-x86-64-uefi'
    image = ARTIFACTS / prefix / (prefix + '.vmdk')
    local_qemu = BUILD / 'qemu/root/usr/bin/qemu-system-x86_64'
    qemu = os.environ.get('QEMU') or shutil.which('qemu-system-x86_64') or str(local_qemu)
    ovmf = Path(os.environ.get('OVMF_DIR', BUILD / 'qemu/jammy/usr/share/OVMF'))
    log = Path(os.environ.get('CAMPUS_TEST_LOG', BUILD / 'logs/gateway-smoke.log'))
    log.parent.mkdir(exist_ok=True)
    print(f'QEMU serial log at {log}', flush=True)
    with tempfile.TemporaryDirectory(prefix='gateway-vm-', dir=BUILD) as directory:
        work = Path(directory)
        disk = work / 'state.qcow2'
        variables = work / 'vars.fd'
        backing_image = work / 'system.vmdk'
        shutil.copyfile(image, backing_image)
        run(['qemu-img', 'create', '-q', '-f', 'qcow2', '-F', 'vmdk', '-b', backing_image, disk])
        shutil.copyfile(ovmf / 'OVMF_VARS_4M.fd', variables)
        media = prepare_media(work)
        command = [
            '-machine', 'q35,accel=tcg', '-cpu', 'max', '-smp', '4', '-m', '2048', '-display', 'none',
            '-monitor', 'none', '-serial', 'stdio',
            '-drive', f'if=pflash,format=raw,readonly=on,file={ovmf / "OVMF_CODE_4M.fd"}',
            '-drive', f'if=pflash,format=raw,file={variables}',
            '-device', 'pvscsi,id=scsi', '-drive', f'if=none,format=qcow2,file={disk},id=disk',
            '-device', 'scsi-hd,bus=scsi.0,drive=disk,bootindex=1',
            '-drive', f'if=none,format=raw,readonly=on,file={media},id=fixture',
            '-device', 'scsi-hd,bus=scsi.0,drive=fixture',
            '-netdev', 'hubport,id=lan,hubid=0', '-device', 'vmxnet3,netdev=lan,romfile=',
        ]
        local_roms = BUILD / 'qemu/root/usr/share/seabios'
        if qemu == str(local_qemu) and local_roms.is_dir():
            command[:0] = ['-L', str(local_roms)]
        with log.open('w') as stream:
            guest = pexpect.spawn(qemu, command, encoding='utf-8', codec_errors='replace', logfile=stream)
            try:
                wait_for_console(guest)
                check(guest, 'test "$(apk list --installed campus-gateway | wc -l)" -eq 1 && '
                      '! /etc/init.d/campus-gateway enabled && '
                      'test "$(jsonfilter -i /etc/campus-gateway/config.json -e "@.enabled")" = false && '
                      'test ! -S /var/run/campus-gateway/portal.sock', 'FACTORY_STATE')
                if os.environ.get('CAMPUS_BOOT_ONLY') == '1':
                    for lockline in (image.parent / 'packages.lock').read_text().splitlines():
                        profile, name, version, *_ = lockline.split('\t')
                        if profile == 'developer' and name in ('campus-gateway', 'luci-app-campus-gateway'):
                            check(guest, f"apk list --installed {name} | grep -F '{name}-{version} '", 'RELEASE_VERSION')
                    check(guest, '''test "$(ubus call campus-gateway status | jsonfilter -e '@.error')" = SERVICE_DISABLED''', 'LUCI_DISABLED_STATE')
                else:
                    check(guest, 'mkdir -p /mnt/fixture /tmp/campus-fixture && for n in 1 2 3 4 5; do mount -t ext4 -o ro,noload "$(block info | grep CG_FIXTURE | cut -d: -f1)" /mnt/fixture && break; sleep 1; done && '
                          'cp /mnt/fixture/*.* /mnt/fixture/mock-campus /tmp/campus-fixture/ && chmod 755 /tmp/campus-fixture/mock-campus',
                          'MOUNT_FIXTURE')
                    check(guest, 'sh /tmp/campus-fixture/vm-setup.sh', 'SETUP')
                    if os.environ.get('CAMPUS_CAPACITY') == '1':
                        check(guest, '/etc/init.d/campus-gateway stop && chmod 755 /tmp/campus-fixture/stress.test && '
                              "CAMPUS_WAN_CAPACITY=1 /tmp/campus-fixture/stress.test -test.run '^TestKernelWANCapacity$' "
                              '-test.timeout=20m -test.v', 'WAN_CAPACITY', timeout=1250)
                    elif os.environ.get('CAMPUS_STRESS') == '1':
                        check(guest, '/etc/init.d/campus-gateway stop && chmod 755 /tmp/campus-fixture/stress.test && '
                              "CAMPUS_WAN_STRESS=1 /tmp/campus-fixture/stress.test -test.run '^TestKernelWANStress$' "
                              '-test.timeout=15m -test.v', 'WAN_STRESS', timeout=1100)
                    else:
                        check(guest, 'sh /tmp/campus-fixture/vm-check.sh', 'INTEGRATION', timeout=560)
                guest.sendline('poweroff')
                guest.expect(pexpect.EOF, timeout=50)
            finally:
                guest.close(force=True)
    print('OpenWrt factory boot passed' if os.environ.get('CAMPUS_BOOT_ONLY') == '1'
          else 'OpenWrt gateway test passed')


if __name__ == '__main__':
    main()
