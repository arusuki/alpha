"""Install only the host's pinned jscpd executable and the Acorn parser."""
import base64
import hashlib
import json
from pathlib import Path
import platform
import subprocess
import sys
import tarfile
import tempfile

TOOLS = json.loads(Path(__file__).with_name('tools.json').read_text())
DEST = Path('bin/arch-tools')


def install(name, member, filename):
    info = TOOLS[name]
    url = f"https://registry.npmjs.org/{name}/-/{name}-{info['version']}.tgz"
    with tempfile.TemporaryDirectory(dir=DEST) as tmp:
        archive = Path(tmp)/'release.tgz'
        subprocess.run(['curl', '-fsSL', '--retry', '2', '--max-time', '120', '--proto', '=https',
                        '-o', archive, url], check=True)
        checksum = base64.b64encode(hashlib.sha512(archive.read_bytes()).digest()).decode()
        if 'sha512-'+checksum != info['integrity']:
            sys.exit(f'{name} 的 SHA-512 校验失败')
        with tarfile.open(archive) as package:
            part = package.getmember('package/'+member)
            if not part.isfile():
                sys.exit(f'{member} 不是普通文件')
            target = Path(tmp)/filename
            target.write_bytes(package.extractfile(part).read())
            target.chmod(0o755 if filename == 'jscpd' else 0o644)
            target.replace(DEST/filename)


if __name__ == '__main__':
    arch = {'x86_64': 'x64', 'aarch64': 'arm64'}.get(platform.machine(), platform.machine())
    # The static musl build also works on older glibc hosts.
    name = f'jscpd-{sys.platform}-{arch}' + ('-musl' if sys.platform == 'linux' else '')
    if name not in TOOLS:
        sys.exit(f'未配置 {name}，支持 macOS 和 Linux 的 x64、arm64')
    DEST.mkdir(parents=True, exist_ok=True)
    install(name, 'bin/jscpd', 'jscpd')
    install('acorn', 'dist/acorn.js', 'acorn.js')
    subprocess.run([DEST/'jscpd', '--version'], check=True)
