"""Discover API families from typed Go regexp uses, constant branches and clients."""
from collections import defaultdict
import re

# A named resource with one captured identifier and a finite suffix list.
FAMILY = re.compile(r'\^(/api/[\w/-]+)/\([^()]+\)\((/[\w/-]+(?:\|/[\w/-]+)*)\)\??\$$')


def analyze(records, reports, edge, emit, remote=()):
    functions, known = {}, set()
    matchers = defaultdict(set)
    actions = defaultdict(lambda: defaultdict(list))
    patterns = defaultdict(set)
    for r in records:
        for f in r['Functions'] or []:
            name = f['Name']
            functions[name] = f, r['File']
            for binding in f.get('Matchers') or []:
                matchers[binding].add(name)
            for x in f.get('Actions') or []:
                if x['Text'].startswith('/api/'):
                    edge(name, x['Text'], 'dispatch', f"{r['File']}:{x['Line']}")
        for p in r.get('Patterns') or []:
            loc = f"{r['File']}:{p['Line']}"
            match = FAMILY.fullmatch(p['Text'])
            if not match:
                continue
            base, suffixes = match.groups()
            patterns[base].add(p.get('Binding'))
            for suffix in suffixes.split('|'):
                actions[base][suffix].append(loc)

    declared = {h['Text'] for r in records for h in r.get('External', [])}
    for base in sorted(actions):
        routes = actions[base]
        roots = {fn for binding in patterns[base] for fn in matchers[binding]}
        if not roots:
            continue  # A filter or allowlist alone does not define a handler.
        handlers = set(roots)
        for root in roots:
            if root in functions:
                handlers.update(c['Target'] for c in functions[root][0]['Calls'] or [] if not c['Spawn'])
        cases, clients = defaultdict(list), defaultdict(list)
        for name in sorted(handlers.intersection(functions)):
            fn, file = functions[name]
            sites = [x for x in fn['Actions'] or [] if not x['Text'].startswith('/api/')]
            if name not in roots and not any(x['Text'] in routes for x in sites):
                continue
            for x in sites:
                suffix = x['Text']
                loc = f"{file}:{x['Line']}"
                cases[suffix].append(loc)
                edge(name, base+'/{id}'+suffix, 'dispatch', loc)
        for r in reports:
            for fn, url, line, _ in r['calls']:
                match = re.fullmatch(re.escape(base)+r'/[^/]+(/[\w/-]+)(?:\{\})?', url)
                if match:
                    loc = f"{r['file']}:{line}"
                    clients[match[1]].append(loc)
                    edge(fn, base+'/{id}'+match[1], 'request', loc)
        for request in remote:
            url = request['to'].partition(' ')[2].split('?')[0]
            match = re.fullmatch(re.escape(base)+r'/[^/]+(/[\w/-]+)', url)
            if match:
                clients[match[1]].append(request['loc'])
        for action in sorted(cases.keys() | routes.keys() | clients.keys()):
            sources = {'处理函数': cases[action], '路由': routes[action]}
            path = base+'/{id}'+action
            if cases[action] and routes[action]:
                known.add(path)
            if path not in declared or path not in known:
                sources['调用方'] = clients[action]
            missing = [key for key, locs in sources.items() if not locs]
            if missing:
                emit('API_CONTRACT', path, len(missing),
                     [loc for locs in sources.values() for loc in locs],
                     '未识别'+ '、'.join(missing)+'。先核对动态和外部调用，再删除失用入口或补齐分发与调用。')
    return known
