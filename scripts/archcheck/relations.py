"""Project-wide evidence. No application paths, identifiers or policy allowlists."""
from collections import defaultdict

import database


def data_access(edges, tables, migrations, emit):
    """Infer the mutation package. Count external readers by package pair."""
    writes, reads = defaultdict(lambda: defaultdict(list)), defaultdict(lambda: defaultdict(list))
    for e in edges:
        if e['kind'] not in ('read', 'write') or e['from'].startswith('trigger:'):
            continue
        package = e['from'].split('.')[0]
        (writes if e['kind'] == 'write' else reads)[e['to']][package].append(e)
    database.schema_owners(tables, reads, writes, migrations, emit)
    for table, packages in reads.items():
        if len(writes[table]) != 1:
            continue  # shared writes are handled by SHARED
        owner, sites = next(iter(writes[table].items()))
        for package, uses in packages.items():
            if package == owner:
                continue
            columns = sorted({c for e in uses for c in e.get('columns', [])})
            emit('DB_BOUNDARY', f'{table} / {package} → {owner}', len(uses),
                 [e['loc'] for e in uses], f'{package} 直接读 {owner} 写入的表。列 '+', '.join(columns)+
                 '。优先复用已有查询入口，依赖方向不允许时由组装层注入只读接口。',
                 writers=sorted({e['from'] for e in sites}), symbols=sorted({e['from'] for e in uses}))


def receiver_fields(functions, receivers, edge):
    """Include same-package helpers with direct state access in the hub budget."""
    groups = defaultdict(lambda: defaultdict(set))
    for name, fn in functions.items():
        for item in fn.get('Fields') or []:
            owner, field = item['Text'].rsplit('.', 1)
            base = name.split('#')[0]
            if owner not in receivers or base not in functions or owner.split('.')[0] != base.split('.')[0]:
                continue
            groups[owner][field].add(base)
            edge(name, 'field:'+item['Text'], 'access', f"{fn['file']}:{item['Line']}")
    return groups


def affiliations(records, methods):
    owners = defaultdict(set)
    for record in records:
        for item in record.get('Embedded') or ():
            if len(methods.get(item['Inner'], ())) >= 2:
                owners[item['Inner']].add(item['Outer'])
        for item in record.get('ShellOf') or ():
            owners[item['Shell']].add(item['Owner'])
    children = defaultdict(set)
    for child, candidates in owners.items():
        if len(candidates) == 1:
            children[next(iter(candidates))].add(child)
    return children


def family(root, children):
    pending = [root]
    seen = set()
    while pending:
        current = pending.pop()
        if current not in seen:
            seen.add(current)
            pending.extend(children.get(current, ()))
    return seen


def hubs(records, functions, methods, rules, edge, emit):
    children = affiliations(records, methods)
    direct = defaultdict(set)
    for name, fn in functions.items():
        base = name.split('#', 1)[0]
        for owner in fn.get('ParamOwners') or ():
            direct[owner].add(base)
        for call in fn.get('MethodCalls') or ():
            direct[call['Owner']].add(base)
    receivers = methods.keys() | children.keys() | direct.keys()
    fields = receiver_fields(functions, receivers, edge)
    for owner in sorted(receivers):
        budget = set()
        users = defaultdict(set)
        for recv in sorted(family(owner, children)):
            budget.update(methods.get(recv, ()))
            budget.update(direct.get(recv, ()))
            for field, names in fields[recv].items():
                label = field if recv == owner else recv+'.'+field
                users[label].update(names)
        members = sorted(budget.union(*users.values()))
        files = {functions[n]['file'] for n in members}
        spread = ((owner in methods or owner in children)
                  and len(members) >= rules['hub_methods'] and len(files) >= rules['hub_files'])
        if spread or len(budget) >= rules['hub_max_methods']:
            detail = f'{len(budget)} 个方法及参数操作，含直接字段访问共 {len(members)} 个函数，分布在 {len(files)} 个文件。'
            if users:
                detail += '优先检查 '+', '.join(sorted(users, key=lambda k: (-len(users[k]), k))[:4])
            emit('HUB', owner, len(members), [functions[n]['loc'] for n in members], detail,
                 symbols=members, field_users={k: sorted(v) for k, v in users.items()})


def client_models(records, reports, minimum, emit):
    """Cross-language overlap is evidence of a second computation, not equivalence."""
    shapes = defaultdict(list)
    for r in records:
        for st in r['Types'] or []:
            fields = frozenset(f.split(' ',1)[0] for f in st['Fields'])
            if len(fields)>=minimum:
                shapes[fields].append(f"{r['File']}:{st['Line']}")
        for fn in r['Functions'] or []:
            for obj in fn.get('Objects') or []:
                if len(obj['Fields'])>=minimum:
                    shapes[frozenset(obj['Fields'])].append(f"{r['File']}:{obj['Line']}")
    for r in reports:
        accumulated = defaultdict(set)
        for fn, field, _ in r['arithmetic']:
            accumulated[fn].add(field)
        for fn, fields, line, calculated in r['objects']:
            computed = accumulated[fn].union(calculated)
            if len(computed)<2:
                continue
            matches = []
            for shape, sites in shapes.items():
                common = shape.intersection(fields)
                if len(common)>=minimum and len(computed & common)>=2:
                    matches.append((common, sites))
            if matches:
                # Multiple server projections may describe the same UI computation.
                names = sorted(set().union(*(m[0] for m in matches)))
                sites = sorted({site for _, group in matches for site in group})
                emit('CLIENT_MODEL', fn, len(names), [f"{r['file']}:{line}", *sites],
                     '前端计算与 Go 对象同名的字段 '+', '.join(sorted(computed.intersection(names)))+
                     '。核对计算口径，合并重复计算，展示换算应与业务模型分离。', fields=names)


def test_only(tests, functions, packages, emit):
    uses = defaultdict(list)
    for test in tests:
        for item in test.get('TestRefs', []):
            uses[item['Text']].append(f"{test['File']}:{item['Line']}")
    for name, sites in uses.items():
        fn = functions.get(name)
        if not fn or not fn['file'].startswith('internal/'):
            continue
        if packages.get(fn['file'].rsplit('/', 1)[0], {}).get('role') == 'testing':
            continue
        if fn['HTTP'] and name.endswith('.ServeHTTP'):
            continue  # net/http.Handler is outside the project type graph.
        emit('GO_TEST_ONLY', name, 1, [fn['loc'], *sites],
             f'仅在 Go 测试中发现 {len(sites)} 处引用，未发现生产引用。核实接口隐式调用。')
