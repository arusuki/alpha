"""Unknown packages and resources must be analyzable without business policy."""
import json
from pathlib import Path
import subprocess
import tempfile
import unittest

import gate
import graph
import organization

HERE = Path(__file__).resolve().parent
BINARY = Path('bin/archcheck').resolve()


class RelationsTest(unittest.TestCase):
    def scan(self, files, **options):
        # No application contracts are needed for these inference rules.
        rules = dict(json.loads((HERE/'rules.json').read_text()), **options)
        with tempfile.TemporaryDirectory() as tmp:
            for name, text in files.items():
                path = Path(tmp)/name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(text)
            go = [name for name in files if name.endswith('.go')]
            output = subprocess.check_output([BINARY, *go], cwd=tmp)
            records = [json.loads(line) for line in output.splitlines()]
            sources = [Path(name) for name in files if name not in go]
            prod = [r for r in records if not r['File'].endswith('_test.go')]
            tests = [r for r in records if r['File'].endswith('_test.go')]
            with gate.in_tree(Path(tmp)):
                report = graph.analyze(prod, sources, rules, tests, [p for p in sources if p.suffix == '.py'])
        self.findings = report['findings']
        self.edges = report['edges']
        return {f['rule']: f for f in report['findings']}

    def test_publication_before_commit(self):
        files = {'internal/pay/tx.go': '''package pay
import db "database/sql"
type Cache struct { items map[int]int; wake chan int; version int }
func atomic(run func(*db.Tx) error) error {return run(nil)}
func register(run func(*db.Tx) error) {}
func (v *Cache) apply() error {
    scratch := map[int]int{}
    register(func(*db.Tx) error {close(v.wake); return nil})
    err := atomic(func(t *db.Tx) error {
        scratch[7]++
        { v := Cache{}; delete(v.items,1) }
        defer func(){scratch[0]++}()
        EFFECT
        _, e := t.Exec("UPDATE receipts SET value=3")
        return e
    })
    if err!=nil{return err}
    v.items = scratch
    v.wake <- 1
    return nil
}''', 'internal/pay/schema.sql': 'CREATE TABLE receipts(value INTEGER);'}
        name = 'internal/pay/tx.go'
        template = files[name]
        files[name] = template.replace('EFFECT', 'delete(v.items,2); v.items[1]=3; v.version=4; select{case v.wake<-2:default:}')
        hit = self.scan(files)['TX_PUBLISH']
        self.assertEqual((hit['subject'], hit['score']), ('pay.Cache.apply', 4))
        self.assertIn('v.items', hit['detail'])
        self.assertIn('v.wake', hit['detail'])
        files[name] = template.replace('EFFECT', '')
        self.assertNotIn('TX_PUBLISH', self.scan(files))

    def test_named_transaction_follows_actual_argument(self):
        files = {
            'internal/pay/store.go': '''package pay
import "database/sql"
type Cache struct { rev int }
func (c *Cache) write(*sql.Tx) error {c.rev++; return nil}
func (c *Cache) read(*sql.Tx) error {return nil}
''',
            'internal/pay/batch.go': '''package pay
import "database/sql"
func atomic(fn func(*sql.Tx)error) error {return fn(nil)}
func save(c *Cache) error {return atomic(c.write)}
func load(c *Cache) error {return atomic(c.read)}''',
        }
        self.scan(files)
        hits = [f for f in self.findings if f['rule']=='TX_PUBLISH']
        self.assertEqual([f['subject'] for f in hits], ['pay.save'])
        self.assertEqual(hits[0]['locations'], ['internal/pay/batch.go:4', 'internal/pay/store.go:4'])

    def test_acknowledgement_requires_related_work_and_unchecked_error(self):
        source = '''package billing
import errs "errors"
func work() error { db.Query("SELECT phase FROM receipts"); return nil }
func cleanup() error { db.Exec("DELETE FROM receipts"); return nil }
func other() error { db.Query("SELECT phase FROM archive"); return nil }
func finish() error { db.Exec("UPDATE receipts SET phase='done' WHERE phase='active'"); return nil }
func reconcile(cancelled bool) error { BODY }
'''
        def scan(body):
            return self.scan({
                'internal/billing/events.go': source.replace('BODY', body),
                'internal/billing/schema.sql': 'CREATE TABLE receipts(phase TEXT); CREATE TABLE archive(phase TEXT);',
            })
        for body in [
            'e:=work(); if cancelled{return e}; return errs.Join(e,finish())',
            'return errs.Join(work(),finish())',
            'e:=work(); done:=finish(); return errs.Join(e,done)',
            'e:=work(); finish(); return e',
        ]:
            with self.subTest(body=body):
                hit = scan(body)['STATE_ACK_ERROR']
                self.assertEqual(hit['subject'], 'billing.work / receipts.phase')
                self.assertIn('billing.finish', hit['detail'])
        inline = '''e:=cleanup()
            _,done:=db.Exec("UPDATE receipts SET phase='done' WHERE phase='active'")
            return errs.Join(e,done)'''
        self.assertEqual(scan(inline)['STATE_ACK_ERROR']['subject'], 'billing.cleanup / receipts.phase')
        for body in [
            'e:=work(); if e!=nil{return e}; return finish()',
            'e:=work(); if e==nil{return finish()}; return e',
            'e:=other(); return errs.Join(e,finish())',
            'if cancelled{return work()}; return finish()',
            'e:=work(); return errs.Join(e,other())',
        ]:
            with self.subTest(body=body):
                self.assertNotIn('STATE_ACK_ERROR', scan(body))

    def test_trigger_copy_requires_reciprocal_column_pair(self):
        ddl = '''
CREATE TABLE original(id INTEGER PRIMARY KEY, title TEXT, memo TEXT);
CREATE TABLE mirror(id INTEGER PRIMARY KEY, label TEXT);
CREATE TRIGGER forward AFTER UPDATE ON original WHEN NEW.title <> 'begin' BEGIN
  INSERT INTO mirror(id,label) VALUES(NEW.id,NEW.title)
  ON CONFLICT(id) DO UPDATE SET label=excluded.label;
END;
CREATE TRIGGER backward AFTER UPDATE ON mirror BEGIN
  UPDATE original SET "title" = NEW."label" WHERE id=NEW.id;
END;'''
        files = {'internal/catalog/catalog.go':'package catalog', 'internal/catalog/schema.sql':ddl}
        self.assertEqual(self.scan(files)['DB_MIRROR']['subject'], 'mirror.label ↔ original.title')
        for alt in ['memo = NEW.label', 'title = upper(NEW.label)', "title = 'NEW.label'"]:
            files['internal/catalog/schema.sql'] = ddl.replace('"title" = NEW."label"', alt)
            self.assertNotIn('DB_MIRROR', self.scan(files))

    def test_field_method_and_external_direct_call(self):
        template = '''package catalog
type Store struct{}
func (s Store) persist(){}
func (s Store) internal(){s.persist()}
type Hooks struct{ save func() }
func setup(s Store) Hooks {return Hooks{save:s.persist}}
func invoke(h Hooks){h.save()}
func use(s Store){DIRECT}
'''
        def scan(code):
            return self.scan({'internal/catalog/store.go':template.replace('DIRECT', code)})
        self.assertEqual(scan('s.persist()')['CALLBACK_MIXED']['subject'], 'catalog.Hooks.save / catalog.Store.persist')
        self.assertNotIn('CALLBACK_MIXED', scan('s.internal()'))
        self.assertNotIn('CALLBACK_MIXED', scan('h:=setup(s); h.save=s.internal; s.persist()'))

    def test_new_table_external_read_and_query_interface(self):
        files = {
            'internal/billing/schema.sql': 'CREATE TABLE invoices (id INTEGER, amount INTEGER);',
            'internal/billing/data.go': '''package billing
func Save(){db.Exec("UPDATE invoices SET amount = ?")}
func Amount(){db.Query("SELECT amount FROM invoices")}''',
            'internal/alerts/list.go': 'package alerts; func notify(){db.Query("select i.amount from invoices i")}',
        }
        rule = self.scan(files)['DB_BOUNDARY']
        self.assertEqual(rule['subject'], 'db:invoices / alerts → billing')
        self.assertEqual(rule['writers'], ['billing.Save'])
        files['internal/alerts/list.go'] = '''package alerts
import "project-alpha/internal/billing"
func notify(){billing.Amount()}'''
        self.assertNotIn('DB_BOUNDARY', self.scan(files))
        index = organization.index(self.edges)
        self.assertIn('billing.Amount', organization.describe(index['db:invoices']))
        self.assertEqual(list(organization.affected(index, {'internal/billing/data.go':[(2,2)]})),
                         ['db:invoices'])

    def test_renamed_state_alias_shadow_and_local_objects(self):
        for store in ['cart', 'shipment']:
            with self.subTest(store=store):
                files = {
                    'internal/alpha/main.go': 'package alpha',
                    'dist/a.js': f'const {store}={{items:[]}}; function add(){{{store}.items.push(1)}}',
                    'dist/b.js': f'const alias={store}; function clear(){{alias["items"]=[]}}',
                }
                self.assertIn(store+'.items', self.scan(files)['JS_SHARED']['subject'])
                files['dist/b.js'] = f'function clear({store}){{{store}.items=[]}}'
                self.assertNotIn('JS_SHARED', self.scan(files))
                files['dist/b.js'] = f'function clear(){{const {store}={{}}; {store}.items=[]}}'
                self.assertNotIn('JS_SHARED', self.scan(files))

    def test_new_family_linked_across_packages(self):
        files = {
            'internal/links/routes.go': '''package links
import "regexp"
var Invoice = regexp.MustCompile(`^/api/invoices/([0-9]+)(/send|/archive)?$`)''',
            'internal/billing/serve.go': '''package billing
import "project-alpha/internal/links"
func router(path string){p:=links.Invoice.FindStringSubmatch(path); handle(p[2])}
func handle(op string){switch op {case "/send","/archive":}}''',
            'dist/orders.js': "const base='/api/invoices/'+encodeURIComponent(id); fetch(base+'/send');",
        }
        self.assertEqual(self.scan(files)['API_CONTRACT']['subject'], '/api/invoices/{id}/archive')
        files['dist/orders.js'] += "request(base+'/archive?confirmed=1');"
        self.assertNotIn('API_CONTRACT', self.scan(files))
        files['internal/billing/serve.go'] = files['internal/billing/serve.go'].replace(',"/archive"', '')
        self.assertIn('处理函数', self.scan(files)['API_CONTRACT']['detail'])

    def test_arithmetic_overlap_and_plain_pass_through(self):
        files = {
            'internal/finance/data.go': '''package finance
func values(){_ = map[string]int{"tax":1,"rate":2,"due":3,"paid":4}}''',
            'dist/invoices.js': 'function calc(){let tax=0,due=0;tax+=1;due+=2;return {tax,rate,due,paid}}',
        }
        self.assertIn('CLIENT_MODEL', self.scan(files))
        files['dist/invoices.js'] = 'function view(){return {tax,rate,due,paid}}'
        self.assertNotIn('CLIENT_MODEL', self.scan(files))

    def test_multiple_resource_roots_and_renamed_registry(self):
        files = {
            'internal/a/main.go': 'package a',
            'dist/orders.js': '''function features(){return {cart:window.CartUI, missing:window.FutureUI}}
window.CartUI={open(){}};
fetch('/api/invoices');fetch('/api/alerts');fetch('/api/alerts/x');''',
        }
        findings = self.scan(files, max_api_domains=1)
        self.assertIn('FutureUI', findings['UI_REGISTRY']['detail'])
        self.assertEqual(findings['JS_API_HUB']['score'], 2)
        files['dist/orders.js'] += 'window.FutureUI={open(){}};'
        self.assertNotIn('UI_REGISTRY', self.scan(files,max_api_domains=2))

    def test_free_helper_does_not_hide_field_usage(self):
        files = {
            'internal/queue/run.go': 'package queue; type Queue struct{size int};func(q *Queue) Push(){q.size++}',
            'internal/queue/pop.go': 'package queue; func pop(q *Queue){q.size--}',
        }
        hub = self.scan(files, hub_methods=2,hub_files=2)['HUB']
        self.assertEqual(hub['field_users']['size'], ['queue.Queue.Push','queue.pop'])

    def test_route_counts_functions_not_sites_or_constants(self):
        files = {'internal/news/router.go': '''package news
const feed = "/api/feed"
func list(){ log("/api/feed", "/api/feed") }
func serve(){ log(`/api/feed`) }
func worker(){ log(feed) }'''}
        self.assertNotIn('ROUTE', self.scan(files))
        files['internal/news/router.go'] += '\nfunc other(){log("/api/feed")}'
        self.assertEqual(self.scan(files)['ROUTE']['score'], 3)

    def test_method_delegation_test_only_then_production(self):
        files = {
            'internal/links/api.go': 'package links; const Route = "/api/invoices"',
            'internal/invoices/router.go': '''package invoices
import ("net/http"; "project-alpha/internal/links")
func serve(w http.ResponseWriter, req *http.Request) (int,any,error) {
    switch req.URL.Path { case links.Route: return handle(req) }
    return 404,nil,nil
}
func handle(req *http.Request) (int,any,error) {
    switch req.Method {case http.MethodGet: return 200,nil,nil
                      case "POST": return 201,nil,nil}
    return 405,nil,nil
}''',
            'dist/page.js': """const opts={method:'POST'};
                fetch('/api/invoices?limit=5',opts); apiURL('/api/invoices');""",
            'internal/invoices/router_test.go': '''package invoices
import ("net/http"; "project-alpha/internal/links")
func check(){expect(http.StatusOK,http.MethodGet,links.Route);http.Get(links.Route)}''',
        }
        issue = self.scan(files)['API_UNUSED']
        self.assertEqual(issue['subject'], 'GET /api/invoices')
        self.assertIn('internal/invoices/router_test.go:3', issue['locations'])
        files['internal/invoices/router_test.go'] = 'package invoices; func deny(){check(405,"GET","/api/invoices")}'
        self.assertFalse(any('_test.go' in x for x in self.scan(files)['API_UNUSED']['locations']))
        files['dist/page.js'] += "fetch('/api/invoices');"
        self.assertNotIn('API_UNUSED', self.scan(files))

    def test_hint_is_exact_not_a_method_or_implementation_waiver(self):
        files = {'internal/stock/api.go': '''package stock
import "net/http"
func serve(r *http.Request){
    path, verb := r.URL.Path, r.Method
    if path == "/api/orders" && (verb=="GET" || verb=="PUT"){run()}
}
// archcheck:external PUT /api/orders
'''}
        self.assertEqual(self.scan(files)['API_UNUSED']['subject'], 'GET /api/orders')
        files['dist/ui.js'] = "fetch('/api/orders');fetch('/api/orders',{method:'PATCH'});"
        self.assertEqual(self.scan(files)['API_METHOD']['subject'], 'PATCH /api/orders')
        for bad in ('PUT /api/orders', 'GET /api/*', 'POST /api/orders', '/api/orders'):
            with self.subTest(bad=bad):
                changed = dict(files)
                changed['internal/stock/api.go'] += '// archcheck:external '+bad
                self.assertIn('API_HINT', self.scan(changed))

    def test_method_guard_callback_and_query_forwarding(self):
        files = {'internal/parcel/api.go': '''package parcel
import "net/http"
func handle(r *http.Request)(int,any,error){
    if r.URL.Path != "/api/parcel" || r.Method != "GET" { return 404,nil,nil }
    return 200,nil,nil
}
func send(method,path string) {
    req,_ := http.NewRequest(method,base+path,nil)
    http.DefaultClient.Do(req)
}
func bind(f func(string,string)){f("GET","/api/parcel")}
func boot(){bind(func(m,p string){send(m,p+"?key="+value)})}'''}
        self.assertNotIn('API_UNUSED', self.scan(files))
        self.assertIn('client', organization.index(self.edges)['GET /api/parcel'])
        files['internal/parcel/api.go'] = files['internal/parcel/api.go'].replace('http.DefaultClient.Do(req)','_ = req')
        self.assertIn('API_UNUSED', self.scan(files))

    def test_conditional_request_path_and_method_use_same_arm(self):
        files = {'internal/box/routes.go': '''package box
import "net/http"
func bind(){http.HandleFunc("POST /api/box",create)}''',
                 'dist/call.js': """api('/api/box'+(id?'/'+id:''),{method:id?'PUT':'POST'});"""}
        self.assertFalse(self.scan(files))
        self.assertNotIn('PUT /api/box', organization.index(self.edges))

    def test_stale_success_fixture_not_error_or_dynamic(self):
        files = {'internal/cart/api.go': '''package cart
import "net/http"
// archcheck:external GET /api/cart
func serve(r *http.Request)(int,any,error){
    if r.Method=="GET" && r.URL.Path=="/api/cart" {return 200,map[string]int{"total":2},nil}
    return 404,nil,nil
}''',
                 'tests/test_cart.py': '''raise RuntimeError("must never execute")
class Cart:
    def do_GET(self):
        if self.path == '/api/cart':
            self.respond(dict(error='gone'), 404)
            self.respond({**other, 'old': 1})
            return self.respond(dict(old=3))
'''}
        self.assertIn('old', self.scan(files)['API_MOCK']['subject'])
        self.assertEqual(len(self.findings), 1)
        files['tests/test_cart.py'] = files['tests/test_cart.py'].replace('old=3', 'total=3')
        self.assertFalse(self.scan(files))

    def test_permissions_need_a_real_resource_but_rejection_tests_do_not(self):
        files = {'internal/queue/api.go': 'package queue',
                 'internal/queue/api_test.go': '''package queue
func check(){
    assertStatus(t,send(t,"POST","/api/relay/"+id+"/api/stale",nil),403)
    expect(404,"POST","/api/gone")
    expect(405,"GET","/api/gone")
}'''}
        self.assertIn('POST /api/stale', self.scan(files)['API_TEST']['subject'])
        self.assertEqual(len(self.findings), 1)

    def test_only_test_references_do_not_count_as_production(self):
        files = {'internal/tool/lib.go': '''package tool
type Agent struct{}
func(Agent) Obsolete(){}
func(Agent) Keep(){}
func Start(){}
var callback = Agent{}.Keep''',
                 'cmd/tool-cli/main.go': '''package main
import "project-alpha/internal/tool"
func main(){tool.Start()}''',
                 'internal/tool/lib_test.go': '''package tool_test
import "project-alpha/internal/tool"
func test(){a:=tool.Agent{}; a.Obsolete();a.Keep();tool.Start();query("UPDATE ghost SET n=1")}'''}
        self.assertEqual(self.scan(files)['GO_TEST_ONLY']['subject'], 'tool.Agent.Obsolete')
        self.assertEqual(len(self.findings), 1)
        files['internal/tool/lib.go'] += '\ntype Worker interface{Obsolete()}\nvar worker Worker = Agent{}'
        self.assertFalse(self.scan(files))

    def test_script_surface_static_reads_shadowing_and_escape(self):
        files = {'internal/a/lib.go':'package a',
                 'dist/lib.js':'const View=(()=>{return {show,reset,extra}})();',
                 'dist/ui.js':'''(()=>{const {show:open}=View;open();View["reset"]();
function local(View){View.extra()}})();'''}
        self.assertIn('View.extra', self.scan(files)['JS_UNUSED']['subject'])
        self.assertEqual(len(self.findings), 1)
        files['dist/ui.js'] += 'View[method]();'
        self.assertFalse(self.scan(files))

    def test_entire_action_family_is_internal_until_declared(self):
        files = {'internal/orders/api.go': '''package orders
import "regexp"
var path = regexp.MustCompile(`^/api/orders/([0-9]+)(/pay|/void)$`)
func serve(url string){switch path.FindStringSubmatch(url)[2]{case "/pay","/void":}}
'''}
        self.scan(files)
        self.assertEqual({f['subject'] for f in self.findings},
                         {'/api/orders/{id}/pay', '/api/orders/{id}/void'})
        files['internal/orders/api.go'] += '// archcheck:external /api/orders/{id}/pay'
        files['dist/app.js'] = "fetch('/api/orders/123/void')"
        self.assertFalse(self.scan(files))
        files['internal/orders/api.go'] = files['internal/orders/api.go'].replace('"/pay",', '')
        self.assertEqual(set(self.scan(files)), {'API_CONTRACT', 'API_HINT'})

    def test_path_registration_and_successful_test_with_wrong_method(self):
        files = {'internal/stock/service.go': '''package stock
import "net/http"
func mux(){http.HandleFunc("/api/stock",read); http.HandleFunc("PUT /api/price",write)}''',
                 'dist/load.js': """fetch(apiURL('/api/price'),{method:'PUT'});""",
                 'internal/stock/service_test.go': '''package stock
func test(){expect(200,"GET","/api/price")}'''}
        hits = self.scan(files)
        self.assertEqual(hits['API_UNUSED']['subject'], '/api/stock')
        self.assertIn('GET /api/price', hits['API_TEST']['subject'])
        files['dist/load.js'] += "fetch('/api/stock')"
        files['internal/stock/service_test.go'] = 'package stock; func test(){expect(405,"GET","/api/price")}'
        self.assertFalse(self.scan(files))

    def test_dynamic_success_does_not_define_a_closed_response_shape(self):
        files = {'internal/book/lib.go': '''package book
import "net/http"
func handle(r *http.Request)(int,any,error) {
    if r.URL.Path == "/api/book" && r.Method == "GET" {
        if ready {return 200, other(),nil}
        return 200,map[string]int{"id":1},nil
    }
    return 404,nil,nil
}''',
                 'dist/book.js': "fetch('/api/book')",
                 'tests/test_book.py': '''class Reader:
    def do_GET(self):
        if self.path == '/api/book':
            return self.reply({'alternative':1})
'''}
        self.assertFalse(self.scan(files))
        files['internal/book/lib.go'] = files['internal/book/lib.go'].replace('if ready {return 200, other(),nil}', '')
        self.assertIn('API_MOCK', self.scan(files))
        files['tests/test_book.py'] = files['tests/test_book.py'].replace('1})', '1},status=403)')
        self.assertFalse(self.scan(files))

    def test_schema_owner_uses_only_direct_production_dml(self):
        files = {'internal/ddl/tables.sql': '''
CREATE TABLE invoices(id INTEGER PRIMARY KEY);
CREATE TABLE archived(id INTEGER);
CREATE TABLE shadow(id INTEGER);
CREATE VIEW report AS SELECT * FROM invoices;
CREATE TRIGGER copy AFTER INSERT ON invoices BEGIN INSERT INTO shadow VALUES(NEW.id); END;
''', 'internal/billing/write.go': '''package billing
func Add(){db.Exec("INSERT INTO invoices VALUES(1)")}'''}
        issue = self.scan(files)['DB_SCHEMA_OWNER']
        self.assertEqual(len([f for f in self.findings if f['rule'] == 'DB_SCHEMA_OWNER']), 1)
        self.assertEqual(issue['locations'], ['internal/ddl/tables.sql:2', 'internal/billing/write.go:2'])
        self.assertEqual(issue['node'], 'db:invoices')
        files['internal/service/list.go'] = 'package service; func list(){db.Query("SELECT * FROM report")}'
        self.assertEqual(set(self.scan(files)), {'DB_BOUNDARY'})
        files['internal/service/list.go'] = 'package service; func drop(){db.Exec("DELETE FROM invoices")}'
        self.assertIn('SHARED', self.scan(files))
        self.assertNotIn('DB_SCHEMA_OWNER', {f['rule'] for f in self.findings})

    def test_only_migration_reusing_the_same_ddl_exempts_owner(self):
        files = {
            'internal/ddl/tables.sql': 'CREATE TABLE invoices (id INTEGER);',
            'internal/ddl/other.sql': 'CREATE TABLE customers (id INTEGER);',
            'internal/ddl/init.go': '''package ddl
import "database/sql"
import _ "embed"
//go:embed tables.sql
var statements string
//go:embed other.sql
var other string
func install(tx *sql.Tx, v bool){
    var script string
    switch v {case true: script=statements; default: script=other}
    tx.Exec(script)
}
func migrate(tx *sql.Tx) {
    install(tx,true)
    tx.Query("PRAGMA foreign_key_check")
    tx.Exec("PRAGMA user_version=7")
}
''',
            'internal/app/write.go': 'package app;func persist(){db.Exec("DELETE FROM invoices")}',
        }
        self.assertNotIn('DB_SCHEMA_OWNER', self.scan(files))
        code = files['internal/ddl/init.go']
        for part in ['install(tx,true)', 'tx.Query("PRAGMA foreign_key_check")',
                     'tx.Exec("PRAGMA user_version=7")']:
            files['internal/ddl/init.go'] = code.replace(part, '')
            self.assertIn('DB_SCHEMA_OWNER', self.scan(files), part)

    def test_external_in_unrelated_file_never_suppresses_missing_client(self):
        files = {
            'internal/catalog/route.go': '''package catalog
import "net/http"
func serve(r *http.Request) {
    if r.URL.Path=="/api/catalog" && r.Method=="GET" { handle() }
}''',
            'internal/catalog/doc.go': 'package catalog\n// archcheck:external GET /api/catalog',
        }
        self.assertEqual(set(self.scan(files)), {'API_HINT', 'API_UNUSED'})
        files['internal/catalog/route.go'] = '''package catalog
import "regexp"
var route = regexp.MustCompile(`^/api/catalog/([0-9]+)(/pay|/refund)$`)
func serve(path string){switch route.FindStringSubmatch(path)[2]{case "/pay","/refund":}}
'''
        files['internal/catalog/doc.go'] = 'package catalog\n// archcheck:external /api/catalog/{id}/pay'
        self.assertEqual(set(self.scan(files)), {'API_HINT', 'API_CONTRACT'})
        self.assertEqual(len([f for f in self.findings if f['rule']=='API_CONTRACT']), 2)

    def test_schema_owner_inlined_declaration_and_dom_index(self):
        files = {
            'internal/ddl/init.go': 'package ddl; func initSchema(){tx.Exec("CREATE TABLE invoices (id INTEGER)")}',
            'internal/orders/work.go': 'package orders;func cancel(){db.Exec("DELETE FROM invoices")}',
        }
        self.assertEqual(self.scan(files)['DB_SCHEMA_OWNER']['locations'][0], 'internal/ddl/init.go:1')
        resources = organization.index([dict(kind='assign', to='dom:#form.hidden', loc='dist/a.js:3',
                                             **{'from': 'render'})])
        self.assertEqual(list(organization.affected(resources, {'dist/a.js': [(3, 3)]})), ['dom:#form.hidden'])

    def test_private_embeds_shells_and_parameters_share_single_hub_budget(self):
        files = {'internal/demo/service.go': '''package demo
import "net/http"
type inner struct{}
func (*inner) a(){}
func (*inner) b(){}
type Server struct{ inner; state int }
func (s *Server) work(){ req := request{s, nil}; req.run() }
type request struct { server *Server; r *http.Request }
func (q request) run(){ q.server.work() }
func increment(s *Server){ s.state++ }
func dispatch(s *Server){ s.work() }
func local(){ var s Server; s.state++ }
'''}
        hit = self.scan(files, hub_max_methods=6)['HUB']
        self.assertEqual(hit['subject'], 'demo.Server')
        self.assertTrue({'demo.inner.a','demo.inner.b','demo.increment','demo.dispatch',
                         'demo.Server.work','demo.request.run'} <= set(hit['symbols']))
        self.assertNotIn('HUB', self.scan(files, hub_max_methods=7))
        files['internal/demo/service.go'] += 'type Second struct{ inner }'
        self.assertNotIn('HUB', self.scan(files, hub_max_methods=6))

    def test_absolute_hub_budget_does_not_drop_inner_or_cycle(self):
        data = {'internal/demo/service.go': '''package demo
type outer struct{ *core }
func (outer) run(){}
type core struct{ *outer }
func (core) a(){}
func (core) b(){}
'''}
        self.scan(data, hub_max_methods=2)
        self.assertEqual({f['subject'] for f in self.findings if f['rule']=='HUB'},
                         {'demo.outer', 'demo.core'})

    def test_field_access_does_not_promote_data_only_type_to_receiver(self):
        files = {
            'internal/demo/item.go': 'package demo; type Item struct{ name string }; func name(i Item)string{return i.name}',
            'internal/demo/format.go': 'package demo; func format(i Item)string{return i.name}',
        }
        self.assertNotIn('HUB', self.scan(files, hub_methods=2, hub_files=2))
        self.assertIn('HUB', self.scan(files, hub_max_methods=2))

    def test_predicate_cannot_justify_external_declaration(self):
        files = {'internal/policy/filter.go': """package policy
import "net/http"
// archcheck:external GET /api/secret
func allowed(r *http.Request)bool{
    if r.URL.Path=="/api/secret" && r.Method=="GET"{return true}
    return false
}"""}
        self.assertEqual(set(self.scan(files)), {'API_HINT'})
        self.assertFalse(any(e['kind']=='serve' for e in self.edges))
