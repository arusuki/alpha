"""Project-wide evidence. No application paths, identifiers or policy allowlists."""
from collections import defaultdict
from itertools import combinations


def data_access(edges, emit):
    """Infer the mutation package. Count external readers by package pair."""
    writes, reads = defaultdict(lambda: defaultdict(list)), defaultdict(lambda: defaultdict(list))
    for e in edges:
        if e['kind'] not in ('read', 'write') or e['from'].startswith('trigger:'):
            continue
        package = e['from'].split('.')[0]
        (writes if e['kind']=='write' else reads)[e['to']][package].append(e)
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
            if owner not in receivers or base not in functions or owner.split('.')[0]!=base.split('.')[0]:
                continue
            groups[owner][field].add(base)
            edge(name, 'field:'+item['Text'], 'access', f"{fn['file']}:{item['Line']}")
    return groups


def state_writers(reports, edge, emit):
    fields = defaultdict(lambda: defaultdict(list))
    for r in reports:
        for fn, field, line in r['writes']:
            loc = f"{r['file']}:{line}"
            edge(fn, 'js:'+field, 'assign', loc)
            fields[field][r['file']].append((loc,fn))
    for field, owners in fields.items():
        for a, b in combinations(sorted(owners), 2):
            sites = owners[a]+owners[b]
            emit('JS_SHARED', f'{field} / {a} ~ {b}', len(sites), [s[0] for s in sites],
                 f'{a} 与 {b} 都写入 {field}。让状态模块负责更新，调用方提交操作。',
                 symbols=sorted({s[1] for s in sites}))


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


def frontend(reports, edge, emit, limit):
    unused_bindings(reports, emit)
    state_writers(reports, edge, emit)
    exports = {ui:(methods,f"{r['file']}:{line}") for r in reports for ui,methods,line in r['exports']}
    registered = set()
    for r in reports:
        resources = defaultdict(list)
        for fn, url, line, _ in r['calls']:
            loc = f"{r['file']}:{line}"
            edge(fn, url, 'request', loc)
            domain = url.split('/')[2]
            if domain and '{}' not in domain:
                resources[domain].append(loc)
        if len(resources)>limit:
            emit('JS_API_HUB', r['file'], len(resources),
                 [loc for k in sorted(resources) for loc in resources[k]],
                 '请求涉及 '+', '.join(sorted(resources))+'。按资源收拢请求和状态更新，页面只编排操作。', domains=dict(resources))
        seen = set()
        for fn, page, ui, line, obj in r['registrations']:
            if not (ui.endswith('UI') or ui in exports and 'open' in exports[ui][0]):
                continue
            loc = f"{r['file']}:{line}"
            edge(fn, 'ui:'+ui, 'register', loc)
            if (obj,page) in seen or ui not in exports:
                emit('UI_REGISTRY', fn+' / '+str(page), 1, [loc], '同一注册表重复键或缺少模块导出。检查 '+ui)
            seen.add((obj,page))
            registered.add(ui)
    for ui, (methods, loc) in sorted(exports.items()):
        if 'open' in methods and ui not in registered:
            emit('UI_REGISTRY', ui, 1, [loc], '模块导出了 open 但未在页面对象中注册。')


def state_groups(reports, limit, emit):
    """Connected components of the field/function write graph per shared object."""
    for report in reports:
        objects = defaultdict(lambda: defaultdict(set))
        sites = defaultdict(list)
        for fn, field, line in report['writes']:
            root, _, key = field.partition('.')
            objects[root][fn].add(key)
            sites[root, key].append(f"{report['file']}:{line}")
        for root, operations in objects.items():
            groups = []
            for fields in operations.values():
                overlap = [group for group in groups if group & fields]
                groups = [group for group in groups if not group & fields]
                groups.append(fields.union(*overlap))
            # A lone flag is insufficient evidence for a separate responsibility.
            groups = sorted(sorted(group) for group in groups if len(group) >= 2)
            if len(groups) > limit:
                emit('JS_HUB', report['file']+' / '+root, len(groups),
                     [loc for group in groups for key in group for loc in sites[root, key]],
                     '独立写入组 '+ '、'.join(' / '.join(g) for g in groups)+
                     '。按实际生命周期核对是否应拆分状态对象。', groups=groups)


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


def unused_bindings(reports, emit):
    used = defaultdict(set)
    for r in reports:
        for name, field in r['bindingsUsed']:
            used[name].add(field)
    for r in reports:
        for name, field, line in r['exposed']:
            if field:
                # An escaped module or computed access may consume any member.
                if not used[name] or None in used[name] or field in used[name]:
                    continue
            elif name in used:
                continue
            symbol = name + ('.'+str(field) if field else '')
            emit('JS_UNUSED', r['file']+' / '+symbol, 1, [f"{r['file']}:{line}"],
                 '未识别到生产脚本引用。核对页面内联代码和动态访问后，清理多余导出或顶层绑定。')
