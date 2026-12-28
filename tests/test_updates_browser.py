"""Update settings navigation, remote targeting, secrets and error feedback."""
import copy
import json
import threading
from browser_support import BrowserHandler, launch_options, start_server
from playwright.sync_api import sync_playwright, expect

node = 'e' * 32
worker = 'f' * 32
writes = []
shared_token = ''
token_committed = threading.Event()
delivery = threading.Event()
delivery.set()
poll_started = threading.Event()
poll_release = threading.Event()
poll_release.set()
offline = False
compute = dict(id=worker, name='计算节点', kind='worker', url='http://10.0.0.11:8766', online=False)

def token_settings():
    return dict(revision=configs['control']['revision'], has_token=bool(shared_token), has_environment_token=False)
configs = {target: dict(revision=1, config=dict(command='/opt/alpha/bin/alpha-updater',
    http_proxy='', repo='arusuki/alpha', prerelease=False, automatic=False,
    has_webhook_secret=False, has_github_token=False), health=dict(mode=role, version='v0.3.2', healthy=True,
    update_state='idle'), webhook_path='/api/webhooks/github')
    for target, role in [('control', 'control'), (node, 'registry'), (worker, 'worker')]}

class Handler(BrowserHandler):
    def do_GET(self):
        if self.path == '/api/session':
            return self.respond(dict(user=dict(id='a'*32, username='admin', role='admin'), csrf='test', setup_required=False))
        if self.path == '/api/cluster/overview':
            return self.respond(dict(nodes=[compute], members=[], online=0, container_count=0, checked_at=1, partial=True))
        if self.path == '/api/updates/github-token':
            return self.respond(token_settings())
        if self.path == '/api/updates/targets':
            return self.respond(dict(nodes=[dict(id=node, name='公网入口', kind='registry', url='https://registry.example'),
                                            compute]))
        if self.path.startswith('/api/updates/'):
            if offline:
                return self.respond(dict(error='节点暂时离线'), 503)
            config = configs[self.path.split('/')[3]]
            if self.path == f'/api/updates/{worker}/health' and not poll_release.is_set() and not poll_started.is_set():
                stale = copy.deepcopy(config['health'])
                poll_started.set()
                poll_release.wait(15)
                return self.respond(stale)
            return self.respond(config['health'] if self.path.endswith('/health') else config)
        self.serve_asset()

    def do_PUT(self):
        global shared_token
        assert self.headers['X-CSRF-Token'] == 'test'
        data = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        if self.path == '/api/updates/github-token':
            writes.append(('shared-token', copy.deepcopy(data)))
            if data['revision'] != configs['control']['revision']:
                return self.respond(dict(error='设置已修改，请重新载入'), 409)
            shared_token = '' if data['clear'] else data['token'] or shared_token
            configs['control']['revision'] += 1
            token_committed.set()
            delivery.wait(10)
            return self.respond(dict(settings=token_settings(), pending_nodes=[]))
        target = self.path.split('/')[3]
        writes.append((target, copy.deepcopy(data)))
        current = configs[target]
        if data['revision'] != current['revision']:
            return self.respond(dict(error='设置已修改，请重新载入'), 409)
        config = data['config']
        secret = config.pop('webhook_secret')
        clear = config.pop('clear_webhook_secret')
        config['has_webhook_secret'] = False if clear else bool(secret) or current['config']['has_webhook_secret']
        assert 'github_token' not in config and 'clear_github_token' not in config
        current.update(revision=current['revision']+1, config=config)
        self.respond(current)

    def do_POST(self):
        assert self.headers['X-CSRF-Token'] == 'test'
        writes.append((self.path, {}))
        self.respond(dict(accepted=True), 202)


def check_worker_shortcut(page):
    target = page.locator('#updateTarget')
    health = page.locator('#updateHealth')
    cluster = page.locator('#platformNav [data-page="cluster"]')
    def open_worker():
        cluster.click()
        toggle = page.locator('.node-toggle')
        if toggle.get_attribute('aria-expanded') != 'true':
            toggle.click()
        page.locator(f'[data-node-update="{worker}"]').click()
    open_worker()
    expect(health).to_contain_text('worker')
    expect(target).to_have_value(worker)
    page.locator('#updateNow').click()
    expect(page.locator('#updateStatus')).to_contain_text('更新已接受')
    assert writes[-1][0] == f'/api/updates/{worker}/update'
    target.select_option(node)
    expect(health).to_contain_text('registry')
    assert page.url.endswith('#update-settings/' + node)
    open_worker()
    expect(health).to_contain_text('worker')
    expect(target).to_have_value(worker)
    assert page.url.endswith('#update-settings/' + worker)
    other = page.context.new_page()
    other.goto(page.url)
    expect(other.locator('#updateHealth')).to_contain_text('worker')
    expect(other.locator('#updateTarget')).to_have_value(worker)
    other.goto(page.url + '/invalid')
    expect(other.locator('#updateError')).to_contain_text('目标已不存在')
    expect(other.locator('#updateTarget')).to_have_value('')
    expect(other.locator('#updateNow')).to_be_disabled()
    other.close()
    page.go_back()
    expect(page.locator('#page-cluster')).to_be_visible()
    page.go_back()
    expect(health).to_contain_text('registry')
    page.go_forward()
    page.go_forward()
    expect(target).to_have_value(worker)
    expect(health).to_contain_text('worker')
    page.reload()
    expect(health).to_contain_text('worker')
    page.route('**/api/updates/targets', lambda route: route.fulfill(json=dict(nodes=[])), times=1)
    open_worker()
    expect(page.locator('#updateError')).to_contain_text('目标已不存在')
    expect(target).to_have_value('')
    expect(health).to_be_empty()
    expect(page.locator('#updateNow')).to_be_disabled()
    expect(page.locator('#updateCommand')).to_be_disabled()
    expect(page.locator('#updateCommand')).to_have_value('')
    page.locator('#updateReload').click()
    expect(health).to_contain_text('worker')
    # A write for the previous target must finish before a new shortcut is loaded.
    previous = configs[node]['health'].copy()
    configs[node]['health'].update(update_state='failed', error='注册入口更新失败',
                                   recovery=dict(command='alpha-updater --role registry', log_path='/registry/update.log'))
    target.select_option(node)
    expect(health).to_contain_text('registry')
    expect(page.locator('#updateRecovery')).to_be_visible()
    held = []
    page.route(f'**/api/updates/{node}/settings', lambda route: held.append(route), times=1)
    page.get_by_role('button', name='保存更新设置', exact=True).click()
    expect(target).to_be_disabled()
    open_worker()
    expect(page.locator('#updateNow')).to_be_disabled()
    expect(target).to_have_value('')
    expect(health).to_be_empty()
    expect(page.locator('#updateRecovery')).to_be_hidden()
    expect(page.locator('#updateRetryCommand')).to_have_value('')
    expect(page.locator('#updateStatus')).to_contain_text('等待')
    held[0].continue_()
    expect(health).to_contain_text('worker')
    expect(target).to_have_value(worker)
    assert [w[0] for w in writes] == [f'/api/updates/{worker}/update', node]
    configs[node]['health'] = previous
    cluster.click()
    page.locator('#platformNav [data-page="update-settings"]').click()
    expect(health).to_contain_text('control')
    expect(target).to_have_value('control')
    assert page.url.endswith('#update-settings')


def check_control_revisions(page):
    save = page.get_by_role('button', name='保存更新设置', exact=True)
    token = page.get_by_role('button', name='保存统一 Token', exact=True)
    for path, ready in [('github-token', '#updateHealth'), ('control/settings', '#updateTokenState')]:
        held = []
        page.route('**/api/updates/' + path, lambda r: held.append(r), times=1)
        with page.expect_request('**/api/updates/' + path):
            page.locator('#updateReload').click()
        expect(page.locator(ready)).not_to_be_empty()
        expect(save).to_be_disabled()
        expect(token).to_be_disabled()
        held[0].continue_()
        expect(save).to_be_enabled()
        expect(token).to_be_enabled()

    # The token response reads the current revision after delivery to the nodes.
    previous = page.locator('#updateAutomatic').is_checked()
    token_committed.clear()
    delivery.clear()
    other = page.context.new_page()
    try:
        page.locator('#updateToken').fill('concurrent-fixture')
        token.click()
        assert token_committed.wait(5)
        other.goto(page.url)
        expect(other.locator('#updateAutomatic')).to_be_enabled()
        expect(other.locator('#updateAutomatic')).to_be_checked(checked=previous)
        other.locator('#updateAutomatic').set_checked(not previous)
        other.get_by_role('button', name='保存更新设置', exact=True).click()
        expect(other.locator('#updateStatus')).to_have_text('更新设置已保存')
    finally:
        delivery.set()
        other.close()
    expect(page.locator('#updateTokenError')).to_contain_text('重新载入')
    expect(page.locator('#updateToken')).to_have_value('')
    page.locator('#updateProxy').fill('http://127.0.0.1:8099')
    with page.expect_response('**/api/updates/control/settings') as result:
        save.click()
    assert result.value.status == 409
    assert configs['control']['config']['automatic'] != previous
    expect(page.locator('#updateError')).to_contain_text('重新载入')
    configs['control']['health']['update_state'] = 'completed'
    page.evaluate('UpdatesUI.refreshHealth()')
    expect(page.locator('#updateHealth')).to_contain_text('上次更新完成')
    expect(page.locator('#updateError')).to_contain_text('重新载入')
    page.locator('#updateReload').click()
    expect(save).to_be_enabled()
    assert page.locator('#updateAutomatic').is_checked() != previous


server = start_server(Handler)
try:
    with sync_playwright() as p:
        browser = p.chromium.launch(**launch_options())
        context = browser.new_context(viewport=dict(width=1440, height=1100))
        page = context.new_page()
        errors = []
        page.on('pageerror', lambda e: errors.append(str(e)))
        page.goto(f'http://127.0.0.1:{server.server_port}/#update-settings')
        expect(page.locator('#pageTitle')).to_have_text('更新设置')
        expect(page.locator('#updateHealth')).to_contain_text('control · v0.3.2')
        check_worker_shortcut(page)
        page.locator('#updateProxy').fill('http://127.0.0.1:7890')
        page.locator('#updateAutomatic').check()
        page.get_by_role('button', name='保存更新设置', exact=True).click()
        expect(page.locator('#updateStatus')).to_have_text('更新设置已保存')
        assert writes[-1][0] == 'control' and writes[-1][1]['config']['http_proxy'].endswith(':7890')
        def save_token():
            with page.expect_response(lambda res: res.request.method == 'PUT' and res.url.endswith('/api/updates/github-token')) as saved:
                page.get_by_role('button', name='保存统一 Token', exact=True).click()
            assert saved.value.status == 200
            expect(page.locator('#updateToken')).to_be_enabled()
            expect(page.locator('#updateTokenError')).to_have_text('')

        page.locator('#updateToken').fill('shared-test-token')
        save_token()
        expect(page.locator('#updateToken')).to_have_value('')
        expect(page.locator('#updateTokenState')).to_contain_text('已保存统一 Token')
        assert writes[-1][0] == 'shared-token' and shared_token == 'shared-test-token'
        save_token()
        assert writes[-1][1]['token'] == '' and shared_token == 'shared-test-token'
        configs[worker]['health'].update(healthy=False, workspace_ready=False, update_state='verifying')
        page.locator('#updateTarget').select_option(worker)
        expect(page.locator('#updateHealth')).to_contain_text('等待运维容器就绪')
        configs[worker]['health'].update(update_state='failed', error='节点运维容器启动检查失败')
        page.locator('#updateReload').click()
        expect(page.locator('#updateFailure')).to_have_text('节点运维容器启动检查失败')
        # A slow periodic read must neither block nor overwrite the newer post-action report.
        failure_text = '更新器不存在或不可执行'
        page.route(f'**/api/updates/{worker}/update',
                   lambda r: r.fulfill(status=400, json=dict(error=failure_text)), times=1)
        poll_release.clear()
        try:
            page.evaluate('() => { window.oldPoll = UpdatesUI.refreshHealth(); }')
            expect(page.locator('#updateNow')).to_be_enabled()
            assert poll_started.wait(5)
            configs[worker]['health']['error'] = failure_text
            page.locator('#updateNow').click()
            expect(page.locator('#updateFailure')).to_have_text(failure_text)
        finally:
            poll_release.set()
        page.evaluate('window.oldPoll')
        expect(page.locator('#updateFailure')).to_have_text(failure_text)
        expect(page.locator('#updateError')).to_be_empty()
        expect(page.locator('#updateStatus')).to_be_empty()
        configs[worker]['health'].update(healthy=True, workspace_ready=True, update_state='completed', error='')
        page.locator('#updateReload').click()
        expect(page.locator('#updateHealth')).to_contain_text('在线 · 上次更新完成')
        expect(page.locator('#updateFailure')).to_be_empty()
        page.locator('#updateTarget').select_option(node)
        expect(page.locator('#updateWebhook')).to_be_visible()
        expect(page.locator('#updateWebhookURL')).to_have_value('https://registry.example/api/webhooks/github')
        expect(page.locator('#updateTokenState')).to_contain_text('已保存统一 Token')
        page.locator('#updateSecret').fill('s'*32)
        page.get_by_role('button', name='保存更新设置', exact=True).click()
        expect(page.locator('#updateSecretState')).to_contain_text('已保存')
        expect(page.locator('#updateSecret')).to_have_value('')
        expect(page.locator('#updateToken')).to_have_value('')
        expect(page.locator('#updateTokenState')).to_contain_text('已保存统一 Token')
        page.get_by_role('button', name='保存更新设置', exact=True).click()
        expect(page.locator('#updateStatus')).to_have_text('更新设置已保存')
        page.locator('#updateToken').fill('rotated-test-token')
        save_token()
        assert writes[-1][0] == 'shared-token' and shared_token == 'rotated-test-token'
        page.locator('#updateClearToken').check()
        save_token()
        expect(page.locator('#updateTokenState')).to_contain_text('尚未配置统一 Token')
        expect(page.locator('#updateClearToken')).not_to_be_checked()
        assert shared_token == ''
        assert configs[node]['config']['has_webhook_secret']
        page.locator('#updateNow').click()
        expect(page.locator('#updateStatus')).to_contain_text('更新已接受')
        assert writes[-1][0] == f'/api/updates/{node}/update'
        # The existing application poll reports failures without reloading settings
        # or overwriting unsaved edits, and treats server text as plain text.
        retry = "'/opt/alpha dir/alpha-updater' '--role' 'registry' '--data-dir' '/data/node' '--tag' 'v0.8.0-rc2'"
        directory = '/srv/' + 'd' * 96
        failure = dict(mode='registry', version='v0.3.2', healthy=True, update_state='failed',
            error='Docker socket permission denied <script>throw Error("injected")</script>',
            delivery_error='下游通知未确认', recovery=dict(command=retry,
            note='修复问题后，在目标节点使用原账号停止主程序并重试。',
            log_path=directory+'/data/node/update.log', pending_path=directory+'/.alpha-update-pending', required=True))
        configs[node]['health'] = failure
        page.locator('#updateProxy').fill('http://127.0.0.1:8900')
        expect(page.locator('#updateHealth')).to_contain_text('上次更新失败', timeout=15000)
        expect(page.locator('#updateFailure')).to_contain_text('Docker socket permission denied <script>')
        expect(page.locator('#updateDeliveryError')).to_contain_text('下游通知未确认')
        expect(page.locator('#updateRecovery')).to_be_visible()
        expect(page.locator('#updateRetryCommand')).to_have_value(retry)
        expect(page.locator('#updateLogPath')).to_contain_text(directory+'/data/node/update.log')
        expect(page.locator('#updatePendingPath')).to_be_visible()
        expect(page.locator('#updatePendingPath')).to_contain_text(directory+'/.alpha-update-pending')
        expect(page.locator('#updateProxy')).to_have_value('http://127.0.0.1:8900')
        expect(page.locator('#updateStatus')).to_have_text('')
        offline = True
        page.evaluate('UpdatesUI.refreshHealth()')
        expect(page.locator('#updateConnectionError')).to_contain_text('节点暂时离线')
        expect(page.locator('#updateRetryCommand')).to_have_value(retry)
        offline = False
        page.screenshot(path='/tmp/project-alpha-updates-desktop.png', full_page=True)
        for width in (320, 390):
            page.set_viewport_size(dict(width=width, height=844))
            assert page.evaluate('document.documentElement.scrollWidth <= innerWidth'), 'mobile overflow'
            for path in ('#updateLogPath', '#updatePendingPath'):
                assert page.locator(path).evaluate('(e) => e.scrollWidth <= e.clientWidth'), path
        page.screenshot(path='/tmp/project-alpha-updates-mobile.png', full_page=True)
        configs[node]['health'] = dict(mode='registry', version='v0.8.0-rc2', healthy=True,
            update_state='completed', error='', recovery=None, delivery_error='下游通知未确认',
            result=dict(state='completed', finished_at='2026-10-10T12:00:00Z'))
        page.evaluate('UpdatesUI.refreshHealth()')
        expect(page.locator('#updateHealth')).to_contain_text('上次更新完成')
        expect(page.locator('#updateFailure')).to_have_text('')
        expect(page.locator('#updateError')).to_have_text('')
        expect(page.locator('#updateConnectionError')).to_have_text('')
        expect(page.locator('#updateRecovery')).to_be_hidden()
        expect(page.locator('#updateRetryCommand')).to_have_value('')
        expect(page.locator('#updateProxy')).to_have_value('http://127.0.0.1:8900')
        expect(page.locator('#updateDeliveryError')).to_contain_text('下游通知未确认')
        # Changing targets must not display the previous node's failure or command.
        configs[node]['health'] = failure
        page.evaluate('UpdatesUI.refreshHealth()')
        expect(page.locator('#updateRecovery')).to_be_visible()
        page.locator('#updateTarget').select_option('control')
        expect(page.locator('#updateHealth')).to_contain_text('control')
        expect(page.locator('#updateRecovery')).to_be_hidden()
        expect(page.locator('#updateFailure')).to_have_text('')
        check_control_revisions(page)
        assert not errors, errors
        browser.close()
    print('Update settings browser checks passed: target routing, settings, secrets, automatic failure reports, retry instructions, offline status, successful recovery, preserved drafts and mobile layout.')
finally:
    server.shutdown()
    server.server_close()
