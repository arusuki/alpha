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
import "net/http"
type Client struct{ mu sync.Mutex }
type Local struct{}
const url = "/api/v1"
func (c Client) send(method, path string){r,_:=http.NewRequest(method,path,nil);http.DefaultClient.Do(r)}
func (c Local) send(method, path string){}
func (c Client) probe(){ c.mu.Lock(); defer c.mu.Unlock(); c.submit() }
func (c Client) submit(){ c.send("PUT", url+"/task") }
func (c Client) read(){ c.mu.Lock(); c.mu.Unlock(); c.send("GET", url) }
func (c Local) probe(){ c.send("PUT", url) }
""")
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
                file('internal/updater', 'internal/members'),
                file('internal/platform', 'internal/cluster'),
                file('internal/app', 'internal/cluster', 'internal/storage'),
                file('internal/unclassified')]
        hits = set()
        imports.analyze(rows, policy, lambda src,dst,kind,loc: dict(to=dst, loc=loc),
                        lambda k,n,*args,**kwargs: hits.add((k,n)))
        self.assertEqual(hits, {
            ('IMPORT_DIRECTION', 'internal/updater → internal/members'),
            ('IMPORT_DIRECTION', 'internal/platform → internal/cluster'),
            ('IMPORT_REACH', 'cmd/alpha-updater → internal/members'),
            ('IMPORT_UNKNOWN', 'internal/unclassified')})

    def test_cli_rejects_new_write_but_not_line_moves(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root/'internal/storage').mkdir(parents=True)
            (root/'internal/storage/schema.sql').write_text('CREATE TABLE tasks (value TEXT);')
            source = root/'internal/storage/api.go'
            rules = json.loads((HERE/'rules.json').read_text())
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
        cmd = [sys.executable, HERE/'check.py', '--binary', BINARY, '--rules', 'rules.json']
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root/'rules.json').write_text(json.dumps(rules))
            app = root/'internal/cluster'
            app.mkdir(parents=True)
            for code, ddl, expected in [
                    ('func call(cb func()){ cb() }', '', 'CALLBACK_UNKNOWN'),
                    ('func a(){}; func b(){}; func run(){f:=a; f=b; f()}', '', 'CALLBACK_AMBIGUOUS'),
                    ('func publish(){'
                     'db.Exec("UPDATE invoices SET pending=1")}',
                     'CREATE TABLE invoices(pending INTEGER);', 'STATE_UNKNOWN')]:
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

    def test_anonymous_spawn_keeps_argument_effects_in_caller(self):
        r = self.scan("""
import "sync"
import "net/http"
var mu sync.Mutex
func send(method,path string){r,_:=http.NewRequest(method,path,nil);http.DefaultClient.Do(r)}
func getTask(){ mu.Lock(); defer mu.Unlock(); go func(){send("POST","/api/task")}() }
func arg() int { send("PUT","/api/arg"); return 1 }
func getArg(){ go func(n int){}(arg()) }
""")
        self.assertNotIn(('LOCK_IO','demo.getTask / mu'), self.results)
        self.assertNotIn(('READ_WRITE','demo.getTask'), self.results)
        self.assertIn(('READ_WRITE','demo.getArg'), self.results)
        self.assertTrue(any(e['kind']=='spawn' and e['to']=='demo.getTask#go' for e in r['edges']))

    def test_resource_consumer_and_dispatch_must_agree(self):
        r = self.scan("""
import "regexp"
var route = regexp.MustCompile(`^/api/jobs/([a-f0-9]{32})(/view|/old|/missing)?$`)
func serve(path string){action:=route.FindStringSubmatch(path)[2]; switch action {case "/view","/old","/private":}}
""", js="""
apiURL(`/api/jobs/${id}/view${query}`);
api(`/api/jobs/${id}/missing`);
// api('/api/jobs/123/old')
""")
        self.assertEqual({sub for k, sub in self.results if k=='API_CONTRACT'},
                         {'/api/jobs/{id}/old','/api/jobs/{id}/missing','/api/jobs/{id}/private'})
        self.assertTrue(any(e['kind']=='request' and e['to'].endswith('/view') for e in r['edges']))

    def test_independent_mutations_are_not_named_domains(self):
        js = """
function pages(){ return {home:window.HomeUI, broken:window.MissingUI}; }
window.HomeUI={open(){}};
function choose(){ basket.a=1; basket.b=2; }
function price(){ basket.c=1; basket.d=2; }
function checkout(){ Object.assign(basket,{e:1,f:2}); }
function deliver(){ basket.g++; basket.h.push(3); }
"""
        r = self.scan('func run(){}', js=js)
        self.assertEqual({k for k,_ in self.results}, {'UI_REGISTRY','JS_HUB'})
        self.assertTrue(any(e['kind']=='register' and e['to']=='ui:HomeUI' for e in r['edges']))
        self.scan('func run(){}', js=js.replace('basket.g','freight.g').replace('basket.h','freight.h'))
        self.assertNotIn('JS_HUB', {k for k,_ in self.results})

    def test_http_effect_follows_arguments_not_names(self):
        result = self.scan("""
import h "net/http"
import "sync"
var guard sync.Mutex
func dispatch(path,verb string){
    r,_:=h.NewRequestWithContext(ctx,verb,origin+path,nil)
    client.Do(r)
}
func forward(method, address string){dispatch(address,method)}
func getInvoice(){ guard.Lock(); defer guard.Unlock(); forward(h.MethodPut,"/api/invoices") }
func getDraft(){guard.Lock();defer guard.Unlock(); h.NewRequest("POST","/api/drafts",nil)}
func readAsync(){guard.Lock();defer guard.Unlock(); go forward("POST","/api/async")}
func getReport(){forward("GET","/api/invoices")}
""")
        self.assertEqual({(k,name) for k,name in self.results if k in ('LOCK_IO','READ_WRITE')},
                         {('LOCK_IO','demo.getInvoice / guard'),('READ_WRITE','demo.getInvoice')})
        self.assertTrue(any(e['kind']=='http' and e['from']=='demo.getInvoice'
                            and e['to']=='PUT /api/invoices' for e in result['edges']))

    def test_direct_send_and_request_reuse(self):
        self.scan("""
import "net/http"
func readAudit(){
    req,_:=http.NewRequest("POST","/api/events",nil)
    http.DefaultClient.Do(req)
    req,_=http.NewRequest("GET","/api/events",nil)
    http.DefaultClient.Do(req)
}
""")
        self.assertIn(('READ_WRITE','demo.readAudit'), self.results)

    def test_new_state_column_does_not_require_writer_registration(self):
        r = self.scan("""
func renameMe(){ db.Exec("UPDATE invoices SET phase='paid' WHERE phase='due'") }
""", ddl="CREATE TABLE invoices(phase TEXT)")
        self.assertFalse(self.results)
        self.assertFalse(r['machines']['invoices.phase']['modeled'])
        self.scan("""
func unsafe(){ db.Exec("UPDATE invoices SET phase='paid'") }
""", ddl="CREATE TABLE invoices(phase TEXT)")
        self.assertTrue(any(k=='STATE_UNKNOWN' for k,_ in self.results))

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
