"""Join browser script evidence without a list of business modules."""
from collections import defaultdict
from itertools import combinations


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


def bindings(reports, emit):
    fields, readers = defaultdict(set), defaultdict(set)
    for r in reports:
        for name, field in r['bindingsUsed']:
            fields[name].add(field)
            readers[name].add(r['file'])
    for r in reports:
        file = r['file']
        private = [d for d in r['topDecls'] if d['localRead'] and readers[d['name']] == {file}]
        if private:
            names = sorted(d['name'] for d in private)
            emit('JS_GLOBAL_LEAK', file, len(names), [f"{file}:{d['line']}" for d in private],
                 '仅本脚本使用的顶层声明 ' + '、'.join(names) + '。将实现细节收进局部作用域。', fields=names)
        # Report a wholly unused closed factory once, even if it exports many fields.
        unused = {}
        for name, field, line in r['exposed']:
            if not readers[name]:
                unused.setdefault(name, line)
            elif field and None not in fields[name] and field not in fields[name]:
                unused[name + '.' + str(field)] = line
        for symbol, line in unused.items():
            emit('JS_UNUSED', file + ' / ' + symbol, 1, [f'{file}:{line}'],
                 '未识别到生产脚本引用。核对页面内联代码和动态访问后，清理多余导出或顶层绑定。')


def registry(reports, edge, emit):
    exports = defaultdict(list)
    for r in reports:
        for item in r['exportDetails']:
            exports[item['name']].append((item, f"{r['file']}:{item['line']}"))

    registered, managed = set(), defaultdict(list)
    for r in reports:
        for table in r['registries']:
            seen = set()
            for page, ui, line in table['entries']:
                lifecycle = any('open' in d['methods'] for d, _ in exports.get(ui, []))
                if not (ui.endswith('UI') or lifecycle or table['lifecycleConsumed'] and ui in exports):
                    continue
                loc = f"{r['file']}:{line}"
                edge(table['fn'], 'ui:' + ui, 'register', loc)
                if page in seen or ui not in exports:
                    emit('UI_REGISTRY', table['fn'] + ' / ' + str(page), 1, [loc],
                         '同一注册表重复键或缺少模块导出。检查 ' + ui)
                seen.add(page)
                registered.add(ui)
                if table['lifecycleConsumed']:
                    managed[ui].append(loc)

    for ui, definitions in sorted(exports.items()):
        whole = [loc for d, loc in definitions if not d['conditional'] and not d['partial']]
        if len(whole) > 1:
            emit('UI_REGISTRY', ui + ' / duplicate', len(whole) - 1, whole, '同名模块被多次整体赋值。')
        for d, loc in definitions:
            methods = set(d['methods'])
            page = 'open' in methods or ui.endswith('UI') and (
                d['apiReachable'] or bool(methods & {'leave', 'close', 'reset'}))
            if page and (ui not in registered or managed and ui not in managed):
                emit('UI_REGISTRY', ui, 1, [loc], '模块导出生命周期操作或请求数据，但未在页面注册表中注册。')
            if ui not in managed or d['partial']:
                continue
            missing = {'reset'} - methods
            if 'close' in methods and 'leave' not in methods:
                missing.add('leave')
            if missing:
                emit('UI_REGISTRY', ui + ' / lifecycle', len(missing), [loc, *managed[ui]],
                     '页面生命周期接口缺少 ' + '、'.join(sorted(missing)) + '。检查登出清理与离开页面的入口。')


def frontend(reports, edge, emit, rules):
    bindings(reports, emit)
    state_writers(reports, edge, emit)
    registry(reports, edge, emit)
    for r in reports:
        file = r['file']
        resources = defaultdict(list)
        for fn, url, line, _ in r['calls']:
            loc = f'{file}:{line}'
            edge(fn, url, 'request', loc)
            domain = url.split('/')[2]
            if domain and '{}' not in domain:
                resources[domain].append(loc)
        if len(resources) > rules['max_api_domains']:
            emit('JS_API_HUB', file, len(resources),
                 [loc for k in sorted(resources) for loc in resources[k]],
                 '请求涉及 ' + '、'.join(sorted(resources)) + '。按资源收拢请求和状态更新，页面只编排操作。',
                 domains=dict(resources))
        for fn, target, line in r['domWrites']:
            edge(fn, 'dom:' + target, 'assign', f'{file}:{line}')
        for poll in r['polls']:
            if poll['guarded']:
                continue
            subject = poll['fn'] + ' / ' + (poll['handle'] or poll['kind'])
            if poll['instanceOf']:
                subject += ' / ' + file + ' / ' + poll['instanceOf']
            sites = [f"{file}:{poll['line']}", poll['timer']]
            emit('JS_POLL_LIFECYCLE', subject, 1, sites,
                 '网络轮询未识别到页面隐藏时停止同一计时器或跳过重排期的路径。')
