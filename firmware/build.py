#!/usr/bin/env python3
import argparse
import csv
import fcntl
import gzip
import hashlib
import json
import os
import shutil
import subprocess
import tempfile
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent
BUILD = ROOT / 'build'
UPSTREAM = BUILD / 'upstream'
CACHE = BUILD / 'cache'
BUILDER = BUILD / 'imagebuilder'
ARTIFACTS = ROOT / 'dist'
VERSION = '25.12.6'
MIB = 1024 ** 2
DIST_URL = 'https://downloads.openwrt.org'
RELEASE_URL = f'{DIST_URL}/releases/{VERSION}/targets/x86/64'
KEY_URL = 'https://raw.githubusercontent.com/openwrt/keyring/master/gpg/0x1D53D1877742E911.asc'
PRIMARY_KEY = '8A8BC12F46B836C0F9CDB36F1D53D1877742E911'
IMAGEBUILDER = f'openwrt-imagebuilder-{VERSION}-x86-64.Linux-x86_64.tar.zst'
PROFILES = ('core', 'pro', 'developer')
DISABLED_SERVICES = (
    'opennds', 'dropbear', 'uhttpd', 'collectd', 'luci_statistics', 'nlbwmon', 'vnstat', 'vnstat2',
    'campus-gateway', 'lldpd', 'prometheus-node-exporter-lua', 'sqm', 'irqbalance', 'etherwake', 'socat',
)


def run(command, **kwargs):
    return subprocess.run(command, check=True, **kwargs)


def output(command, **kwargs):
    return run(command, stdout=subprocess.PIPE, text=True, **kwargs).stdout


def sha256(path):
    with path.open('rb') as source:
        return hashlib.file_digest(source, 'sha256').hexdigest()


def fetch(url, path, offline):
    if path.is_file():
        return
    if offline:
        raise SystemExit(f'Offline cache is missing {path}')
    path.parent.mkdir(parents=True, exist_ok=True)
    partial = path.with_name(path.name + '.part')
    run(['curl', '-fsSL', '--retry', '3', '--connect-timeout', '12',
         '--max-time', '180', '-o', partial, url])
    partial.replace(path)


def prepare_builder(offline):
    inputs = ('sha256sums', 'sha256sums.asc', 'profiles.json', 'version.buildinfo', IMAGEBUILDER)
    for name in inputs:
        fetch(f'{RELEASE_URL}/{name}', UPSTREAM / name, offline)
    public_key = UPSTREAM / 'openwrt-release.asc'
    fetch(KEY_URL, public_key, offline)
    with tempfile.TemporaryDirectory(prefix='gpg-', dir=BUILD) as directory:
        gpg = ['gpg', '--no-options', '--homedir', directory, '--batch']
        key_info = output([*gpg, '--with-colons', '--show-keys', public_key])
        if sum(line.startswith('pub:') for line in key_info.splitlines()) != 1 or next(
            line.split(':')[9] for line in key_info.splitlines() if line.startswith('fpr:')
        ) != PRIMARY_KEY:
            raise SystemExit('OpenWrt release key fingerprint does not match')
        run([*gpg, '--dearmor', '--output', Path(directory) / 'release.gpg', public_key])
        run(['gpgv', '--homedir', directory, '--keyring', 'release.gpg',
             UPSTREAM / 'sha256sums.asc', UPSTREAM / 'sha256sums'])
    checksums = dict((name.lstrip('*'), digest) for digest, name in (
        line.split(maxsplit=1) for line in (UPSTREAM / 'sha256sums').read_text().splitlines()
    ))
    for name in inputs[2:]:
        if sha256(UPSTREAM / name) != checksums[name]:
            raise SystemExit(f'Signed checksum mismatch for {name}')

    if not (BUILDER / 'repositories.upstream').is_file():
        with tempfile.TemporaryDirectory(prefix='imagebuilder-', dir=BUILD) as directory:
            source = Path(directory) / 'source'
            source.mkdir()
            run(['tar', '--zstd', '-xf', UPSTREAM / IMAGEBUILDER, '--strip-components=1', '-C', source])
            shutil.copyfile(source / 'repositories', source / 'repositories.upstream')
            source.rename(BUILDER)


def prepare_repositories(offline, gateway=False):
    repositories = (BUILDER / 'repositories.upstream').read_text().splitlines()
    index_paths = []
    for url in repositories:
        if not url.startswith(DIST_URL + '/') or not url.endswith('/packages.adb'):
            raise SystemExit(f'Unexpected ImageBuilder repository {url}')
        path = CACHE / url.removeprefix(DIST_URL + '/')
        fetch(url, path, offline)
        index_paths.append(path)

    apk_binary = BUILDER / 'staging_dir/host/bin/apk'
    run([apk_binary, '--keys-dir', BUILDER / 'keys', 'verify', *index_paths])
    if gateway:
        gateway_repo = BUILD / 'gateway/repo/packages.adb'
        run([apk_binary, '--keys-dir', ARTIFACTS / 'gateway', 'verify', gateway_repo])
        index_paths.append(gateway_repo)
    (BUILDER / 'repositories').write_text(''.join(f'{path}\n' for path in index_paths))
    run(['make', '--no-print-directory', '-s', '_check_keys', 'package_index'], cwd=BUILDER)
    embedded = BUILDER / 'packages/packages.adb'
    run([apk_binary, '--keys-dir', BUILDER / 'keys', 'verify', embedded])
    query_root = BUILD / 'apk-query'
    query_root.mkdir(exist_ok=True)
    apk = [apk_binary, '--root', query_root, '--keys-dir', BUILDER / 'keys',
           '--repositories-file', BUILDER / 'repositories', '--repository', embedded,
           '--arch', 'x86_64', '--network=no']
    run([*apk, 'add', '--initdb', '--usermode'])
    return apk, index_paths


def resolve_profiles(apk, gateway=False):
    release = json.loads((UPSTREAM / 'profiles.json').read_text())
    defaults = set(release['default_packages'] + release['profiles']['generic']['device_packages'])
    defaults.discard('nftables')
    defaults.discard('ip-tiny')
    embedded = [f'{name}={next((BUILDER / "packages").glob(name + "-*.apk")).stem[len(name) + 1:]}'
                for name in ('base-files', 'kernel', 'libc')]
    missing_optional = []
    profiles = {}
    requests = []
    for profile in PROFILES:
        for package in (ROOT / f'firmware/profiles/{profile}.txt').read_text().split():
            if package.startswith('?'):
                package = package[1:]
                matches = json.loads(output([*apk, 'query', '--available', '--fields', 'name',
                                             '--format', 'json', package]))
                if not any(match.get('name') == package for match in matches):
                    missing_optional.append(package)
                    continue
            requests.append(package)
        if gateway and profile == 'developer':
            requests.extend(['campus-gateway', 'luci-app-campus-gateway'])
        requirements = sorted((defaults | set(requests)) - {'base-files', 'kernel', 'libc'})
        packages = json.loads(output([*apk, 'query', '--recursive', '--format', 'json',
                                      '--fields', 'name,version,repositories', *embedded, *requirements]))
        if not packages or any('error' in package for package in packages):
            raise SystemExit(f'Cannot resolve the {profile} package set')
        profiles[profile] = (['-nftables', '-ip-tiny', *requests], packages)
    return profiles, missing_optional


def cache_packages(profiles, offline):
    downloads = {}
    paths = {}
    for profile, (_, packages) in profiles.items():
        for package in packages:
            name, version = package['name'], package['version']
            filename = f'{name}-{version}.apk'
            index = Path(package['repositories'][0])
            path = index.with_name(filename)
            if index.is_relative_to(CACHE):
                source = f'{DIST_URL}/{path.relative_to(CACHE)}'
                downloads[path] = source
            elif index.is_relative_to(BUILD / 'gateway'):
                source = f'local-gateway/{filename}'
            else:
                source = f'{RELEASE_URL}/{IMAGEBUILDER}#packages/{filename}'
            paths[profile, name, version] = path, source
    with ThreadPoolExecutor(max_workers=12) as pool:
        list(pool.map(lambda pair: fetch(pair[1], pair[0], offline), downloads.items()))
    return paths


def build_image(profile, profiles, paths, indexes, missing_optional, gateway=False):
    flavor = "gateway-lab" if gateway else "bootstrap"
    prefix = f'campuswrt-{VERSION}-{profile}-{flavor}-x86-64-uefi'
    destination = ARTIFACTS / prefix
    destination.mkdir(parents=True, exist_ok=True)
    log_dir = BUILD / 'logs'
    log_dir.mkdir(exist_ok=True)
    make = ['make', '--no-print-directory', 'PROFILE=generic']
    with tempfile.TemporaryDirectory(prefix='firmware-', dir=BUILD) as directory:
        scratch = Path(directory)
        artifacts = scratch / 'artifacts'
        artifacts.mkdir()
        info = output(['make', '--no-print-directory', 'info'], cwd=BUILDER)
        if 'Current Target: "x86/64"' not in info or '\ngeneric:\n' not in info:
            raise SystemExit('Unexpected OpenWrt ImageBuilder target')
        (artifacts / 'imagebuilder-info.txt').write_text(info)
        for name, (requests, packages) in profiles.items():
            manifest = output([*make, 'manifest', f'PACKAGES={" ".join(requests)}'], cwd=BUILDER)
            expected = {(package['name'], package['version']) for package in packages}
            installed = {tuple(line.split(' - ', 1)) for line in manifest.splitlines() if ' - ' in line}
            if expected != installed:
                raise SystemExit(f'{name} manifest differs from the signed index resolution: '
                                 f'missing={sorted(expected - installed)}, extra={sorted(installed - expected)}')
            (artifacts / f'{name}.manifest').write_text(manifest)

        log_path = log_dir / f'{profile}.log'
        requests, _ = profiles[profile]
        print(f'Building {profile}; log at {log_path}', flush=True)
        # The image target clears MAKEFLAGS before calling its inner build.
        config = BUILDER / '.config'
        original_config = config.read_text()
        disabled_formats = {'CONFIG_GRUB_IMAGES', 'CONFIG_TARGET_ROOTFS_SQUASHFS', 'CONFIG_TARGET_ROOTFS_TARGZ'}
        config.write_text(''.join(line for line in original_config.splitlines(keepends=True)
                                  if line.split('=', 1)[0] not in disabled_formats))
        grub = BUILDER / 'target/linux/x86/image/grub-efi.cfg'
        original_grub = grub.read_text()
        try:
            # The bundled EFI binary sets root to the ESP and lacks the search command.
            boot_config = original_grub.replace('search -l kernel -s root\n', '')
            if gateway:
                boot_config = boot_config.replace('@CMDLINE@', '@CMDLINE@ module_blacklist=nft_flow_offload')
            grub.write_text(boot_config)
            with log_path.open('w') as log:
                run([*make, 'image', 'ROOTFS_PARTSIZE=2048', f'PACKAGES={" ".join(requests)}',
                     f'FILES={ROOT / "firmware/overlay"}', f'BIN_DIR={scratch / "upstream-images"}',
                     f'DISABLED_SERVICES={" ".join(DISABLED_SERVICES)}'],
                    cwd=BUILDER, stdout=log, stderr=subprocess.STDOUT)
        finally:
            config.write_text(original_config)
            grub.write_text(original_grub)
        built_image, = (scratch / 'upstream-images').glob('*-ext4-combined-efi.img.gz')
        image = artifacts / f'{prefix}.img.gz'
        verify_and_convert(built_image, image, artifacts / f'{prefix}.vmdk', scratch, log_path)
        shutil.copyfile(log_path, artifacts / 'build.log')

        with (artifacts / 'packages.lock').open('w', newline='') as lock:
            writer = csv.writer(lock, delimiter='\t', lineterminator='\n')
            writer.writerow(('profile', 'package', 'version', 'sha256', 'source'))
            for (profile_name, name, version), (path, source) in sorted(paths.items()):
                writer.writerow((profile_name, name, version, sha256(path), source))
        (artifacts / 'repository-indexes.sha256').write_text(''.join(
            f'{sha256(path)}  {path.relative_to(CACHE) if path.is_relative_to(CACHE) else path.relative_to(BUILD)}\n'
            for path in indexes
        ))
        (artifacts / 'build-inputs.txt').write_text(
            f'OpenWrt {VERSION}\nImageBuilder SHA256 {sha256(UPSTREAM / IMAGEBUILDER)}\n'
            f'Release signing GPG fingerprint {PRIMARY_KEY}\n'
            f'Optional packages unavailable: {", ".join(missing_optional) or "none"}\n'
        )
        (artifacts / 'SHA256SUMS').write_text(''.join(
            f'{sha256(path)}  {path.name}\n' for path in sorted(artifacts.iterdir())
        ))
        for path in artifacts.iterdir():
            path.replace(destination / path.name)
        if not gateway:
            shutil.copyfile(destination / 'packages.lock', ROOT / 'firmware/packages.lock')
    print(destination, flush=True)


def verify_and_convert(built_image, image, vmdk, scratch, log_path):
    raw = scratch / 'disk.img'
    with gzip.open(built_image, 'rb') as compressed, raw.open('wb') as disk:
        shutil.copyfileobj(compressed, disk)
    with log_path.open('a') as log:
        # Upstream ptgen leaves the FAT boot partition typed as Linux and the
        # backup GPT before OpenWrt's trailing padding. Preserve the PARTUUIDs.
        run(['sgdisk', '--move-second-header', '--typecode=1:EF00', raw],
            stdout=log, stderr=subprocess.STDOUT)
        verification = output(['sgdisk', '--verify', raw], stderr=subprocess.STDOUT)
        log.write(verification)
        if 'No problems found.' not in verification:
            raise SystemExit('Generated UEFI disk has an invalid GPT')
    partition_json = output(['sfdisk', '--json', raw])
    table = json.loads(partition_json)['partitiontable']
    efi, rootfs = table['partitions'][:2]
    sector_size = table['sectorsize']
    if (table['label'] != 'gpt' or efi['type'].lower() != 'c12a7328-f81f-11d2-ba4b-00a0c93ec93b'
            or rootfs['size'] * sector_size != 2048 * MIB):
        raise SystemExit('Expected GPT, an EFI System Partition, and a 2048 MiB root partition')
    for partition, filesystem in ((efi, 'vfat'), (rootfs, 'ext4')):
        actual = output(['blkid', '-p', '-O', str(partition['start'] * sector_size),
                         '-S', str(partition['size'] * sector_size), '-s', 'TYPE', '-o', 'value', raw])
        if actual.strip() != filesystem:
            raise SystemExit(f'Expected {filesystem}, found {actual.strip()}')
    efi_offset = efi['start'] * sector_size
    efi_binary = scratch / 'bootx64.efi'
    run([BUILDER / 'staging_dir/host/bin/mcopy', '-i', f'{raw}@@{efi_offset}',
         '::/EFI/BOOT/BOOTX64.EFI', efi_binary])
    if 'EFI application' not in output(['file', '-b', efi_binary]):
        raise SystemExit('Invalid EFI fallback boot application')
    (image.parent / 'partitions.json').write_text(partition_json.replace(str(raw), 'disk.img'))
    with image.open('wb') as compressed:
        run(['gzip', '-nc', raw], stdout=compressed)
    run(['qemu-img', 'convert', '-f', 'raw', '-O', 'vmdk', '-o',
         'subformat=streamOptimized,adapter_type=lsilogic,hwversion=14', raw, vmdk])
    run(['qemu-img', 'compare', '-f', 'raw', '-F', 'vmdk', raw, vmdk])
    (image.parent / 'vmdk-info.json').write_text(output(['qemu-img', 'info', '--output=json', vmdk.name],
                                                         cwd=image.parent))


def main():
    parser = argparse.ArgumentParser(description='Build the CampusWrt UEFI bootstrap image')
    parser.add_argument('--profile', default='developer', choices=PROFILES)
    parser.add_argument('--offline', action='store_true')
    parser.add_argument('--prepare-only', action='store_true', help='Verify downloads and populate the APK cache')
    parser.add_argument('--gateway', action='store_true', help='build the Developer Campus Gateway lab image')
    args = parser.parse_args()
    if args.gateway and args.profile != 'developer':
        parser.error('Gateway lab image requires the Developer profile')
    if os.geteuid() == 0:
        parser.error('Run ImageBuilder as an ordinary user')
    os.environ['LC_ALL'] = 'C'
    BUILD.mkdir(exist_ok=True)
    host_bin = BUILD / 'host/bin'
    if host_bin.is_dir():
        os.environ['PATH'] = f'{host_bin}{os.pathsep}{os.environ["PATH"]}'
    with (BUILD / 'firmware.lock').open('w') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        prepare_builder(args.offline)
        gateway_key = BUILDER / 'keys/campus-gateway-lab.pem'
        if args.gateway:
            shutil.copyfile(ARTIFACTS / 'gateway/campus-gateway-lab.pem', gateway_key)
        try:
            apk, indexes = prepare_repositories(args.offline, args.gateway)
            profiles, missing_optional = resolve_profiles(apk, args.gateway)
            paths = cache_packages(profiles, args.offline)
            if not args.prepare_only:
                build_image(args.profile, profiles, paths, indexes, missing_optional, args.gateway)
        finally:
            if args.gateway:
                gateway_key.unlink(missing_ok=True)


if __name__ == '__main__':
    main()
