"""Join HTTP evidence on the verb and the exact path, keeping tests separate."""
from collections import defaultdict
import re

import fixtures
import routes

VERBS = {'GET', 'HEAD', 'POST', 'PUT', 'PATCH', 'DELETE', 'OPTIONS', 'CONNECT', 'TRACE'}
PATH = re.compile(r'/api/[\w./~-]+')


def handlers(records):
    functions = {fn['Name']: (fn, r['File']) for r in records for fn in r['Functions'] or []}
    unqualified = []
    methods = set()
    for name, (fn, file) in functions.items():
        for site in fn.get('Endpoints', []):
            path = site['Path']
            if not PATH.fullmatch(path):
                continue
            loc = f"{file}:{site['Line']}"
            if not site['Method'] and (site['Registration'] or site['Reply']):
                unqualified.append((path, name, loc))
            if site['Method'] in VERBS:
                methods.add(path)
                yield path, site['Method'], name, loc, site['Fields'] if site['Reply'] else ()
            if site['Target'] not in functions:
                continue
            target, source = functions[site['Target']]
            # A dispatcher that makes its own path choices can also serve subpaths.
            branches = target.get('Endpoints', [])
            if any(x['Path'] for x in branches):
                continue
            for case in branches:
                method = site['Method'] or case['Method']
                if case['Path'] or method not in VERBS or case['Method'] not in ('', method):
                    continue
                methods.add(path)
                yield path, method, name, loc, ()
                yield path, method, site['Target'], f"{source}:{case['Line']}", case['Fields'] if case['Reply'] else ()
    for path, name, loc in unqualified:
        if path not in methods:
            yield path, '', name, loc, ()


def clients(reports, remote):
    for r in reports:
        for name, path, line, verbs in r['calls']:
            for verb in verbs:
                yield path, verb, name, f"{r['file']}:{line}"
    for e in remote:
        verb, _, path = e['to'].partition(' ')
        yield path.split('?')[0], verb, e['from'], e['loc']


def external(records, served, edge, emit):
    hints = {}
    for r in records:
        for hint in r.get('External', []):
            loc = f"{r['File']}:{hint['Line']}"
            key = hint['Text']
            if key not in served:
                emit('API_HINT', key, 1, [loc],
                     '未匹配到对应方法和完整路径。请核对 // archcheck:external METHOD /api/path 声明与实现。')
            elif not any(site.rsplit(':', 1)[0] == r['File'] for site in served[key]):
                emit('API_HINT', key, 1, [loc, *sorted(served[key])],
                     '外部声明应与该接口的注册、分发或委托位于同一文件。')
            elif key in hints:
                emit('API_HINT', key, 1, [hints[key], loc], '重复声明外部接口。')
            else:
                edge(r['File'], key, 'external', loc)
                hints[key] = loc
    return hints


def test_requests(records, tests, served, supported, edge, emit):
    exercised = defaultdict(set)
    roots = {x['Text'].split('/')[2] for r in records for fn in r['Functions'] or []
             for x in (fn.get('Actions') or []) + (fn.get('Routes') or [])
             if x['Text'].startswith('/api/')}
    roots.update(p['Text'].split('/')[2] for r in records for p in r.get('Patterns') or [])
    for test in tests:
        for req in test.get('TestRequests', []):
            key = req['Method']+' '+req['Path']
            loc = f"{test['File']}:{req['Line']}"
            if req['Status']//100 == 2:
                exercised[key].add(loc)
                edge(test['File'], key, 'example', loc)
                path = req['Path']
                if path in supported and path not in served and key not in served:
                    emit('API_TEST', key+' / '+test['File'], 1, [loc]+sorted(supported[path]),
                         f"测试期待 {req['Status']}，未在该路径识别到对应方法。", node=key)
            elif req['Status'] not in (401, 403):
                continue
            if req['Path'].split('/')[2] not in roots and req['Path'] not in supported:
                emit('API_TEST', key+' / '+test['File'], 1, [loc],
                     f"测试期待 {req['Status']}，生产路径中未识别到该一级资源。确认测试确实覆盖了目标接口。", node=key)
    return exercised


def analyze(records, reports, remote, tests, files, actions, edge, emit):
    served, used, supported = defaultdict(set), defaultdict(set), defaultdict(set)
    incomplete = set()
    shapes = defaultdict(set)
    for path, method, fn, loc, fields in handlers(records):
        key = method+' '+path if method else path
        if loc not in served[key]:
            edge(fn, key, 'serve', loc)
        served[key].add(loc)
        supported[path].add(loc)
        if fields is None:
            incomplete.add(key)
        elif fields:
            shapes[key].update(fields)
    declarations = dict(served)
    for path, evidence in actions.items():
        if evidence['routes'] and evidence['cases']:
            declarations[path] = evidence['cases'] + evidence['routes']
    hints = external(records, declarations, edge, emit)
    routes.check(actions, hints, emit)
    consumed_paths = set()
    for path, method, fn, loc in clients(reports, remote):
        if not path.startswith('/api/'):
            continue
        key = (method if method in VERBS or method == '*' else '?')+' '+path
        consumed_paths.add(path)
        used[key].add(loc)
        edge(fn, key, 'client', loc)
    for key in incomplete:
        shapes.pop(key, None)
    fixtures.analyze(files, served, shapes, edge, emit)
    exercised = test_requests(records, tests, served, supported, edge, emit)
    for key, locs in used.items():
        method, path = key.split(' ', 1)
        if path in supported and path not in served and method in VERBS and key not in served:
            emit('API_METHOD', key, len(locs), sorted(locs)+sorted(supported[path]),
                 '生产请求的方法未在该路径的分发中识别到。请核对方法和请求目标。')
    for key, locs in served.items():
        if key in hints or key in used or key in consumed_paths:
            continue
        path = key.split(' ')[-1]
        if '* '+path in used:
            for site in sorted(used['* '+path]):
                edge('* '+path, key, 'forward', site)
            continue
        detail = '未发现同方法同路径的生产请求。'
        if exercised.get(key):
            detail += '仅识别到期待成功的测试。'
        if '? '+path in used:
            detail += '存在方法未解析的动态请求，请核实。'
        emit('API_UNUSED', key, 1, sorted(locs)+sorted(exercised[key]), detail)
