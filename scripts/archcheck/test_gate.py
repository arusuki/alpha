"""Verify progress and commit decisions with the real scanner and isolated Git index."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from check import HERE, ZERO_POINT, project_score


def write_policy(root, *packages):
    config = root / 'scripts/archcheck'
    config.mkdir(parents=True)
    policy = dict(groups={'demo': list(packages)}, allow={}, isolated={}, contracts={}, surface={})
    (config/'imports.json').write_text(json.dumps(policy))
    (config/'state_contracts.json').write_text('{}')
    return config


class ProgressTest(unittest.TestCase):
    def test_fixed_scale(self):
        self.assertEqual(project_score(0), 100)
        self.assertEqual(project_score(1), 99.75)
        self.assertEqual(project_score(398), 0.5)
        self.assertEqual(project_score(ZERO_POINT), 0)
        self.assertEqual(project_score(ZERO_POINT+1), 0)

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        # Never inherit the calling hook's index or repository.
        self.env = {k: v for k, v in os.environ.items() if not k.startswith('GIT_')}
        self.env['GIT_CONFIG_GLOBAL'] = os.devnull
        self.git('init', '-q')
        self.config = write_policy(self.root, 'storage')
        self.git('add', 'scripts')
        self.source = self.root/'internal/storage/scan.go'
        self.source.parent.mkdir(parents=True)
        rules = json.loads((HERE/'rules.json').read_text())
        rules['max_complexity'] = 1
        (self.root/'rules.json').write_text(json.dumps(rules))

    def git(self, *args):
        subprocess.run(['git', *args], cwd=self.root, env=self.env, check=True, capture_output=True)

    def write(self, body):
        self.source.write_text('package storage\n'+body+'\n')

    def baseline(self, body):
        self.write(body)
        self.git('add', 'internal')
        self.git('-c', 'user.name=Test', '-c', 'user.email=test@example.invalid',
                 '-c', 'commit.gpgSign=false', 'commit', '-qm', 'fixture')

    def check(self, code, *args):
        cmd = [sys.executable, HERE/'check.py', '--binary', Path('bin/archcheck').resolve(),
               '--rules', 'rules.json', *args]
        run = subprocess.run(cmd, cwd=self.root, env=self.env, text=True, capture_output=True)
        self.assertEqual(run.returncode, code, run.stdout+run.stderr)
        out = self.root/'bin/check'
        report = json.loads((out/'report.json').read_text())
        for text in [run.stdout, (out/'report.md').read_text(), (out/'index.html').read_text()]:
            self.assertIn(report['summary'], text)
        return report

    def test_unchanged_debt_only_passes_incremental_check(self):
        self.baseline('func old(){ if a {} }')
        self.write('\nfunc old(){ if b {} }')
        full = self.check(1, '--base-ref', 'HEAD')
        self.assertFalse(full['passed'])
        self.assertNotIn('incremental_passed', full)
        result = self.check(0, '--changed')
        self.assertTrue(result['incremental_passed'])
        self.assertFalse(result['passed'])
        self.assertEqual(result['changes'], [])
        self.assertEqual(result['findings'][0]['touched'], 'internal/storage/scan.go:3')

    def test_improving_total_cannot_hide_new_or_worsening_violation(self):
        self.baseline('func old(){ if a {} }\nfunc other(){ if b {} }')
        for body in ('func newName(){ if a {} }', 'func old(){ if a && b {} }'):
            self.write(body)
            result = self.check(1, '--changed')
            self.assertGreater(result['score'], result['baseline_score'])
            self.assertFalse(result['incremental_passed'])
        self.write('func old(){}')
        result = self.check(0, '--changed')
        self.assertTrue(result['passed'])
        self.assertEqual(result['score'], 100)

    def test_clean_baseline_rejects_staged_error_even_if_fixed_locally(self):
        self.baseline('func clean(){}')
        self.write('func clean(){ if a {} }')
        self.git('add', 'internal')
        self.write('func clean(){}')
        self.assertTrue(self.check(0, '--changed')['passed'])
        result = self.check(1, '--changed', '--staged')
        self.assertEqual(result['baseline_score'], 100)
        self.assertFalse(result['passed'])
        self.assertFalse(result['incremental_passed'])
        self.git('add', 'internal')
        self.source.with_name('extra.go').write_text('package storage\nfunc extra(){ if a {} }')
        self.assertTrue(self.check(0, '--changed', '--staged')['passed'])
        self.assertFalse(self.check(1, '--changed')['passed'])

    def test_transaction_publication_rejected_in_staged_tree(self):
        body = '''import "database/sql"
var wake chan int
func run(fn func(*sql.Tx)){fn(nil)}
func save(){run(func(*sql.Tx){%s})}
'''
        self.baseline(body % '')
        self.write(body % 'wake<-1')
        self.git('add', 'internal')
        self.write(body % '')
        self.assertTrue(self.check(0, '--changed')['passed'])
        report = self.check(1, '--staged', '--changed')
        self.assertEqual(report['changes'], [dict(key='TX_PUBLISH storage.save', before=0, after=1)])
        self.assertEqual(report['findings'][0]['touched'], 'internal/storage/scan.go:5')

    def test_modified_read_write_must_improve_even_if_measurement_is_flat(self):
        ddl = self.source.with_suffix('.sql')
        ddl.write_text('CREATE TABLE tasks(id INTEGER);')
        self.baseline('func getTask(){ query("UPDATE tasks SET id=1") }')
        self.write('func getTask(){ query("UPDATE tasks SET id=2") }')
        result = self.check(1, '--changed')
        self.assertEqual(result['changes'], [])
        self.assertTrue(result['findings'][0]['must_repair'])
        self.git('add', 'internal')
        self.write('func getTask(){ query("SELECT id FROM tasks") }')
        self.check(0, '--changed')
        self.check(1, '--changed', '--staged')

    def test_unregistered_cross_file_write_staged_only(self):
        (self.root/'dist').mkdir()
        owner = self.root/'dist/cart.js'
        owner.write_text("const cart={}; function reset(){cart.lines=[]}")
        self.git('add', 'dist')
        self.baseline('func clean(){}')
        other = owner.with_name('checkout.js')
        other.write_text("function pay(){cart.lines.push(item);return cart.lines}")
        self.git('add', 'dist')
        other.write_text("function pay(){reset();return cart.lines}")
        working = self.check(0, '--changed')
        self.assertFalse(working['findings'])
        staged = self.check(1, '--staged', '--changed')
        self.assertEqual([f['rule'] for f in staged['findings']], ['JS_SHARED'])
        self.assertIn('js:cart.lines', staged['affected'])
        self.assertEqual(len(staged['resources']['js:cart.lines']['assign']), 2)

    def test_fixtures_and_external_hints_use_the_selected_tree(self):
        (self.root/'rules.json').write_bytes((HERE/'rules.json').read_bytes())
        (self.root/'tests').mkdir()
        mock = self.root/'tests/test_orders.py'
        fixture = """class Handler:
    def do_GET(self):
        if self.path == '/api/orders':
            return self.respond(dict(items=[]))
"""
        mock.write_text(fixture)
        test = self.source.with_name('orders_test.go')
        test.write_text('package storage; func test(){expect(404,"POST","/api/removed")}')
        self.git('add', 'tests', 'internal')
        body = '''import "net/http"
// archcheck:external GET /api/orders
func serve(r *http.Request)(int,any,error) {
    switch r.URL.Path {case "/api/orders":
        switch r.Method {case "GET":return 200,map[string]int{"items":1},nil}
    }
    return 404,nil,nil
}'''
        self.baseline(body)
        self.write(body.replace('// archcheck:external GET /api/orders', ''))
        mock.write_text(fixture.replace('items=', 'expired='))
        test.write_text(test.read_text().replace('404', '403'))
        self.git('add', 'tests', 'internal')
        self.write(body)
        mock.write_text(fixture)
        test.write_text(test.read_text().replace('403','404'))
        result = self.check(1, '--changed', '--staged')
        self.assertEqual({f['rule'] for f in result['findings']}, {'API_UNUSED','API_TEST','API_MOCK'})
        self.assertEqual(result['baseline_score'], 100)
        self.assertIn('GET /api/orders', result['affected'])
        self.assertTrue(self.check(0, '--changed')['passed'])

    def test_deletion_in_witness_function_not_next_function(self):
        self.source.with_suffix('.sql').write_text('CREATE TABLE items(id INTEGER);')
        code = '''func unrelated() {
    first()
}
func getItems() { prepare() }
func prepare() {
    second()
    issue()
}
func issue() { query("UPDATE items SET id=1") }
'''
        self.baseline(code)
        self.write(code.replace('    first()\n', ''))
        self.assertTrue(self.check(0, '--changed')['incremental_passed'])
        self.write(code.replace('    second()\n', ''))
        hit = self.check(1, '--changed')['findings'][0]
        self.assertTrue(hit['must_repair'])
        self.assertIn('scan.go:7', hit['touched'])

    def test_stale_declaration_added_only_to_index(self):
        self.baseline('func clean(){}')
        state = self.config / 'state_contracts.json'
        state.write_text(json.dumps({'items.status': {'initial': ['new'], 'transitions': {'new': []}}}))
        self.git('add', 'scripts')
        state.write_text('{}')
        self.assertTrue(self.check(0, '--changed')['passed'])
        result = self.check(1, '--staged', '--changed')
        self.assertEqual(result['changes'], [])
        hit, = result['findings']
        self.assertEqual(hit['rule'], 'STATE_CONTRACT_STALE')
        self.assertTrue(hit['must_repair'])

    def test_stale_surface_symbols_are_compared_individually(self):
        path = self.config / 'imports.json'
        policy = json.loads(path.read_text())
        policy['groups']['demo'].append('other')
        allowed = ['Old']
        policy['surface'] = {'internal/storage': {'internal/other': allowed}}
        path.write_text(json.dumps(policy))
        self.git('add', 'scripts')
        self.baseline('func clean(){}')
        self.assertTrue(self.check(0, '--changed')['incremental_passed'])
        allowed.append('Added')
        path.write_text(json.dumps(policy))
        report = self.check(1, '--changed')
        changed = [f['subject'] for f in report['findings'] if f.get('must_repair')]
        self.assertEqual(changed, ['internal/storage → internal/other.Added'])

    def test_lock_targets_are_compared_in_addition_to_call_counts(self):
        from check import compare
        def report(*targets):
            paths = [[{'to': t}] for t in targets]
            return dict(rules={}, findings=[dict(rule='LOCK_IO', subject='task / mu', score=1, paths=paths)])
        changes = compare(report('exec:a', 'exec:c'), report('exec:a', 'exec:b'))
        self.assertEqual(changes, [
            dict(key='LOCK_IO task / mu → exec:b', before=1, after=0),
            dict(key='LOCK_IO task / mu → exec:c', before=0, after=1)])

    def test_invalid_thresholds_and_duplicate_keys_fail_closed(self):
        self.write('func clean(){}')
        path = self.root / 'rules.json'
        original = json.loads(path.read_text())
        for key, value in [('hub_max_methods', 0), ('hub_max_methods', True),
                           ('packed_min_statements', 1), ('packed_min_statements', 6.5)]:
            with self.subTest(key=key, value=value):
                path.write_text(json.dumps(dict(original, **{key: value})))
                self.invalid_config(key)
        path.write_text(json.dumps(original))
        (self.config/'imports.json').write_text('{"groups": {"x":[],"x":[]}}')
        self.invalid_config('重复键')

    def invalid_config(self, reason):
        cmd = [sys.executable, HERE/'check.py', '--binary', Path('bin/archcheck').resolve(),
               '--rules', 'rules.json']
        run = subprocess.run(cmd, cwd=self.root, env=self.env, text=True, capture_output=True)
        self.assertEqual(run.returncode, 2)
        self.assertIn(reason, run.stderr)
