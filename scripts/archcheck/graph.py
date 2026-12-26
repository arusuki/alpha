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


def paths_to(start, calls, effects, allowed=None):
    queue = deque([(start, [])])
    seen = {start}
    while queue:
        current, chain = queue.popleft()
        for e in effects.get(current, []):
            if allowed is None or allowed(e):
                yield chain + [e]
        for e in calls.get(current, []):
            if e['to'] not in seen and (allowed is None or allowed(e)):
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


IO = {'http', 'ssh', 'exec'}
MUTATING = {'POST', 'PUT', 'PATCH', 'DELETE'}


class Graph:
    def __init__(self):
        self.functions = {}
        self.receivers = defaultdict(set)
        self.edges = []
        self.findings = []
        self.calls = defaultdict(list)
        self.blocking = defaultdict(list)
        self.io = defaultdict(list)
        self.writes = defaultdict(list)
        self.locks = defaultdict(list)
        self.background = set()

    def edge(self, src, dst, kind, loc):
        e = {'from': src, 'to': dst, 'kind': kind, 'loc': loc}
        self.edges.append(e)
        if kind in IO:
            self.io[src].append(e)
        if kind in ('write', 'fs_write') or kind == 'http' and dst.partition(' ')[0] in MUTATING:
            self.writes[src].append(e)
        return e

    def emit(self, rule, subject, score, locs, detail, **extra):
        self.findings.append(dict(rule=rule, subject=subject, score=score,
                                  locations=list(dict.fromkeys(locs)), detail=detail, **extra))

    def annotate(self, e, site, scope=None, forwarded=False):
        name, kind = e['from'], e['kind']
        e['column'] = site.get('Column', 0)
        e['guards'] = network.guards(site) if scope is None else scope
        if site.get('Cases'):
            e['cases'] = site['Cases']
        if kind == 'spawn':
            self.background.add(e['to'])
        if kind == 'spawn' or e.get('asynchronous') or forwarded:
            return
        if kind in ('call', 'callback', 'candidate'):
            self.calls[name].append(e)
            self.blocking[name].append(e)
        elif kind == 'wait':
            self.blocking[name].append(e)
        if kind in IO or kind in ('call', 'callback', 'candidate', 'wait'):
            for lock in site.get('Locks') or ():
                loc = f"{self.functions[name]['file']}:{lock['Line']}"
                self.locks[name, lock['Text'], loc].append(e)

    def effect(self, name, dst, kind, site, **options):
        loc = f"{self.functions[name]['file']}:{site['Line']}"
        e = self.edge(name, dst, kind, loc)
        self.annotate(e, site, **options)
        return e


def index_facts(records):
    graph = Graph()
    for rec in records:
        file = rec['File']
        for fn in rec['Functions'] or ():
            name = fn['Name']
            if name in graph.functions:
                name += f"@{file}:{fn['Line']}"
            fn['file'] = file
            fn['loc'] = f"{file}:{fn['Line']}"
            graph.functions[name] = fn
            if fn['Receiver']:
                graph.receivers[fn['Receiver']].add(name)
                graph.edge(fn['Receiver'], name, 'method', fn['loc'])
            for key, kind in [('Bindings', 'bind'), ('Routes', 'route')]:
                for site in fn[key] or ():
                    graph.edge(name, site['Text'], kind, f"{file}:{site['Line']}")
    return graph


def build_call_graph(g, records, rules):
    dynamic = defaultdict(deque)
    for name, fn in g.functions.items():
        for call in fn['Calls'] or ():
            g.effect(name, call['Target'], 'spawn' if call['Spawn'] else 'call', call)
        for wait in fn.get('Waits') or ():
            e = g.effect(name, wait['Target'], 'wait', wait)
            e['handler'] = wait['Handler']
            if wait.get('Queue'):
                e['queue'] = wait['Queue']
        for site in fn.get('Dynamic') or ():
            loc = f"{fn['file']}:{site['Line']}"
            for target in {t['Target'] for t in site['Targets'] or ()}:
                dynamic[name, loc, site['Slot'], target].append(site)
    network.analyze(g.functions, g.effect)
    start = len(g.edges)
    sites = callbacks.analyze(records, g.functions, rules, g.edge, g.emit)
    for e in g.edges[start:]:
        if 'slot' in e:
            key = e['from'], e['loc'], e['slot'], e['to']
            g.annotate(e, dynamic[key].popleft())
    callbacks.mixed_methods(sites, g.functions, g.calls, g.emit)
    return sites


def migration_files(g):
    scripts = defaultdict(list)
    for name, fn in g.functions.items():
        for item in fn.get('EmbeddedFiles') or ():
            scripts[name].append(g.edge(name, item['Text'], 'schema', f"{fn['file']}:{item['Line']}"))
    return {path[-1]['to'] for name, fn in g.functions.items() if fn.get('Migration')
            for path in paths_to(name, g.calls, scripts)}


def check_routes(g, records, reports, tests, fixtures):
    requests = [e for e in g.edges if e['kind'] == 'http']
    actions = routes.analyze(records, reports, g.edge, requests)
    endpoints.analyze(records, reports, requests, tests, fixtures, actions, g.edge, g.emit)


def literal_budgets(g, rules):
    literals = defaultdict(list)
    for e in g.edges:
        if e['kind'] == 'route':
            literals[e['to']].append(e)
    for url, uses in literals.items():
        symbols = sorted({e['from'] for e in uses})
        if len(symbols) >= rules['route_mentions']:
            g.emit('ROUTE', url, len(symbols), [e['loc'] for e in uses],
                   f'{len(symbols)} 个函数引用同一 API 字面量', symbols=symbols)


def check_locks(g):
    for (name, lock, loc), locked in g.locks.items():
        witnesses = []
        count = 0
        for e in locked:
            if e['kind'] in IO:
                witnesses.append([e])
                count += 1
                continue
            targets = {}
            for chain in paths_to(e['to'], g.blocking, g.io):
                targets.setdefault(chain[-1]['to'], chain)
            if targets:
                count += 1
                witnesses.extend([e] + chain for chain in targets.values())
        if witnesses:
            g.edge(name, lock, 'lock', loc)
            locs = [loc]+[step['loc'] for path in witnesses for step in path]
            g.emit('LOCK_IO', name+' / '+lock, count, locs,
                   f'{count} 个持锁调用点可达远程请求或外部命令', paths=witnesses)


def function_budgets(g, rules):
    for name, fn in g.functions.items():
        loc = fn['loc']
        targets = sorted({e['to'] for e in g.calls[name]})
        if len(targets) >= rules['fanout']:
            g.emit('FANOUT', name, len(targets), [loc], f'{len(targets)} 个不同的项目内直接被调函数', symbols=targets)
        if len(fn['Assertions'] or []) >= rules['assertions']:
            g.emit('ASSERT', name, len(fn['Assertions']), [f"{fn['file']}:{a['Line']}" for a in fn['Assertions']],
                   f"单值类型断言达到 {rules['assertions']} 处或以上")
        if fn['Zeros']:
            g.emit('ZERO', name, len(fn['Zeros']), [f"{fn['file']}:{z['Line']}" for z in fn['Zeros']],
                   '禁止用 0, nil, nil 同时编码路由与响应状态')


def report_writes(g, rule, subject, roots, paths):
    chains = {}
    for path in paths:
        target = path[-1]['to']
        if target not in chains or len(path) < len(chains[target]):
            chains[target] = path
    if chains:
        locs = roots + [p['loc'] for path in chains.values() for p in path]
        g.emit(rule, subject, len(chains), locs, f'{len(chains)} 个不同的写入目标', paths=list(chains.values()))


def named_reads(g, rules):
    for name, fn in g.functions.items():
        leaf = name.split('.')[-1]
        if leaf.endswith('#ModifyResponse'):
            rule = 'RESPONSE_WRITE'
        elif re.match(rules['read_names'], leaf):
            rule = 'READ_WRITE'
        else:
            continue
        report_writes(g, rule, name, [fn['loc']], paths_to(name, g.blocking, g.writes))


def executed_writes(g):
    """Only SQL executions carry request conditions. Keep declaration edges for legacy rules."""
    result = defaultdict(list)
    for name, effects in g.writes.items():
        for effect in effects:
            if effect['kind'] != 'write':
                result[name].append(effect)
                continue
            for point in effect.get('executions', ()):
                loc = f"{g.functions[name]['file']}:{point['Line']}"
                result[name].append(dict(effect, loc=loc, column=point['Column'], guards=network.guards(point)))
    return result


def read_guards(e):
    # After branches reconverge the extractor can list every verb. That is
    # path evidence only, and cannot turn a dispatcher into a GET root.
    by_path = defaultdict(set)
    for method, path in e['guards']:
        by_path[path].add(method)
    for path, methods in by_path.items():
        if '' in methods or endpoints.VERBS <= methods:
            continue
        for method in sorted(methods & {'GET', 'HEAD'}):
            yield method, path


def read_roots(g, writes):
    roots = defaultdict(list)
    for name, fn in g.functions.items():
        for e in g.blocking[name] + writes[name]:
            for method, path in read_guards(e):
                if path.startswith('/api/'):
                    roots[method, path].append([e])
        for site in fn.get('Endpoints') or ():
            path, target = site['Path'], site['Target']
            if not path.startswith('/api/') or target not in g.functions:
                continue
            loc = f"{fn['file']}:{site['Line']}"
            delegation = {'kind': 'serve', 'to': target, 'loc': loc, 'from': name}
            if site['Method'] in ('GET', 'HEAD'):
                roots[site['Method'], path].append([delegation])
            elif not site['Method']:
                # A path-only dispatcher may delegate the method switch. Start
                # in its read arm, not after read and mutation arms rejoin.
                for e in g.blocking[target] + writes[target]:
                    if any(m not in ('GET', 'HEAD') for m, _ in e['guards']):
                        continue
                    for method, child_path in read_guards(e):
                        if not child_path:
                            roots[method, path].append([delegation, e])
    return roots


def read_paths(g, writes, starts, method, path):
    def compatible(e):
        return any((not m or m == method) and (not p or p == path) for m, p in e['guards'])

    for prefix in starts:
        e = prefix[-1]
        if e['kind'] in ('write', 'http', 'fs_write'):
            yield prefix
        else:
            for chain in paths_to(e['to'], g.blocking, writes, compatible):
                yield prefix + chain


def request_reads(g):
    writes = executed_writes(g)
    for (method, path), starts in read_roots(g, writes).items():
        report_writes(g, 'READ_WRITE', method+' '+path, [], read_paths(g, writes, starts, method, path))


def mixed_queues(g):
    waits, sends = defaultdict(list), defaultdict(list)
    for name, fn in g.functions.items():
        waits[name] = [e for e in g.blocking[name] if e.get('queue')]
        for send in fn.get('AsyncSends') or ():
            loc = f"{fn['file']}:{send['Line']}"
            e = g.edge(name, send['Queue'], 'enqueue', loc)
            e.update(field=send['Field'], value=send['Value'])
            sends[name].append(e)

    synchronous = defaultdict(list)
    if not any(waits.values()) or not sends:
        return
    for name, fn in g.functions.items():
        if fn['HTTP']:
            for path in paths_to(name, g.calls, waits):
                synchronous[path[-1]['queue']].append(path)
    found = {}
    for worker in sorted(g.background):
        if worker not in g.functions or g.functions[worker]['HTTP']:
            continue
        for path in paths_to(worker, g.calls, sends):
            send = path[-1]
            case = {'Field': send['field'], 'Value': send['value']}
            for http in synchronous[send['to']]:
                handler = http[-1]['to']
                def matches(e):
                    return e['from'] != handler or case in e.get('cases', ())

                slow = next(paths_to(handler, g.calls, g.io, matches), None)
                if not slow:
                    continue
                key = send['to'], send['field'], send['value']
                pair = [http, path+slow]
                if key not in found or sum(map(len, pair)) < sum(map(len, found[key])):
                    found[key] = pair
    for (queue, field, value), pair in sorted(found.items()):
        locs = [e['loc'] for path in pair for e in path] + [pair[0][-1]['handler']]
        g.emit('QUEUE_MIXED', f'{queue} / {field}={value}', 1, locs,
               '同步请求与可达远程请求或外部命令的后台任务共用队列，可能延长请求等待。', paths=pair)


def run_rules(g, records, files, rules, tests, fixtures):
    packages = imports.analyze(records, rules['imports'], g.edge, g.emit) if 'imports' in rules else {}
    tables, states = database.analyze(records, files, g.functions, rules, g.edge, g.emit)
    relations.data_access(g.edges, tables, migration_files(g), g.emit)
    machines = lifecycle.analyze(states, g.functions, rules, g.edge, g.emit, tables)
    recovery.analyze(g.functions, g.edges, states, g.emit)
    state_entries(g.functions, g.background, states, g.calls, g.blocking, g.emit)
    mixed_queues(g)
    relations.test_only(tests, g.functions, packages, g.emit)
    budgets, reports = quality.analyze(records, files, rules, g.edge, g.emit)
    check_routes(g, records, reports, tests, fixtures)
    literal_budgets(g, rules)
    relations.hubs(records, g.functions, g.receivers, rules, g.edge, g.emit)
    check_locks(g)
    function_budgets(g, rules)
    named_reads(g, rules)
    request_reads(g)
    return dict(tables=tables, states=states, machines=machines, packages=packages, budgets=budgets)


def analyze(records, files, rules, tests=(), fixtures=()):
    g = index_facts(records)
    sites = build_call_graph(g, records, rules)
    report = run_rules(g, records, files, rules, tests, fixtures)
    metrics = {name: dict(location=f['loc'], end=f['End'], decisions=f['Decisions'],
                          unresolved=f['Unresolved'], receiver=f['Receiver'], http=f['HTTP'],
                          background=name in g.background)
               for name, f in g.functions.items()}
    return dict(report, functions=metrics, edges=g.edges, callbacks=sites,
                findings=sorted(g.findings, key=lambda x: (x['rule'], -x['score'], x['subject'])))
