"""Exercise the actual extractor against isolated inputs, without pinning application smells."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

import clones
from check import compare, HERE
from graph import analyze

BINARY = Path('bin/archcheck').resolve()


class ArchCheck(unittest.TestCase):
    def scan(self, source, js='', ddl='', **options):
        rules = json.loads((HERE/'rules.json').read_text())
        rules.update(options)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root/'internal/demo').mkdir(parents=True)
            path = Path('internal/demo/demo.go')
            (root/path).write_text('package demo\n'+source)
            raw = subprocess.check_output([BINARY, path], cwd=root)
            files = []
            for name, text in [('ui.js', js), ('schema.sql', ddl)]:
                if text:
                    (root/name).write_text(text)
                    files.append(root/name)
            report = analyze([json.loads(raw)], files, rules)
        self.results = {(f['rule'], f['subject']): f for f in report['findings']}
        return report

    def test_callback_registration_does_not_execute_body(self):
        r = self.scan("""
type Proxy struct { ModifyResponse func() }
func getProxy() Proxy {
    return Proxy{ModifyResponse: func(){ enqueue() }}
}
func enqueue() { query("INSERT INTO jobs VALUES ('queued')") }
""", ddl="CREATE TABLE jobs (status TEXT);")
        f = self.results['RESPONSE_WRITE', 'demo.getProxy#ModifyResponse']
        self.assertEqual([e['to'] for e in f['paths'][0]], ['demo.enqueue', 'db:jobs'])
        self.assertNotIn(('READ_WRITE', 'demo.getProxy'), self.results)
        self.assertTrue(any(e['kind'] == 'bind' for e in r['edges']))

    def test_method_identity_and_lock_boundaries(self):
        self.scan("""
import "sync"
type Client struct{ mu sync.Mutex }
type Local struct{}
const url = "/api/v1"
func (c Client) send(method, path string){}
func (c Local) send(method, path string){}
func (c Client) probe(){ c.mu.Lock(); defer c.mu.Unlock(); c.submit() }
func (c Client) submit(){ c.send("PUT", url+"/task") }
func (c Client) read(){ c.mu.Lock(); c.mu.Unlock(); c.send("GET", url) }
func (c Local) probe(){ c.send("PUT", url) }
""", remote_calls={'demo.Client.send': [0, 1]})
        self.assertIn(('LOCK_IO', 'demo.Client.probe / c.mu'), self.results)
        self.assertNotIn(('LOCK_IO', 'demo.Client.read / c.mu'), self.results)
        self.assertNotIn(('READ_WRITE', 'demo.Local.probe'), self.results)
        self.assertNotIn(('READ_WRITE', 'demo.Client.read'), self.results)
        f = self.results['READ_WRITE', 'demo.Client.probe']
        self.assertEqual(f['paths'][0][-1]['to'], 'PUT /api/v1/task')

    def test_shared_state_writer_and_read_only_sql(self):
        report = self.scan("""
import "net/http"
func handler(r *http.Request){ advance() }
func start(){go consume()}
func consume(){advance()}
func advance(){query("UPDATE jobs SET status='running' WHERE status IN ('queued','pending')")}
func fail(){query("UPDATE jobs SET status=? WHERE id=?")}
func initJobs(){query("INSERT INTO jobs VALUES (?, 'queued')")}
func getJobs(){query("SELECT 'update jobs set status=1' FROM jobs")}
""", ddl='CREATE TABLE jobs (id TEXT,status TEXT);')
        self.assertIn(('ENTRY', 'demo.advance / jobs.status'), self.results)
        self.assertEqual(self.results['STATE', 'jobs.status']['score'], 3)
        events = report['states']['jobs.status']
        self.assertEqual([x['target'] for x in events], ["'running'", "?", "'queued'"])
        self.assertEqual(events[0]['guard'], "'queued','pending'")
        self.assertNotIn(('READ_WRITE', 'demo.getJobs'), self.results)

    def test_sql_and_shapes(self):
        self.scan("""
type A struct { X int `json:"x"`; Y string `json:"y"` }
type B struct { Count int `json:"x"`; Value string `json:"y,omitempty"` }
func one(){ db.Exec("CREATE TABLE data (id INTEGER PRIMARY KEY, title TEXT CHECK(length(title) > 0));") }
func two(){ query("select title from data where id=? and length(title) > 0 order by title") }
func three(){ query("SELECT title FROM data  WHERE id=? and length(title) > 0 ORDER BY title") }
""", ddl="CREATE TABLE cache (id INTEGER REFERENCES other(id), title TEXT);", shared_fields=2)
        self.assertIn('外键不同', self.results['TABLE', 'cache ~ data']['detail'])
        self.assertTrue(any(k == 'FIELDS' for k, _ in self.results))
        self.assertTrue(any(k == 'SQL' for k, _ in self.results))

    def test_jscpd_go_and_js(self):
        rules = json.loads((HERE/'rules.json').read_text())
        pairs = []
        with tempfile.TemporaryDirectory() as tmp:
            files = []
            for suffix, keyword in [('go', 'func'), ('js', 'function')]:
                path = Path(tmp)/('ui.'+suffix)
                body = ''.join(f'  call{i}();\n' for i in range(20))
                path.write_text(''.join(f'{keyword} {name}() {{\n{body}}}\n' for name in ['one', 'two']))
                files.append(path)
            clones.analyze(files, rules, lambda kind, name, score, locs, detail, **extra:
                           pairs.append((kind, locs)))
        exact = [locs for kind, locs in pairs if kind == 'CLONE']
        self.assertEqual({Path(locs[0].split(':')[0]).suffix for locs in exact}, {'.go', '.js'})
        self.assertTrue(all(len(locs) == 2 for locs in exact))

    def test_jscpd_boundaries_are_inclusive(self):
        rules = json.loads((HERE/'rules.json').read_text())
        pair = dict(kind='similar', method='ast', similarity=0.82, firstFile=dict(nodes=75),
                    secondFile=dict(nodes=80))
        self.assertEqual(clones.violation(pair, rules), 'SIMILAR')
        self.assertIsNone(clones.violation(dict(pair, similarity=0.819), rules))
        self.assertIsNone(clones.violation(dict(pair, firstFile=dict(nodes=74)), rules))
        exact = dict(kind='exact', tokens=60, lines=5)
        self.assertEqual(clones.violation(exact, rules), 'CLONE')
        self.assertIsNone(clones.violation(dict(exact, tokens=59), rules))
        self.assertIsNone(clones.violation(dict(exact, lines=4), rules))

    def test_function_budgets_are_local(self):
        r = self.scan("""
func outer(){
 if a && b { for ok { do() } } else if x { do() }
 f(func(){if a { if b { if c { use() } } }})
}
""", js='function check(){ if (x && y) return ok(); else if (y) return 2; }',
                      max_complexity=4, max_depth=2)
        self.assertEqual(r['budgets']['demo.outer']['complexity'], 5)
        self.assertEqual(r['budgets']['demo.outer']['depth'], 2)
        self.assertIn(('COMPLEXITY', 'demo.outer'), self.results)
        self.assertIn(('NESTING', 'demo.outer@func1'), self.results)
        self.assertEqual(sum(k == 'COMPLEXITY' for k, _ in self.results), 1)
        js = next(v for k, v in r['budgets'].items() if k.endswith('/check'))
        self.assertEqual((js['complexity'], js['depth']), (4, 1))

    def test_import_directions_and_transitive_leaks(self):
        import imports
        policy = json.loads((HERE/'imports.json').read_text())
        def file(pkg, *deps):
            return dict(File=pkg+'/a.go', Imports=[dict(Text=p, Line=2) for p in deps])
        rows = [file('cmd/alpha-updater', 'internal/updater'),
                file('internal/updater', 'internal/assistant'),
                file('internal/platform', 'internal/cluster'),
                file('internal/app', 'internal/cluster', 'internal/storage'),
                file('internal/unclassified')]
        hits = set()
        imports.analyze(rows, policy, lambda src,dst,kind,loc: dict(to=dst, loc=loc),
                        lambda k,n,*args,**kwargs: hits.add((k,n)))
        self.assertEqual(hits, {
            ('IMPORT_DIRECTION', 'internal/updater → internal/assistant'),
            ('IMPORT_DIRECTION', 'internal/platform → internal/cluster'),
            ('IMPORT_REACH', 'cmd/alpha-updater → internal/assistant'),
            ('IMPORT_UNKNOWN', 'internal/unclassified')})

    def test_cli_rejects_new_write_but_not_line_moves(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root/'internal/storage').mkdir(parents=True)
            (root/'internal/storage/schema.sql').write_text('CREATE TABLE tasks (value TEXT);')
            source = root/'internal/storage/api.go'
            rules = json.loads((HERE/'rules.json').read_text())
            rules['remote_calls'] = {}
            (root/'rules.json').write_text(json.dumps(rules))
            cmd = [sys.executable, HERE/'check.py', '--binary', BINARY, '--rules', 'rules.json']

            def run(text, *args):
                source.write_text('package storage\n'+text)
                return subprocess.run(cmd+list(args), cwd=root, capture_output=True, text=True)

            base = 'func probe(){ query("SELECT value FROM tasks") }'
            result = run(base, '--out', 'before')
            self.assertEqual(result.returncode, 0, result.stderr)
            options = ['--baseline', 'before/report.json']
            self.assertEqual(run('\n'+base, *options).returncode, 0)
            result = run('func probe(){ query("UPDATE tasks SET value=?") }', *options)
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertIn('READ_WRITE storage.probe → db:tasks', result.stdout)
            # A baseline must not turn an existing error into a passing check.
            invalid = 'func probe(){ query("UPDATE tasks SET value=?") }'
            self.assertEqual(run(invalid, '--out', 'bad').returncode, 1)
            self.assertEqual(run(invalid, '--baseline', 'bad/report.json').returncode, 1)
            self.assertEqual(run('func broken(', *options).returncode, 2)

    def test_unknowns_fail_on_their_own(self):
        rules = json.loads((HERE/'rules.json').read_text())
        rules['remote_calls'] = {}
        cmd = [sys.executable, HERE/'check.py', '--binary', BINARY, '--rules', 'rules.json']
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root/'rules.json').write_text(json.dumps(rules))
            app = root/'internal/cluster'
            app.mkdir(parents=True)
            for code, ddl, expected in [
                    ('func call(cb func()){ cb() }', '', 'CALLBACK_UNKNOWN'),
                    ('func a(){}; func b(){}; func run(){f:=a; f=b; f()}', '', 'CALLBACK_AMBIGUOUS'),
                    ('type Control struct{}; func (c Control) dispatchMemberResource(){'
                     'db.Exec("UPDATE member_work SET pending=1")}',
                     'CREATE TABLE member_work(pending INTEGER);', 'STATE_UNKNOWN')]:
                (app/'main.go').write_text('package cluster\n'+code)
                (app/'schema.sql').write_text(ddl)
                result = subprocess.run(cmd, cwd=root, capture_output=True, text=True)
                self.assertEqual(result.returncode, 1, result.stderr)
                r = json.loads((root/'bin/check/report.json').read_text())
                self.assertFalse(r['passed'])
                self.assertEqual([x['rule'] for x in r['findings']], [expected])

    def test_runtime_evidence_cannot_certify_static_unknowns(self):
        from observe import evaluate
        contracts = {'jobs.status': dict(initial=['queued'], transitions={'queued':['running']})}
        observed = evaluate([json.dumps(['jobs.status', 'INSERT', 'queued', 'a.go:1']),
                             json.dumps(['jobs.status', 'running', 'queued', 'b.go:2'])], contracts)
        self.assertEqual([e['legal'] for e in observed], [True, False])
        with self.assertRaises(ValueError):
            evaluate([], contracts)

    def test_baseline(self):
        def report(subject, count):
            return dict(rules={}, findings=[dict(rule='STATE', subject=subject, score=count)])
        self.assertFalse(compare(report('x', 3), report('x', 3)))
        self.assertEqual(compare(report('x', 4), report('x', 3))[0]['before'], 3)
        self.assertEqual(len(compare(report('y', 3), report('x', 3))), 2)
        with self.assertRaises(ValueError):
            compare(report('x', 3), dict(rules={'threshold': 42}))


if __name__ == '__main__':
    unittest.main()
