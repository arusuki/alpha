"""SQLite owns parsing and name resolution. Tokens retain written state expressions."""
from collections import defaultdict
import re
import sqlite3

TOKEN = re.compile(r"""--[^\n]*|/\*.*?\*/|'(?:''|[^'])*'|"(?:""|[^"])*"|`[^`]*`|\[[^\]]*\]|\?\d*|\w+|<=|>=|<>|!=|==|\|\||\S""", re.S)
DML = ('select', 'with', 'replace', 'delete', 'insert', 'update')


def tokens(text):
    for m in TOKEN.finditer(text):
        t = m[0]
        if t.startswith(('--', '/*')):
            continue
        yield t if t.startswith("'") else t.lower()


def statements(text):
    """Keep trigger bodies and quoted semicolons together."""
    start = 0
    for end in [m.end() for m in re.finditer(';', text)] + [len(text)]:
        stmt = text[start:end]
        if end < len(text) and not sqlite3.complete_statement(stmt):
            continue
        first = next((m for m in TOKEN.finditer(stmt) if not m[0].startswith(('--', '/*'))), None)
        if first:
            yield text.count('\n', 0, start+first.start()), stmt[first.start():].strip().rstrip(';')
        start = end


def bare(t):
    return t.strip('"`[]')


def trigger_writes(sql):
    """Split at the keyword, ignoring BEGIN in a comment or WHEN literal."""
    start = next(m.end() for m in TOKEN.finditer(sql) if m[0].lower() == 'begin')
    for _, stmt in statements(sql[start:]):
        ts = list(tokens(stmt))
        if not ts or ts[0] not in ('update', 'insert', 'replace'):
            continue
        i = ts.index('into')+1 if 'into' in ts else (3 if ts[1] == 'or' else 1)
        yield bare(ts[i]), ts


def quote(name):
    return '"' + name.replace('"', '""') + '"'


class Schema:
    """Build empty schema objects. Compile DML via EXPLAIN; never run it."""
    def __init__(self):
        self.db = sqlite3.connect(':memory:', cached_statements=0)
        self.tables = []
        self.columns = {}
        self.defaults = {}
        self.triggers = {}
        self.effects = defaultdict(lambda: defaultdict(set))

    def close(self):
        self.db.close()

    def install(self, sources):
        objects = []
        for path, line, text in sources:
            for offset, stmt in statements(text):
                ts = list(tokens(stmt))
                if len(ts) >= 2 and ts[0] == 'create' and ts[1] in ('table', 'trigger', 'index', 'view', 'unique'):
                    objects.append((ts, f'{path}:{line+offset}', stmt))
        for ts, loc, stmt in sorted(objects, key=lambda x: x[0][1] != 'table'):
            try:
                # Exclude CREATE TABLE AS SELECT and any utility statements.
                idx = 5 if ts[2:5] == ['if', 'not', 'exists'] else 2
                name = bare(ts[idx])
                if ts[1] == 'table' and ts[idx+1] != '(':
                    raise ValueError('仅允许显式列声明的 CREATE TABLE')
                self.db.execute(stmt)
                if ts[1] == 'table':
                    cols = list(self.db.execute('SELECT name,type FROM pragma_table_info(?)', (name,)))
                    refs = sorted(self.db.execute(
                        'SELECT "table","from","to" FROM pragma_foreign_key_list(?)', (name,)))
                    self.defaults[name] = dict(self.db.execute(
                        'SELECT lower(name),dflt_value FROM pragma_table_info(?) WHERE dflt_value IS NOT NULL',
                        (name,)))
                    self.columns[name] = [col.lower() for col, _ in cols]
                    self.tables.append(dict(name=name, loc=loc, source=loc.rsplit(':', 1)[0],
                        fields=[f'{n.lower()} {t.upper()}' for n, t in cols],
                        references=[dict(table=t, column=k, target=c) for t, k, c in refs]))
                elif ts[1] == 'trigger':
                    table = bare(ts[ts.index('on')+1])
                    self.triggers[name] = (table, loc, stmt)
            except (sqlite3.Error, IndexError, ValueError) as exc:
                raise ValueError(f'{loc} SQLite schema: {exc}') from exc

        # Compiling one synthetic DML of each kind also discovers triggers that
        # have no matching static call site, including BEFORE ... WHEN guards.
        for table in sorted({v[0] for v in self.triggers.values()}):
            cols = ','.join(f'{quote(k)}=NULL' for k in self.columns[table])
            for sql in (f'INSERT INTO {quote(table)} DEFAULT VALUES',
                        f'UPDATE {quote(table)} SET {cols}', f'DELETE FROM {quote(table)}'):
                try:
                    self.compile(sql)
                except sqlite3.Error as exc:
                    raise ValueError(f'{table} 触发器预编译失败 {exc}') from exc

    def compile(self, sql):
        seen = defaultdict(set)

        def authorize(action, table, column, database, context):
            table = (table or '').lower()
            if table in self.columns:
                if action == sqlite3.SQLITE_READ:
                    kind = 'read'
                elif action in (sqlite3.SQLITE_INSERT, sqlite3.SQLITE_UPDATE, sqlite3.SQLITE_DELETE):
                    kind = 'write'
                else:
                    return sqlite3.SQLITE_OK
                owner = (context or '').lower()
                dest = self.effects[owner] if owner in self.triggers else seen
                columns = dest[kind, table]
                if column:
                    columns.add(column.lower())
            return sqlite3.SQLITE_OK

        self.db.set_authorizer(authorize)
        # Replace positional parameters only outside comments and quoted strings.
        query = TOKEN.sub(lambda m: 'NULL' if m[0].startswith('?') else m[0], sql)
        self.db.execute('EXPLAIN '+query)
        return seen


def top(ts, start=0):
    """Yield top-level token positions, with each parenthesis group as one token."""
    depth = 0
    for i in range(start, len(ts)):
        if depth == 0:
            yield i
        depth += (ts[i] == '(') - (ts[i] == ')')


def split(ts, start, stop):
    chunk = start
    for i in top(ts, start):
        if i >= stop:
            break
        if ts[i] == ',':
            yield chunk, i
            chunk = i+1
    if chunk < stop:
        yield chunk, stop


def guard(ts, key):
    """Only complete standalone conjuncts prove a precondition.

    In particular NOT status='x', status='x' IS FALSE, subqueries, OR,
    BETWEEN and computed comparisons must never certify the write.
    """
    indices = list(top(ts))
    if any(ts[i] in ('or', 'between', 'case') for i in indices):
        return '*'
    start = 0
    for end in [i for i in indices if ts[i] == 'and'] + [len(ts)]:
        term = ts[start:end]
        start = end+1
        if len(term) < 3 or bare(term[0]) != key:
            continue
        if term[1] in ('=', '==') and len(term) == 3:
            values = term[2:]
        elif term[1:3] == ['in', '('] and term[-1] == ')':
            values = term[3:-1]
        else:
            continue
        if len(values) % 2 and all(
                token == ',' if i % 2 else token.startswith(("'", '?')) or token.isdigit()
                for i, token in enumerate(values)):
            return ''.join(values)
    return '*'


def assignments(ts, columns):
    """Yield (column, guard, start, end) where start/end delimit its SQL expression."""
    indices = list(top(ts))
    end = len(ts)
    into = next((i for i in indices if ts[i] == 'into'), None)
    if into is not None:
        src = next((i for i in indices if i > into and ts[i] in ('values', 'select')), end)
        group = next((i for i in indices if into < i < src and ts[i] == '('), None)
        keys = columns if group is None else [bare(t) for t in ts[group+1:ts.index(')', group)] if t != ',']
        if src < end and ts[src] == 'select':
            stop = next((i for i in indices if i > src and ts[i] in ('from', 'where', 'on', 'returning')), end)
            for key, (a, b) in zip(keys, split(ts, src+1, stop)):
                yield key, 'INSERT', a, b
        elif src < end:
            for i in indices[indices.index(src)+1:]:
                if ts[i] in ('on', 'returning'):
                    break
                if ts[i] == '(':
                    stop = next((j for j in indices if j > i), end)-1
                    for key, (a, b) in zip(keys, split(ts, i+1, stop)):
                        yield key, 'INSERT', a, b
    for i in indices:
        if ts[i] != 'set':
            continue
        stop = next((j for j in indices if j > i and ts[j] in ('where', 'from', 'returning', 'on')), end)
        where = ts[stop+1:] if stop < end and ts[stop] == 'where' else []
        for a, b in split(ts, i+1, stop):
            if a+2 < b and ts[a+1] == '=':
                key = bare(ts[a])
                yield key, guard(where, key), a+2, b
            elif ts[a] == '(':
                close = ts.index(')', a)
                if ts[close+1:close+3] == ['=', '('] and ts[close+3] != 'select':
                    keys = [bare(t) for t in ts[a+1:close] if t != ',']
                    for key, (x, y) in zip(keys, split(ts, close+3, b-1)):
                        yield key, guard(where, key), x, y


def transitions(ts, columns, pattern, args, defaults):
    inserted = set()
    for key, before, a, b in assignments(ts, columns):
        if key not in columns or not pattern.search(key):
            continue
        if before == 'INSERT':
            inserted.add(key)
        expression = ' '.join(ts[a:b])
        target = expression if b == a+1 else 'expression'
        event = dict(guard=before, target=target, expression=expression)
        if target.startswith('?'):
            largest = 0
            for token in ts[:a+1]:
                if token.startswith('?'):
                    n = int(token[1:]) if token[1:] else largest+1
                    largest = max(largest, n)
            event['parameter'] = n
            if 1 <= n <= len(args):
                event['param'] = args[n-1]
        yield key, event
    if 'into' in ts and any(ts[i] in ('insert', 'replace') for i in top(ts)):
        # INSERT ... SELECT * may contain a state value even when the first
        # expression is not its column. Do not invent a default in that case.
        wildcard = any(ts[i] == '*' for i in top(ts))
        for key in columns:
            if key not in inserted and pattern.search(key):
                value = defaults.get(key) if not wildcard else None
                if value is None:
                    yield key, dict(guard='INSERT', target='expression', expression='unknown')
                else:
                    yield key, dict(guard='INSERT', target=value, expression=value, default=True)
