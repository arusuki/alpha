"""Unknown packages and resources must be analyzable without business policy."""
import json
from pathlib import Path
import subprocess
import tempfile
import unittest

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
            sources = [Path(tmp)/name for name in files if name not in go]
            prod = [r for r in records if not r['File'].endswith('_test.go')]
            tests = [r for r in records if r['File'].endswith('_test.go')]
            report = graph.analyze(prod, sources, rules, tests, [p for p in sources if p.suffix == '.py'])
        self.findings = report['findings']
        self.edges = report['edges']
        return {f['rule']: f for f in report['findings']}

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
                 'dist/ui.js':'''const {show:open}=View;open();View["reset"]();
function local(View){View.extra()}'''}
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
