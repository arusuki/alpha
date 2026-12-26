"""Go-level fixtures for the binding forms used in application assembly."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

import callbacks
import graph


class CallbackTests(unittest.TestCase):
    def scan(self, *files):
        binary = Path(os.environ.get('ARCHCHECK_BINARY', 'bin/archcheck')).resolve()
        with tempfile.TemporaryDirectory() as root:
            names = []
            for source in files:
                package = source.split()[1]
                path = Path('internal', package, 'main.go')
                (Path(root)/path).parent.mkdir(parents=True)
                (Path(root)/path).write_text(source)
                names.append(path)
            raw = subprocess.check_output([binary, *names], cwd=root)
        records = [json.loads(line) for line in raw.splitlines()]
        self.records = records
        functions = {fn['Name']: dict(fn, file=record['File'])
                     for record in records for fn in record['Functions'] or []}
        self.edges, self.findings = [], []

        def edge(src, dst, kind, loc):
            self.edges.append((src, dst, kind))
            return {}

        def emit(rule, subject, *args, **kw):
            self.findings.append((rule, subject))

        return callbacks.analyze(records, functions, {}, edge, emit)

    def test_fields_and_forwarded_arguments(self):
        sites = self.scan("""package users
type Handler struct { Reserve, Done func() }
func (h *Handler) Register(){ forward(h.Reserve); h.Done() }
func forward(f func()){ use(f) }
func use(action func()){ action() }
""", """package app
import "project-alpha/internal/users"
type Other struct{ Reserve func() }
func unrelated(){}
func done(){}
func assemble(h *users.Handler, other *Other) {
    other.Reserve = unrelated
    h.Reserve = func(){ save() }
    h.Done = done
}
func save(){}
""")
        self.assertEqual(len(sites), 2)
        self.assertIn(('users.use', 'app.assemble#h.Reserve', 'callback'), self.edges)
        self.assertIn(('users.Handler.Register', 'app.done', 'callback'), self.edges)
        self.assertIn(('app.assemble', 'app.done', 'register'), self.edges)
        self.assertFalse(any(e[0] == 'app.assemble' and e[2] == 'callback' for e in self.edges))
        self.assertFalse(self.findings)

    def test_interface_implementation_bound_by_field_and_type_assertion(self):
        self.scan("""package demo
type Module interface{Serve()}
type A struct{}
type B struct{}
func (a A) Serve(){}
func (a A) Reconcile(){}
func (b B) Serve(){}
type Modules struct{ Storage,Other Module }
func newA() *A { return &A{} }
func initModules() Modules {return Modules{Storage:newA(),Other:B{}}}
func (m Modules) Run(){
    m.Storage.Serve()
    if x,ok:=m.Storage.(interface{Reconcile()});ok { x.Reconcile() }
}
""")
        self.assertIn(('demo.Modules.Run', 'demo.A.Serve', 'callback'), self.edges)
        self.assertIn(('demo.Modules.Run', 'demo.A.Reconcile', 'callback'), self.edges)
        self.assertFalse(any(e[1] == 'demo.B.Serve' for e in self.edges))
        self.assertFalse(self.findings)

    def test_incomplete_and_multiple_bindings_are_not_definite(self):
        sites = self.scan("""package demo
type Handler struct{ First, Second, Missing func() }
func a(){}
func b(){}
func external() func()
func connect(h *Handler) {
    h.First = a
    h.First = b
    h.Second = a
    h.Second = external()
}
func (h *Handler) Run(){ h.First(); h.Second(); h.Missing() }
""")
        self.assertEqual([s['status'] for s in sites], ['ambiguous', 'unknown', 'unknown'])
        self.assertEqual(sites[0]['targets'], ['demo.a', 'demo.b'])
        self.assertEqual(sites[1]['targets'], ['demo.a'])
        self.assertNotIn('callback', [kind for _, _, kind in self.edges])
        self.assertIn(('CALLBACK_AMBIGUOUS', 'demo.Handler.First'), self.findings)
        self.assertIn(('CALLBACK_UNKNOWN', 'demo.Handler.Missing'), self.findings)

    def test_bound_runner_dispatches_another_callback(self):
        self.scan("""package demo
type App struct {run func(func())}
type Impl struct{}
func (Impl) Invoke(tool func()){tool()}
func wire() App{return App{run:Impl{}.Invoke}}
func (a App) Handle(){a.run(func(){ save() })}
func save(){}
""")
        self.assertIn(('demo.App.Handle', 'demo.Impl.Invoke', 'callback'), self.edges)
        self.assertIn(('demo.Impl.Invoke', 'demo.App.Handle#a.run.arg0', 'callback'), self.edges)
        self.assertFalse(self.findings)

    def test_optional_callback_guards_are_per_invocation(self):
        sites = self.scan("""package demo
func first() bool {return true}
func second() bool {return false}
func unknown() func() bool
func setup(){
    pair(nil); pair(first)
    guard(nil); guard(first); guard(second)
    missing(nil); missing(first); missing(unknown())
    overwritten(first)
    escaped(first)
    other(first, nil); other(first, second)
}
func pair(f func() bool) {if f != nil {f()}; f()}
func guard(f func() bool) bool {return nil != f && !f()}
func missing(f func() bool) {if f != nil {f()}}
func overwritten(f func() bool) {if f != nil {f=nil; f()}}
func escaped(f func() bool) {p:=&f; if f != nil {*p=nil; f()}}
func other(f, g func() bool) {if f != nil {g()}}
""")
        self.assertEqual([s['status'] for s in sites],
                         ['resolved', 'unknown', 'ambiguous', 'unknown', 'unknown', 'unknown', 'unknown'])
        self.assertEqual(sites[0]['targets'], ['demo.first'])
        self.assertEqual(sites[2]['targets'], ['demo.first', 'demo.second'])
        self.assertTrue(sites[3]['gaps'])

    def test_nil_and_indexed_dispatch_are_unresolved(self):
        sites = self.scan("""package demo
func ready(){}
func run(flag bool, table map[string]func()) {
 f:=ready
 if flag {f=nil}
 f()
 table["x"]()
}
""")
        self.assertEqual([s['status'] for s in sites], ['unknown', 'unknown'])
        self.assertEqual(sites[0]['targets'], ['demo.ready'])
        self.assertTrue(any(gap.startswith('nil:') for gap in sites[0]['gaps']))
        self.assertIn('indirect-expression', sites[1]['gaps'])

    def test_registry_table_does_not_pick_an_arbitrary_entry(self):
        sites = self.scan("""package demo
type Upgrade struct {Apply func()}
var stages=[]Upgrade{{Apply:first},{Apply:second}}
func first(){}
func second(){}
func migrate(stage Upgrade){stage.Apply()}
""")
        self.assertEqual(sites[0]['targets'], ['demo.first', 'demo.second'])
        self.assertEqual(sites[0]['status'], 'ambiguous')
        self.assertNotIn('callback', [kind for _, _, kind in self.edges])

    def test_returned_closure_runs_on_invocation_not_on_creation(self):
        sites = self.scan("""package demo
func acquire() (int,func(),error) { return 0,func(){ release() },nil }
func release(){}
func use(){ _,unlock,_:=acquire(); defer unlock() }
""")
        self.assertEqual(len(sites), 1)
        self.assertIn(('demo.use', 'demo.acquire#return1', 'callback'), self.edges)
        functions = {f['Name']: f for f in self.records[0]['Functions']}
        self.assertFalse(functions['demo.acquire']['Calls'])
        self.assertEqual(functions['demo.acquire#return1']['Calls'][0]['Target'], 'demo.release')

    def test_transactions_keep_distinct_effects(self):
        sites = self.scan("""package journal
import q "database/sql"
type Session struct{}
func (d Session) Within(work func(*q.Tx)){ work(nil) }
""", """package app
import "project-alpha/internal/journal"
import "database/sql"
func changeA(*sql.Tx){}
func changeB(*sql.Tx){}
func saveA(d journal.Session){ d.Within(changeA) }
func saveB(d journal.Session){ d.Within(changeB) }
func saveC(d journal.Session){ d.Within(func(tx *sql.Tx){ inlineWork() }) }
func inlineWork(){}
""")
        self.assertEqual(len(sites), 2)
        self.assertIn(('app.saveA', 'app.changeA', 'callback'), self.edges)
        self.assertIn(('app.saveB', 'app.changeB', 'callback'), self.edges)
        self.assertNotIn(('app.saveA', 'app.changeB', 'callback'), self.edges)

    def test_query_and_lock_rules_follow_calls_not_registration(self):
        self.scan("""package demo
import "sync"
import "net/http"
type Handler struct {Hook func(); mu sync.Mutex}
func getHandler() Handler{return Handler{Hook:func(){ send("PUT","/api/task") }}}
func send(method, path string){req,_:=http.NewRequest(method,path,nil);http.DefaultClient.Do(req)}
func (h Handler) probe(){h.mu.Lock(); defer h.mu.Unlock(); h.Hook()}
""")
        rules = json.loads(Path(__file__).with_name('rules.json').read_text())
        report = graph.analyze(self.records, [], rules)
        hits = {(x['rule'], x['subject']): x for x in report['findings']}
        self.assertNotIn(('READ_WRITE', 'demo.getHandler'), hits)
        for key in [('READ_WRITE', 'demo.Handler.probe'), ('LOCK_IO', 'demo.Handler.probe / h.mu')]:
            self.assertEqual([e['kind'] for e in hits[key]['paths'][0]], ['callback', 'http'])

    def test_inline_argument_scoped_to_invocation(self):
        self.scan("""package demo
type Hook func()
type Handler struct{ hook Hook }
func newHandler(arg Hook) Handler{return Handler{hook:arg}}
func makeHandler() Handler {return newHandler(func(){ save() })}
func save(){}
func (h Handler) Go(){go h.hook()}
""")
        self.assertIn(('demo.Handler.Go', 'demo.makeHandler#demo.newHandler.arg0', 'spawn'), self.edges)
        self.assertFalse(self.findings)
