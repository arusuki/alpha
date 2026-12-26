"""State contract tests use the real Go extractor and in-memory SQLite parser."""
from pathlib import Path
import json
import os
import subprocess
import tempfile
import unittest

import database
import states

CONTRACTS = json.loads(Path(__file__).with_name('state_contracts.json').read_text())
BINARY = Path(os.environ.get('ARCHCHECK_BINARY', 'bin/archcheck')).resolve()


class StateTests(unittest.TestCase):
    def scan(self, code, ddl="CREATE TABLE tasks(status TEXT);"):
        with tempfile.TemporaryDirectory() as root:
            file = Path('internal/demo/main.go')
            (Path(root)/file).parent.mkdir(parents=True)
            (Path(root)/file).write_text('package demo\n'+code)
            record = json.loads(subprocess.check_output([BINARY, file], cwd=root))
            functions = {f['Name']: dict(f, file=str(file)) for f in record['Functions'] or []}
            schema = Path(root)/'schema.sql'
            schema.write_text(ddl)
            rules = dict(state_fields='status$', table_packages=2, shared_fields=4, state_writers=3)
            tables, events = database.analyze([record], [schema], functions, rules,
                                             lambda *a: {}, lambda *a, **kw: None)
        return functions, events, tables

    def evaluate(self, code, spec, ddl="CREATE TABLE tasks(status TEXT);"):
        functions, events, tables = self.scan(code, ddl)
        self.findings = []
        self.edges = []
        self.events = events['tasks.status'] if 'tasks.status' in events else []

        def emit(rule, _key, _score, locs, desc, **extra):
            self.findings.append((rule, desc))
            self.assertTrue(locs)

        def edge(src, dest, kind, loc):
            self.edges.append((src, dest, kind))

        rules = dict(state_contracts={'tasks.status': spec}, state_fields='status$')
        self.report = states.analyze(events, functions, rules, edge, emit, tables)
        return [rule for rule, _ in self.findings]

    def setUp(self):
        self.spec = dict(initial=['queued'], transitions=dict(
            queued=['running'], running=['failed', 'done'], failed=[], done=[]))

    def test_contract_definitions(self):
        for field, spec in CONTRACTS.items():
            states.validate(field, spec)
        self.spec['transitions']['lost'] = []
        with self.assertRaises(ValueError):
            states.validate('tasks.status', self.spec)

    def test_removed_column_or_entire_schema_leaves_a_stale_contract(self):
        for ddl in ('CREATE TABLE tasks(id INTEGER);', ''):
            with self.subTest(ddl=ddl):
                self.assertEqual(self.evaluate('func f(){}', self.spec, ddl), ['STATE_CONTRACT_STALE'])

    def test_initial_transition_terminal_and_renamed_writer(self):
        rules = self.evaluate("""
func advance(){
    db.Exec("INSERT INTO tasks VALUES ('running')")
    db.Exec("UPDATE tasks SET status='done' WHERE status='failed'")
    db.Exec("UPDATE tasks SET status='failed' WHERE status IN ('running','bogus')")
}
func other(){db.Exec("UPDATE tasks SET status='running' WHERE status='queued'")}
""", self.spec)
        self.assertEqual(rules.count('STATE_INVALID'), 3)
        self.assertNotIn('STATE_WRITER', rules)
        self.assertIn(('state:tasks.status=running', 'state:tasks.status=failed', 'transition'), self.edges)

    def test_callback_and_caller_duplicate_transition(self):
        rules = self.evaluate("""
func advance() {
    callback := func() {
        db.Exec("UPDATE tasks SET status='running' WHERE status='queued'")
    }
    callback()
    db.Exec("UPDATE tasks SET status='running' WHERE status='queued'")
}
""", self.spec)
        self.assertIn('STATE_WRITER', rules)
        self.assertEqual({e['writer'] for e in self.events}, {'demo.advance','demo.advance#callback'})

    def test_guard_loss_and_removed_writes(self):
        self.spec['required'] = {'running':['queued']}
        self.assertIn('STATE_MISSING', self.evaluate('func advance(){}', self.spec))
        self.assertIn('STATE_MISSING', self.evaluate("""
func advance(){db.Exec("UPDATE tasks SET status='running'")}
""", self.spec))
        self.assertFalse(self.evaluate("""
func renamedWriter(){db.Exec("UPDATE tasks SET status='running' WHERE status='queued'")}
""", self.spec))
        self.assertIn('STATE_UNKNOWN', self.evaluate('func f(){}', self.spec,
                                                    'CREATE TABLE other(status TEXT);'))

    def test_dynamic_values_at_bind_site(self):
        rules = self.evaluate("""
func advance(fail bool, external string){
    next := "running"
    db.Exec("UPDATE tasks SET status=? WHERE status='queued'", next)
    next = "done"
    if fail {next = "failed"}
    db.Exec("UPDATE tasks SET status=? WHERE status='running'", next)
    if fail {next = "invented"}
    db.Exec("UPDATE tasks SET status=? WHERE status='running'", next)
    db.Exec("UPDATE tasks SET status=? WHERE status='running'", external)
}
""", self.spec)
        self.assertEqual(self.events[0]['targets'], ['running'])
        self.assertEqual(self.events[1]['targets'], ['done', 'failed'])
        self.assertEqual(rules, ['STATE_INVALID', 'STATE_UNKNOWN'])

    def test_named_sql_and_struct_field_producer(self):
        self.evaluate("""
type Completion struct{ Status string }
type Unrelated struct{ Status string }
func makeCompletion() Completion { return Completion{Status:"done"} }
func other() Unrelated {return Unrelated{Status:"invented"}}
func advance(p Completion) {
    query := "UPDATE tasks SET status=? WHERE status='running'"
    db.Exec(query, p.Status)
}
""", self.spec)
        self.assertEqual(self.events[0]['targets'], ['done'])
        self.assertEqual(self.events[0]['check'], 'unproven')

    def test_protected_state_unproven_without_sql_guard(self):
        self.evaluate("""
func advance(){
    db.Exec("UPDATE tasks SET status='running'")
    db.Exec("UPDATE tasks SET status=CASE WHEN status='done' THEN status ELSE 'running' END")
    db.Exec("UPDATE tasks SET status='running' WHERE status='queued'")
}
""", self.spec)
        self.assertEqual([e['check'] for e in self.events], ['unproven','unproven','checked'])

    def test_unknown_source_is_invalid_even_when_result_is_dynamic(self):
        rules = self.evaluate("""
func advance(status string){
    db.Exec("UPDATE tasks SET status=? WHERE status='misspelled'", status)
    db.Exec("UPDATE tasks SET status=CASE WHEN status='typo' THEN status ELSE 'running' END")
}
""", self.spec)
        self.assertEqual(rules, ['STATE_INVALID', 'STATE_INVALID'])

    def test_negated_and_computed_predicates_do_not_prove_state(self):
        for predicate in ["NOT status='queued'", "status='queued' IS FALSE",
                          "status='queued' OR id=1", "status='queued'||'suffix'",
                          "status IN ('queued') = 0"]:
            rules = self.evaluate(f"""func advance(){{ db.Exec("UPDATE tasks SET status='running' WHERE {predicate}") }}""",
                                  self.spec, 'CREATE TABLE tasks(id INT, status TEXT);')
            self.assertIn('STATE_UNKNOWN', rules, predicate)
            self.assertEqual(self.events[0]['check'], 'unproven')

    def test_identity_preserving_case(self):
        self.assertFalse(self.evaluate("""
func advance(){ db.Exec("UPDATE tasks SET status=CASE WHEN status='queued' THEN 'running' ELSE status END") }
""", self.spec))
        self.assertEqual(self.events[0]['check'], 'checked')
        self.assertIn('STATE_INVALID', self.evaluate("""
func advance(){ db.Exec("UPDATE tasks SET status=CASE WHEN status='done' THEN 'running' ELSE status END") }
""", self.spec))


if __name__ == '__main__':
    unittest.main()
