"""Propagate HTTP argument positions through synchronous Go forwarders."""
from collections import defaultdict, deque


def analyze(functions, edge, lock_sites):
    callers = defaultdict(list)
    todo = deque()
    for name, fn in functions.items():
        for call in fn['Calls'] or []:
            if not call['Spawn']:
                callers[call['Target']].append((name, call))
        for site in fn.get('Dynamic') or []:
            if not site['Spawn'] and site.get('Arguments'):
                for target in sorted({t['Target'] for t in site['Targets'] or []}):
                    callers[target].append((name, site['Arguments']))
        for effect in fn.get('Network') or []:
            if effect.get('SSH'):
                file = fn['file']
                e = edge(name, 'exec:ssh', 'ssh', f"{file}:{effect['Line']}")
                for lock in effect['Locks'] or []:
                    lock_sites[name, lock['Text'], f"{file}:{lock['Line']}"].append(e)
                continue
            todo.append((name, effect, effect['Method'], effect['Path'],
                         effect['MethodArg'], effect['PathArg']))
    seen = set()
    emitted = set()
    while todo:
        name, site, method, path, m, p = todo.popleft()
        file = functions[name]['file']
        loc = f"{file}:{site['Line']}"
        # Include the call site, so two wrappers using different lock scopes
        # do not share a lock witness. Cycles have finitely many argument slots.
        key = name, loc, method, path, m, p
        if key in seen:
            continue
        seen.add(key)
        if (name, loc, method, path) not in emitted:
            emitted.add((name, loc, method, path))
            e = edge(name, method+' '+path, 'http', loc)
            if 'Target' not in site:
                for lock in site['Locks'] or []:
                    lock_sites[name, lock['Text'], f"{file}:{lock['Line']}"].append(e)
        if m < 0 and p < 0:
            continue
        for caller, call in callers[name]:
            values, params = call['Args'] or [], call['ArgParams'] or []
            def bind(i, value):
                if i < 0:
                    return value, -1
                return (values[i], params[i]) if i < len(params) else ('?', -1)
            verb, mi = bind(m, method)
            address, pi = bind(p, path)
            alternatives = call.get('Paths', {}).get(str(p))
            for candidate in alternatives or [address]:
                todo.append((caller, call, verb, candidate, mi, pi))
