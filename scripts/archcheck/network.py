"""Bind HTTP arguments through synchronous forwarders, preserving branch evidence."""
from collections import defaultdict, deque


def callers_of(functions):
    callers = defaultdict(list)
    for name, fn in functions.items():
        for call in fn['Calls'] or ():
            if not call['Spawn']:
                callers[call['Target']].append((name, call))
        for site in fn.get('Dynamic') or ():
            if not site['Spawn'] and site.get('Arguments'):
                for target in sorted({t['Target'] for t in site['Targets'] or ()}):
                    callers[target].append((name, site['Arguments']))
    return callers


def guards(site):
    return tuple((g['Method'], g['Path']) for g in site.get('Guards') or ()) or (('', ''),)


def intersect(first, second):
    common = {(m or verb, p or url) for m, p in first for verb, url in second
              if (not m or not verb or m == verb) and (not p or not url or p == url)}
    return tuple(sorted(common))


def bind(call, index, value):
    if index < 0:
        return value, -1
    params = call['ArgParams'] or ()
    return (call['Args'][index], params[index]) if index < len(params) else ('?', -1)


def analyze(functions, edge):
    callers = callers_of(functions)
    todo = deque()
    for name, fn in functions.items():
        for effect in fn.get('Network') or ():
            if effect.get('SSH') or effect.get('Exec'):
                ssh = effect.get('SSH')
                program = 'ssh' if ssh else effect['Exec']
                edge(name, 'exec:'+program, 'ssh' if ssh else 'exec', effect)
            else:
                todo.append((name, effect, effect['Method'], effect['Path'],
                             effect['MethodArg'], effect['PathArg'], guards(effect)))
        for effect in fn.get('FSWrites') or ():
            edge(name, 'fs:'+effect['Text'], 'fs_write', effect)

    seen, emitted = set(), set()
    while todo:
        name, site, method, path, m, p, scope = todo.popleft()
        # Cycles have finitely many argument slots and guard intersections.
        key = name, site['Line'], site.get('Column'), method, path, scope
        if (key, m, p) in seen:
            continue
        seen.add((key, m, p))
        if key not in emitted:
            emitted.add(key)
            edge(name, method+' '+path, 'http', site, scope=scope, forwarded='Target' in site)
        if m < 0 and p < 0:
            continue
        for caller, call in callers[name]:
            verb, mi = bind(call, m, method)
            address, pi = bind(call, p, path)
            alternatives = call.get('Paths', {}).get(str(p))
            for candidate in alternatives or [address]:
                todo.append((caller, call, verb, candidate, mi, pi, intersect(scope, guards(call))))
