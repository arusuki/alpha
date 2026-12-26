"""Connect invocation sites to their bindings without executing registrations."""
from collections import defaultdict


def mixed_methods(sites, functions, calls, emit):
    direct, bound = defaultdict(list), defaultdict(list)
    for caller, edges in calls.items():
        for e in edges:
            target = e['to']
            recv = functions.get(target, {}).get('Receiver')
            if e['kind'] == 'call' and recv and functions[caller]['Receiver'] != recv:
                direct[target].append(e)
    for site in sites:
        if site['field'] and site['status'] == 'resolved' and not site['spawn']:
            target, = site['targets']
            if target in direct:
                bound[site['slot'], target].append(site)
    for (slot, target), uses in bound.items():
        locs = [e['loc'] for e in direct[target]] + [s['loc'] for s in uses]
        bindings = [loc for s in uses for loc in s['bindings'][target]]
        emit('CALLBACK_MIXED', slot+' / '+target, len(locs), locs+bindings,
             f'字段回调 {len(uses)} 处，接收者类型外直调 {len(direct[target])} 处。',
             node=target, slot=slot)


def analyze(records, functions, rules, edge, emit):
    result, registrations = [], set()
    review = defaultdict(list)
    for caller, fn in functions.items():
        for call in fn.get('Dynamic') or []:
            loc = f"{fn['file']}:{call['Line']}"
            slot = call['Slot']
            targets = defaultdict(list)
            gaps = set(call.get('Gaps') or [])
            partial = call['Unknown']
            for item in call['Targets'] or []:
                target, origin, binding = item['Target'], item['Origin'], item['Loc']
                if target not in functions:
                    partial = True
                    gaps.add('missing-body:'+target)
                    continue
                targets[target].append(binding)
                key = origin, target, binding
                if key not in registrations and '#' not in target:
                    edge(origin, target, 'register', binding)
                    registrations.add(key)
            status = 'resolved'
            if partial or not targets:
                status = 'unknown'
                if not targets:
                    gaps.add('empty-target-set')
            elif len(targets) > 1:
                status = 'ambiguous'
            site = dict(caller=caller, loc=loc, slot=slot, field=call.get('Field', False),
                        status=status, gaps=sorted(gaps),
                        targets=sorted(targets), bindings=dict(targets),
                        spawn=call['Spawn'], locks=call['Locks'] or [], guarded=call.get('Guarded', False))
            result.append(site)
            if status != 'resolved':
                review[slot, status].append(site)
            for target, bindings in targets.items():
                kind = 'candidate'
                if status == 'resolved':
                    kind = 'spawn' if call['Spawn'] else 'callback'
                e = edge(caller, target, kind, loc)
                e.update(slot=slot, bindings=bindings, asynchronous=call['Spawn'])
    for (slot, status), sites in sorted(review.items()):
        symbols = sorted({t for s in sites for t in s['targets']})
        locs = [s['loc'] for s in sites]
        locs.extend(loc for s in sites for group in s['bindings'].values() for loc in group)
        if status == 'unknown':
            reasons = sorted({gap for s in sites for gap in s['gaps']})
            emit('CALLBACK_UNKNOWN', slot, len(sites), locs,
                 f'{len(sites)} 处动态调用缺少完整的非空绑定集。' + ', '.join(reasons), symbols=symbols)
        else:
            emit('CALLBACK_AMBIGUOUS', slot, len(symbols), locs,
                 f'{len(sites)} 处动态调用存在 {len(symbols)} 个可能目标', symbols=symbols)
    return result
