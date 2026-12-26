"""Project-specific dependency boundaries with source witnesses."""
from collections import defaultdict, deque


def reachable(root, deps):
    todo, seen = deque([(root, [])]), {root}
    while todo:
        src, path = todo.popleft()
        for dst, site in sorted(deps[src].items()):
            if dst not in seen:
                seen.add(dst)
                yield dst, path + [site]
                todo.append((dst, path + [site]))


def package_roles(policy):
    roles = {'dist': 'assets'}
    for group, packages in policy['groups'].items():
        for package in packages:
            path = f'internal/{package}'
            if path in roles:
                raise ValueError(f'重复分组 {path}')
            roles[path] = group
    groups = set(policy['groups']) | {'assets', 'command'}
    referenced = set(policy['allow'])
    for group in [*policy['allow'].values(), *policy['isolated'].values()]:
        referenced.update(group)
    if referenced - groups:
        raise ValueError(f'依赖契约中的未知角色 {sorted(referenced - groups)}')
    for section in ('contracts', 'surface'):
        for src, targets in policy[section].items():
            if src in targets:
                raise ValueError(f'{section} 不允许自引用 {src}')
            for path in (src, *targets):
                if path not in roles and not path.startswith('cmd/'):
                    raise ValueError(f'{section} 未知包 {path}')
    return roles


def analyze(records, policy, edge, emit):
    roles = package_roles(policy)
    uses = defaultdict(lambda: defaultdict(list))
    deps, files, sites = defaultdict(dict), defaultdict(list), defaultdict(list)
    for rec in records:
        path = rec['File']
        src = path.rsplit('/', 1)[0]
        files[src].append(path)
        if src.startswith('cmd/'):
            roles[src] = 'command'
        for dep in rec['Imports'] or []:
            dst, loc = dep['Text'], f"{path}:{dep['Line']}"
            sites[src, dst].append(loc)
            e = edge('pkg:'+src, 'pkg:'+dst, 'import', loc)
            for use in rec.get('ImportUses', {}).get(dst, []):
                uses[src, dst][use['Text']].append(f"{path}:{use['Line']}")
            deps[src].setdefault(dst, e)
    for name in sorted(files):
        if name not in roles or (roles[name] == 'command' and name not in policy['contracts']):
            emit('IMPORT_UNKNOWN', name, 1, files[name], '新包尚未声明职责或入口依赖', node='pkg:'+name)
    for (src, dst), locs in sorted(sites.items()):
        a, b = roles.get(src), roles.get(dst)
        names = uses[src, dst]
        surface = policy['surface'].get(src, {}).get(dst)
        if surface is not None:
            for symbol in sorted(set(names)-set(surface) if names else {'*'}):
                loc = names.get(symbol, locs)
                emit('IMPORT_API', f'{src} → {dst}.{symbol}', len(loc), loc,
                     '跨模块引用超过约定的公开符号范围', node='pkg:'+src, paths=[[deps[src][dst]]])
        if b in policy['allow'].get(a, []) or dst in policy['contracts'].get(src, []):
            continue
        emit('IMPORT_DIRECTION', src+' → '+dst, len(locs), locs,
             f'{a or "未分类"} → {b or "未分类"}，没有声明此依赖方向。引用 ' + ', '.join(sorted(names)),
             node='pkg:'+src, paths=[[deps[src][dst]]])
    for src, targets in policy['surface'].items():
        for dst, allowed in targets.items():
            for symbol in sorted(set(allowed) - uses[src, dst].keys()):
                emit('IMPORT_SURFACE_STALE', f'{src} → {dst}.{symbol}', 1,
                     ['scripts/archcheck/imports.json'], '未发现约定符号的生产引用。',
                     node='pkg:'+src, contract=(src, dst, symbol))
    for root, forbidden in policy['isolated'].items():
        # Keep the shortest path for each forbidden package. Even if direct
        # dependencies are legal, a helper must not pull in a control service.
        for dst, path in reachable(root, deps):
            if roles.get(dst) in forbidden:
                emit('IMPORT_REACH', root+' → '+dst, 1, [e['loc'] for e in path],
                     f"独立命令传递依赖 {roles[dst]} 包", node='pkg:'+root, paths=[path])
    return {name: dict(role=roles.get(name), imports=sorted(deps[name]),
                       uses={d: dict(uses[name, d]) for d in sorted(deps[name])},
                       dependents=sorted(s for s in files if name in deps[s]))
            for name in sorted(files)}
