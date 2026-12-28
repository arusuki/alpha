"""Workspace navigation and process regressions against deterministic local APIs."""
import json
from urllib.parse import urlparse
from browser_support import NodeHandler, NODE_ID, NODE_PATH, launch_options, start_server
from playwright.sync_api import sync_playwright, expect


user = None
calls = []
unavailable = False
process_snapshot = None
managed = []
settings = dict(endpoint='unix:///var/run/docker.sock', image='train:test', base_dir='/docker',
                start_port=2222, ssh_host='host.example', proxy_jump='')


def process(pid, binary, children=None, command=None):
    return dict(exec_id='exec-' + str(pid), pid=pid, uid=1000, binary=binary,
                command=command or binary, cwd='/workspace', started_at='2026-09-14T08:00:00Z',
                children=children or [])


class Handler(NodeHandler):
    filesystems = [dict(mount='/', fs='ext4', total=8192, used=4096, available=4096)]

    def do_GET(self):
        if self.control_request():
            return
        path = urlparse(self.path).path
        calls.append(self.path)
        if path == '/api/session':
            return self.respond(dict(user=user, csrf='test', setup_required=False))
        if path == '/api/containers':
            return self.respond(dict(managed=managed, ssh_host=settings['ssh_host'], proxy_jump=settings['proxy_jump']))
        if path == '/api/containers/settings':
            return self.respond(settings)
        if path == '/api/containers/permissions':
            return self.respond(dict(username='worker', uid=1001, endpoint=settings['endpoint'], base_dir='/docker',
                                     directory_writable=True, docker_available=True, group_member=True))
        if path == '/api/process/forest':
            if process_snapshot is not None:
                return self.respond(process_snapshot)
            if unavailable:
                return self.respond(dict(error='未启用容器进程监控'), 503)
            forest = dict(captured_at='2026-09-14T08:30:00Z', containers=[
                dict(id='training-container', name='Zebra-training', process_count=3, roots=[process(101, '/bin/bash', [
                    process(102, '/usr/bin/python', command='python train.py --data /workspace'),
                    process(103, '/usr/bin/worker', command='<img src=x onerror=alert(1)>')])]),
                dict(id='web-container', name='Alpha-web', process_count=1, roots=[process(201, '/usr/bin/nginx')])])
            if 'host=1' in self.path:
                forest['host'] = dict(id='', process_count=1, roots=[process(1, '/sbin/init')])
            return self.respond(dict(status=dict(connected=True, bootstrapped=True,
                                                 last_observed_at='2026-09-14T08:29:50Z'), forest=forest))

        if path == '/api/users':
            return self.respond(dict(users=[dict(user, enabled=True)]))
        if path == '/api/audit':
            return self.respond(dict(events=[]))
        self.serve_asset()

    def do_POST(self):
        global user
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        if self.path == '/api/storage/workspace':
            usage = dict(revision='1', disks=[dict(self.filesystems[0], groups=[], difference=4096)])
            if body['action'] == 'usage':
                return self.respond(usage)
            assert body == dict(action='open')
            return self.respond(dict(targets=[], session='live', changed=False, usage=usage))
        if self.path == '/api/containers':
            return self.respond(dict(id='d'*64, name=body['name'], port=2223, password='generated-test-secret'))
        if self.path == '/api/login':
            user = dict(id='user', username=body['username'], role='viewer' if body['username'] == 'reader' else 'admin')
            return self.respond(dict(user=user, csrf='test'))
        if self.path == '/api/logout':
            user = None
            return self.respond(dict(ok=True))
        self.send_error(404)


def check_storage_picker(page):
    picker = page.get_by_label('按归属进入')
    refresh = page.locator('#storageTools [data-action=connect]')
    pending = []
    pattern = '**/api/storage/workspace'

    def intercept(route):
        action = route.request.post_data_json['action']
        if action == 'open':
            pending.append(route)
        elif action == 'list':
            route.fulfill(json=dict(entries=[], observed_at=1))
        else:
            route.continue_()

    def placeholder(text):
        expect(picker.locator('option')).to_have_text([text])
        expect(picker).to_be_disabled()
        expect(picker).to_have_value('')

    def connect():
        with page.expect_request(lambda r: r.url.endswith('/api/storage/workspace') and r.post_data_json['action'] == 'open'):
            refresh.click()
        placeholder('正在连接…')
        return pending.pop()

    placeholder('暂无可浏览目录')
    page.route(pattern, intercept)
    connect().fulfill(status=503, json=dict(error='只读目录不可用'))
    placeholder('连接失败')
    expect(page.locator('#onlineStorage [data-slot=notice]')).to_have_text('只读目录不可用')
    request = connect()
    result = request.fetch().json()
    target = dict(id='d'*64, owner='storage-reader', sources=[])
    result['targets'] = [target]
    request.fulfill(json=result)
    placeholder('暂无可浏览目录')
    target['sources'] = [dict(destination='/')]
    connect().fulfill(json=result)
    expect(picker).to_be_enabled()
    expect(picker.locator('option')).to_have_text(['选择使用者', target['owner']])
    picker.select_option(target['id'])
    expect(page.locator('#onlineStorage [data-slot=time]')).to_contain_text('目录更新')
    expect(picker).to_have_attribute('title', target['owner'])
    page.unroute(pattern)
    return picker


def check_container_link(page, viewer=False):
    base = f'http://127.0.0.1:{server.server_port}{NODE_PATH}'
    rows = page.locator('#managedContainerRows details')
    target = managed[10]
    # A digest in the first image must never shadow the target on page two.
    managed[0]['spec']['image'] = 'train@sha256:' + target['id']
    link = base + '?container=' + target['id'] + '#containers'
    page.goto(link)
    expect(rows).to_have_count(1)
    expect(rows).to_have_attribute('data-id', target['id'])
    expect(rows).to_have_attribute('open', '')
    expect(rows.locator('.inspector-name')).to_contain_text(target['owner'])
    expect(page.locator('#containerPager')).to_be_hidden()
    if viewer:
        expect(rows.locator('[data-container-action]')).to_have_count(0)
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth')
        page.get_by_role('button', name='查看全部容器').click()
        expect(rows).to_have_count(10)
        assert page.url == base + '#containers'
        return
    rows.locator('[data-container-action=delete]').click()
    expect(page.locator('#containerActionTitle')).to_contain_text(target['name'])
    expect(page.locator('#containerActionHint')).to_contain_text(target['owner'])
    page.locator('#containerActionClose').click()
    managed.remove(target)
    page.locator('#containersRefresh').click()
    expect(page.locator('#managedContainerRows')).to_contain_text('找不到指定的已接管容器')
    expect(rows).to_have_count(0)
    managed.insert(10, target)
    for invalid in (target['id'][:12], '', target['id'] + '&container=' + managed[0]['id']):
        page.goto(base + '?container=' + invalid + '#containers')
        expect(page.locator('#managedContainerRows')).to_contain_text('ID 无效')
        expect(rows).to_have_count(0)
    page.goto(link)
    expect(rows).to_have_count(1)
    page.locator('.platform-nav [data-page="dashboard"]').click()
    assert page.url == base + '#dashboard'
    page.go_back()
    expect(rows).to_have_attribute('data-id', target['id'])
    page.locator('#containerSearch').fill('member-03')
    expect(rows).to_have_attribute('data-id', managed[3]['id'])
    assert page.url == base + '#containers'


def check_member_return(page):
    url = f'http://127.0.0.1:{server.server_port}/#allocations'
    site = dict(id=NODE_ID, name='GPU 01')
    records = [dict(c, managed=True) for c in managed]
    node = dict(site, kind='worker', online=True, inventory=dict(containers=records, filesystems=[], gpu=dict(devices=[])))
    members = [dict(username=f'hulu{i:02}', count=0, nodes=[]) for i in range(11)]
    members.append(dict(username='huluhulu', count=len(records), nodes=[dict(site, containers=records)]))
    overview = dict(nodes=[node], members=members, online=1, container_count=len(records), partial=False)
    page.route('**/api/cluster/overview', lambda route: route.fulfill(json=overview))
    page.goto(url)
    row = page.locator('details[data-owner="huluhulu"]')
    search = page.locator('#allocationSearch')
    page.get_by_label('按归属筛选').get_by_text('使用者', exact=True).click()
    search.fill('hulu')
    page.locator('#allocationPager [data-next]').click()
    row.locator('summary').click()
    row.get_by_role('button', name='下一页').click()
    page.evaluate("history.replaceState({other:7},'')")
    link = row.locator('[data-open-node]')
    page.route('**/api/state', lambda route: route.fulfill(status=503, json=dict(error='暂时离线')), times=1)
    link.click()
    expect(page.locator('#nodeUnavailableDialog')).to_be_visible()
    assert page.evaluate('history.state') == dict(other=7)
    page.locator('#nodeUnavailableClose').click()
    link.click()
    expect(page.locator('#page-containers')).to_be_visible()
    assert 'hulu' not in page.url
    page.go_back()
    expect(row).to_have_attribute('open', '')
    expect(search).to_have_value('hulu')
    expect(page.locator('#allocationFilter [value=members]')).to_be_checked()
    expect(page.locator('#allocationPager span')).to_have_text('第 2 / 2 页')
    expect(row.locator('.directory-pager span')).to_have_text('第 2 / 2 页')
    assert page.url == url and page.evaluate('history.state') == dict(other=7)
    # Reload the current history entry, including when the driver would navigate to a new one.
    with page.expect_navigation():
        page.evaluate('location.reload()')
    assert page.evaluate('history.state') == dict(other=7)
    expect(page.locator('#allocationFilter [value=all]')).to_be_checked()
    expect(page.locator('#allocationRows > details')).to_have_count(10)
    expect(search).to_have_value('')
    search.fill('huluhulu')
    link.click()
    expect(page.locator('#page-containers')).to_be_visible()
    other = dict(id='different', username='another', role='viewer')
    page.route('**/api/session', lambda route: route.fulfill(json=dict(user=other, csrf='test')), times=1)
    page.go_back()
    expect(page.locator('#sessionUser')).to_contain_text('another')
    expect(page.locator('#allocationRows > details')).to_have_count(10)
    expect(search).to_have_value('')
    assert page.evaluate('history.state') == dict(other=7)
    page.unroute('**/api/cluster/overview')


server = start_server(Handler)
try:
    with sync_playwright() as p:
        browser = p.chromium.launch(**launch_options())
        page = browser.new_page(viewport=dict(width=1440, height=1080))
        errors = []
        page.on('pageerror', lambda e: errors.append(str(e)))
        page.goto('http://127.0.0.1:' + str(server.server_port) + NODE_PATH)
        page.locator('#authUsername').fill('admin')
        page.locator('#authPassword').fill('test-password')
        page.screenshot(path='/tmp/project-alpha-login.png', full_page=True, animations='disabled')
        page.locator('#authSubmit').click()
        page.wait_for_selector('#dashboardDisks .volume')
        assert page.locator('#page-dashboard').is_visible()
        assert not any('/view' in path for path in calls if path.startswith('/api/'))
        assert page.locator('#resultLoadingDialog').is_hidden()
        page.wait_for_function('getComputedStyle(document.querySelector(".workspace-art")).opacity === "1"')
        page.screenshot(path='/tmp/project-alpha-dashboard.png', full_page=True, animations='disabled')

        page.locator('.module-containers').click()
        page.wait_for_function("document.querySelector('#managedContainerRows').children.length > 0 && !document.querySelector('#containersRefresh').disabled")
        assert page.locator('#page-containers').is_visible()
        assert page.locator('#containerEndpoint').input_value() == 'unix:///var/run/docker.sock', (page.locator('#containersError').inner_text(), calls, errors)
        assert '命令行' in page.locator('#page-containers').inner_text()
        page.locator('#containerCreateToggle').click()
        expect(page.locator('#newContainerName')).to_be_focused()
        page.locator('#newContainerPassword').fill('clear-on-cancel')
        page.locator('#containerCreateCancel').click()
        expect(page.locator('#newContainerPassword')).to_have_value('')
        expect(page.locator('#containerCreateToggle')).to_be_focused()
        page.locator('#containerCreateToggle').click()
        page.locator('#newContainerName').fill('bob')
        page.locator('#newContainerOwner').fill('bob')
        page.locator('#createContainerForm button[type=submit]').click()
        page.locator('#containerCredentialsDialog').wait_for(state='visible')
        assert 'generated-test-secret' in page.locator('#containerCredentials').inner_text()
        page.locator('#containerCredentialsClose').click()
        assert page.locator('#containerCredentials').inner_text() == ''
        expect(page.locator('#containerCreatePanel')).to_be_hidden()
        managed.extend(dict(id=f'{i:064x}', name=f'alpha-{i:032x}', owner=f'member-{i:02d}', initialized=True,
                            origin='create', state='exited' if i == 10 else 'running',
                            spec=dict(image='training:test', port=2200+i, network='bridge', gpus='all'))
                       for i in range(12))
        managed[-1]['owner'] = 'an-operator-with-a-long-username'
        managed[-1]['spec']['image'] = 'registry.example.org/research/' + 'image-name-' * 10 + 'v2'
        managed[2].update(owner='', state='', error='检查失败 <unsafe>')
        managed[3].update(initialized=False, state='created')
        page.locator('#containersRefresh').click()
        rows = page.locator('#managedContainerRows details')
        expect(rows).to_have_count(10)
        expect(page.locator('#managedRunning')).to_have_text('9')
        expect(page.locator('#managedStopped')).to_have_text('1')
        expect(page.locator('#managedOther')).to_have_text('2')
        expect(rows.first.locator('summary button')).to_have_count(0)
        expect(rows.first).to_have_attribute('open', '')
        taps = rows.locator('.managed-tap code').evaluate_all(
            'els => els.map(e => [Number(e.lastChild.textContent), e.getBoundingClientRect().y])')
        assert all(a[0] < b[0] and a[1] < b[1] for a, b in zip(taps, taps[1:])), taps
        rows.first.locator('summary').press('ArrowRight')
        expect(rows.nth(1).locator('summary')).to_be_focused()
        expect(rows.nth(1)).to_have_attribute('open', '')
        assert rows.first.evaluate('el=>!el.open')
        for key, index in [('ArrowDown', 2), ('ArrowUp', 1), ('ArrowLeft', 0)]:
            page.keyboard.press(key)
            expect(rows.nth(index).locator('summary')).to_be_focused()
            expect(rows.nth(index)).to_have_attribute('open', '')
        expect(rows.first.locator('[data-container-action=stop]')).to_be_visible()
        expect(rows.first.locator('[data-container-action=delete]')).to_have_count(0)
        expect(rows.first.locator('.managed-access')).to_contain_text('ssh -p 2200 root@host.example')
        rows.first.locator('[data-copy-ssh]').click()
        expect(rows.first.locator('.managed-access [role=status]')).to_have_text('已复制')
        assert rows.first.locator('[data-container-action=stop]').bounding_box()['y'] < rows.first.locator('.container-id').bounding_box()['y']
        page.evaluate('AlphaClipboard.writeText = async text => {window.lastCopy=text}')
        rows.first.locator('[data-copy-id]').click()
        expect(rows.first.locator('.container-id [role=status]')).to_have_text('已复制')
        assert page.evaluate('window.lastCopy') == managed[0]['id']
        page.locator('#containersRefresh').click()
        expect(page.locator('#containersRefresh')).to_be_enabled()
        expect(rows.first).to_have_attribute('open', '')
        rows.first.locator('[data-container-action=stop]').click()
        expect(page.locator('#containerActionClose')).to_be_focused()
        expect(page.locator('#containerActionSubmit')).to_have_text('确认停止')
        page.locator('#containerActionClose').press('Enter')
        expect(page.locator('#containerActionDialog')).to_be_hidden()
        page.locator('#containerPager [data-next]').click()
        expect(rows).to_have_count(2)
        page.get_by_label('按容器状态筛选').get_by_text('已停止').click()
        expect(rows).to_have_count(1)
        expect(rows.first.locator('summary')).to_contain_text('member-10')
        expect(rows.first.locator('.managed-access')).to_contain_text('启动后使用')
        expect(rows.first.locator('summary')).to_have_attribute('data-ready', 'false')
        rows.first.locator('summary').click()
        rows.first.locator('[data-container-action=delete]').click()
        expect(page.locator('#containerConfirmName')).to_be_visible()
        expect(page.locator('#containerActionTitle')).to_contain_text(managed[10]['name'])
        page.locator('#containerActionClose').click()
        page.locator('#containerSearch').fill('2202')
        expect(page.locator('#managedContainerRows')).to_contain_text('没有匹配')
        expect(page.locator('#managedResultCount')).to_have_text('0 / 1 个容器')
        page.get_by_label('按容器状态筛选').get_by_text('其他').click()
        expect(rows).to_have_count(1)
        rows.first.locator('summary').click()
        expect(rows.first.locator('[data-container-action]')).to_have_count(1)
        expect(rows.first.locator('[data-container-action=release]')).to_be_visible()
        expect(page.locator('#managedResultCount')).to_have_text('1 / 2 个容器')
        expect(rows.first).to_contain_text('检查失败 <unsafe>')
        expect(rows.first.locator('unsafe')).to_have_count(0)
        page.locator('#containerSearch').fill('')
        expect(rows.last.locator('[data-container-action=initialize]')).to_have_count(1)
        page.get_by_label('按容器状态筛选').get_by_text('全部').click()
        expect(page.locator('#containerPager [data-prev]')).to_be_disabled()
        page.locator('#containerSearch').fill(managed[-1]['id'])
        expect(rows).to_have_count(1)
        rows.first.locator('summary').click()
        page.screenshot(path='/tmp/project-alpha-containers.png', full_page=True, animations='disabled')
        page.set_viewport_size(dict(width=320, height=740))
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth'), 'container mobile overflow'
        assert rows.first.evaluate('(el) => el.scrollWidth <= el.clientWidth'), 'container detail clipped'
        summary = rows.first.locator('summary')
        hardware = summary.locator('.managed-spec small')
        expect(hardware).to_be_visible()
        expect(hardware).to_have_text('bridge · 全部 GPU')
        expect(page.locator('.managed-root .tap-hint')).to_be_visible()
        original = summary.bounding_box()['height']
        arrows = []
        for opened in (False, True):
            summary.press('Enter')
            page.wait_for_function("!document.getAnimations().some(a=>a.id==='alpha-fold')")
            assert rows.first.evaluate('el=>el.open') == opened
            expect(summary).to_be_focused()
            expect(hardware).to_be_visible()
            assert abs(summary.bounding_box()['height'] - original) < 1, 'container summary jumped'
            arrows.append(summary.evaluate("el=>getComputedStyle(el,'::after').transform"))
        assert arrows[0] != arrows[1]
        assert rows.first.inner_text().count('bridge · 全部 GPU') == 1
        expect(rows.first.locator('dl')).to_contain_text(managed[-1]['spec']['image'])
        expect(rows.first.locator('summary')).to_contain_text(managed[-1]['owner'])
        managed[-1]['spec']['port'] = 0
        page.locator('#containersRefresh').click()
        expect(rows.first.locator('summary')).to_contain_text('未配置')
        expect(rows.first.locator('[data-copy-ssh]')).to_have_count(0)
        expect(rows.first.locator('.managed-access')).to_have_count(0)
        page.set_viewport_size(dict(width=1440, height=1080))
        page.locator('.platform-nav [data-page="dashboard"]').click()
        check_container_link(page)
        page.goto('http://127.0.0.1:' + str(server.server_port) + NODE_PATH + '#processes')
        expect(page.locator('#processWorkspace')).to_be_visible()
        assert page.locator('#processTotalCount').inner_text() == '4'
        assert page.locator('#processTree tr').count() == 3
        assert page.locator('#processTree img').count() == 0
        training = page.locator('[data-process-group="training-container"]')
        assert training.locator('strong').inner_text() == 'Zebra-training'
        assert training.locator('.process-container-id').inner_text() == 'training-container'
        assert page.locator('#processTreeTitle').inner_text() == 'Zebra-training'
        assert page.locator('#processTreeID').inner_text() == 'training-container'
        for order, first in [('count-asc', 'web-container'), ('count-desc', 'training-container'),
                             ('name-asc', 'web-container'), ('name-desc', 'training-container')]:
            page.locator('#processSort').select_option(order)
            assert page.locator('[data-process-group]').first.get_attribute('data-process-group') == first
            expect(training, 'sorting must preserve selection').to_have_attribute('aria-pressed', 'true')
        page.locator('#processSearch').fill('Alpha-web')
        assert page.locator('[data-process-group]').count() == 1
        assert page.locator('#processTreeTitle').inner_text() == 'Alpha-web'
        page.locator('#processSearch').fill('training-container')
        assert page.locator('#processTreeTitle').inner_text() == 'Zebra-training'
        page.locator('#processSearch').fill('')
        page.locator('#processSort').select_option('count-desc')
        page.locator('[data-process-toggle=exec-101]').focus()
        refresh = page.locator('#processRefresh')
        with page.expect_response('**/api/process/forest*'):
            refresh.evaluate('button => button.click()')
        expect(refresh).to_be_enabled()
        assert page.locator('[data-process-toggle=exec-101]').evaluate('(e) => e === document.activeElement')
        page.locator('[data-process-toggle=exec-101]').click()
        assert page.locator('#processTree tr').count() == 1
        page.locator('#processSearch').fill('train.py')
        assert page.locator('#processTree tr').count() == 2
        page.locator('#processSearch').fill('no-matching-process')
        assert page.locator('#processEmptyTitle').inner_text() == '没有匹配的进程'
        page.locator('#processSearch').fill('')
        page.locator('#processExpand').click()
        page.locator('#processHost').check()
        expect(page.locator('[data-process-group="@host"]')).to_be_visible()
        assert page.locator('#processTotalCount').inner_text() == '5'
        page.locator('[data-process-group="@host"]').click()
        assert page.locator('#processTreeTitle').inner_text() == '宿主机'
        page.locator('[data-process-group="training-container"]').click()
        page.screenshot(path='/tmp/project-alpha-processes.png', full_page=True, animations='disabled')
        observed = page.locator('#processCaptured')
        last = page.evaluate("new Date('2026-09-14T08:29:50Z').toLocaleTimeString('zh-CN')")
        expect(observed).to_have_text(last)
        disconnected = dict(connected=False, bootstrapped=False, reconnects=1, error='未找到 Tetragon 套接字。')
        process_snapshot = dict(status=dict(disconnected, last_observed_at='2026-09-14T08:29:50Z'),
                                forest=dict(captured_at='2026-09-14T09:00:00Z', containers=[]))
        page.locator('#processRefresh').click()
        expect(page.locator('#processConnection')).to_have_text('正在重连')
        expect(page.locator('#processTotalCount')).to_have_text('0')
        expect(observed).to_have_text(last)
        assert '快照生成' in observed.get_attribute('title')
        process_snapshot = dict(status=disconnected, forest=dict(captured_at='2026-09-14T09:01:00Z', containers=[]))
        page.locator('#processRefresh').click()
        expect(page.locator('#processStatusHint')).to_contain_text('尚未成功采集')
        for selector in ['#processCaptured', '#processTotalCount', '#processContainerCount']:
            expect(page.locator(selector)).to_have_text('—')
        process_snapshot = None
        page.locator('#processRefresh').click()
        expect(page.locator('#processTotalCount')).to_have_text('5')
        unavailable = True
        page.locator('#processRefresh').click()
        expect(page.locator('#processConnection')).to_have_attribute('data-state', 'error')
        assert '上次采集' in page.locator('#processTreeHint').inner_text()
        page.locator('.platform-nav [data-page=dashboard]').click()
        expect(refresh).to_be_enabled()
        count = len([c for c in calls if '/api/process/' in c])
        page.wait_for_timeout(3200)
        assert len([c for c in calls if '/api/process/' in c]) == count
        page.go_back()
        assert page.locator('#page-processes').is_visible()
        unavailable = False
        page.locator('#processRefresh').click()
        expect(page.locator('#processConnection')).to_have_attribute('data-state', 'connected')
        page.locator('.platform-nav [data-page=overview]').click()
        page.wait_for_selector('#onlineStorage [data-slot=partitions] button')
        assert not page.locator('#storageNav, #startScan, #page-history').count()
        page.screenshot(path='/tmp/project-alpha-storage.png', full_page=True, animations='disabled')
        page.goto('http://127.0.0.1:' + str(server.server_port) + NODE_PATH)
        page.wait_for_selector('#page-dashboard')
        page.emulate_media(reduced_motion='reduce')
        page.set_viewport_size(dict(width=390, height=844))
        assert page.locator('#page-dashboard').evaluate('(e) => getComputedStyle(e).animationName') == 'none'
        for module in ['dashboard', 'overview', 'containers', 'processes']:
            expect(page.locator('#platformNav')).to_be_hidden()
            expect(page.locator('#nodeContext a')).to_be_visible()
            page.locator('#controlMenu').click()
            page.locator('.platform-nav [data-page=' + module + ']').click()
            expect(page.locator('#platformNav')).to_be_hidden()
            if module == 'containers':
                assert page.locator('#managedContainerRows').bounding_box()['y'] <= 305
            if module == 'overview':
                page.wait_for_selector('#onlineStorage [data-slot=partitions] button')
            assert page.evaluate('document.documentElement.scrollWidth <= innerWidth'), module
            page.screenshot(path='/tmp/project-alpha-' + module + '-mobile.png', full_page=True, animations='disabled')
        page.locator('#controlMenu').click()
        page.locator('.platform-nav [data-page=overview]').click()
        picker = check_storage_picker(page)
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth')
        page.locator('#controlMenu').click()
        page.locator('#logoutButton').click()
        expect(page.locator('#authUsername')).to_be_visible()
        expect(picker.locator('option')).to_have_text(['未连接'])
        expect(picker).to_be_disabled()
        assert picker.get_attribute('title') is None
        expect(page.locator('#onlineStorage [data-slot=fullName]')).to_be_empty()
        page.locator('#authUsername').fill('reader')
        page.locator('#authPassword').fill('test-password')
        page.locator('#authSubmit').click()
        page.wait_for_function('platform.user?.role === "viewer"')
        assert page.locator('#page-dashboard').is_visible()
        page.locator('.module-containers').click()
        page.wait_for_function("document.querySelector('#managedContainerRows').children.length > 0 && !document.querySelector('#containersRefresh').disabled")
        assert page.locator('#createContainerForm').is_hidden()
        expect(page.locator('#containerCreateToggle')).to_be_hidden()
        expect(page.locator('#containerSearch')).to_have_value('')
        expect(page.locator('#managedContainerRows [data-container-action]')).to_have_count(0)
        check_container_link(page, viewer=True)
        check_member_return(page)
        page.goto('http://127.0.0.1:' + str(server.server_port) + NODE_PATH + '#containers')
        expect(page.locator('#page-containers')).to_be_visible()
        page.locator('#controlMenu').click()
        page.locator('.platform-nav [data-page=dashboard]').click()
        unavailable = True
        page.locator('.module-process').click()
        expect(page.locator('#processConnection')).to_have_attribute('data-state', 'error')
        assert page.locator('#processEmptyTitle').inner_text() == '暂时无法读取进程'
        assert page.locator('#processTotalCount').inner_text() == '—'
        expect(page.locator('#processStatusHint')).to_have_text('未启用容器进程监控')
        expect(page.locator('#processEmptyHint')).not_to_contain_text('未启用容器进程监控')
        route = '**/api/process/forest*'
        page.route(route, lambda r: r.fulfill(status=502, content_type='text/html', body='<!DOCTYPE html>gateway'))
        page.locator('#processRetry').click()
        expect(page.locator('#processStatusHint')).to_have_text('服务返回的数据格式不正确（HTTP 502）')
        expect(page.locator('#page-processes')).not_to_contain_text('DOCTYPE')
        page.unroute(route)
        unavailable = False
        page.locator('#processRetry').click()
        expect(page.locator('#processWorkspace')).to_be_visible()
        expect(page.locator('#processConnection')).to_have_attribute('data-state', 'connected')

        page.locator('#controlMenu').click()
        page.locator('#logoutButton').click()
        page.locator('#authUsername').fill('admin')
        page.locator('#authPassword').fill('test-password')
        page.locator('#authSubmit').click()
        page.wait_for_function('platform.user !== null')
        page.wait_for_selector('#dashboardDisks .volume')
        page.locator('.module-storage').click()
        page.wait_for_selector('#onlineStorage [data-slot=partitions] button')
        assert not errors, errors
        browser.close()
    print('Workspace browser checks passed: login dashboard, online capacity, module navigation/history, CLI-only import entry, container creation/passwords, process search/tree/host/errors/polling, permissions and responsive layouts.')
finally:
    server.shutdown()
