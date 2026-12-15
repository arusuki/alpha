"""Validate SQLite state writes against the application's explicit lifecycle contracts."""
from collections import Counter, defaultdict
import re


def validate(field, spec):
    transitions = spec['transitions']
    known = set(transitions)
    initial = set(spec['initial'])
    targets = {v for group in [*transitions.values(), *spec['writers'].values()] for v in group}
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
    for writer, protected in spec.get('preserve', {}).items():
        if writer not in spec['writers'] or set(protected) - known:
            raise ValueError(f'{field} 未知受保护状态或写入者 {writer}')
    for writer, dest, guards in spec.get('required', []):
        if not guards or dest not in spec['writers'][writer] or any(
                dest not in (initial if src == 'INSERT' else transitions[src]) for src in guards):
            raise ValueError(f'{field} 要求的转换与许可冲突 {writer} {guards} → {dest}')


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
    allowed = spec['writers'].get(writer)
    guard = {value_of(v.strip()) for v in event['guard'].split(',')}
    pairs, partial = resolve(event, field.rsplit('.', 1)[1], functions.get(writer, {}), producers, guard)
    event['targets'] = sorted({dest for _, dest in pairs})
    unknown = partial or not pairs or any(src is None for src, _ in pairs)
    transitions = spec['transitions']
    # Even when the destination is dynamic, a stale WHERE or CASE value
    # would let a recovery or cancellation silently miss its intended row.
    sources = (guard | {event.get('case_test')}) - {None, 'INSERT'}
    issues = {f'未声明前置状态 {src!r}' for src in sources - transitions.keys()}
    for src, dest in sorted(set(pairs), key=lambda item: (str(item[0]), item[1])):
        if dest not in transitions:
            issues.add(f'未声明目标 {dest!r}')
        elif allowed is not None and dest not in allowed:
            issues.add(f'此写入者不允许写入 {dest!r}')
        if src is None:
            continue
        if src != dest and src in spec.get('preserve', {}).get(writer, ()):
            issues.add(f'写入者必须保留 {src}')
        if src != 'INSERT' and src not in transitions:
            continue
        if dest not in (spec['initial'] if src == 'INSERT' else transitions[src]):
            issues.add(f'未允许转换 {src} → {dest}')
        else:
            if not unknown:
                covered.add((writer, src, dest))
        edge(f'state:{field}={src}', f'state:{field}={dest}', 'transition', loc)
    if allowed is None:
        emit('STATE_WRITER', subject, 1, [loc], '写入者未在字段契约中声明')
    if issues:
        reason = '，'.join(sorted(issues))
        emit('STATE_INVALID', subject+' / '+reason, 1, [loc], reason)
        event['check'] = 'invalid'
    elif allowed is None:
        event['check'] = 'undeclared'
    elif unknown:
        protected = set(spec.get('preserve', {}).get(writer, [])) - set(event.get('preserves', []))
        if protected and event['guard'] == '*':
            reason = '缺少对以下状态的保护条件 ' + ', '.join(sorted(protected))
        else:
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
    for field in sorted(states.keys() | schema.keys()):
        events = states.get(field, [])
        locs = [e['loc'] for e in events] or [schema[field]]
        spec = contracts.get(field)
        if spec is None:
            emit('STATE_WRITER', field, max(1, len(events)), locs, '状态字段未建模')
            for e in events:
                e['check'] = 'undeclared'
            summaries[field] = dict(writes=len(events), undeclared=len(events))
            continue
        covered = set()
        for e in events:
            check_event(field, e, functions, producers, spec, covered, edge, emit)
        missing = 0
        for writer, dest, guards in spec.get('required', []):
            absent = sorted(src for src in guards if (writer, src, dest) not in covered)
            if not absent:
                continue
            missing += len(absent)
            sites = [e['loc'] for e in events if e['writer'] == writer] or locs[:1]
            emit('STATE_MISSING', f'{field} / {writer} → {dest}', len(absent), sites,
                 f'缺少规定的写入或 SQL 守卫 {", ".join(absent)} → {dest}')
        counts = Counter(e['check'] for e in events)
        if not events and not missing:
            emit('STATE_UNKNOWN', field, 1, locs[:1], '状态字段没有可证明的写入点')
            counts['unproven'] += 1
        summaries[field] = dict(writes=len(events), missing=missing, **counts)
    return summaries
