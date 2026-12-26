"""Rules operate on evidence edges. Each path is a witness, not a runtime trace."""
from collections import defaultdict, deque
import re

import callbacks
import database
import endpoints
import imports
import network
import quality
import recovery
import relations
import routes
import states as lifecycle


def paths_to(start, calls, effects):
    queue = deque([(start, [])])
    seen = {start}
    while queue:
        current, chain = queue.popleft()
        for e in effects.get(current, []):
            yield chain + [e]
        for e in calls.get(current, []):
            if e['to'] not in seen:
                seen.add(e['to'])
                queue.append((e['to'], chain+[e]))


def state_entries(functions, background, states, calls, blocking, emit):
    sites = defaultdict(list)
    for field, events in states.items():
        for event in events:
            writer = event['writer']
            sites[writer].append({'kind': 'state', 'loc': event['loc'], 'from': writer, 'to': field})

    def shortest(roots, graph):
        found = {}
        for root in roots:
            for path in paths_to(root, graph, sites):
                key = path[-1]['from'], path[-1]['to']
                if key not in found or len(path) < len(found[key]):
                    found[key] = path
        return found

    http = [name for name, fn in functions.items() if fn['HTTP']]
    workers = [name for name in functions if name in background and name not in http]
    direct = shortest(http, calls)
    tasks = shortest(workers, calls)
    # A worker completing the very job that HTTP is waiting for is not
    # an independent trigger. Keep all direct witnesses, then check queues.
    by_relay = {}
    for key, path in shortest(http, blocking).items():
        if key in direct or key not in tasks:
            continue
        relays = frozenset((e['handler'], e['to']) for e in path if e['kind'] == 'wait')
        if relays not in by_relay:
            independent = {n: [e for e in edges if (e['loc'], e['to']) not in relays]
                           for n, edges in calls.items()}
            by_relay[relays] = shortest(workers, independent)
        other = by_relay[relays].get(key)
        if other:
            direct[key], tasks[key] = path, other
    for (writer, field), path in direct.items():
        if other := tasks.get((writer, field)):
            detail = 'HTTP 处理函数和后台协程均可达此写入点'
            locs = [e['loc'] for chain in (path, other) for e in chain]
            # A job type can carry several commands. Don't attribute every
            # branch of its handler to the first HTTP submitter we visited.
            for i, e in enumerate(path):
                if e['kind'] == 'wait':
                    path = path[i:]
                    detail += '。HTTP 经任务提交入口等待结果，未区分任务参数'
                    break
            locs.extend(e['handler'] for e in path if e['kind'] == 'wait')
            emit('ENTRY', writer+' / '+field, 2, locs, detail, paths=[path, other])


def analyze(records, files, rules, tests=(), fixtures=()):
    edges, findings, functions = [], [], {}
    receivers = defaultdict(list)
    calls, remote, writes = defaultdict(list), defaultdict(list), defaultdict(list)

    def edge(src, dst, kind, loc):
        e = {'from': src, 'to': dst, 'kind': kind, 'loc': loc}
        edges.append(e)
        if kind in ('call', 'callback'):
            calls[src].append(e)
        if kind in ('http', 'ssh'):
            remote[src].append(e)
        if kind == 'write' or (kind == 'http' and dst.split(' ')[0] in ('POST', 'PUT', 'PATCH', 'DELETE')):
            writes[src].append(e)
        return e

    def emit(rule, subject, score, locs, detail, **extra):
        findings.append(dict(rule=rule, subject=subject, score=score, locations=list(dict.fromkeys(locs)),
                             detail=detail, **extra))

    packages = imports.analyze(records, rules['imports'], edge, emit) if 'imports' in rules else {}
    lock_sites = defaultdict(list)
    for rec in records:
        file = rec['File']
        for fn in rec['Functions'] or []:
            name = fn['Name']
            if name in functions:
                name += '@'+file+':'+str(fn['Line'])
            functions[name] = fn
            fn['file'] = file
            fn['loc'] = f"{file}:{fn['Line']}"
            if fn['Receiver']:
                receivers[fn['Receiver']].append(name)
                edge(fn['Receiver'], name, 'method', fn['loc'])
            for key, kind in [('Bindings', 'bind'), ('Routes', 'route')]:
                for site in fn[key] or []:
                    edge(name, site['Text'], kind, f"{file}:{site['Line']}")
            for call in fn['Calls'] or []:
                target = call['Target']
                loc = f"{file}:{call['Line']}"
                if call['Spawn']:
                    edge(name, target, 'spawn', loc)
                    continue
                e = edge(name, target, 'call', loc)
                for lock in call['Locks'] or []:
                    lock_sites[name, lock['Text'], f"{file}:{lock['Line']}"].append(e)
    network.analyze(functions, edge, lock_sites)
    sites = callbacks.analyze(records, functions, rules, edge, emit)
    callbacks.mixed_methods(sites, functions, calls, emit)
    for e in edges:
        if e['kind'] == 'candidate' and not e.get('asynchronous'):
            calls[e['from']].append(e)
    for site in sites:
        if site['targets'] and not site['spawn']:
            for lock in site['locks']:
                name = site['caller']
                key = name, lock['Text'], f"{functions[name]['file']}:{lock['Line']}"
                lock_sites[key].extend(e for e in calls[name]
                                       if e.get('slot') == site['slot'] and e['loc'] == site['loc'])
    tables, states = database.analyze(records, files, functions, rules, edge, emit)
    relations.data_access(edges, emit)
    machines = lifecycle.analyze(states, functions, rules, edge, emit, tables)
    recovery.analyze(functions, edges, states, emit)
    background = {e['to'] for e in edges if e['kind'] == 'spawn'}
    blocking = {name: list(targets) for name, targets in calls.items()}
    for name, fn in functions.items():
        for wait in fn.get('Waits', []):
            e = edge(name, wait['Target'], 'wait', f"{fn['file']}:{wait['Line']}")
            e['handler'] = wait['Handler']
            blocking.setdefault(name, []).append(e)
            for lock in wait['Locks'] or []:
                lock_sites[name, lock['Text'], f"{fn['file']}:{lock['Line']}"].append(e)
    state_entries(functions, background, states, calls, blocking, emit)
    relations.test_only(tests, functions, packages, emit)
    budgets, reports = quality.analyze(records, files, rules, edge, emit)
    requests = [e for e in edges if e['kind']=='http']
    actions = routes.analyze(records, reports, edge, emit, requests)
    endpoints.analyze(records, reports, requests, tests, fixtures, actions, edge, emit)
    literals = defaultdict(list)
    for e in edges:
        if e['kind'] == 'route':
            literals[e['to']].append(e)
    for url, uses in literals.items():
        symbols = sorted({e['from'] for e in uses})
        if len(symbols) >= rules['route_mentions']:
            emit('ROUTE', url, len(symbols), [e['loc'] for e in uses],
                 f'{len(symbols)} 个函数引用同一 API 字面量', symbols=symbols)
    groups = relations.receiver_fields(functions, receivers, edge)
    for recv, methods in receivers.items():
        fields = groups[recv]
        methods = sorted(set(methods).union(*fields.values()))
        paths = sorted({functions[n]['file'] for n in methods})
        if len(methods) >= rules['hub_methods'] and len(paths) >= rules['hub_files']:
            emit('HUB', recv, len(methods), [functions[n]['loc'] for n in methods],
                 f'{len(methods)} 个方法及直接访问字段的函数分布在 {len(paths)} 个文件。'
                 '优先检查 '+', '.join(sorted(fields, key=lambda k:(-len(fields[k]), k))[:4]),
                 symbols=methods, field_users={k:sorted(v) for k,v in fields.items()})
    for (name, lock, loc), locked in lock_sites.items():
        witnesses = []
        for e in locked:
            chain = next(paths_to(e['to'], blocking, remote), [])
            if e['kind'] in ('http', 'ssh') or chain:
                witnesses.append([e] + chain)
        if witnesses:
            edge(name, lock, 'lock', loc)
            emit('LOCK_IO', name+' / '+lock, len(witnesses), [loc]+[p[0]['loc'] for p in witnesses],
                 f'{len(witnesses)} 个持锁调用点可达远程请求', paths=witnesses)
    for name, fn in functions.items():
        loc = fn['loc']
        targets = sorted({e['to'] for e in calls[name]})
        if len(targets) >= rules['fanout']:
            emit('FANOUT', name, len(targets), [loc], f'{len(targets)} 个不同的项目内直接被调函数', symbols=targets)
        if len(fn['Assertions'] or []) >= rules['assertions']:
            emit('ASSERT', name, len(fn['Assertions']), [f"{fn['file']}:{a['Line']}" for a in fn['Assertions']],
                 f"单值类型断言达到 {rules['assertions']} 处或以上")
        if fn['Zeros']:
            emit('ZERO', name, len(fn['Zeros']), [f"{fn['file']}:{z['Line']}" for z in fn['Zeros']],
                 '禁止用 0, nil, nil 同时编码路由与响应状态')
        leaf = name.split('.')[-1]
        if leaf.endswith('#ModifyResponse'):
            rule = 'RESPONSE_WRITE'
        elif re.match(rules['read_names'], leaf):
            rule = 'READ_WRITE'
        else:
            continue
        chains = {}
        for chain in paths_to(name, blocking, writes):
            chains.setdefault(chain[-1]['to'], chain)
        if chains:
            emit(rule, name, len(chains), [loc]+[p['loc'] for path in chains.values() for p in path],
                 f'{len(chains)} 个不同的写入目标', paths=list(chains.values()))
    metrics = {name: dict(location=f['loc'], end=f['End'], decisions=f['Decisions'],
                          unresolved=f['Unresolved'], receiver=f['Receiver'], http=f['HTTP'], background=name in background)
               for name, f in functions.items()}
    return dict(functions=metrics, edges=edges, tables=tables, states=states, machines=machines,
                callbacks=sites, packages=packages, budgets=budgets,
                findings=sorted(findings, key=lambda x: (x['rule'], -x['score'], x['subject'])))
