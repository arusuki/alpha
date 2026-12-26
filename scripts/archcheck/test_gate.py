"""Verify progress and commit decisions with the real scanner and isolated Git index."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from check import HERE, ZERO_POINT, project_score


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
        other.write_text("function pay(){cart.lines.push(item)}")
        self.git('add', 'dist')
        other.write_text("function pay(){reset()}")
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
