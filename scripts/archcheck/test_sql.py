"""SQLite integration, exercised through the production Go extractor."""
from contextlib import closing
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

import database
from sqlitefacts import Schema

BINARY = Path(os.environ.get('ARCHCHECK_BINARY', 'bin/archcheck')).resolve()
DDL = """
CREATE TABLE jobs(id INTEGER PRIMARY KEY, state TEXT DEFAULT 'queued', note TEXT);
CREATE TABLE copies(id INTEGER PRIMARY KEY, state TEXT, note TEXT);
"""


class SQLFacts(unittest.TestCase):
    def scan(self, src, ddl=DDL):
        self.edges, self.unresolved = {}, []

        def edge(src, dst, kind, loc):
            rel = dict(loc=loc)
            self.edges[src, kind, dst] = rel
            return rel

        def emit(rule, name, *args, **kwargs):
            if rule == 'SQL_UNRESOLVED':
                self.unresolved.append(name)

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            path = Path('internal/demo/demo.go')
            (root/path).parent.mkdir(parents=True)
            (root/path).write_text('package demo\n'+src)
            record = json.loads(subprocess.check_output([BINARY, path], cwd=root))
            functions = {f['Name']: dict(f, file=record['File']) for f in record['Functions']}
            schema = root/'schema.sql'
            schema.write_text(ddl)
            rules = dict(state_fields='^state$', shared_fields=4, field_jaccard=0.7,
                         state_writers=3, table_packages=2)
            _, states = database.analyze([record], [schema], functions, rules, edge, emit)
        return states

    def test_cte_and_trigger_attribution(self):
        states = self.scan("""
func run(){q(`WITH ids AS (SELECT id FROM copies WHERE note=';UPDATE jobs SET state=1')
UPDATE jobs SET note=coalesce(note, 'a,b') WHERE id IN (SELECT id FROM ids)`)}
""", DDL+"""
CREATE TRIGGER sync_note AFTER UPDATE OF note ON jobs BEGIN
    SELECT CASE WHEN NEW.note IS NULL THEN RAISE(ABORT, 'bad; note') END;
    UPDATE copies SET state='done' WHERE id=NEW.id AND state='waiting';
END;
""")
        self.assertIn(('demo.run','read','db:copies'), self.edges)
        self.assertNotIn(('demo.run','write','db:copies'), self.edges)
        self.assertIn(('db:jobs','trigger','trigger:sync_note'), self.edges)
        self.assertEqual(self.edges['demo.run','write','db:jobs']['columns'], ['note'])
        self.assertIn(('trigger:sync_note','write','db:copies'), self.edges)
        self.assertNotIn('jobs.state', states)
        self.assertEqual(states['copies.state'][0]['guard'], "'waiting'")
        self.assertEqual(states['copies.state'][0]['writer'], 'trigger:sync_note')
        self.assertFalse(self.unresolved)

    def test_table_binding_and_constants(self):
        self.scan("""
type Access struct{ table string }
const projection = "SELECT id FROM jobs"
func run() {
 q(projection + " ORDER BY id")
 for _, t := range []string{"jobs","copies"} {q("DELETE FROM "+t+" WHERE id=?",1)}
 use(Access{table:"jobs"})
 use(Access{table:"copies"})
}
func use(a Access){read(a.table)}
func read(t string){q("SELECT note FROM "+t)}
""")
        for name in ['jobs', 'copies']:
            self.assertTrue(self.edges['demo.run','write','db:'+name]['dynamic'])
            self.assertTrue(self.edges['demo.read','read','db:'+name]['dynamic'])
        self.assertIn(('demo.run','read','db:jobs'), self.edges)
        self.assertFalse(self.unresolved)

    def test_states_and_bindings(self):
        states = self.scan("""
func patch() {
 q("INSERT INTO jobs(id,note) VALUES(1, 'first; row')")
 q("INSERT INTO jobs(id,state) SELECT id, 'waiting' FROM copies WHERE true ON CONFLICT(id) DO UPDATE SET state=CASE WHEN state='done' THEN state ELSE 'waiting' END")
 q("UPDATE jobs SET note=coalesce(?, '?,x'), state=? WHERE id IN (SELECT id FROM copies WHERE state='wrong')", title, next)
}
""")
        self.assertFalse(self.unresolved)
        default, insert, conflict, update = states['jobs.state']
        self.assertTrue(default['default'])
        self.assertEqual(default['target'], "'queued'")
        self.assertEqual(insert['target'], "'waiting'")
        self.assertEqual(conflict['expression'], "case when state = 'done' then state else 'waiting' end")
        self.assertEqual(update['guard'], '*')
        self.assertEqual((update['param'], update['parameter']), ('next', 2))

    def test_tuple_and_subquery(self):
        states = self.scan('''
func update() {
 q("UPDATE jobs SET (note,state)=(?,?) WHERE state='queued'", note, next)
 q("UPDATE jobs SET (state,note)=(SELECT state,note FROM copies LIMIT 1)")
}
''')
        first, second = states['jobs.state']
        self.assertEqual((first['param'], first['guard']), ('next', "'queued'"))
        self.assertEqual(second['target'], 'expression')

    def test_unsupported_name_and_quoted_keywords(self):
        self.scan("""
func unresolved(table string){q("UPDATE "+table+" SET note='ok'")}
func get(){q("SELECT 'DELETE FROM jobs; UPDATE jobs SET state=1' /* FROM copies */")}
""")
        self.assertEqual(len(self.unresolved), 1)
        self.assertFalse(self.edges)

    def test_missing_statement_source_fails(self):
        self.scan("func apply(raw string){ db.Exec(raw) }")
        self.assertEqual(self.unresolved, ['demo.apply'])

    def test_preparation_does_not_execute_dml(self):
        with closing(Schema()) as db:
            db.install([('schema.sql', 1, DDL+"INSERT INTO jobs VALUES(1, 'done', 'ok');")])
            db.compile("INSERT INTO jobs(id) VALUES (123)")
            self.assertEqual(db.db.execute("SELECT count(*) FROM jobs").fetchone(), (0,))
