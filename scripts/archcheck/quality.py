"""Decision and nesting budgets shared by Go ASTs and Acorn."""
from collections import defaultdict
import json
from pathlib import Path
import subprocess

import frontend
import relations


def scripts(paths, rules, edge, emit):
    if not paths:
        return []
    script = Path(__file__).with_name('frontend.js')
    reports = json.loads(subprocess.check_output(['node', script, *paths]))
    for r in reports:
        path = Path(r['file'])
        sites = [f'{path}:{i}' for i, line in enumerate(path.read_text().splitlines(), 1)
                 if len(line) > rules['long_js_line']]
        if sites:
            emit('LONG_JS', str(path), len(sites), sites, f'{len(sites)} 行超过 {rules["long_js_line"]} 字符')
        minimum = rules.get('packed_min_statements', 6)
        packed = [row for row in r['packedLines'] if row['count'] >= minimum]
        if packed:
            score = sum(row['count'] - (minimum - 1) for row in packed)
            emit('JS_PACKED', str(path), score, [f"{path}:{row['line']}" for row in packed],
                 f'{len(packed)} 行在同一语句块内写了至少 {minimum} 条语句。按操作分行。', lines=packed)
        hooks = defaultdict(list)
        for name, ui, method, line in r['hooks']:
            loc = f'{path}:{line}'
            edge(name, 'ui:'+ui, method, loc)
            hooks[name].append((ui, loc))
        for name, refs in hooks.items():
            modules = sorted({ui for ui, _ in refs})
            if len(modules) >= rules['ui_calls']:
                emit('UI', name, len(modules), [loc for _, loc in refs], ', '.join(modules))
    return reports


def analyze(records, files, rules, edge, emit):
    sources = [(r['File'], r['Quality'] or []) for r in records]
    reports = scripts([p for p in files if p.suffix == '.js'], rules, edge, emit)
    frontend.frontend(reports, edge, emit, rules)
    relations.client_models(records, reports, rules['shared_fields'], emit)
    frontend.state_groups(reports, rules['max_state_groups'], emit)
    sources.extend((r['file'], r['metrics']) for r in reports)
    result = {}
    for path, metrics in sources:
        for m in metrics:
            name = m['Name']
            if name in result:
                name += f"@{path}:{m['Line']}"
            loc = f"{path}:{m['Line']}"
            cc, depth = m['Complexity'], m['Depth']
            result[name] = dict(location=loc, end=m['End'], complexity=cc, depth=depth)
            if cc > rules['max_complexity']:
                emit('COMPLEXITY', name, cc, [loc], f"圈复杂度 {cc}，上限 {rules['max_complexity']}")
            if depth > rules['max_depth']:
                emit('NESTING', name, depth, [loc, f"{path}:{m['Deepest']}"],
                     f"控制流嵌套 {depth} 层，上限 {rules['max_depth']} 层")
    return result, reports
