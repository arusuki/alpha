"""Exercise the actual extractor against isolated inputs, without pinning application smells."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

import clones
import gate
from test_gate import write_policy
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
            for name, text in [('ui.js', js), ('internal/demo/schema.sql', ddl)]:
                if text:
                    (root/name).write_text(text)
                    files.append(Path(name))
            with gate.in_tree(root):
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

    def test_ssh_requires_execution_and_follows_bound_method(self):
        report = self.scan("""
import runner "os/exec"
import "sync"
import "context"
type pool struct {mu sync.Mutex; remote func()}
func (p *pool) wire(){p.remote=p.send}
func (p *pool) send(){cmd:=runner.CommandContext(context.Background(),"ssh","host"); cmd.Run()}
func (p *pool) sync(){p.mu.Lock(); defer p.mu.Unlock(); p.remote()}
func (p *pool) probe(){
    p.mu.Lock()
    cmd:=runner.Command("ssh")
    runner.Command("ssh-keygen").Run()
    p.mu.Unlock()
    cmd.Output()
}
func (p *pool) direct(){p.mu.Lock(); defer p.mu.Unlock(); runner.Command("/usr/bin/ssh").CombinedOutput()}
func idle(){runner.Command("ssh")}
""")
        locks = {name for k, name in self.results if k == 'LOCK_IO'}
        self.assertEqual(locks, {'demo.pool.sync / p.mu', 'demo.pool.direct / p.mu', 'demo.pool.probe / p.mu'})
        probe = self.results['LOCK_IO', 'demo.pool.probe / p.mu']['paths']
        self.assertEqual([(p[-1]['kind'], p[-1]['to']) for p in probe], [('exec', 'exec:ssh-keygen')])
        path = self.results['LOCK_IO', 'demo.pool.sync / p.mu']['paths'][0]
        self.assertEqual([e['kind'] for e in path], ['callback', 'ssh'])
        self.assertFalse(any(e['kind']=='http' or e['from']=='demo.idle' for e in report['edges']))

    def test_try_lock_success_failure_and_shadowing(self):
        self.scan("""
import "sync"
import "net/http"
func fetch(){ http.Get("/api/info") }
func guarded(g *sync.Mutex) {
    if !g.TryLock() { fetch(); return }
    defer g.Unlock()
    { var g sync.Mutex; g.Lock(); g.Unlock() }
    fetch()
}
func readLock(m *sync.RWMutex) {
    if m.TryRLock() { fetch(); m.RUnlock(); fetch() } else { fetch() }
    fetch()
}
func released(g *sync.Mutex) {
    if !g.TryLock() { return }
    g.Unlock()
    fetch()
}
func alternate(g *sync.Mutex) {
    if !g.TryLock() { fetch() } else { fetch(); g.Unlock() }
}
func early(g *sync.Mutex, fail bool) {
    if !g.TryLock() {return}
    if fail {g.Unlock(); fetch(); return}
    fetch()
    g.Unlock()
}
func forward(g *sync.Mutex, remove bool) {
    if remove {g.Lock(); defer g.Unlock()} else {fetch()}
    fetch()
}
func returning(g *sync.Mutex, remove bool) {
    if remove {g.Lock(); defer g.Unlock(); return}
    fetch()
}
func nested(g *sync.Mutex) {g.Lock(); { g.Unlock() }; fetch()}
func unchecked(g *sync.Mutex) { g.TryLock(); fetch() }
""")
        locks = {name: x['score'] for (k, name), x in self.results.items() if k == 'LOCK_IO'}
        self.assertEqual(locks, {'demo.guarded / g': 1, 'demo.readLock / m': 1, 'demo.alternate / g': 1,
                                 'demo.early / g': 1, 'demo.forward / g': 1})

    def test_wait_for_job_distinguishes_worker_from_independent_entry(self):
        report = self.scan("""
import "net/http"
import "sync"
type task struct { done chan struct{}; result int }
type service struct { commands chan *task; mu sync.Mutex }
func (s *service) getResult(r *http.Request, j task) {
    if !s.mu.TryLock() {return}
    defer s.mu.Unlock()
    select {case s.commands <- &j: case <-r.Context().Done(): return}
    <-j.done
}
func (s *service) start(){go s.consume(); go retry()}
func (s *service) consume() {
    var wg sync.WaitGroup
    select {
    case j := <-s.commands:
        wg.Go(func(){j.result=j.run(); close(j.done)})
    }
}
func (j *task) run() int {
    query("UPDATE jobs SET status='running' WHERE status='queued'")
    http.Get("/api/worker/info")
    retry()
    return 1
}
func retry(){query("UPDATE jobs SET pending=0 WHERE pending=1")}
""", ddl='CREATE TABLE jobs (status TEXT, pending INTEGER);')
        self.assertNotIn(('ENTRY', 'demo.task.run / jobs.status'), self.results)
        hit = self.results['ENTRY', 'demo.retry / jobs.pending']
        self.assertEqual([e['kind'] for e in hit['paths'][0]], ['wait', 'call', 'state'])
        self.assertEqual(hit['paths'][1][0]['from'], 'demo.retry')
        self.assertIn(hit['paths'][0][0]['handler'], hit['locations'])
        self.assertIn(('READ_WRITE', 'demo.service.getResult'), self.results)
        self.assertIn(('LOCK_IO', 'demo.service.getResult / s.mu'), self.results)
        self.assertEqual([e['to'] for e in report['edges'] if e['kind']=='wait'], ['demo.task.run'])

    def test_wait_requires_matching_queue_job_and_reply(self):
        report = self.scan("""
type task struct { done, other chan struct{} }
type queue struct { work, unused chan *task }
type unrelated struct { work chan *task }
func (j *task) run(){}
func (q *queue) drain(){ j:=<-q.work; j.run(); close(j.done) }
func (q *queue) matched(j *task){q.work<-j; <-j.done}
func (q *queue) release(j *task){q.work<-j}
func (q *queue) swapped(j,k *task){q.work<-j; <-k.done}
func (q *queue) wrongReply(j *task){q.work<-j; <-j.other}
func (q *queue) wrongQueue(j *task){q.unused<-j; <-j.done}
func (q *unrelated) send(j *task){q.work<-j; <-j.done}
""")
        self.assertEqual([e['from'] for e in report['edges'] if e['kind']=='wait'], ['demo.queue.matched'])

    def test_queue_result_send_requires_same_job_and_queue(self):
        report = self.scan("""
type work[T any] struct{}
func (*work[T]) Submit(key string, t T)bool{return true}
func (*work[T]) Next(key string)(T,bool){var t T;return t,false}
type task struct { result chan error }
type queue struct { work[task] }
type other struct { work[task] }
func (t task) run()error{return nil}
func (q *queue) drain(){ j,ok:=q.Next("k");if !ok{return};j.result<-j.run() }
func (q *queue) submit(j task)error{if q.Submit("k",j){go q.drain()};return <-j.result}
func (q *queue) swap(j,k task)error{if q.Submit("k",j){go q.drain()};return <-k.result}
func (q *other) send(j task)error{if q.Submit("k",j){};return <-j.result}
""")
        waits = [(e['from'], e['to']) for e in report['edges'] if e['kind'] == 'wait']
        self.assertEqual(waits, [('demo.queue.submit', 'demo.task.run')])

    def test_optional_job_reply_keeps_independent_triggers_visible(self):
        report = self.scan("""
import "net/http"
type task struct { result chan error }
type pool struct { jobs chan task }
func (p *pool) submit(r *http.Request, j task)error{
    select { case p.jobs<-j: case <-r.Context().Done(): return nil }
    return <-j.result
}
func (p *pool) start(){go p.serve(); go retry()}
func (p *pool) serve(){
    select{case j:=<-p.jobs:
        err:=j.apply()
        if j.result!=nil{j.result<-err}
    }
}
func (j task) apply()error{ retry();return nil }
func retry(){query("UPDATE jobs SET pending=0 WHERE pending=1")}
func (p *pool) unrelated(other task){
    j:=<-p.jobs
    err:=j.apply()
    if other.result!=nil{j.result<-err}
}
""", ddl="CREATE TABLE jobs (pending INTEGER);")
        self.assertEqual([e['to'] for e in report['edges'] if e['kind']=='wait'], ['demo.task.apply'])
        self.assertIn(('ENTRY', 'demo.retry / jobs.pending'), self.results)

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
        policy['surface'] = {}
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
            write_policy(root, 'storage')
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
            write_policy(root, 'cluster')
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


    def test_surface_stale_per_symbol_and_deny_all(self):
        import imports
        policy = dict(groups={'types': ['a', 'b']}, allow={'types': ['types']}, contracts={}, isolated={},
                      surface={'internal/a': {'internal/b': ['One', 'Two']}})
        records = [dict(File='internal/a/c.go', Imports=[dict(Text='internal/b', Line=2)],
                        ImportUses={'internal/b': [{'Text': 'One', 'Line': 3}]})]

        def scan():
            hits = []
            imports.analyze(records, policy, lambda *a: {}, lambda rule, key, *a, **kw: hits.append((rule,key)))
            return hits

        self.assertEqual(scan(), [('IMPORT_SURFACE_STALE', 'internal/a → internal/b.Two')])
        policy['surface']['internal/a']['internal/b'] = []
        self.assertEqual(scan(), [('IMPORT_API', 'internal/a → internal/b.One')])
        records[0]['Imports'] = []
        self.assertFalse(scan())
        policy['groups']['new'] = ['a']
        with self.assertRaises(ValueError):
            scan()
        policy['groups'].pop('new')
        policy['allow']['types'] = ['unknown']
        with self.assertRaises(ValueError):
            scan()

    def test_lock_io_keeps_all_targets_but_counts_the_locked_call_once(self):
        self.scan("""
import "sync"
import runner "os/exec"
var guard sync.Mutex
func run(program string){
    guard.Lock()
    work(program)
    guard.Unlock()
    runner.Command("outside").Run()
}
func work(p string){
    _, c := 0, runner.Command(p)
    alias := c
    alias.Output()
    runner.Command("inspect").CombinedOutput()
    runner.Command("unstarted")
    go runner.Command("background").Run()
}
""")
        finding = self.results['LOCK_IO', 'demo.run / guard']
        self.assertEqual(finding['score'], 1)
        self.assertEqual({path[-1]['to'] for path in finding['paths']}, {'exec:*', 'exec:inspect'})

    def test_request_writes_follow_methods_not_whole_dispatch(self):
        self.scan("""
import "net/http"
import "os"
func serve(r *http.Request){
    switch {
    case r.URL.Path=="/api/readonly" && (r.Method=="GET" || r.Method=="PUT"):
        both(r)
    case r.URL.Path=="/api/query" && r.Method=="GET":
        update()
    case r.URL.Path=="/api/conditional" && r.Method=="HEAD":
        db.Exec("DELETE FROM items")
    case r.URL.Path=="/api/side" && r.Method=="PUT":
        update()
    }
}
func both(r *http.Request){if r.Method=="PUT"{update()}}
func update(){os.Rename("tmp","cfg")}
func register(){http.HandleFunc("GET /api/handler",handler)}
func handler(w http.ResponseWriter,r *http.Request){update()}
func readOnly(){os.OpenFile("lock",os.O_RDWR|os.O_CREATE,0600)}
func readSave(){os.OpenFile("data",os.O_WRONLY|os.O_CREATE,0600)}
""", ddl='CREATE TABLE items(id INTEGER);')
        writes = {name for k,name in self.results if k=='READ_WRITE'}
        self.assertEqual(writes, {'GET /api/handler','GET /api/query','HEAD /api/conditional','demo.readSave'})
        self.assertEqual(self.results['READ_WRITE','HEAD /api/conditional']['paths'][0][-1]['to'], 'db:items')

    def test_path_delegation_binds_method_before_reconvergence(self):
        self.scan("""
import "net/http"
import "os"
func serve(w http.ResponseWriter, r *http.Request) (int,any,error) {
    if r.URL.Path=="/api/delegated" {return child(w,r)}
    if r.Method!="GET"{guard()}
    if r.URL.Path=="/api/path-only"{unknown()}
    return 404,nil,nil
}
func child(w http.ResponseWriter, r *http.Request)(int,any,error) {
    switch r.Method {
    case "GET": os.Rename("tmp","dst")
    case "POST": os.WriteFile("dst",nil,0600)
    default: return 405,nil,nil
    }
    return 200,nil,nil
}
func unknown(){os.Remove("tmp")}
""")
        reads = [hit for (rule,_),hit in self.results.items() if rule=='READ_WRITE']
        self.assertEqual([x['subject'] for x in reads], ['GET /api/delegated'])
        self.assertEqual([p[-1]['to'] for p in reads[0]['paths']], ['fs:os.Rename'])

    def test_same_line_guarded_sql_and_callback(self):
        self.scan("""
import "net/http"
import "os"
type Handlers struct { change func() }
func save(){os.WriteFile("config",nil,0600)}
func start(){_ = Handlers{change:save}}
func (h Handlers) Serve(r *http.Request) {
    query := "DELETE FROM items"
    if r.URL.Path=="/api/one" && r.Method=="GET" { h.change() }; if r.URL.Path=="/api/two" && r.Method=="POST" { h.change(); db.Exec(query) }
    if r.URL.Path=="/api/three" && r.Method=="GET" { db.Exec(query) }
    if r.URL.Path=="/api/unused" && r.Method=="GET" { _ = "DELETE FROM items" }
}
""", ddl="CREATE TABLE items(id INTEGER);")
        writes = {name:hit for (rule,name),hit in self.results.items() if rule=='READ_WRITE'}
        self.assertEqual(set(writes), {'GET /api/one','GET /api/three'})
        self.assertEqual([e['kind'] for e in writes['GET /api/one']['paths'][0]], ['callback','fs_write'])
        self.assertEqual(writes['GET /api/three']['paths'][0][-1]['to'], 'db:items')

    def test_queue_requires_independent_sender_and_exact_slow_action(self):
        code = """
import "net/http"
type task struct {kind int; done chan error}
const (fast=iota; slow)
type pool struct { q, other chan task }
func (p *pool) serve(r *http.Request, t task) error { p.q<-t; return <-t.done }
func (p *pool) worker() {
    t:=<-p.q
    err:=t.run()
    if t.done!=nil{t.done<-err}
}
func (t task) run() error {
    switch t.kind {
    case fast: return nil
    case slow: remote()
    }
    return nil
}
func remote(){http.Get("/api/busy")}
func (p *pool) boot(){go p.worker(); go p.recover()}
func (p *pool) recover(){ p.q<-task{kind:slow} }
"""
        self.scan(code)
        hit, = [f for (rule,_),f in self.results.items() if rule=='QUEUE_MIXED']
        self.assertIn('demo.pool.q', hit['subject'])
        self.assertEqual(hit['paths'][0][-1]['kind'], 'wait')
        self.assertEqual(hit['paths'][1][-1]['kind'], 'http')
        for change in ['p.q<-task{kind:fast}', 'p.other<-task{kind:slow}', 'p.q<-task{kind:slow,done:make(chan error)}']:
            self.scan(code.replace('p.q<-task{kind:slow}', change))
            self.assertFalse(any(k=='QUEUE_MIXED' for k,_ in self.results), change)
        self.scan(code.replace('go p.recover()', 'p.recover()'))
        self.assertFalse(any(k=='QUEUE_MIXED' for k,_ in self.results))


if __name__ == '__main__':
    unittest.main()
