"""Member status page: identity, node states, synchronous creation and stale responses."""
import copy
import json
import os
import threading
import time
from urllib.parse import urlsplit, parse_qs
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from playwright.sync_api import sync_playwright, expect
from browser_support import check_guide

repo = Path(__file__).resolve().parents[1]
member = 'a' * 32
username = 'alice'
token = 'b' * 64
password = 'Member-password-123'
endpoint = '/api/status/' + username
nodes = []
for index, (name, online, state) in enumerate([
    ('已有账号', True, 'ready'), ('可申请节点', True, 'unallocated'),
    ('离线节点', False, 'unallocated'), ('<img src=x onerror=alert(1)>', True, 'failed'),
    ('管理员分配', True, 'unallocated'), ('等待分配', True, 'pending'),
]):
    nodes.append(dict(allowed=True, node_id=str(index + 1) * 32, node_name=name, online=online, state=state,
                      internal_ip='10.0.0.' + str(11 + index), host='compute-one', container_count=5,
                      observed_at='', containers=[], container_id='', name='',
                      port=0, error='默认镜像不可用' if state == 'failed' else ''))
nodes[0].update(container_id='c' * 64, name='alpha-existing', port=2222,
                containers=[dict(id='c' * 64, name='alpha-existing', managed=True, state='running')])
nodes[4]['containers'] = [dict(id='d' * 64, name='manual-alice', state='running', managed=True)]
nodes[1]['candidates'] = [
    dict(id='f' * 64, name='pytorch-workspace', owner='legacy', claimed=False),
    dict(id='9' * 64, name='another-workspace', claimed_by='bob', claimed=True),
]
public_key = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f'
second_key = 'ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBIvR3cOir2XFsX4NiA4QO1JKQ7c87emaiV0rBXS3fiseEt0seHFTvuv2Tl0Zz5jQJS1Ko0oVLFAQZ4BtLtn6hKg='
member_keys = public_key
key_writes = []
writes = []
fail = True
hold = threading.Event()
started = threading.Event()
hold.set()
gpu_hold = threading.Event()
gpu_started = threading.Event()
gpu_hold.set()
gpu_fail = False
metrics_denied = False
gpu_calls = []
disk_calls = []
disk_hold = threading.Event()
disk_started = threading.Event()
disk_hold.set()
disk_fail = False


def disk_view(query):
    volume = dict(mount='/data', fs='ext4', total=8192, used=4096, available=4096)
    if query['node_id'] == [nodes[3]['node_id']]:
        return dict(targets=[], filesystems=[volume])
    groups = [
        dict(kind='owner', name='alice', allocated=128, lines=[
            dict(name='可写层', container='mine', source=0, allocated=128)]),
        dict(kind='owner', name='bob', allocated=1024, lines=[]),
        dict(kind='owner', name='未归属 · abcdef12', allocated=512, lines=[]),
    ] + [dict(kind='owner', name='member-'+str(i), allocated=256, lines=[]) for i in range(8)]
    usage = dict(revision='1', disks=[dict(volume, groups=groups, difference=384)])
    if 'usage' in query:
        assert query['usage'] == ['1'] and query['after'] == ['1'] and query['session'] == ['session']
        return usage
    if 'container' not in query:
        return dict(session='session', usage=usage,
                    targets=[dict(id='mine', owner='alice', sources=[dict(destination='/')])])
    rows=[dict(name='model.bin',kind='file',allocated=2048)] if 'path' in query else [
        dict(name='workspace',kind='directory',allocated=2048),dict(name='<img src=x onerror=alert(1)>',kind='file',allocated=1024)]
    return dict(entries=rows,observed_at=1800000000,measurement=dict(entries=rows,allocated=4096))


gpu_devices = [dict(uuid='GPU-1', index=0, name='NVIDIA Test GPU', utilization=42, memory_used_mib=1024,
                    memory_total_mib=24576, temperature=58, compute_mode='Default', mig=False,
                    processes=[dict(pid=1234, name='python train.py', kind='C', memory_mib=1024,
                                    container_id='bob-container', container='bob-workspace', owner='bob', started_at=time.time()-3600)]),
               dict(uuid='GPU-2', index=1, name='<img src=x onerror=alert(1)>', utilization=None,
                    memory_used_mib=None, memory_total_mib=None, temperature=None, compute_mode='Default', mig=False, processes=[])]


def gpu_overview(query):
    now = time.time()
    node_id = query['node_id'][0]
    end = min(float(query.get('end', [now])[0]), now)
    step = float(query.get('step', [60])[0])
    start = end - float(query.get('hours', [6])[0])*3600
    devices = [] if node_id == nodes[1]['node_id'] else copy.deepcopy(gpu_devices)
    stale = node_id == nodes[3]['node_id']
    for device in devices:
        device.update(state='unknown' if stale else 'busy' if device['processes'] else 'idle',
                      process_count=len(device['processes']), owners=sorted(set(p['owner'] for p in device['processes'])))
    return dict(now=now, sample_seconds=15,
                current=dict(at=now-120 if stale else now, stale=stale, devices=devices, error='采集异常' if stale else '', warning=''),
                history={'from': start, 'to': end, 'step': step, 'since': start,
                         'series': [dict(uuid=d['uuid'], name=d['name'], points=[dict(at=start, utilization=42, observed_seconds=step, owners={'bob':step}),dict(at=start+step, utilization=60, observed_seconds=step, owners={'alice':step,'bob':step})]) for d in devices],
                         'users': [dict(owner='bob', seconds=3600), dict(owner='alice', seconds=1800)] if devices else []})


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def send(self, code, value, content_type='application/json'):
        body = json.dumps(value).encode() if content_type == 'application/json' else value
        self.send_response(code)
        self.send_header('Content-Type', content_type)
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        try:
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def authorized(self):
        if self.headers.get('Authorization') != 'Bearer ' + token:
            self.send(401, dict(error='用户名或密码错误'))
            return False
        if not self.path.startswith(endpoint):
            self.send(403, dict(error='登录会话与页面使用者不匹配'))
            return False
        return True

    def do_GET(self):
        if urlsplit(self.path).path == endpoint + '/disk':
            if self.authorized():
                query = parse_qs(urlsplit(self.path).query)
                disk_calls.append(query)
                disk_started.set()
                disk_hold.wait(15)
                if metrics_denied:
                    self.send(403, dict(error='无权查看此节点的用量'))
                elif query['node_id'][0] == nodes[1]['node_id']:
                    self.send(404, dict(error='磁盘服务不可用'))
                elif query['node_id'][0] == nodes[2]['node_id']:
                    self.send(502, dict(error='节点不可达'))
                elif disk_fail:
                    self.send(503, dict(error='磁盘查询失败'))
                else:
                    self.send(200, disk_view(query))
            return
        if urlsplit(self.path).path == endpoint + '/gpu':
            if self.authorized():
                query = parse_qs(urlsplit(self.path).query)
                gpu_calls.append(query)
                gpu_started.set()
                gpu_hold.wait(15)
                if metrics_denied:
                    self.send(403, dict(error='无权查看此节点的用量'))
                elif query['node_id'][0] == nodes[2]['node_id']:
                    self.send(502, dict(error='节点不可达'))
                elif gpu_fail:
                    self.send(503, dict(error='GPU 查询失败'))
                else:
                    self.send(200, gpu_overview(query))
            return
        if self.path.startswith('/api/status/'):
            if self.authorized():
                self.send(200, dict(member_id=member, username='alice', ssh_public_key=member_keys, control=dict(status_url='http://100.64.0.2:9765/status/alice'), access=dict(key_state='ready', invite_state='invited', share_host='100.64.0.2', share_ssh_port=2222, status_port=9765), nodes=copy.deepcopy(nodes), checked_at=1800000000))
            return
        filename = 'status.html' if self.path.startswith('/status/') else self.path.lstrip('/')
        if filename not in ('status.html', 'status.js', 'status.css', 'storage-live.css', 'disk-capacity.js', 'disk-capacity.css', 'clipboard.js', 'gpu.js', 'gpu.css', 'usage.js', 'member-disk.js'):
            self.send(404, {})
            return
        mime = {'html': 'text/html', 'js': 'application/javascript', 'css': 'text/css'}[filename.split('.')[-1]]
        self.send(200, (repo / 'dist' / filename).read_bytes(), mime + '; charset=utf-8')

    def do_POST(self):
        global member_keys
        if self.path.endswith('/login'):
            body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
            if self.path != endpoint + '/login':
                self.send(401, dict(error='用户名或密码错误'))
            elif body.get('password') != password:
                self.send(401, dict(error='用户名或密码错误'))
            else:
                self.send(200, dict(session_token=token))
            return
        if self.path.endswith('/logout'):
            self.send(200, dict(ok=True))
            return
        if not self.authorized():
            return
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        if self.path == endpoint + '/keys':
            if body['ssh_public_key'] == 'invalid':
                self.send(400, dict(error='第 1 行：请提供有效公钥'))
                return
            key_writes.append(body)
            member_keys = body['ssh_public_key']
            nodes[0].update(key_state='failed', key_error='容器已停止，请启动后重试')
            self.send(202, dict(ok=True))
            return
        writes.append(body)
        started.set()
        hold.wait(15)
        node = next(n for n in nodes if n['node_id'] == body['node_id'])
        if fail:
            node.update(state='failed', error='默认镜像不可用', mode=body['mode'], target_id=body['container_id'])
            self.send(409, dict(error='默认镜像不可用'))
            return
        container_id = body['container_id'] or 'e' * 64
        allocation = dict(node_id=node['node_id'], state='ready', error='', mode=body['mode'],
                          target_id=body['container_id'], container_id=container_id, name='alpha-new', port=2223)
        node.update(allocation, can_reselect=False,
                    containers=[dict(id=container_id, name='alpha-new', managed=True, state='running')])
        self.send(200, dict(member_id=member, nodes=[allocation]))


server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
thread = threading.Thread(target=server.serve_forever, daemon=True)
thread.start()
url = 'http://127.0.0.1:' + str(server.server_port)
try:
    with sync_playwright() as p:
        launch = dict(headless=True, args=['--no-sandbox'])
        if os.environ.get('PROJECT_ALPHA_BROWSER_EXECUTABLE'):
            launch['executable_path'] = os.environ['PROJECT_ALPHA_BROWSER_EXECUTABLE']
        browser = p.chromium.launch(**launch)
        page = browser.new_page(viewport=dict(width=1440, height=1080))
        errors = []
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.goto(url + '/status/' + username)
        expect(page.locator('#memberIdentity')).to_have_text('使用者 · alice')
        expect(page.locator('#loginPanel')).to_be_visible()
        expect(page.locator('#statusContent')).to_be_hidden()
        page.locator('#loginPassword').fill('invalid')
        page.locator('#loginSubmit').click()
        expect(page.locator('#statusError')).to_contain_text('用户名或密码错误')
        page.locator('#loginPassword').fill(password)
        page.locator('#loginSubmit').click()
        expect(page.locator('#totalNodes')).to_have_text('6')
        assert page.evaluate('sessionStorage.getItem("alpha.member-session.alice")') == token
        def navigate(name):
            link=page.locator(f'#memberNav [data-page="{name}"]')
            link.click()
            expect(link).to_have_attribute('aria-current','page')
            expect(page.locator('[data-view]:visible')).to_have_count(1)
            expect(page.locator(f'[data-view="{name}"]')).to_be_visible()

        def node_button(index):
            return page.locator('[data-switch-node="'+nodes[index]['node_id']+'"]')

        def switch_node(index):
            node_button(index).click()
            expect(node_button(index)).to_have_attribute('aria-pressed','true')
            expect(node_button(index).locator('svg')).to_be_visible()
            expect(page.locator('#nodeOptions [aria-pressed=true]')).to_have_count(1)

        def expand_request(index):
            page.locator('[data-node="'+nodes[index]['node_id']+'"] summary').click()

        expect(page.locator('#pageTitle')).to_have_text('我的容器')
        expect(page.locator('#nodePicker')).to_be_hidden()
        expect(page.locator('#gpuPanel')).to_be_hidden()
        assert not gpu_calls and not disk_calls
        page.locator('[data-node="'+nodes[1]['node_id']+'"] a[href^="#gpu/"]').click()
        expect(page.locator('#gpuEmpty')).to_be_visible()
        expect(node_button(1)).to_have_attribute('aria-pressed','true')
        expect(page.locator('#pickerTitle')).to_have_text('切换计算节点')
        expect(page.locator('#nodeOptions button')).to_have_count(len(nodes))
        expect(node_button(2)).to_contain_text('离线')
        assert not page.locator('#nodeOptions img').count()
        switch_node(0)
        expect(page.locator('#gpuCards')).to_contain_text('42%')
        expect(page.locator('#gpuCards')).to_contain_text('58 °C')
        expect(page.locator('#gpuMemory')).to_have_text('—')
        expect(page.locator('#gpuUUID')).to_have_text('GPU-1')
        expect(page.locator('#gpuProcessRows')).to_contain_text('bob')
        expect(page.locator('#gpuProcessRows')).to_contain_text('python train.py')
        expect(page.locator('#gpuProcessRows')).to_contain_text('bob-workspace')
        expect(page.locator('#gpuCharts .gpu-chart')).to_have_count(2)
        expect(page.locator('#gpuCharts')).to_contain_text('bob')
        expect(page.locator('#gpuRanking')).to_contain_text('alice')
        expect(page.locator('#gpuRanking')).to_contain_text('bob')
        for width in (1900, 3840, 1320, 390, 1440):
            page.set_viewport_size(dict(width=width, height=915))
            expect(page.locator('#pickerTitle')).to_be_visible()
            expect(node_button(0).locator('.connection')).to_be_visible()
            assert node_button(0).bounding_box()['y'] == node_button(1).bounding_box()['y'], width
            assert page.evaluate('document.documentElement.scrollWidth <= innerWidth'), width
            summary = page.locator('.gpu-summary').bounding_box()
            devices = page.locator('.gpu-monitor').bounding_box()
            if width >= 1900:
                assert summary['x'] >= devices['x'] + devices['width'], width
                assert devices['width'] <= 1000, width
            else:
                assert summary['y'] + summary['height'] <= devices['y'], width
                assert summary['height'] < 110, width
        # Both views follow the selected node. Only the visible one should fetch.
        expect(page.locator('#diskPanel')).to_be_hidden()
        assert not disk_calls
        navigate('disk')
        expect(page.locator('#gpuPanel')).to_be_hidden()
        expect(node_button(0)).to_have_attribute('aria-pressed','true')
        expect(page.locator('#pickerTitle')).to_be_visible()
        expect(node_button(0).locator('svg')).to_be_visible()
        expect(page.locator('#diskPanel [data-slot=partitions]')).to_contain_text('50% 已用')
        expect(page.locator('#diskPanel select[data-slot=target]')).to_have_count(0)
        expect(page.locator('#diskPanel [data-action=mine]')).to_be_enabled()
        expect(page.locator('#diskPanel [data-slot=browser]')).to_be_hidden()
        overview = page.locator('#diskPanel [data-slot=overview]')
        expect(overview.locator('button.usage-key')).to_have_count(2)
        overview.locator('[data-mode=rank]').click()
        expect(overview.locator('button.usage-rank')).to_have_count(0)
        overview.locator('[data-step="1"]').click()
        expect(overview.locator('button.usage-rank')).to_have_count(1)
        expect(overview.locator('button.usage-rank')).to_contain_text('alice')
        expect(overview.locator('.usage-rank').filter(has_text='member-7')).to_have_count(1)
        overview.locator('[data-mode=chart]').click()
        for name in ('bob', '未归属 · abcdef12'):
            peer = overview.locator('.usage-key').filter(has_text=name)
            expect(peer).to_have_count(1)
            assert peer.get_attribute('data-pick') is None
            arc = overview.locator('[data-arc="'+peer.get_attribute('data-item')+'"]')
            assert arc.get_attribute('data-pick') is None
            peer.click()
            expect(overview.locator('[data-slot=heading]')).to_have_text('按归属查看')
            expect(overview.locator('.usage-focus')).to_contain_text(name)
        for width in (1440, 390, 320, 1440):
            page.set_viewport_size(dict(width=width, height=1200))
            overview.scroll_into_view_if_needed()
            for name in ('bob', '未归属 · abcdef12', 'alice'):
                overview.locator('.usage-key').filter(has_text=name).focus()
                check_guide(page)
            assert overview.evaluate('e=>e.scrollWidth<=e.clientWidth+1'),width
        overview.locator('.usage-key').filter(has_text='alice').click()
        expect(overview.locator('[data-slot=heading]')).to_have_text('alice · 用量明细')
        overview.get_by_role('button', name='可写层', exact=False).click()
        expect(page.locator('#diskPanel .usage-ring')).to_be_visible()
        expect(page.locator('#diskPanel .live-list')).to_contain_text('<img src=x onerror=alert(1)>')
        page.locator('#diskPanel .usage-key[data-dir=workspace]').click()
        expect(page.locator('#diskPanel .live-list')).to_contain_text('model.bin')
        page.locator('#diskPanel [data-crumb="0"]').click()
        expect(page.locator('#diskPanel .live-list')).to_contain_text('workspace')
        assert not page.locator('#diskPanel [data-copy], #diskPanel [data-sync]').count()
        assert page.locator('#diskPanel img').count() == 0
        assert all(q.get('container', ['mine']) == ['mine'] for q in disk_calls)
        page.locator('#diskPanel').screenshot(path='/tmp/alpha-status-disk-desktop.png')
        page.set_viewport_size(dict(width=390, height=844))
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth')
        navigate('containers')
        page.locator('[data-node="'+nodes[0]['node_id']+'"] a[href^="#disk/"]').click()
        expect(page.locator('#diskPanel')).to_be_visible()
        expect(node_button(0)).to_have_attribute('aria-pressed','true')
        switch_node(3)
        expect(page.locator('#diskPanel .volume')).to_be_visible()
        switch_node(0)
        expect(page.locator('#diskPanel .usage-ring')).to_be_visible()
        page.screenshot(path='/tmp/alpha-status-disk-mobile.png')
        page.set_viewport_size(dict(width=1440, height=1080))
        disk_fail = True
        page.locator('#diskPanel [data-action=connect]').click()
        expect(page.locator('#diskPanel .live-info')).to_contain_text('磁盘查询失败')
        expect(page.locator('#diskPanel .live-list')).to_be_empty()
        disk_fail = False
        page.locator('#diskPanel [data-action=connect]').click()
        page.locator('#diskPanel [data-action=mine]').click()
        expect(page.locator('#diskPanel .live-list')).to_contain_text('workspace')
        switch_node(3)
        expect(page.locator('#diskPanel .volume')).to_contain_text('50% 已用')
        expect(page.locator('#diskPanel [data-action=mine]')).to_be_disabled()
        expect(page.locator('#diskPanel .live-list')).to_be_empty()
        switch_node(1)
        expect(page.locator('#diskPanel .live-info')).to_contain_text('磁盘服务不可用')
        expect(node_button(1)).to_have_attribute('aria-pressed','true')
        switch_node(2)
        expect(page.locator('#diskPanel .live-info')).to_contain_text('节点不可达')
        switch_node(0)
        expect(page.locator('#diskPanel [data-action=mine]')).to_be_enabled()
        switch_node(1)
        navigate('gpu')
        expect(node_button(1)).to_have_attribute('aria-pressed','true')
        expect(page.locator('#gpuEmpty')).to_be_visible()
        switch_node(0)
        expect(page.locator('#gpuCards')).to_contain_text('42%')
        expect(page.locator('#diskPanel')).to_be_hidden()
        count = len(disk_calls)
        page.locator('#diskPanel [data-action=connect]').evaluate('(b)=>b.click()')
        page.wait_for_timeout(100)
        assert len(disk_calls) == count
        assert page.locator('#gpuCards img').count() == 0
        assert page.locator('#statusContent a[href^="/nodes/"], #statusContent a[href="/"]').count() == 0
        with page.expect_response(lambda r: '/gpu?' in r.url and 'hours=72' in r.url):
            page.locator('[data-gpu-hours="72"]').click()
        expect(page.locator('#gpuPan')).to_be_disabled()
        with page.expect_response(lambda r: '/gpu?' in r.url and 'hours=36' in r.url):
            page.locator('#gpuZoomIn').click()
        with page.expect_response(lambda r: '/gpu?' in r.url and 'end=' in r.url):
            page.locator('#gpuPan').fill('18')
        with page.expect_response(lambda r: '/gpu?' in r.url and 'step=300' in r.url):
            page.locator('#gpuStep').select_option('300')
        assert gpu_calls[-1]['node_id'] == [nodes[0]['node_id']]
        page.screenshot(path='/tmp/alpha-status-gpu-overview.png')
        page.locator('#gpuPanel').screenshot(path='/tmp/alpha-status-gpu-desktop.png')
        page.set_viewport_size(dict(width=390, height=844))
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth')
        page.locator('#gpuPanel').screenshot(path='/tmp/alpha-status-gpu-mobile.png')
        page.set_viewport_size(dict(width=1440, height=1080))
        gpu_fail = True
        page.locator('#gpuRefresh').click()
        expect(page.locator('#gpuStatus')).to_contain_text('GPU 查询失败')
        expect(page.locator('#gpuCards')).to_contain_text('42%')
        gpu_fail = False
        switch_node(1)
        expect(page.locator('#gpuEmpty')).to_be_visible()
        expect(page.locator('#gpuProcessRows')).to_have_text('')
        expect(page.locator('#gpuRanking')).not_to_contain_text('bob')
        switch_node(2)
        expect(page.locator('#gpuStatus')).to_contain_text('节点不可达')
        expect(page.locator('#gpuCards')).to_have_text('')
        switch_node(3)
        expect(page.locator('#gpuStatus')).to_contain_text('采集异常')
        expect(page.locator('.gpu-state').first).to_have_text('状态未知')
        switch_node(0)
        expect(page.locator('#gpuProcessRows')).to_contain_text('bob')
        navigate('containers')
        expect(page.locator('#gpuPanel')).to_be_hidden()
        count = len(gpu_calls)
        page.evaluate("document.getElementById('gpuRefresh').click()")
        page.wait_for_timeout(100)
        assert len(gpu_calls) == count
        # A pending allocation is visible after revocation, but is not a metrics grant.
        nodes[5]['allowed'] = nodes[4]['allowed'] = False
        page.locator('#refreshStatus').click()
        pending = page.locator('[data-node="' + nodes[5]['node_id'] + '"]')
        expect(pending).to_be_visible()
        expect(pending.locator('.node-links')).to_have_count(0)
        page.evaluate("id => location.hash = 'gpu/'+id", nodes[5]['node_id'])
        page.wait_for_function("location.hash === '#containers'")
        assert len(gpu_calls) == count
        navigate('gpu')
        expect(node_button(5)).to_have_count(0)
        expect(node_button(4)).to_be_visible()
        expect(page.locator('#gpuProcessRows')).to_contain_text('bob')
        for panel, refresh in [('gpu', '#gpuRefresh'), ('disk', '#diskPanel [data-action=connect]')]:
            if panel == 'disk':
                expect(page.locator('#diskPanel .usage-ring')).to_be_visible()
            metrics_denied = True
            page.locator(refresh).click()
            expect(page.locator('#statusError')).to_contain_text('无权查看')
            expect(page.locator('#pageTitle')).to_have_text('我的容器')
            expect(page.locator('#gpuProcessRows')).to_be_empty()
            expect(page.locator('#diskPanel [data-slot=partitions]')).to_be_empty()
            assert page.evaluate('sessionStorage.getItem("alpha.member-session.alice")') == token
            metrics_denied = False
            page.locator('#refreshStatus').click()
            expect(page.locator('[data-node="' + nodes[0]['node_id'] + '"] .node-links')).to_be_visible()
            if panel == 'gpu':
                page.locator('[data-node="' + nodes[0]['node_id'] + '"] a[href^="#disk/"]').click()
                expect(node_button(0)).to_have_attribute('aria-pressed','true')
        nodes[5]['allowed'] = nodes[4]['allowed'] = True
        page.locator('#refreshStatus').click()
        expect(pending.locator('.node-links')).to_have_count(1)
        expect(page.locator('#onlineNodes')).to_have_text('5')
        expect(page.locator('#allocatedNodes')).to_have_text('2')
        expect(page.locator('#statusNodes')).to_contain_text('alpha-existing')
        expect(page.locator('#statusNodes')).to_contain_text('manual-alice')
        navigate('ssh')
        expect(page.locator('#sshConfig')).to_contain_text('HostName 100.64.0.2')
        expect(page.locator('#sshConfig')).to_contain_text('User alpha-jump')
        expect(page.locator('#sshConfig')).to_contain_text('HostName 10.0.0.11')
        expect(page.locator('#sshConfig')).to_contain_text('Port 2222')
        expect(page.locator('#sshConfig')).to_contain_text('ProxyJump alpha-jump')
        page.context.grant_permissions(['clipboard-read', 'clipboard-write'], origin=url)
        page.evaluate("() => { navigator.clipboard.writeText = async () => { throw new DOMException('Denied', 'NotAllowedError'); }; }")
        page.locator('#copySSHConfig').click()
        expect(page.locator('#sshCopyStatus')).to_contain_text('SSH 配置已复制')
        assert page.evaluate('navigator.clipboard.readText()') == page.locator('#sshConfig').inner_text()
        navigate('account')
        expect(page.locator('#controlStatusAddress')).to_contain_text('/status/alice')
        assert 'node.test' not in page.locator('#statusNodes').inner_text()
        assert page.locator('#sshCommands img').count() == 0
        assert page.locator('#statusNodes img').count() == 0
        assert page.locator('[data-node="' + nodes[4]['node_id'] + '"] [data-apply]').count() == 1
        expect(page.locator('[data-apply="' + nodes[2]['node_id'] + '"]')).to_be_disabled()
        assert page.locator('[data-node="' + nodes[5]['node_id'] + '"] [data-apply]').count() == 0
        assert token not in page.url
        assert page.locator('#loginPassword').input_value() == ''
        page.reload()
        expect(page.locator('[data-view=account]')).to_be_visible()
        expect(page.locator('#statusContent')).to_be_visible()
        expect(page.locator('#memberKeys')).to_have_value(public_key)
        page.locator('#memberKeys').fill('invalid')
        page.locator('#keysSubmit').click()
        expect(page.locator('#keysError')).to_contain_text('第 1 行')
        expect(page.locator('#memberKeys')).to_have_value('invalid')
        keys = public_key + '\n' + second_key
        page.locator('#memberKeys').fill(keys)
        page.locator('#refreshStatus').click()
        expect(page.locator('#refreshStatus')).to_be_enabled()
        expect(page.locator('#memberKeys')).to_have_value(keys)
        page.locator('#keysSubmit').click()
        expect(page.locator('#keysMessage')).to_contain_text('公钥已保存')
        expect(page.locator('#keysSyncState')).to_contain_text('下发失败 · 容器已停止')
        expect(page.locator('#memberKeys')).to_have_value(keys)
        assert key_writes == [dict(ssh_public_key=keys)]
        navigate('containers')
        expand_request(1)
        target = page.locator('[data-apply="' + nodes[1]['node_id'] + '"]')
        expect(page.locator('[data-choice][value="' + '9' * 64 + '"]')).to_be_disabled()
        expect(page.locator('[data-choice="' + nodes[2]['node_id'] + '"]')).to_be_disabled()
        target.click()
        expect(page.locator('#statusError')).to_contain_text('请先选择')
        assert not writes
        choice = page.locator('[data-choice="' + nodes[1]['node_id'] + '"][value="' + 'f' * 64 + '"]')
        choice.check()
        page.locator('#refreshStatus').click()
        expect(page.locator('#refreshStatus')).to_be_enabled()
        expect(choice).to_be_checked()
        expect(page.locator('[data-choice][value="' + '9' * 64 + '"]')).to_be_disabled()
        page.locator('#statusNodes').screenshot(path='/tmp/alpha-status-choices-desktop.png')
        page.set_viewport_size(dict(width=390, height=844))
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth')
        page.locator('[data-node="' + nodes[1]['node_id'] + '"]').screenshot(path='/tmp/alpha-status-choices-mobile.png')
        page.set_viewport_size(dict(width=1440, height=1080))
        target.click()
        expect(page.locator('#statusError')).to_contain_text('默认镜像不可用')
        expect(target).to_be_enabled()
        fail = False
        hold.clear()
        started.clear()
        target.click()
        assert started.wait(5)
        expect(target).to_be_disabled()
        expect(page.locator('#statusMessage')).to_contain_text('正在为 可申请节点 分配容器')
        assert len(writes) == 2
        assert all(w == dict(node_id=nodes[1]['node_id'], mode='adopt', container_id='f' * 64) for w in writes)
        hold.set()
        expect(page.locator('#statusMessage')).to_contain_text('分配成功 · alpha-new')
        expect(page.locator('#allocatedNodes')).to_have_text('3')
        expect(page.locator('#sshConfig')).to_contain_text('HostName 10.0.0.12')
        expect(page.locator('#sshConfig')).to_contain_text('Port 2223')
        assert target.count() == 0
        page.set_viewport_size(dict(width=390, height=844))
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth')
        page.screenshot(path='/tmp/alpha-status-mobile.png', full_page=True)
        page.set_viewport_size(dict(width=1440, height=1080))
        page.screenshot(path='/tmp/alpha-status-desktop.png', full_page=True)
        page.locator('#refreshStatus').click()
        expect(page.locator('#refreshStatus')).to_be_enabled()
        expect(page.locator('#statusMessage')).to_contain_text('分配成功 · alpha-new')
        # A management record without a live Docker match cannot advertise the old SSH port.
        missing = page.locator('[data-node="' + nodes[1]['node_id'] + '"]')
        nodes[1].update(container_id='f' * 64, containers=[dict(id='f' * 64, name='alpha-new', managed=True, state='')])
        page.locator('#refreshStatus').click()
        expect(missing).to_contain_text('原容器待核对')
        expect(missing).not_to_contain_text('2223')
        expect(page.locator('#allocatedNodes')).to_have_text('2')
        expect(page.locator('#statusMessage')).to_be_empty()
        expect(page.locator('#sshConfig')).not_to_contain_text('HostName 10.0.0.12')
        expect(page.locator('#sshCommands')).not_to_contain_text('可申请节点')
        expect(missing.locator('[data-reselect]')).to_have_count(0)
        def refresh_allocation(**fields):
            nodes[1].update(**fields)
            with page.expect_response(url + endpoint):
                page.locator('#refreshStatus').click()
            expect(page.locator('#refreshStatus')).to_be_enabled()

        refresh_allocation(connection_error='Docker 读取失败')
        expect(missing).to_contain_text('原容器待核对')
        expect(page.locator('#sshConfig')).not_to_contain_text('HostName 10.0.0.12')
        refresh_allocation(online=False, connection_error='节点超时', containers=[])
        expect(missing).not_to_contain_text('2223')
        expect(page.locator('#allocatedNodes')).to_have_text('2')
        expect(page.locator('#sshConfig')).not_to_contain_text('HostName 10.0.0.12')
        record = dict(id='f' * 64, name='alpha-new', managed=True, state='running')
        refresh_allocation(online=True, connection_error='', containers=[record])
        expect(missing).to_contain_text('2223')
        expect(page.locator('#sshConfig')).to_contain_text('HostName 10.0.0.12')
        expect(page.locator('#allocatedNodes')).to_have_text('3')
        refresh_allocation(containers=[], candidates_error='候选读取失败')
        expect(missing).to_contain_text('原容器待核对')
        expect(missing.locator('[data-reselect]')).to_have_count(0)
        expect(page.locator('#sshConfig')).not_to_contain_text('HostName 10.0.0.12')
        # Key installation can fail after the worker has claimed the target.
        refresh_allocation(state='failed', container_id='', name='', port=0, candidates_error='',
                           containers=[dict(record, state='')])
        expect(missing).to_contain_text('分配失败')
        expect(missing).not_to_contain_text('alpha-new')
        expect(page.locator('#allocatedNodes')).to_have_text('2')
        # Creation can fail before either allocation ID is available.
        pending_record = dict(record, id=nodes[0]['container_id'], state='')
        refresh_allocation(mode='create', target_id='', containers=[pending_record])
        expect(missing).to_contain_text('分配失败')
        expect(missing).not_to_contain_text('alpha-new')
        expect(page.locator('#allocatedNodes')).to_have_text('2')
        refresh_allocation(connection_error='Docker 读取失败')
        expect(missing).not_to_contain_text('alpha-new')
        expect(page.locator('#allocatedNodes')).to_have_text('2')
        refresh_allocation(online=False, connection_error='节点超时', containers=[])
        refresh_allocation(online=True, connection_error='Docker 读取失败', containers=[pending_record])
        expect(missing).not_to_contain_text('alpha-new')
        expect(page.locator('#allocatedNodes')).to_have_text('2')
        refresh_allocation(connection_error='', containers=[dict(pending_record, state='running')])
        expect(missing).to_contain_text('alpha-new')
        refresh_allocation(connection_error='Docker 读取失败', containers=[pending_record])
        expect(missing).to_contain_text('已登记 · 运行状态待采集')
        expect(page.locator('#allocatedNodes')).to_have_text('3')
        refresh_allocation(mode='adopt', target_id='f' * 64, state='ready', container_id='f' * 64,
                           name='alpha-new', port=2223, containers=[], can_reselect=True, connection_error='')
        expect(missing.locator('summary')).to_contain_text('重新选择')
        expect(missing).not_to_contain_text('2223')
        expect(page.locator('#sshConfig')).not_to_contain_text('HostName 10.0.0.12')
        expand_request(1)
        missing.locator('input[value=create]').check()
        missing.locator('[data-reselect]').click()
        expect(page.locator('#statusMessage')).to_contain_text('分配成功')
        assert writes[-1] == dict(node_id=nodes[1]['node_id'], mode='create', container_id='',
                                  previous_state='ready', previous_target_id='f' * 64)
        expect(page.locator('#allocatedNodes')).to_have_text('3')
        expect(page.locator('#sshConfig')).to_contain_text('HostName 10.0.0.12')
        # Leaving while GPU and creation responses are outstanding cannot restore private data.
        gpu_hold.clear()
        gpu_started.clear()
        disk_hold.clear()
        disk_started.clear()
        navigate('disk')
        assert disk_started.wait(5)
        navigate('gpu')
        assert gpu_started.wait(5)
        navigate('containers')
        expand_request(3)
        hold.clear()
        started.clear()
        page.locator('[data-choice="' + nodes[3]['node_id'] + '"][value=create]').check()
        page.locator('[data-apply="' + nodes[3]['node_id'] + '"]').click()
        assert started.wait(5)
        page.locator('#logout').click()
        hold.set()
        gpu_hold.set()
        disk_hold.set()
        expect(page.locator('#statusContent')).to_be_hidden()
        assert page.locator('#statusNodes').inner_text() == ''
        expect(page.locator('#nodeOptions')).to_be_empty()
        assert page.locator('#gpuCards').inner_text() == ''
        expect(page.locator('#gpuUUID')).to_be_empty()
        expect(page.locator('#gpuResolution')).to_be_empty()
        assert page.locator('#gpuProcessRows').inner_text() == ''
        assert 'bob' not in page.locator('#gpuCharts').inner_text()
        assert 'bob' not in page.locator('#gpuRanking').inner_text()
        expect(page.locator('#gpuPanel')).to_be_hidden()
        expect(page.locator('#diskPanel')).to_be_hidden()
        expect(page.locator('#diskPanel .live-list')).to_be_empty()
        for slot in ('chart','distribution','breakdown'):
            expect(page.locator(f'#diskPanel [data-slot={slot}]')).to_be_empty()
        assert page.locator('#sshConfig').inner_text() == ''
        assert page.locator('#memberKeys').input_value() == ''
        assert page.evaluate('sessionStorage.length') == 0
        page.wait_for_timeout(200)
        expect(page.locator('#statusContent')).to_be_hidden()
        page.goto(url + '/status/bob')
        page.locator('#loginPassword').fill(password)
        page.locator('#loginSubmit').click()
        expect(page.locator('#statusError')).to_contain_text('用户名或密码错误')
        expect(page.locator('#statusContent')).to_be_hidden()
        assert not errors, errors
        browser.close()
    print('Member status browser checks passed.')
finally:
    hold.set()
    gpu_hold.set()
    disk_hold.set()
    server.shutdown()
    server.server_close()
