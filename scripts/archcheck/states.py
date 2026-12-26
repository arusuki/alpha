"""Validate SQLite state writes against the application's explicit lifecycle contracts."""
from collections import Counter, defaultdict
import re


def validate(field, spec):
    transitions = spec['transitions']
    known = set(transitions)
    initial = set(spec['initial'])
    if set(spec) - {'initial', 'transitions', 'required'}:
        raise ValueError(f'{field} 状态契约只能声明初态、许可转换和必需转换')
    targets = {v for group in transitions.values() for v in group}
    if not initial or not (targets | initial) <= known:
        raise ValueError(f'{field} 状态定义不完整，检查初始值、写入目标和所有状态的后继列表')
    reachable = initial.copy()
    while True:
        more = {dest for src in reachable for dest in transitions[src]} - reachable
        if not more:
            break
        reachable.update(more)
    if known - reachable:
        raise ValueError(f'{field} 存在不可达状态 {sorted(known - reachable)}')
    for dest, guards in spec.get('required', {}).items():
        if not guards or any(dest not in (initial if src == 'INSERT' else transitions[src]) for src in guards):
            raise ValueError(f'{field} 要求的转换与许可冲突 {guards} → {dest}')


def value_of(raw):
    if raw.isdigit() or raw == 'INSERT':
        return raw
    if re.fullmatch(r"'(?:''|[^'])*'", raw):
        return raw[1:-1].replace("''", "'")
    return None


def parameter_values(event, fn, producers):
    param = event.get('param', '')
    if re.fullmatch(r'"[a-zA-Z0-9_-]*"|`[a-zA-Z0-9_-]*`', param):
        return {param[1:-1]}, False
    if param.isdigit():
        return {param}, False
    line = int(event['loc'].rsplit(':', 1)[1])
    bindings = [v for v in fn.get('StateValues') or [] if v['Line'] == line and v['Name'] == param]
    values = {value for v in bindings for value in v['Values'] or []}
    if not values:
        # The producer may be in a different callback. Field identity narrows
        # the candidates but does not prove that every instance reaches SQL.
        values = {value for v in bindings for value in producers.get(v.get('Field'), ())}
        return values, True
    return values, any(v['Unknown'] for v in bindings)


def resolve(event, column, fn, producers, guard):
    """Expand simple identity-preserving CASE arms without inventing an old state."""
    value = event['target']
    if value.startswith('?'):
        values, partial = parameter_values(event, fn, producers)
        return [(src, dest) for src in guard for dest in sorted(values)], partial
    if value == 'expression':
        key = re.escape(column)
        arm = rf"({key}|'(?:''|[^'])*'|\d+)"
        case = re.fullmatch(
            rf"case when {key} ==? ('[^']*'|\d+) then {arm} else {arm} end",
            event.get('expression', ''))
        if not case:
            return [], True
        test = value_of(case[1])
        event['case_test'] = test
        if case[2] == column:
            event['preserves'] = [test]
        pairs = []
        if case[2] != column and (None in guard or test in guard):
            pairs.append((test, value_of(case[2])))
        if case[3] != column:
            pairs.extend((src, value_of(case[3])) for src in guard if src != test)
        return pairs, False
    dest = value_of(value)
    return ([], True) if dest is None else ([(src, dest) for src in guard], False)


def check_event(field, event, functions, producers, spec, covered, edge, emit):
    writer, loc = event['writer'], event['loc']
    subject = f'{field} / {writer}'
    guard = {value_of(v.strip()) for v in event['guard'].split(',')}
    pairs, partial = resolve(event, field.rsplit('.', 1)[1], functions.get(writer, {}), producers, guard)
    event['targets'] = sorted({dest for _, dest in pairs})
    unknown = partial or not pairs or any(src is None for src, _ in pairs)
    transitions = spec.get('transitions')
    sources = (guard | {event.get('case_test')}) - {None, 'INSERT'}
    issues = set()
    if transitions is not None:
        issues.update(f'未声明前置状态 {src!r}' for src in sources - transitions.keys())
    for src, dest in sorted(set(pairs), key=lambda item: (str(item[0]), item[1])):
        if transitions is not None and dest not in transitions:
            issues.add(f'未声明目标 {dest!r}')
        if src is None:
            continue
        if transitions is not None:
            if src != 'INSERT' and src not in transitions:
                continue
            if dest not in (spec['initial'] if src == 'INSERT' else transitions[src]):
                issues.add(f'未允许转换 {src} → {dest}')
                continue
        if not unknown:
            covered[src, dest][writer].append(loc)
        edge(f'state:{field}={src}', f'state:{field}={dest}', 'transition', loc)
    if issues:
        reason = '，'.join(sorted(issues))
        emit('STATE_INVALID', subject+' / '+reason, 1, [loc], reason)
        event['check'] = 'invalid'
    elif unknown:
        reason = '绑定值或表达式未完全解析' if partial else '前置状态缺少可证明的 SQL 限制'
        emit('STATE_UNKNOWN', subject+' / '+reason, 1, [loc], reason)
        event['check'] = 'unproven'
    else:
        event['check'] = 'checked'


def analyze(states, functions, rules, edge, emit, tables=()):
    contracts = rules.get('state_contracts', {})
    for field, spec in contracts.items():
        validate(field, spec)
    summaries = {}
    producers = defaultdict(set)
    for fn in functions.values():
        for v in fn.get('StateValues') or []:
            if v.get('Producer'):
                producers[v['Field']].update(v['Values'])
    schema = {}
    for table in tables:
        for declaration in table['fields']:
            column = declaration.split()[0]
            field = table['name']+'.'+column
            if field in contracts or re.search(rules['state_fields'], column):
                schema[field] = table['loc']
    for field in sorted(contracts.keys() - schema.keys()):
        emit('STATE_CONTRACT_STALE', field, 1, ['scripts/archcheck/state_contracts.json'],
             '当前数据库结构中没有对应的状态字段。', contract=(field,))
    for field in sorted(states.keys() | schema.keys()):
        events = states.get(field, [])
        locs = [e['loc'] for e in events] or [schema[field]]
        spec = contracts.get(field, {})
        covered = defaultdict(lambda: defaultdict(list))
        for e in events:
            check_event(field, e, functions, producers, spec, covered, edge, emit)
        for (src, dest), writers in sorted(covered.items()):
            if len(writers) > 1:
                emit('STATE_WRITER', f'{field} / {src} → {dest}', len(writers),
                     [loc for sites in writers.values() for loc in sites],
                     '同一状态转换存在多个写入者。检查事务与前态条件，合并相同操作。'+', '.join(sorted(writers)))
        missing = 0
        for dest, guards in spec.get('required', {}).items():
            absent = sorted(src for src in guards if (src, dest) not in covered)
            if not absent:
                continue
            missing += len(absent)
            emit('STATE_MISSING', f'{field} / → {dest}', len(absent), locs[:1],
                 f'缺少规定的写入或 SQL 守卫 {", ".join(absent)} → {dest}')
        counts = Counter(e['check'] for e in events)
        if not events and not missing:
            emit('STATE_UNKNOWN', field, 1, locs[:1], '状态字段没有可证明的写入点')
            counts['unproven'] += 1
        summaries[field] = dict(writes=len(events), missing=missing, modeled=bool(spec), **counts)
    return summaries
