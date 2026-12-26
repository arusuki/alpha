"""Index resource users even for modules with zero violations."""
from collections import defaultdict

ROLES = {
    'read': '读取', 'write': '写入', 'assign': '前端写入', 'access': '字段访问',
    'dispatch': '路径判断', 'request': '前端请求', 'http': '节点请求',
    'serve': '方法分发', 'client': '生产请求', 'external': '对外契约',
    'example': '成功用例', 'mock': '模拟响应', 'forward': '转发原方法',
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
        if len(roles)==1 and not any(k in roles for k in ('assign','write','dispatch','serve')):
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
    for kind in ROLES:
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
    out.extend(['### 接口方法', '',
                '默认对内。测试不计作生产调用方。带 * 的请求沿用传入方法，? 表示方法未解析。', ''])
    endpoints = set()
    for key, roles in resources.items():
        if 'serve' in roles and ' ' in key:
            endpoints.add(key.split(' ', 1)[1])
            out.append(f'- `{key}` · {describe(roles)}')
    out.append('')
    for prefix, title in [('db:', '数据表'), ('js:', '前端状态'), ('dom:', 'DOM 写入'), ('/api/', '接口路径')]:
        out.extend(['### '+title,''])
        for key, roles in resources.items():
            if not key.startswith(prefix):
                continue
            note = ''
            if prefix=='/api/' and key not in endpoints and 'dispatch' in roles and not ({'request','http','external'} & roles.keys()):
                note = ' · 未识别静态调用方，需复核'
            out.append(f'- `{key}` · {describe(roles)}{note}')
        out.append('')
    return out
