"""Exercise the rendered Tetragon supervisor with a local stand-in, without starting Docker."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import time

repo = Path(__file__).resolve().parents[1]
compose = subprocess.check_output([
    'docker', 'compose', '-f', str(repo / 'deploy/services.yaml'), 'config', '--format', 'json',
])
shell, flag, script = json.loads(compose)['services']['tetragon']['entrypoint']
assert [shell, flag] == ['/bin/sh', '-c']
# Compose escapes dollar signs again when serializing its config.
script = script.replace('$$', '$')
with tempfile.TemporaryDirectory(prefix='alpha-tetragon-') as temporary:
    root = Path(temporary)
    script = script.replace('/var/run/tetragon/', './').replace('/usr/bin/tetragon', './agent')
    agent = root / 'agent'
    agent.write_text('#!/bin/sh\nexit 17\n')
    agent.chmod(0o700)
    assert subprocess.run([shell, flag, script], cwd=root, timeout=3).returncode == 17

    agent.write_text("""#!/bin/sh
trap 'echo stopped > stopped; exit 0' TERM
echo $$ > pid
while :; do sleep 0.05; done
""")
    for case in ('timeout', 'signal'):
        entry = script.replace('remaining=300', 'remaining=3') if case == 'timeout' else script
        with subprocess.Popen([shell, flag, entry], cwd=root) as proc:
            try:
                deadline = time.monotonic() + 3
                while not (root / 'pid').exists() and time.monotonic() < deadline:
                    time.sleep(.01)
                pid = int((root / 'pid').read_text())
                if case == 'signal':
                    proc.terminate()
                assert proc.wait(timeout=8) == (143 if case == 'signal' else 1)
                assert (root / 'stopped').read_text().strip() == 'stopped'
                try:
                    os.kill(pid, 0)
                except ProcessLookupError:
                    pass
                else:
                    raise AssertionError('agent still alive')
            finally:
                if proc.poll() is None:
                    proc.kill()
                (root / 'pid').unlink(missing_ok=True)
                (root / 'stopped').unlink(missing_ok=True)
print('Tetragon entrypoint checks passed.')
