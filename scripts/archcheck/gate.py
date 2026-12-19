"""Compare working, staged and historical sources with the same checker."""
from contextlib import contextmanager
from difflib import SequenceMatcher
import io
import os
from pathlib import Path
import subprocess
import tempfile
import zipfile

ROOTS = ('cmd', 'internal', 'dist')
POLICIES = ('rules.json', 'imports.json', 'state_contracts.json')
# A modified high-risk path must make progress even when its counts are unchanged.
REPAIR = {'LOCK_IO', 'READ_WRITE', 'RESPONSE_WRITE', 'STATE_INVALID', 'STATE_WRITER',
          'STATE_UNKNOWN', 'JS_SHARED', 'API_CONTRACT', 'CLIENT_MODEL'}


def policy_changes(tree):
    paths = [Path('scripts/archcheck')/name for name in POLICIES]
    return [str(p) for p in paths if p.exists() and
            (not (tree/p).exists() or p.read_bytes() != (tree/p).read_bytes())]


def sources():
    return sorted(p for root in ROOTS for p in Path(root).rglob('*')
                  if p.is_file() and 'testdata' not in p.parts and p.suffix in ('.go', '.js', '.sql')
                  and not p.name.endswith(('_test.go', '.test.js')))


def test_sources():
    go = (p for root in ROOTS for p in Path(root).rglob('*_test.go'))
    return sorted(p for p in (*go, *Path('tests').rglob('*.py'))
                  if p.is_file() and 'testdata' not in p.parts)


def modified_lines(tree, paths):
    """Use the same baseline as the scan, including new, untracked sources."""
    result = {}
    for path in paths:
        original = tree / path
        before = original.read_bytes() if original.is_file() else b''
        after = path.read_bytes()
        if before == after:
            continue
        diff = SequenceMatcher(None, before.splitlines(), after.splitlines(), autojunk=False)
        result[str(path)] = [(i+1, j) for tag, _, _, i, j in diff.get_opcodes()
                             if tag in ('insert', 'replace')]
    return result


def touched_location(finding, ranges, budgets):
    """Intersect evidence sites and named functions with edits."""
    def match(location, end=None):
        if ':' not in location:  # IMPORT_UNKNOWN reports whole files.
            return location if ranges.get(location) else None
        file, lines = location.rsplit(':', 1)
        parts = lines.split('-')
        start, stop = int(parts[0]), end or int(parts[-1])
        for a, b in ranges.get(file, []):
            if start <= b and a <= stop:
                return f'{file}:{max(start, a)}'

    for loc in finding['locations']:
        if hit := match(loc):
            return hit
    for name in finding['subject'].split(' / '):
        fn = budgets.get(name)
        if fn and (hit := match(fn['location'], fn['end'])):
            return hit


@contextmanager
def snapshot(ref):
    # A hook checks exactly the index, including partially staged files.
    cmd = ['git', 'write-tree'] if ref is None else [
        'git', 'rev-parse', '--verify', '--end-of-options', ref+'^{commit}']
    tree = subprocess.check_output(cmd, text=True).strip()
    paths = [*ROOTS, 'tests', *('scripts/archcheck/'+p for p in POLICIES)]
    if ref is None:
        paths.extend(['go.mod','go.sum'])
    roots = subprocess.check_output(['git', 'ls-tree', '--name-only', tree, '--', *paths],
                                    text=True).splitlines()
    if not set(ROOTS).intersection(roots):
        raise ValueError('Git 快照中未找到项目源码')
    archive = subprocess.check_output(['git', 'archive', '--format=zip', tree, '--', *roots])
    with tempfile.TemporaryDirectory() as tmp, zipfile.ZipFile(io.BytesIO(archive)) as z:
        for item in z.infolist():
            # Staged tests need the exact templates, styles, embedded assets and fixtures.
            if ref is None or item.filename.endswith(('.go', '.js', '.sql', '.json', '.py')):
                z.extract(item, tmp)
        yield Path(tmp)


@contextmanager
def in_tree(path):
    cwd = Path.cwd()
    try:
        os.chdir(path)
        yield
    finally:
        os.chdir(cwd)
