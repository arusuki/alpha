"""Exercise real Acorn output and Python findings for anonymous browser scripts."""
from pathlib import Path
import json
import tempfile
import unittest

import quality


class FrontendTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.rules = json.loads(Path(__file__).with_name('rules.json').read_text())

    def scan(self, *sources, **limits):
        paths = []
        for i, code in enumerate(sources):
            path = self.root / f'script{i}.js'
            path.write_text(code)
            paths.append(path)
        self.edges, self.findings = [], []

        def emit(rule, subject, score, locations, detail, **extra):
            self.findings.append(dict(rule=rule, subject=subject, score=score, locations=locations,
                                      detail=detail, **extra))

        _, self.reports = quality.analyze([], paths, dict(self.rules, **limits),
                                          lambda *edge: self.edges.append(edge), emit)

    def hits(self, rule):
        return [f for f in self.findings if f['rule'] == rule]

    def test_lifecycle_registry_across_files(self):
        modules = """
window.FirstUI = (() => ({open(){}, close(){}}))();
globalThis.SecondUI = {open(){}, ...unknown};
window.Third = (() => {
  const build = () => ({open(){}, reset(){}});
  return {...build()};
})();
window.FourthUI = {open(){}};
Object.assign(window.FourthUI, {reset(){}});
"""
        table = """function registry(){return {a:window.FirstUI, b:globalThis.SecondUI,
                    c:window.Third, d:window.FourthUI}}"""
        caller = """for(const [k, item] of Object.entries(registry())) item?.open?.();"""
        self.scan(caller, table, modules)
        issues = self.hits('UI_REGISTRY')
        self.assertEqual([(f['subject'], f['score']) for f in issues], [('FirstUI / lifecycle', 2)])
        self.assertTrue(self.reports[1]['registries'][0]['lifecycleConsumed'])
        self.assertEqual(sum(e[2] == 'register' for e in self.edges), 4)
        self.scan(table, modules)
        self.assertFalse(self.hits('UI_REGISTRY'))

    def test_api_ownership_and_non_lifecycle_tables(self):
        self.scan("""
(() => {
  const read = () => fetch('/api/summary');
  window.ReportUI = {read:()=>read()};
  window.EffectUI = {show(){}, hide(){}};
  window.PageUI = {open(){},reset(){}};
  const unrelated = {fake: window.ReportUI};
  for(const obj of Object.values({real:window.PageUI})) obj.reset();
})();
""")
        self.assertEqual([f['subject'] for f in self.hits('UI_REGISTRY')], ['ReportUI'])
        self.assertEqual([d['apiReachable'] for d in self.reports[0]['exportDetails']],
                         [True, False, False])

    def test_shadowed_browser_and_duplicate_exports(self):
        self.scan("""
function local(window,globalThis){window.PretendUI={open(){}};globalThis.XUI.reset()}
if (compact) window.ModeUI = {show(){}};
else globalThis.ModeUI = {hide(){}};
window['SameUI'] = {};
globalThis.SameUI = {};
""")
        self.assertEqual([d['name'] for d in self.reports[0]['exportDetails']],
                         ['ModeUI', 'ModeUI', 'SameUI', 'SameUI'])
        self.assertEqual([f['subject'] for f in self.hits('UI_REGISTRY')], ['SameUI / duplicate'])
        self.assertFalse(self.reports[0]['hooks'])

    def test_factory_initialization_and_closed_extensions(self):
        self.scan("""
window.LandingUI=(()=>{api('/api/init');return {render(){}}})();
window.BoxUI={open(){}};
Object.assign(window.BoxUI, unknown);
Object.values({box:window.BoxUI}).forEach(module=>module.reset());
window.name='first'; window.name='second';
""")
        self.assertEqual([f['subject'] for f in self.hits('UI_REGISTRY')], ['LandingUI'])

    def test_resolved_hooks_and_shadowed_alias(self):
        self.scan("""
window.Widget={open(){},reset(){}};
const pages={box:window.Widget};
function enter(){
  const w=globalThis['Widget'];
  w?.open?.(); window['ListUI']['reset']();
}
function shadow(window){ window.BogusUI.open() }
""", ui_calls=2)
        self.assertEqual([f['detail'] for f in self.hits('UI')], ['ListUI, Widget'])

    def test_scoped_requests_and_template_parameters(self):
        self.scan("""
const cache = new Map(), values = new Set();
cache.get('/api/cache');values.delete('/api/member');
const route = ready ? '/api/first' : '/api/second';
fetch(route, {method:ready?'POST':'GET'});
const path=(id,action)=>`/api/items/${encodeURIComponent(id)}/${action}`;
api(path(id,'move'), {method:'PUT'});
const target=action=>`/api/tasks/${current()}/${action}`;
api(target('status'));
client.get('/api/third');
""", max_api_domains=4)
        self.assertEqual([(path, methods) for _, path, _, methods in self.reports[0]['calls']], [
            ('/api/first', ['POST']), ('/api/second', ['GET']), ('/api/items/{}/move', ['PUT']),
            ('/api/tasks/{}/status', ['GET']), ('/api/third', ['GET'])])
        self.assertEqual([f['score'] for f in self.hits('JS_API_HUB')], [5])

    def test_private_globals_exclude_modules_dead_code_and_shadows(self):
        self.scan("""
const helper = () => 1;
const unused = () => 2;
let written;
written = 1;
var shared = helper();
function run(){return helper()}
run();
""", """console.log(shared);function shadow(helper){return helper()}""",
                  """export const view=()=>local();function local(){}""")
        self.assertEqual([f['fields'] for f in self.hits('JS_GLOBAL_LEAK')], [['helper', 'run']])

    def test_zero_consumer_closed_factory_is_reported_once(self):
        lib = "const Tools=(()=>({paint,clear}))();"
        self.scan(lib, "function local(Tools){Tools.paint()}")
        self.assertEqual([f['subject'].split(' / ')[1] for f in self.hits('JS_UNUSED')], ['Tools'])
        self.scan(lib, 'Tools.paint();')
        self.assertEqual([f['subject'].split(' / ')[1] for f in self.hits('JS_UNUSED')], ['Tools.clear'])
        self.scan(lib, 'Tools[choice]();')
        self.assertFalse(self.hits('JS_UNUSED'))

    def test_dom_writes_are_indexed_without_shared_state_errors(self):
        self.scan("""
document.getElementById('detail').hidden=true;
$('form').reset();
function local($){$('box').hidden=true}
""", """$('detail').hidden=false;""")
        self.assertEqual([e[1] for e in self.edges if e[1].startswith('dom:')],
                         ['dom:#detail.hidden', 'dom:#form.reset', 'dom:#detail.hidden'])
        self.assertFalse(self.hits('JS_SHARED'))

    def test_statement_density_and_stable_identity(self):
        row = "a();b();c();d();e();f();"
        body = row + "\n" + row + "g();\n"
        self.scan(body, packed_min_statements=6)
        before, = self.hits('JS_PACKED')
        self.assertEqual(before['score'], 3)
        self.assertEqual([p['count'] for p in before['lines']], [6, 7])
        self.scan("\n\n" + body, packed_min_statements=6)
        after, = self.hits('JS_PACKED')
        self.assertEqual((before['subject'], before['score']), (after['subject'], after['score']))
        self.assertNotEqual(before['locations'], after['locations'])
        self.scan(row, packed_min_statements=7)
        self.assertFalse(self.hits('JS_PACKED'))

    def test_sibling_blocks_for_headers_strings_and_empty_statements_do_not_add(self):
        self.scan("""
if (ready) {a();b();c()} else {e();f();g()}
for(let i=0;i<9;++i){a();b();c();}
const text=';;;;;';;;;;;
switch(k){case 1:a();b();c();break; default:a();b();}
""")
        self.assertFalse(self.hits('JS_PACKED'))
        self.assertEqual([r['count'] for r in self.reports[0]['packedLines']], [3, 3, 4])
        self.scan("//" + "🟡"*498 + "\n//" + "🟡"*499)
        issue, = self.hits('LONG_JS')
        self.assertEqual(issue['locations'], [str(self.root / 'script0.js') + ':2'])

    def test_recursive_poll_requires_an_actual_scheduled_network_cycle(self):
        self.scan("""
(() => {
  let timer;
  function plan(){timer=setTimeout(load,1000)}
  async function load(){try {await api('/api/pulse')} finally {plan()}}
  document.addEventListener('visibilitychange', () => {clearTimeout(notThisOne)});
  function tick(){setTimeout(tick,500);draw()}
  setTimeout(()=>fetch('/api/once'),500);
  setInterval(draw,50);
  function shadow(setTimeout,setInterval){
    function fake(){fetch('/api/fake');setTimeout(fake,1)}
    setInterval(()=>fetch('/api/fake'),2);
  }
})();
""")
        self.assertEqual(len(self.reports[0]['polls']), 1)
        issue, = self.hits('JS_POLL_LIFECYCLE')
        self.assertTrue(issue['subject'].endswith('/plan / timer'))

    def test_handle_identity_and_visible_guard(self):
        self.scan("""
(() => {
  const state={};
  state.good=setInterval(()=>fetch('/api/items'), 50);
  state.bad=window.setInterval(()=>fetch('/api/items'), 50);
  function pause(){ clearInterval(state.good) }
  document.addEventListener('visibilitychange', () => {
    if(document.hidden) pause();
    {const state={}; clearInterval(state.bad)}
  });
  function cycle(){
    fetch('/api/pulse');
    if(document.hidden||stopped)return;
    state.more=setTimeout(cycle, 2000);
  }
})();
""")
        self.assertEqual([(p['handle'], p['guarded']) for p in self.reports[0]['polls']],
                         [('state.good', True), ('state.bad', False), ('state.more', True)])
        self.assertEqual(len(self.hits('JS_POLL_LIFECYCLE')), 1)

    def test_factory_injected_request_and_cleanup_are_per_instance(self):
        factory = """
const Feed=(()=>{
  function make({request}){
    let timer;
    function loop(){request({mode:'snapshot'});timer=setTimeout(loop,1000)}
    function stop(){clearTimeout(timer)}
    return {open:loop,pause:stop};
  }
  return {make};
})();
"""
        self.scan(factory, """
const left=Feed.make({request: options=>fetch('/api/x',options)});
const right=Feed.make({request: options=>fetch('/api/y',options)});
const local=Feed.make({request: x=>paint(x)});
document.addEventListener('visibilitychange',()=>{if(document.hidden)left.pause()});
""")
        self.assertEqual([(p['instanceOf'], p['guarded']) for p in self.reports[1]['polls']],
                         [('left', True), ('right', False)])
        issue, = self.hits('JS_POLL_LIFECYCLE')
        self.assertTrue(issue['subject'].endswith(' / right'))
        self.assertEqual(issue['locations'], [str(self.root/'script1.js')+':3',
                                              str(self.root/'script0.js')+':5'])

    def test_factory_call_in_same_script_and_other_page(self):
        self.scan("""
(() => {
  function create({active,request}){
    const state={};
    function tick(){request('/api/next');if(active())state.timer=setTimeout(tick,500)}
    return {open:tick,reset(){clearTimeout(state.timer)}};
  }
  window.MonitorUI={create};
  if(root)Object.assign(window.MonitorUI,create({active:()=>enabled,request:path=>fetch(path)}));
})();
""", """
const view=MonitorUI.create({active:()=>enabled&&!document.hidden, request:path=>fetch(path)});
""")
        self.assertEqual([[p['guarded'] for p in r['polls']] for r in self.reports], [[False], [True]])
        issue, = self.hits('JS_POLL_LIFECYCLE')
        self.assertTrue(issue['locations'][0].endswith('script0.js:9'))

    def test_exported_instance_visibility_listener_and_wrong_branch(self):
        body = """
(() => {
  function build(){
    const state={};
    const later=window.setInterval;
    state.handle=later(()=>fetch('/api/events'), 5);
    const alias=state;
    return {pause(){clearInterval(alias.handle)}};
  }
  window.View={};
  Object.assign(window.View, build());
  document.addEventListener('visibilitychange',()=>{
    if(document.hidden)window.View.pause();
  });
})();
"""
        self.scan(body)
        self.assertEqual([p['guarded'] for p in self.reports[0]['polls']], [True])
        self.scan(body.replace('if(document.hidden)', 'if(!document.hidden)'))
        self.assertEqual(len(self.hits('JS_POLL_LIFECYCLE')), 1)

    def test_cross_script_call_and_constant_alias(self):
        self.scan("""
(() => {
  const data=window.ReaderUI;
  function loop(){data.read();setTimeout(()=>loop(), 1)}
})();
""", "globalThis.ReaderUI={read(){fetch('/api/x')}};")
        self.assertEqual(len(self.hits('JS_POLL_LIFECYCLE')), 1)
        self.scan('setInterval(()=>lookup(item),500);', 'function lookup(item){return item.name}')
        self.assertFalse(self.hits('JS_POLL_LIFECYCLE'))

    def test_unrelated_write_through_alias_and_static_key(self):
        self.scan("const store={}; const field='items'; store[field]=[];",
                  "(() => {const ref=store;ref.items.push(1)})();")
        issue, = self.hits('JS_SHARED')
        self.assertTrue(issue['subject'].startswith('store.items / '))
        self.scan("const store={};store.items=[];", "function update(store){store.items.push(1)}")
        self.assertFalse(self.hits('JS_SHARED'))
