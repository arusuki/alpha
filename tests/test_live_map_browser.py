"""One committed view per refresh, with opt-in sync only in an open directory."""
import json
from pathlib import Path
from urllib.parse import urlparse, parse_qs

from playwright.sync_api import sync_playwright, expect
from browser_support import NodeHandler, NODE_PATH, launch_options, start_server, snapshot_view

gib = 1024**3
record = 'a'*32
sample = json.loads((Path(__file__).parent/'fixtures/snapshot.json').read_text())
sample.update(job_id=record, revision=0, scan={'omitted_references': 0})


def node(path, size, children=None, **extra):
    return dict(name=path.split('/')[-1], path=path, kind='directory', allocated=size*gib,
                apparent=size*gib, files=1, errors=0, children=children or [], **extra)


data = node('/data', 30, omitted_entries=100)
host = node('/host-data', 30, omitted_entries=100)
sample['tree'] = node('@root', 60, [data, host])
sample['tree'].update(kind='root', name='已扫描存储')
container = sample['containers'][0]
container.update(upper_path='/data', mounts=[], log_path=None, writable_layer=dict(
    allocated=30*gib, apparent=30*gib, status='complete', permission_denied=False))
sample['containers'] = [container]
sample['resources'] = [dict(path='/data', kinds=['writable'], containers=[container['id']])]
sample['filesystems'] = [dict(device='1', mount='/', fs='ext4', total=100*gib, used=70*gib,
                              available=30*gib, scanned=60*gib, unexplained=10*gib)]
base = dict(id=record, status='completed', trigger='manual', created_at=1, finished_at=2,
            created_by='admin', allocated=60*gib, config={}, snapshot_revision=0)
state = dict(recent=[base], record_revision=0, active=None, latest=base, interval_minutes=0, scan_mode='normal')
requests, scans = [], []


def finish(parent):
    job = state['active']
    assert job['incremental_path'] == parent['path']
    path = parent['path']
    parent.update(omitted_entries=0, children=[
        node(path+'/MNIST-v2', 20, omitted_entries=40),
        node(path+'/images', 5, omitted_entries=10),
        node(path+'/models', 5, omitted_entries=8)])
    sample['revision'] += 1
    sample['updated_at'] = '2026-09-13T12:00:00Z'
    job.update(status='completed', finished_at=4)
    state['directory_job'] = job
    state['active'] = None
    state['record_revision'] = base['snapshot_revision'] = sample['revision']


class Handler(NodeHandler):
    def do_GET(self):
        if self.control_request():
            return
        parsed = urlparse(self.path)
        requests.append(parsed.path)
        if parsed.path == '/api/session':
            return self.respond(dict(user=dict(id='admin', username='admin', role='admin'), csrf='test'))
        if parsed.path == '/api/state':
            return self.respond(state)
        if parsed.path.endswith('/view'):
            return self.respond(snapshot_view(sample, parse_qs(parsed.query).get('path', [''])[0]))
        return self.serve_asset()

    def do_POST(self):
        if not self.path.endswith('/expand'):
            return self.send_error(404)
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        scans.append(body)
        job = dict(id='b'*32, status='running', trigger='incremental', created_at=3, created_by='admin',
                   base_job_id=record, incremental_path=body['path'],
                   progress=dict(entries=100, phase='directory'))
        state.update(active=job, directory_job=None)
        self.respond(job, 202)


server = start_server(Handler)
try:
    with sync_playwright() as p:
        browser = p.chromium.launch(**launch_options())
        page = browser.new_page(viewport=dict(width=1440, height=1000))
        errors = []
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.goto('http://127.0.0.1:'+str(server.server_port)+NODE_PATH)
        page.locator('.platform-nav [data-page=overview]').click()
        page.wait_for_function('platform.loaded!==null && !platform.resultLoad')
        expect(page.locator('#taskScanned')).to_have_text('60 GiB')
        expect(page.locator('#taskCapacityNote')).to_contain_text('30 GiB')
        page.locator('#containerChart [data-container]').first.click()
        gray = page.locator('.map-tile').filter(has_text='子目录待分析的历史占用')
        gray.click()
        expect(page.locator('#directoryStatus')).to_contain_text('100 项已遍历')
        assert page.evaluate('snapshot.revision') == 0
        expect(gray).to_contain_text('30 GiB')
        expect(page.locator('#refreshDirectory')).to_be_disabled()
        page.locator('#mapSearch').fill('MNIST')
        finish(data)
        page.wait_for_function('snapshot.revision===1 && !platform.changesLoad')
        expect(page.locator('#mapSearch')).to_be_focused()
        expect(page.locator('#mapSearch')).to_have_value('MNIST')
        expect(page.locator('.map-tile')).to_contain_text('66.7%')
        page.locator('#mapSearch').fill('')
        expect(page.locator('.map-tile')).to_have_count(3)
        sync = page.locator('#directorySync')
        expect(sync).not_to_be_checked()
        sync.check()
        page.evaluate('syncState()')
        assert len(scans) == 1
        page.evaluate('''() => {
            explorer.sync.next=0;
            Object.defineProperty(document,'hidden',{value:true,configurable:true});
            syncOpenDirectory();
            delete document.hidden;
            platform.active={status:'running'};
            syncOpenDirectory();
            platform.active=null;
        }''')
        assert page.evaluate('explorer.sync.next') == 0
        assert len(scans) == 1
        page.evaluate('syncState()')
        expect(page.locator('#directoryStatus')).to_contain_text('100 项已遍历')
        assert scans[-1] == dict(path='/data', revision=1, depth=3)
        page.evaluate('syncState()')
        assert len(scans) == 2
        finish(data)
        page.wait_for_function('snapshot.revision===2 && !platform.changesLoad')
        expect(sync).to_be_checked()
        page.locator('.map-tile').filter(has_text='MNIST-v2').click()
        expect(page.locator('.map-tile')).to_contain_text('20 GiB')
        expect(sync).not_to_be_checked()
        page.locator('[data-storage-up]').click()
        expect(sync).not_to_be_checked()
        page.keyboard.press('Escape')
        page.locator('.host-explorer-entry').click()
        page.locator('.map-tile').filter(has_text='/host-data').click()
        page.locator('#refreshDirectory').click()
        expect(page.locator('#directoryStatus')).to_contain_text('100 项已遍历')
        finish(host)
        page.wait_for_function('snapshot.revision===3')
        assert page.evaluate('selected===HOST')
        expect(page.locator('#directoryMap')).to_contain_text('MNIST-v2')
        page.set_viewport_size(dict(width=390, height=844))
        assert page.locator('#containerDialog').evaluate('(e)=>e.scrollWidth<=e.clientWidth')
        assert not any(r.endswith(('/snapshot', '/changes', '/events')) for r in requests)
        assert not errors, errors
        browser.close()
        print('Directory refresh, idle sync, navigation, mobile and version polling passed.')
finally:
    server.shutdown()
