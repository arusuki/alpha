"""Candidate-only behavior checks. Never execute code from a comparison base."""
from pathlib import Path
import subprocess
import sys


def discover():
    for script in sorted(Path('tests').glob('test_*.js')):
        yield script, ['node', str(script)]
    # A portable regression pairs x_contract_test.go with x.go. This keeps
    # file tests buildable even when the full package requires another OS.
    for root in ('cmd', 'internal'):
        for test in sorted(Path(root).rglob('*_contract_test.go')):
            if 'testdata' in test.parts:
                continue
            source = test.with_name(test.name[:-len('_contract_test.go')]+'.go')
            yield test, ['go', 'test', '-count=1', str(source), str(test)]


def verify():
    results = {}
    for test, cmd in discover():
        run = subprocess.run(cmd, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        results[str(test)] = dict(passed=run.returncode == 0, command=' '.join(cmd))
        if run.returncode:
            print(run.stdout, file=sys.stderr)
    return results
