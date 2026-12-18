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
            report = graph.analyze(records, sources, rules)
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
