"""Collect SQL evidence without opening application databases."""
import hashlib
import itertools
import re
import sqlite3
from collections import defaultdict
from contextlib import closing
from pathlib import Path

from sqlitefacts import DML, Schema, assignments, bare, statements, tokens, transitions, trigger_writes


def digest(value):
    return hashlib.sha256(value.encode()).hexdigest()[:16]


def overlap(groups, kind, rules, emit):
    for a, b in itertools.combinations(groups, 2):
        x, y = set(a['fields']), set(b['fields'])
        same = x & y
        if len(same) < rules['shared_fields'] or len(same)/len(x | y) < rules['field_jaccard']:
            continue
        names = sorted([a['name'], b['name']])
        subject = ' ~ '.join(names)
        note = f'共有 {len(same)}/{len(x | y)} 个同名同类型字段'
        if kind == 'TABLE' and a['references'] != b['references']:
            note += '，外键不同 ' + ' / '.join(
                ', '.join(f"{r['column']} → {r['table']}.{r['target']}" for r in t['references']) or '无'
                for t in (a, b))
        emit(kind, subject, len(same), [a['loc'], b['loc']], note, fields=sorted(same))


def schema_owners(tables, reads, writes, migrations, emit):
    declarations = defaultdict(list)
    for item in tables:
        declarations['db:'+item['name']].append(item)
    for table, definitions in declarations.items():
        if len(writes[table]) != 1 or len(reads[table].keys() | writes[table].keys()) != 1:
            continue
        packages = {Path(t['source']).parent for t in definitions}
        if len(packages) != 1 or any(t['source'] in migrations for t in definitions):
            continue
        package = packages.pop()
        if package.parts[:1] == ('internal',):
            package = package.relative_to('internal')
        source = package.as_posix()
        owner, sites = next(iter(writes[table].items()))
        if source == owner:
            continue
        locs = [t['loc'] for t in definitions] + [e['loc'] for e in sites]
        emit('DB_SCHEMA_OWNER', f'{table} / {source} → {owner}', 1, locs,
             f'{source} 建表，只有 {owner} 直接读写，未发现迁移复用建表脚本。',
             node=table, symbols=sorted({e['from'] for e in sites}))


def analyze(records, files, functions, rules, edge, emit):
    sources = [(str(p), 1, p.read_text()) for p in files if p.suffix == '.sql']
    sources.extend((rec['File'], s['Line'], s['Text']) for rec in records
                   for s in rec['Strings'] or [] if s['Text'].lstrip().lower().startswith('create'))
    with closing(Schema()) as db:
        db.install(sources)
        return scan(db, records, functions, rules, edge, emit)


def scan(db, records, functions, rules, edge, emit):
    tables = db.tables
    for table in tables:
        for ref in table['references']:
            edge('db:'+table['name'], 'db:'+ref['table'], 'fk', table['loc'])
    overlap(tables, 'TABLE', rules, emit)
    shapes = []
    for rec in records:
        for t in rec['Types'] or []:
            name = t['Name'] or 'anonymous-' + digest(str(sorted(t['Fields'])))
            shapes.append(dict(name=f"{rec['File']}/{name}", fields=t['Fields'],
                               loc=f"{rec['File']}:{t['Line']}"))
    overlap(shapes, 'FIELDS', rules, emit)
    pattern = re.compile(rules['state_fields'])
    mutations, states, duplicates = defaultdict(list), defaultdict(list), defaultdict(list)

    def record_access(owner, accesses, loc, dynamic=False, deleting=False, executions=()):
        for (kind, table), columns in sorted(accesses.items()):
            rel = edge(owner, 'db:'+table, kind, loc)
            if rel is not None:
                if columns:
                    rel['columns'] = sorted(columns)
                if dynamic:
                    rel['dynamic'] = True
                if executions and kind == 'write':
                    rel['executions'] = executions
                if deleting and kind == 'write':
                    rel['delete'] = True

    def record_states(owner, table, loc, ts, args, updated=()):
        assigned = set()
        for key, event in transitions(ts, db.columns[table], pattern, args, db.defaults[table]):
            assigned.add(key)
            states[table+'.'+key].append(dict(writer=owner, loc=loc, **event))
        # Keep an unresolved state write when SQLite found an UPDATE target
        # but we could not recover its SQL expression (e.g. tuple subquery).
        for key in sorted(set(updated) - assigned):
            if pattern.search(key):
                states[table+'.'+key].append(dict(writer=owner, loc=loc, guard='*',
                    target='expression', expression='unknown'))

    copies = defaultdict(list)
    for trigger, (table, loc, sql) in db.triggers.items():
        owner = 'trigger:'+trigger
        edge('db:'+table, owner, 'trigger', loc)
        record_access(owner, db.effects[trigger], loc)
        for target, ts in trigger_writes(sql):
            if ('write', target) not in db.effects[trigger]:
                continue
            record_states(owner, target, loc, ts, [])
            if table == target:
                continue
            for col, _, a, b in assignments(ts, db.columns[target]):
                if b-a == 3 and bare(ts[a]) == 'new' and ts[a+1] == '.':
                    copies[table+'.'+bare(ts[a+2]), target+'.'+col].append(loc)
    for (left, right), sites in sorted(copies.items()):
        if left < right and (right, left) in copies:
            reverse = copies[right, left]
            emit('DB_MIRROR', f'{left} ↔ {right}', len(sites)+len(reverse), sites+reverse,
                 f'触发器直接复制 NEW 列值，正向 {len(sites)} 处，反向 {len(reverse)} 处。',
                 node='db:'+left.rsplit('.', 1)[0])

    for name, fn in functions.items():
        for lit in fn['SQL'] or []:
            if not lit['Text'] and lit.get('Partial'):
                emit('SQL_UNRESOLVED', name, 1, [f"{fn['file']}:{lit['Line']}"], 'SQL 执行入口缺少可静态追踪的语句来源')
            for offset, stmt in statements(lit['Text']):
                ts = list(tokens(stmt))
                if not ts or ts[0] not in DML:
                    continue
                # CLI/help text also contains sentences beginning with "update".
                if ts[0] == 'update' and 'set' not in ts and not lit.get('Partial'):
                    continue
                loc = f"{fn['file']}:{lit['Line']+offset}"
                sql = ' '.join(ts)
                try:
                    accesses = db.compile(stmt)
                except sqlite3.Error:
                    accesses = {}
                    partial = True
                else:
                    partial = lit.get('Partial')
                if partial:
                    emit('SQL_UNRESOLVED', name+' / '+digest(sql), 1, [loc],
                         'SQL 展开不完整或预编译失败 ' + sql[:120])
                record_access(name, accesses, loc, lit.get('Dynamic'), ts[0] == 'delete', lit.get('Executions'))
                for kind, table in sorted(accesses):
                    if kind == 'write':
                        mutations[table].append((name, loc))
                        record_states(name, table, loc, ts, lit.get('Args') or [], accesses[kind, table])
                if len(sql) >= rules.get('sql_min_chars', 60) and not partial:
                    duplicates[sql].append((name, loc))
    for sql, sites in duplicates.items():
        if len(set(sites)) > 1:
            emit('SQL', digest(sql), len(sites), [loc for _, loc in sites],
                 sql[:120], symbols=sorted(set(n for n, _ in sites)))
    for table, sites in mutations.items():
        packages = sorted(set(n.split('.')[0] for n, _ in sites))
        if len(packages) >= rules['table_packages']:
            emit('SHARED', 'db:'+table, len(packages), [loc for _, loc in sites],
                 '写入包 ' + ', '.join(packages), symbols=sorted(set(n for n, _ in sites)))
    for key, events in states.items():
        writers = sorted(set(e['writer'] for e in events))
        if len(writers) >= rules['state_writers']:
            emit('STATE', key, len(writers), [e['loc'] for e in events],
                 f'{len(writers)} 个写入函数，{len(events)} 处赋值', symbols=writers)
    return tables, states
