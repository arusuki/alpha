"""Node-scoped permission checks and one-shot sudo dialogs, with mocked host actions."""
import json
from urllib.parse import urlparse
from playwright.sync_api import sync_playwright, expect
from browser_support import NodeHandler, NODE_PATH, launch_options, start_server

user = dict(id='admin', username='admin', role='admin')
config = dict(endpoint='unix:///var/run/docker.sock', base_dir='/docker', image='training:test',
              start_port=2222, ssh_host='', proxy_jump='')
permissions = dict(username='node-service', uid=1001, endpoint=config['endpoint'], base_dir=config['base_dir'],
                   group_member=False, group_active=False, group_error='', restart_required=False,
                   directory_writable=False, directory_error='permission denied', docker_available=False,
                   docker_error='socket permission denied', sudo_error='')
actions = []
records = []


class Handler(NodeHandler):
    def do_GET(self):
        if self.control_request():
            return
        path = urlparse(self.path).path
        if path == '/api/session':
            return self.respond(dict(user=user, csrf='test', setup_required=False))
        if path == '/api/containers':
            return self.respond(dict(managed=records,error='' if permissions['docker_available'] else permissions['docker_error']))
        if path == '/api/containers/settings':
            return self.respond(config)
        if path == '/api/containers/permissions':
            return self.respond(permissions)
        self.serve_asset()

    def do_PUT(self):
        assert self.path == '/api/containers/settings'
        assert self.headers.get('X-CSRF-Token') == 'test'
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        if body['endpoint'] != config['endpoint']:
            return self.respond(dict(error='未完成的成员创建计划绑定其他 Docker endpoint'), 409)
        config.update(body)
        return self.respond(config)

    def do_POST(self):
        global user
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        assert self.headers.get('X-CSRF-Token') == 'test'
        if self.path == '/api/containers/permissions':
            password = body.pop('sudo_password')
            assert body['base_dir'] == config['base_dir'] and body['endpoint'] == config['endpoint']
            actions.append(body['action'])
            if password == 'incorrect':
                return self.respond(dict(error='sudo 认证失败'), 403)
            if body['action'] == 'docker_group':
                permissions.update(group_member=True, restart_required=True)
            else:
                permissions.update(directory_writable=True, directory_error='')
            return self.respond(permissions)
        if self.path == '/api/logout':
            user = None
            return self.respond(dict(ok=True))
        self.send_error(404)


server = start_server(Handler)
try:
    with sync_playwright() as p:
        browser = p.chromium.launch(**launch_options())
        page = browser.new_page(viewport=dict(width=1440, height=1050))
        errors = []
        page.on('pageerror', lambda e: errors.append(str(e)))
        page.goto('http://127.0.0.1:' + str(server.server_port) + NODE_PATH + '#containers')
        page.wait_for_function('!document.getElementById("containerGroupRepair").disabled')
        assert 'node-service' in page.locator('#containerPermissionAccount').inner_text()
        assert 'permission denied' in page.locator('#containerDirectoryStatus').inner_text()
        page.locator('#containerGroupRepair').click()
        assert 'node-service' in page.locator('#containerPermissionHint').inner_text()
        page.locator('#containerSudoPassword').fill('cancel-this')
        page.locator('#containerPermissionClose').click()
        assert page.locator('#containerSudoPassword').input_value() == '' and not actions
        page.locator('#containerGroupRepair').click()
        page.locator('#containerSudoPassword').fill('incorrect')
        page.locator('#containerPermissionForm button[type=submit]').click()
        page.wait_for_function('document.getElementById("containerPermissionDialogError").textContent.includes("sudo 认证失败")')
        assert page.locator('#containerSudoPassword').input_value() == ''
        assert page.locator('#containerPermissionDialog').is_visible()
        page.locator('#containerSudoPassword').fill('test-only-browser-secret')
        page.locator('#containerPermissionForm button[type=submit]').click()
        page.wait_for_function('!document.getElementById("containerPermissionDialog").open')
        assert page.locator('#containerGroupRepair').is_disabled()
        assert '重启 worker' in page.locator('#containerGroupStatus').inner_text()
        page.locator('#containerDirectoryRepair').click()
        assert '/docker' in page.locator('#containerPermissionHint').inner_text()
        # Empty password is supported for NOPASSWD; no secret enters the fixture log.
        page.locator('#containerPermissionForm button[type=submit]').click()
        page.wait_for_function('!document.getElementById("containerPermissionDialog").open')
        assert '可写' in page.locator('#containerDirectoryStatus').inner_text()
        assert page.locator('#containerDirectoryRepair').is_disabled()
        page.screenshot(path='/tmp/project-alpha-container-permissions.png', full_page=True)
        page.set_viewport_size(dict(width=390, height=844))
        assert page.evaluate('document.documentElement.scrollWidth <= window.innerWidth')
        assert actions == ['docker_group', 'docker_group', 'directory']
        permissions.update(group_error='账号不可解析', sudo_error='无法验证 sudo')
        page.locator('#containerPermissionsRefresh').click()
        page.wait_for_function('document.querySelector("#containerSudoStatus").textContent==="无法验证 sudo"')
        assert page.locator('#containerGroupStatus').inner_text() == '账号不可解析'
        assert 'socket permission denied' in page.locator('#containerAvailability').inner_text()
        assert '连接异常' in page.locator('#containerDockerStatus').inner_text()
        page.locator('#page-containers summary').filter(has_text='容器创建配置').click()
        folder = '/docker/' + 'long-directory-' * 10
        permissions.update(base_dir=folder, directory_writable=False, directory_error=f'目录 {folder} 不可访问')
        page.locator('#containerBaseDir').fill(folder)
        save = page.locator('#containerSettingsForm button[type=submit]')
        save.click()
        expect(page.locator('#containersStatus')).to_contain_text('容器配置已保存')
        expect(page.locator('#containerDirectoryStatus')).to_have_text(f'目录 {folder} 不可访问')
        page.locator('#containerEndpoint').fill('unix:///run/second.sock')
        save.click()
        expect(page.locator('#containersError')).to_contain_text('未完成的成员创建计划')
        expect(page.locator('#containersStatus')).to_be_empty()
        for width in (320, 390):
            page.set_viewport_size(dict(width=width, height=844))
            assert page.evaluate('document.documentElement.scrollWidth <= innerWidth')
            assert page.locator('#containerDirectoryStatus').evaluate('e => e.scrollWidth <= e.clientWidth')
        page.locator('#page-containers summary').filter(has_text='容器创建配置').click()
        failure='worker 找不到 docker 命令，请安装 Docker CLI 并检查服务的 PATH'
        permissions['docker_error']=failure
        records.append(dict(name='legacy',id='1'*64,owner='alice',state='',origin='create',initialized=True,error=failure,
                            spec=dict(image='training:test',port=2200,network='bridge',gpus='all')))
        page.locator('#containersRefresh').click()
        page.wait_for_function('!document.getElementById("containersRefresh").disabled')
        page.locator('#managedContainerRows summary').click()
        assert page.locator('#page-containers').inner_text().count(failure)==1
        warning = page.locator('.managed-details .managed-offline')
        expect(warning).to_be_visible()
        expect(warning).to_contain_text('仅显示已保存的配置')
        expect(page.locator('[data-container-action=release]')).to_be_visible()
        assert page.locator('[data-container-action=start]').count()==0
        assert not page.locator('[data-copy-ssh]').count()
        assert page.locator('#containerDirectoryRepair').is_disabled()
        page.route('**/api/containers/permissions', lambda route: route.fulfill(status=500, json=dict(error='节点检查中断')))
        page.locator('#containerPermissionsRefresh').click()
        page.wait_for_function('document.querySelector("#containerPermissionError").textContent==="节点检查中断"')
        assert page.locator('#containersError').inner_text() == ''
        assert page.locator('#containerSudoStatus').inner_text() == ''
        assert page.locator('#containerDockerStatus').inner_text() == ''
        assert not errors, errors
        browser.close()
        print('Container permissions browser checks passed: node scope, password cleanup, failure retry, group restart and ACL repair.')
finally:
    server.shutdown()
