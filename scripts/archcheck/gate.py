"""Compare working, staged and historical sources with the same checker."""
from contextlib import contextmanager
from difflib import SequenceMatcher
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import zipfile

ROOTS = ('cmd', 'internal', 'dist')
POLICIES = ('rules.json', 'imports.json', 'state_contracts.json')
POLICY_DIR = Path('scripts/archcheck')


def read_policy(path):
    def unique(pairs):
        obj = {}
        for name, value in pairs:
            if name in obj:
                raise ValueError(f'{path} 重复键 {name}')
            obj[name] = value
        return obj

    return json.loads(path.read_text(), object_pairs_hook=unique)


def changed_contracts(base, changes, rules):
    """A candidate policy is also applied to the base, so compare declarations separately."""
    def previous(name):
        path = base / POLICY_DIR / name
        return json.loads(path.read_text()) if path.is_file() else {}

    touched = set()
    if str(POLICY_DIR/'imports.json') in changes:
        old = previous('imports.json').get('surface', {})
        for src, targets in rules['imports']['surface'].items():
            for dst, symbols in targets.items():
                added = set(symbols) - set(old.get(src, {}).get(dst, []))
                touched.update((src, dst, sym) for sym in added)
    if str(POLICY_DIR/'state_contracts.json') in changes:
        old = previous('state_contracts.json')
        for field, spec in rules['state_contracts'].items():
            if old.get(field) != spec:
                touched.add((field,))
    return touched


def policy_changes(tree):
    paths = [POLICY_DIR/name for name in POLICIES]
    return [str(p) for p in paths if p.exists() and
            (not (tree/p).exists() or p.read_bytes() != (tree/p).read_bytes())]


def sources(tree=Path('.')):
    return sorted(p for root in ROOTS for p in (tree/root).rglob('*')
                  if p.is_file() and 'testdata' not in p.parts and p.suffix in ('.go', '.js', '.sql')
                  and not p.name.endswith(('_test.go', '.test.js')))


def test_sources(tree=Path('.')):
    go = (p for root in ROOTS for p in (tree/root).rglob('*_test.go'))
    return sorted(p for p in (*go, *(tree/'tests').rglob('*.py'))
                  if p.is_file() and 'testdata' not in p.parts)


def modified_lines(tree, paths):
    """Compare both sides so a pure deletion never implicates the next function."""
    old, new = {}, {}
    previous = {p.relative_to(tree) for p in sources(tree) + test_sources(tree)}
    for path in previous.union(paths):
        original = tree / path
        before = original.read_bytes() if original.is_file() else b''
        after = path.read_bytes() if path.is_file() else b''
        if before == after:
            continue
        diff = SequenceMatcher(None, before.splitlines(), after.splitlines(), autojunk=False)
        for tag, i, j, a, b in diff.get_opcodes():
            if tag in ('replace', 'delete'):
                old.setdefault(str(path), []).append((i+1, j))
            if tag in ('replace', 'insert'):
                new.setdefault(str(path), []).append((a+1, b))
    return old, new


def touched_location(finding, ranges, report):
    """Match evidence sites and named functions, including callback bodies."""
    def match(location, end=None):
        if ':' not in location:
            return location if ranges.get(location) else None
        file, lines = location.rsplit(':', 1)
        parts = lines.split('-')
        start, stop = int(parts[0]), end or int(parts[-1])
        for a, b in ranges.get(file, []):
            if start <= b and a <= stop:
                return f'{file}:{max(start, a)}'

    names = dict.fromkeys(finding['subject'].split(' / '))
    for loc in finding['locations']:
        if hit := match(loc):
            return hit
    for path in finding.get('paths', ()):
        for step in path:
            names[step['from']] = None
            if hit := match(step['loc']):
                return hit
            if step.get('handler') and (hit := match(step['handler'])):
                return hit
    for name in names:
        fn = report['functions'].get(name) or report['budgets'].get(name)
        if fn and (hit := match(fn['location'], fn['end'])):
            return hit


def mark_touched(report, before, base):
    changes = policy_changes(base)
    report['policy_changes'] = changes
    policy_edits = changed_contracts(base, changes, report['rules'])
    old, new = modified_lines(base, sources() + test_sources())
    deleted = {}
    for item in before['findings']:
        if hit := touched_location(item, old, before):
            deleted[item['rule'], item['subject']] = hit
    for item in report['findings']:
        key = item['rule'], item['subject']
        if tuple(item.get('contract', ())) in policy_edits:
            item['touched'] = item['locations'][0]
            item['must_repair'] = True
        elif hit := touched_location(item, new, report):
            item['touched'] = hit
        elif key in deleted:
            item['touched'] = deleted[key] + '（基线）'
    return new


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
