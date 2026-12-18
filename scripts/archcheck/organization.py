"""Index resource users even for modules with zero violations."""
from collections import defaultdict

ROLES = {
    'read': '读取', 'write': '写入', 'assign': '前端写入', 'access': '字段访问',
    'dispatch': '路径判断', 'request': '前端请求', 'http': '节点请求',
}


def index(edges):
    groups = defaultdict(lambda: defaultdict(set))
    for e in edges:
        kind, key = e['kind'], e['to']
        if kind not in ROLES:
            continue
        if kind == 'http':
            key = key.partition(' ')[2].split('?')[0]
            if not key.startswith('/api/'):
                continue
        groups[key][kind].add((e['from'], e['loc']))
    return {key: {role: sorted(sites) for role, sites in roles.items()}
            for key, roles in sorted(groups.items())}


def affected(resources, ranges):
    for key, roles in resources.items():
        if len(roles)==1 and not any(k in roles for k in ('assign','write','dispatch')):
            continue
        for sites in roles.values():
            if any(changed(loc, ranges) for _,loc in sites):
                yield key
                break


def changed(loc, ranges):
    name, _, line = loc.rpartition(':')
    return any(a <= int(line) <= b for a,b in ranges.get(name, []))


def describe(roles):
    result = []
    for kind in ('write','assign','dispatch','read','request','http','access'):
        if kind in roles:
            names = sorted({name for name,_ in roles[kind]})
            sample = '、'.join(names[:3])
            if len(names)>3:
                sample += f' 等 {len(names)} 处'
            result.append(ROLES[kind]+' '+sample)
    return ' · '.join(result)


def section(report):
    resources = report['resources']
    out = ['', '## 资源与调用方', '',
           '优先复用已有写入和查询入口。路径判断包括鉴权与代理。未找到静态调用方时须核查动态调用、其他服务和外部客户端。', '']
    if 'affected' in report:
        out.extend(['### 改动涉及的资源', ''])
        out.extend(f'- `{key}` · {describe(resources[key])}' for key in report['affected'])
        out.append('')
    for prefix, title in [('db:', '数据表'), ('js:', '前端状态'), ('/api/', '接口路径')]:
        out.extend(['### '+title,''])
        for key, roles in resources.items():
            if not key.startswith(prefix):
                continue
            note = ''
            if prefix=='/api/' and 'dispatch' in roles and not ({'request','http'} & roles.keys()):
                note = ' · 未识别静态调用方，需复核'
            out.append(f'- `{key}` · {describe(roles)}{note}')
        out.append('')
    return out
