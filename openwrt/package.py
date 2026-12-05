import gzip
import tarfile
import hashlib
import os
import shutil
import subprocess
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
BUILD = ROOT / 'build/gateway'
OUT = ROOT / 'dist/gateway'
APK = ROOT / 'build/imagebuilder/staging_dir/host/bin/apk'
VERSION = '0.6.0-r1'
NAME = f'campus-gateway-{VERSION}.apk'
LUCI = f'luci-app-campus-gateway-{VERSION}.apk'


def run(*args, **kwargs):
    subprocess.run(args, check=True, **kwargs)


PROXY_INPUTS = {
    'mihomo.gz': (
        'https://github.com/MetaCubeX/mihomo/releases/download/v1.19.34/mihomo-linux-amd64-v1-v1.19.34.gz',
        '0c07340a01408d033dda4088ea2a4c1e4d82aeed7b2f84f7c046e93b6ff3290c'),
    'panel.tgz': (
        'https://github.com/MetaCubeX/metacubexd/releases/download/v1.278.1/compressed-dist.tgz',
        'c99b71a5bf48898d14ed7fdb71866938abe66cb4b7950e18e3162557a1b40c53'),
    'mihomo.LICENSE': (
        'https://raw.githubusercontent.com/MetaCubeX/mihomo/v1.19.34/LICENSE',
        '3972dc9744f6499f0f9b2dbf76696f2ae7ad8af9b23dde66d6af86c9dfb36986'),
    'panel.LICENSE': (
        'https://raw.githubusercontent.com/MetaCubeX/metacubexd/v1.278.1/LICENSE',
        'cd0735ba06f26a0008bbca399890c7ca87fe129aacc302c2e33fb03e60a4e8c3'),
}


def install_proxy(files):
    cache = BUILD / 'proxy'
    cache.mkdir(exist_ok=True)
    for name, (url, expected) in PROXY_INPUTS.items():
        path = cache / name
        if not path.exists():
            if os.environ.get('OFFLINE') == '1':
                raise SystemExit(f'Missing offline input: {path}')
            with tempfile.NamedTemporaryFile(dir=cache) as temp:
                run('curl', '--fail', '--location', '--retry', '3', '--output', temp.name, url)
                if hashlib.sha256(Path(temp.name).read_bytes()).hexdigest() != expected:
                    raise SystemExit(f'Proxy download checksum mismatch: {name}')
                shutil.copyfile(temp.name, path)
        if hashlib.sha256(path.read_bytes()).hexdigest() != expected:
            raise SystemExit(f'Proxy input checksum mismatch: {name}')
    binary = files / 'usr/libexec/campus-gateway/mihomo'
    with gzip.open(cache / 'mihomo.gz', 'rb') as source, binary.open('wb') as dest:
        shutil.copyfileobj(source, dest)
    binary.chmod(0o755)
    shared = files / 'usr/share/campus-gateway'
    panel = shared / 'metacubexd'
    panel.mkdir(parents=True)
    with tarfile.open(cache / 'panel.tgz') as archive:
        for entry in archive:
            if not entry.isfile():
                continue
            relative = Path(entry.name)
            if relative.is_absolute() or '..' in relative.parts:
                raise SystemExit('Invalid dashboard archive path')
            target = panel / relative
            target.parent.mkdir(exist_ok=True, parents=True)
            with target.open('wb') as out:
                shutil.copyfileobj(archive.extractfile(entry), out)
    # Keep the native remote-config dialog; send its URL to the group's gateway
    # so the browser never needs CORS access or a separate subscription form.
    entry = panel / '_nuxt/wRaCi-60.js'
    js = entry.read_text()
    native = 'let t=await(await hM.get(e)).text();await zP().put(`configs`,{searchParams:{force:!0},json:{path:``,payload:t}})'
    if js.count(native) != 1:
        raise SystemExit('metacubexd remote-config adapter needs review')
    entry.write_text(js.replace(native, 'await window.campusRemoteConfig(e)'))
    shutil.copyfile(ROOT / 'openwrt/panel-config.js', panel / 'config.js')
    for name in ('mihomo.LICENSE', 'panel.LICENSE'):
        shutil.copyfile(cache / name, shared / name)


def main():
    BUILD.mkdir(parents=True, exist_ok=True)
    OUT.mkdir(parents=True, exist_ok=True)
    signing = BUILD / 'signing'
    signing.mkdir(mode=0o700, exist_ok=True)
    key = Path(os.environ.get('CAMPUS_SIGNING_KEY', signing / 'private.pem'))
    public = OUT / 'campus-gateway-lab.pem'
    if not key.exists():
        if 'CAMPUS_SIGNING_KEY' in os.environ:
            raise SystemExit('CAMPUS_SIGNING_KEY does not exist')
        run('openssl', 'genpkey', '-algorithm', 'RSA', '-pkeyopt', 'rsa_keygen_bits:2048', '-out', key)
        key.chmod(0o600)
    run('openssl', 'pkey', '-in', key, '-pubout', '-out', public)
    with tempfile.TemporaryDirectory(prefix='package-', dir=BUILD) as temp:
        files = Path(temp) / 'root'
        shutil.copytree(ROOT / 'openwrt/files', files, symlinks=True)
        binary = files / 'usr/sbin/campus-gatewayd'
        binary.parent.mkdir(parents=True)
        shutil.copy2(BUILD / 'campus-gatewayd', binary)
        install_proxy(files)
        metadata = files / 'lib/apk/packages'
        metadata.mkdir(parents=True)
        path = '/etc/campus-gateway/config.json'
        digest = hashlib.sha256((files / path.lstrip('/')).read_bytes()).hexdigest()
        (metadata / 'campus-gateway.conffiles').write_text(path + '\n')
        (metadata / 'campus-gateway.conffiles_static').write_text(f'{path} {digest}\n')
        run(APK, 'mkpkg', '--sign-key', key, '--info', 'name:campus-gateway',
            '--info', f'version:{VERSION}', '--info', 'arch:x86_64',
            '--info', 'description:Campus Gateway trusted lab controller',
            '--info', 'depends:opennds firewall4 nftables-json ip-full ip-bridge iputils-arping kmod-nft-bridge kmod-macvlan kmod-tun kmod-veth conntrack ca-bundle',
            '--script', f'pre-deinstall:{ROOT / "openwrt/pre-deinstall.sh"}',
            '--files', files, '--output', OUT / NAME)
    hook = ROOT / 'openwrt/luci-refresh.sh'
    run(APK, 'mkpkg', '--sign-key', key, '--info', 'name:luci-app-campus-gateway',
        '--info', f'version:{VERSION}', '--info', 'arch:noarch',
        '--info', 'description:LuCI administration for Campus Gateway',
        '--info', f'depends:campus-gateway={VERSION} luci-base rpcd',
        '--script', f'post-install:{hook}', '--script', f'post-upgrade:{hook}',
        '--script', f'post-deinstall:{hook}', '--files', ROOT / 'openwrt/luci', '--output', OUT / LUCI)
    repo = BUILD / 'repo'
    repo.mkdir(exist_ok=True)
    for name in (NAME, LUCI):
        run(APK, '--keys-dir', OUT, 'verify', OUT / name)
        shutil.copy2(OUT / name, repo / name)
    run(APK, 'mkndx', '--keys-dir', OUT, '--sign-key', key,
        '--output', repo / 'packages.adb', repo / NAME, repo / LUCI)
    (OUT / 'SHA256SUMS').write_text(''.join(
        f'{hashlib.sha256((OUT / name).read_bytes()).hexdigest()}  {name}\n'
        for name in (NAME, LUCI, public.name)
    ))


if __name__ == '__main__':
    main()
