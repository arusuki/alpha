"""Real control + two API-only workers: navigation, isolation, registration and outages."""
import json
import os
import re
import sqlite3
import subprocess
import tempfile
import time
from pathlib import Path
from urllib.parse import urlsplit

from playwright.sync_api import sync_playwright, expect


def check_cancelled_probe(page, url, node):
    endpoint = url + '/api/cluster/nodes/' + node['id'] + '/api/state'
    for origin, destination in [('cluster', 'allocations'), ('allocations', 'cluster')]:
        if origin == 'allocations':
            page.locator('#allocationSearch').fill('node-one-training')
        link = page.locator(f'#page-{origin} [data-open-node="{node["id"]}"]').first
        held = []
        page.route(endpoint, lambda route: held.append(route), times=1)
        with page.expect_request(endpoint):
            link.click()
        with page.expect_event('requestfailed', predicate=lambda r: r.url == endpoint, timeout=5000):
            page.locator(f'#platformNav [data-page="{destination}"]').click()
        held[0].continue_()
        expect(page.locator('#page-' + destination)).to_be_visible()
        expect(page.locator('#nodeUnavailableDialog')).to_be_hidden()
        expect(link).not_to_have_attribute('aria-busy', 'true')
    page.locator('#platformNav [data-page="allocations"]').click()
    page.locator('#allocationSearch').fill('')
    page.locator('#platformNav [data-page="cluster"]').click()


repo = Path(__file__).resolve().parents[1]
with tempfile.TemporaryDirectory(prefix='alpha-cluster-') as temporary:
    root = Path(temporary)
    binary = root / 'project-alpha'
    subprocess.run(['go', 'build', '-o', str(binary), './cmd/project-alpha'], cwd=repo, check=True)
    processes, logs = [], []

    def start(name, mode, port=0, override=''):
        log = (root / (name + '.log')).open('w+')
        logs.append(log)
        env = dict(os.environ, PROJECT_ALPHA_WORKER_TOKEN=override)
        # Keep fixture workers isolated from the host Docker daemon.
        (root/'docker').write_text('#!/bin/sh\nif [ "$3" = ps ]; then exit 0; fi\nexit 1\n')
        (root/'docker').chmod(0o700)
        env['PATH']=str(root)+os.pathsep+env['PATH']
        process = subprocess.Popen([str(binary), mode, '--data-dir', str(root / name), '--port', str(port),
                                    '--tetragon-socket', str(root / 'missing.sock')],
                                   cwd=repo, env=env, stdout=log, stderr=log)
        processes.append(process)
        for _ in range(150):
            log.seek(0)
            output = log.read()
            match = re.search(r'project alpha: (http://127\.0\.0\.1:\d+)', output)
            token_path = root / name / 'worker-token'
            if match and mode == '--control':
                return process, match[1], ''
            if match and override:
                assert override not in output
                return process, match[1], override
            if match and f'worker token file: {token_path}' in output:
                token = token_path.read_text().strip()
                assert re.fullmatch('[a-f0-9]{64}', token) and token not in output
                return process, match[1], token
            if process.poll() is not None:
                break
            time.sleep(.1)
        log.seek(0)
        raise AssertionError(log.read())

    try:
        _, url, _ = start('control', '--control')
        node1, url1, token1 = start('node-one', '--worker')
        node2, url2, token2 = start('node-two', '--worker')
        for name in ['node-one', 'node-two']:
            with sqlite3.connect(root / name / 'platform.sqlite3') as db:
                # The same container ID on different nodes must count twice.
                db.execute("INSERT INTO owners VALUES(?, 'alice')", ('a' * 64,))
                db.execute("INSERT INTO container_records VALUES(?, 'unix:///missing.sock','test',?,?, 'fingerprint','create','',1,1)",
                           ('a' * 64, name + '-training', json.dumps(dict(image='test', network='bridge', port=2222, gpus='all'))))
                assert db.execute('SELECT count(*) FROM users').fetchone()[0] == 0
                assert not db.execute("SELECT name FROM sqlite_master WHERE name='members'").fetchall()
        with sync_playwright() as p:
            launch = dict(headless=True, args=['--no-sandbox'])
            if os.environ.get('PROJECT_ALPHA_BROWSER_EXECUTABLE'):
                launch['executable_path'] = os.environ['PROJECT_ALPHA_BROWSER_EXECUTABLE']
            browser = p.chromium.launch(**launch)
            context = browser.new_context(viewport=dict(width=1440, height=1000), reduced_motion='reduce')
            page = context.new_page()
            errors, requests = [], []
            page.on('pageerror', lambda error: errors.append(str(error)))
            page.on('request', lambda request: requests.append(request.url))
            public = p.request.new_context()
            assert public.get(url1).status == 401
            assert public.get(url1 + '/', headers={'Authorization': 'Bearer ' + token1}).status == 409
            page.goto(url)
            page.locator('#authUsername').fill('operator')
            page.locator('#authPassword').fill('A-test-password-123')
            page.locator('#authSubmit').click()
            expect(page.locator('#page-cluster')).to_be_visible()
            expect(page.locator('#clusterNodes')).to_contain_text('首个节点')
            expect(page.locator('body')).to_have_class('control-room')
            expect(page.locator('.platform-nav [data-page="overview"]')).not_to_be_visible()
            for name, node_url, token in [('GPU 01', url1, token1), ('GPU 02', url2, token2)]:
                page.locator('#clusterAdd').click()
                page.locator('#nodeName').fill(name)
                page.locator('#nodeURL').fill(node_url)
                page.locator('#nodeInternalIP').fill('10.0.0.11' if name == 'GPU 01' else '10.0.0.12')
                page.locator('#nodeToken').fill(token)
                page.locator('#nodeSave').click()
                expect(page.locator('#nodeDialog')).not_to_be_visible()
                expect(page.locator('#clusterNodes')).to_contain_text(name)
                assert page.locator('#nodeToken').input_value() == ''
            expect(page.locator('#clusterOnline')).to_have_text('2 / 2')
            expect(page.locator('#clusterContainers')).to_have_text('2')
            expect(page.locator('.node-services')).to_have_count(2)
            expect(page.locator('.node-disks')).to_have_count(2)
            expect(page.locator('.node-disks').first.get_by_role('meter', name='/ 磁盘占用', exact=True)).to_be_visible()
            expect(page.locator('[data-service="tetragon"]')).to_have_count(2)
            expect(page.locator('[data-service="dram-bw"]')).to_have_count(2)
            expect(page.locator('.node-services').first).to_contain_text('节点服务')
            # Searching and filtering keep the cluster totals; empty results can be cleared.
            page.locator('#clusterSearch').fill('GPU 02')
            expect(page.locator('.node-card')).to_have_count(1)
            expect(page.locator('.node-card h3')).to_have_text('GPU 02')
            expect(page.locator('#clusterContainers')).to_have_text('2')
            page.locator('[data-node-filter="offline"]').click()
            expect(page.locator('#clusterNodes')).to_contain_text('没有匹配的节点')
            page.locator('[data-clear-nodes]').click()
            expect(page.locator('.node-card')).to_have_count(2)
            page.locator('.node-open').first.focus()
            page.evaluate('ClusterUI.refresh()')
            assert page.locator('.node-open').first.evaluate('(el) => el === document.activeElement'), 'refresh lost keyboard focus'
            assert not any('/api/' in u and '/view' in u for u in requests), 'control room loaded a node snapshot'
            page.route(url + '/api/cluster/overview', lambda route: route.fulfill(status=503,
                       content_type='application/json', body=json.dumps(dict(error='临时连接失败'))), times=1)
            page.locator('#clusterRefresh').click()
            expect(page.locator('#clusterError')).to_contain_text('保留上次结果')
            expect(page.locator('#clusterContainers')).to_have_text('2')
            expect(page.locator('#clusterHealth')).to_have_text('集群状态更新失败')
            page.locator('#clusterRefresh').click()
            expect(page.locator('#clusterError')).to_be_empty()
            nodes = context.request.get(url + '/api/cluster/nodes').json()['nodes']
            assert all('token' not in n for n in nodes)
            first = next(n for n in nodes if n['name'] == 'GPU 01')
            second = next(n for n in nodes if n['name'] == 'GPU 02')
            check_cancelled_probe(page, url, first)
            assert not page.locator('#clusterScanSchedule').count()
            # Users register only on the central control, via the existing invitation flow.
            page.locator('.platform-nav [data-page="members"]').click()
            expect(page.locator('#memberSchemaEditor')).to_be_enabled()
            page.locator('#memberCreateInvitation').click()
            expect(page.locator('#memberInvitationDialog')).to_be_visible()
            code = page.locator('#memberInvitationCode').input_value()
            page.locator('#memberInvitationClose').click()
            response = public.post(url + '/api/members/register', data=dict(username='alice', password='Member-password-123', invitation_code=code,
                                  containers=[dict(node_id=n['id'], mode='skip') for n in nodes],
                                  ssh_public_key='ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f', schema_revision=1, profile={}))
            assert response.status == 201, response.text()
            registered_member_id = response.json()['id']
            # Associate the preloaded container without provisioning on a real daemon.
            with sqlite3.connect(root / 'control' / 'platform.sqlite3') as db:
                db.execute("INSERT INTO member_node_resources(member_id,node_id,state,container_id,name,updated_at) VALUES(?,?,'ready',?,?,1)",
                           (registered_member_id, second['id'], 'a' * 64, 'node-two-training'))
            page.locator('.platform-nav [data-page="allocations"]').click()
            expect(page.locator('#allocationRows')).to_contain_text('alice')
            expect(page.locator('#allocationRows summary')).to_contain_text('2 个容器 · 2 个节点')
            expect(page.locator('#allocationRows')).not_to_contain_text('未登记')
            page.route(url + '/api/cluster/overview', lambda route: route.fulfill(status=503,
                       content_type='application/json', body=json.dumps(dict(error='统计刷新失败'))), times=1)
            page.locator('#allocationsRefresh').click()
            expect(page.locator('#allocationStatus')).to_contain_text('上次结果')
            page.locator('#allocationSearch').fill('alice')
            expect(page.locator('#allocationStatus')).to_contain_text('上次结果')
            page.locator('#allocationSearch').fill('')
            page.locator('#allocationsRefresh').click()
            expect(page.locator('#allocationStatus')).to_contain_text('计算节点统计完整')
            expect(page.locator('#allocationRows')).to_contain_text('node-one-training')
            expect(page.locator('#allocationRows')).to_contain_text('node-two-training')
            page.screenshot(path='/tmp/project-alpha-cluster-users.png', full_page=True)
            page.locator('.platform-nav [data-page="cluster"]').click()
            page.screenshot(path='/tmp/project-alpha-cluster.png', full_page=True)
            page.set_viewport_size(dict(width=390, height=844))
            assert page.evaluate('document.documentElement.scrollWidth <= window.innerWidth'), 'mobile overflow'
            page.screenshot(path='/tmp/project-alpha-cluster-mobile.png', full_page=True)
            page.set_viewport_size(dict(width=1440, height=1000))
            # The name area is part of the card's real link, not a JS-only click target.
            card_title = page.locator('.node-card').filter(has=page.locator(f'a.node-open[href="/nodes/{first["id"]}/"]')).locator('h3')
            card_title.scroll_into_view_if_needed()
            box = card_title.bounding_box()
            page.mouse.click(box['x'] + 10, box['y'] + 10)
            expect(page.locator('#page-dashboard')).to_be_visible()
            expect(page.locator('#nodeContextName')).to_have_text('GPU 01')
            expect(page.locator('body')).not_to_have_class('control-room')
            expect(page.locator('.platform-nav [data-page="members"]')).not_to_be_visible()
            # Hold the final deferred module until the session handlers have registered.
            delayed = []
            page.route(url + '/cluster.js', lambda route: delayed.append(route), times=1)
            page.goto(url + '/nodes/' + first['id'] + '/', wait_until='commit')
            for _ in range(100):
                if page.evaluate('typeof showAuth === "function"'):
                    break
                page.wait_for_timeout(25)
            assert page.evaluate('typeof showAuth === "function"')
            page.wait_for_timeout(500)
            assert delayed
            delayed[0].continue_()
            page.wait_for_load_state('domcontentloaded')
            expect(page.locator('#page-dashboard')).to_be_visible()
            expect(page.locator('.platform-nav [data-page="members"]')).not_to_be_visible()
            page.screenshot(path='/tmp/project-alpha-node-dashboard.png', full_page=True)
            page.locator('.platform-nav [data-page="overview"]').click()
            expect(page.locator('#nodeDisks .volume').first).to_be_visible()
            assert not any('/api/jobs' in u or '/api/settings' in u for u in requests)
            assert all(not u.startswith(url1 + '/') and not u.startswith(url2 + '/') for u in requests), 'browser connected directly to worker'
            page.locator('#nodeContext a').click()
            expect(page.locator('#page-cluster')).to_be_visible()
            # A worker becoming unavailable after the overview loaded cannot log us out.
            node2.terminate()
            node2.wait(timeout=10)
            node2, restarted_url, _ = start('node-two', '--worker', urlsplit(url2).port, override='invalid-token-' * 5)
            assert restarted_url == url2
            page.locator(f'a.node-open[href="/nodes/{second["id"]}/"]').click()
            expect(page.locator('#nodeUnavailableDialog')).to_be_visible()
            expect(page.locator('#page-cluster')).to_be_visible()
            expect(page.locator('#authPanel')).not_to_be_visible()
            page.locator('#nodeUnavailableClose').click()
            # Direct navigation to a failed node also preserves the authenticated workspace.
            page.goto(url + '/nodes/' + second['id'] + '/')
            expect(page.locator('#nodeUnavailableDialog')).to_be_visible()
            expect(page.locator('#authPanel')).not_to_be_visible()
            page.locator('#nodeUnavailableHome').click()
            expect(page.locator('#page-cluster')).to_be_visible()
            node2.terminate()
            node2.wait(timeout=10)
            page.locator('#clusterRefresh').click()
            expect(page.locator('#clusterPartial')).to_be_visible()
            expect(page.locator('#clusterOnline')).to_have_text('1 / 2')
            expect(page.locator('#clusterHealth')).to_have_text('1 个节点暂时不可用')
            page.locator('[data-node-filter="offline"]').click()
            expect(page.locator('.node-card')).to_have_count(1)
            expect(page.locator('.node-metrics strong').first).to_have_text('—')
            page.locator('.node-open').click()
            expect(page.locator('#nodeUnavailableDialog')).to_be_visible()
            expect(page.locator('#page-cluster')).to_be_visible()
            expect(page.locator('#authPanel')).not_to_be_visible()
            page.locator('#nodeUnavailableClose').click()
            page.screenshot(path='/tmp/project-alpha-cluster-offline.png', full_page=True)
            # Per-node reconnect stays in the directory, blocks duplicate clicks,
            # and reports a failed attempt without changing the central session.
            page.evaluate('clearTimeout(platform.poll)')
            reconnect_path = url + '/api/cluster/nodes/' + second['id'] + '/reconnect'
            deferred_reconnects = []
            page.route(reconnect_path, lambda route: deferred_reconnects.append(route), times=1)
            reconnect_button = page.locator(f'[data-reconnect-node="{second["id"]}"]')
            reconnect_button.click()
            expect(reconnect_button).to_be_disabled()
            expect(reconnect_button).to_have_text('正在重连…')
            page.evaluate('document.querySelector("[data-reconnect-node]").dispatchEvent(new MouseEvent("click", {bubbles:true}))')
            assert len(deferred_reconnects) == 1
            deferred_reconnects[0].continue_()
            expect(reconnect_button).to_be_enabled()
            expect(page.locator('.node-unavailable')).to_contain_text('节点连接中断')
            expect(page.locator('#page-cluster')).to_be_visible()
            expect(page.locator('#authPanel')).not_to_be_visible()
            page.set_viewport_size(dict(width=390, height=844))
            assert page.evaluate('document.documentElement.scrollWidth <= window.innerWidth'), 'offline reconnect card overflow'
            page.set_viewport_size(dict(width=1440, height=1000))
            node2, restarted_url, restarted_token = start('node-two', '--worker', urlsplit(url2).port)
            assert restarted_url == url2 and restarted_token == token2
            with page.expect_response(lambda response: response.url == reconnect_path and response.request.method == 'POST') as reconnected:
                reconnect_button.click()
            assert reconnected.value.status == 200
            expect(page.locator('#clusterOnline')).to_have_text('2 / 2')
            expect(page.locator('#clusterNodes')).to_contain_text('没有匹配的节点')
            expect(page.locator('#clusterPartial')).to_be_hidden()
            expect(page.locator('#page-cluster')).to_be_visible()
            # Restore an offline observation for the existing enter-node retry check.
            node2.kill()
            node2.wait(timeout=10)
            page.locator('#clusterRefresh').click()
            expect(page.locator('#clusterOnline')).to_have_text('1 / 2')
            # Kill and restart the default worker, keeping its data and listening address.
            # The stale offline card must probe again without waiting for an overview refresh.
            page.evaluate('clearTimeout(platform.poll)')
            node2, restarted_url, restarted_token = start('node-two', '--worker', urlsplit(url2).port)
            assert restarted_url == url2 and restarted_token == token2, 'restart changed node credentials'
            page.locator('.node-open').click()
            expect(page.locator('#page-dashboard')).to_be_visible()
            expect(page.locator('#nodeContextName')).to_have_text('GPU 02')
            expect(page.locator('.platform-nav [data-page="members"]')).not_to_be_visible()
            # Recover within an already-open node page using the failure dialog.
            node2.kill()
            node2.wait(timeout=10)
            page.reload()
            expect(page.locator('#nodeUnavailableDialog')).to_be_visible()
            expect(page.locator('#authPanel')).not_to_be_visible()
            page.evaluate('clearTimeout(platform.poll)')
            node2, _, restarted_token = start('node-two', '--worker', urlsplit(url2).port)
            assert restarted_token == token2
            page.locator('#nodeUnavailableRetry').click()
            expect(page.locator('#nodeUnavailableDialog')).not_to_be_visible()
            expect(page.locator('#page-dashboard')).to_be_visible()
            expect(page.locator('#authPanel')).not_to_be_visible()
            page.locator('#nodeContext a').click()
            expect(page.locator('#clusterOnline')).to_have_text('2 / 2')
            page.locator('#clusterRefresh').click()
            expect(page.locator('#clusterOnline')).to_have_text('2 / 2')
            page.reload()
            expect(page.locator('#clusterOnline')).to_have_text('2 / 2')
            page.locator('[data-node-filter="all"]').click()
            csrf = page.evaluate('platform.csrf')
            blocked = context.request.delete(url + '/api/cluster/nodes/' + second['id'], headers={'X-CSRF-Token': csrf}, data={})
            assert blocked.status == 409, blocked.text()
            # This fixture creates no Tailscale shares or bastion keys.
            with sqlite3.connect(root / 'control' / 'platform.sqlite3') as db:
                db.execute("UPDATE member_access SET invite_state='deleted',key_state='deleted' WHERE member_id=?",
                           (registered_member_id,))
            page.locator('.platform-nav [data-page="allocations"]').click()
            page.set_viewport_size(dict(width=390, height=844))
            assert page.evaluate('document.documentElement.scrollWidth <= window.innerWidth'), 'member delete mobile overflow'
            delete_member = page.locator(f'[data-delete-member="{registered_member_id}"]')
            expect(delete_member).to_be_hidden()
            page.locator('#allocationRows details[data-owner="alice"] summary').click()
            expect(delete_member).to_be_visible()
            page.set_viewport_size(dict(width=1440, height=1000))
            delete_member.click()
            expect(page.locator('#memberDeleteDialog')).to_be_visible()
            page.locator('#memberDeleteConfirm').fill('alice')
            page.locator('#memberDeleteSubmit').click()
            expect(page.locator('#memberDeleteError')).to_contain_text('删除使用者未完成')
            # The fixture has no Docker daemon. Verify ownership survived the failed
            # key removal, then unassign the containers and retry the deletion.
            for node, name in [(first, 'node-one'), (second, 'node-two')]:
                with sqlite3.connect(root / name / 'platform.sqlite3') as db:
                    assert db.execute('SELECT owner FROM managed_containers').fetchall() == [('alice',)]
                released = context.request.put(url + '/api/cluster/nodes/' + node['id'] + '/api/owners',
                                               headers={'X-CSRF-Token': csrf}, data=dict(container_id='a' * 64, owner=''))
                assert released.ok, released.text()
            page.locator('#memberDeleteSubmit').click()
            expect(page.locator('#memberDeleteDialog')).not_to_be_visible()
            expect(page.locator('#allocationRows')).not_to_contain_text('alice')
            expect(page.locator('#allocationRows')).to_contain_text('未关联成员')
            expect(page.locator('#allocationRows')).to_contain_text('node-one-training')
            expect(page.locator('#allocationRows')).to_contain_text('node-two-training')
            expect(page.locator('#allocationContainerCount')).to_have_text('2')
            remaining = context.request.get(url + '/api/members/' + registered_member_id + '/resources')
            assert remaining.status == 404, remaining.text()
            for node_name in ['node-one', 'node-two']:
                with sqlite3.connect(root / node_name / 'platform.sqlite3') as db:
                    assert db.execute('SELECT owner FROM managed_containers').fetchall() == [('',)]
                    assert db.execute('SELECT owner FROM owners').fetchall() == [('',)]
            page.set_viewport_size(dict(width=390, height=844))
            assert page.evaluate('document.documentElement.scrollWidth <= window.innerWidth'), 'allocation mobile overflow'
            page.set_viewport_size(dict(width=1440, height=1000))
            page.locator('.platform-nav [data-page="cluster"]').click()
            page.locator(f'[data-toggle-node="{second["id"]}"]').click()
            page.locator(f'[data-remove-node="{second["id"]}"]').click()
            page.locator('#nodeRemoveConfirm').click()
            expect(page.locator('#nodeRemoveDialog')).not_to_be_visible()
            expect(page.locator('#clusterOnline')).to_have_text('1 / 1')
            # Viewer role is central and applies to every proxied node operation.
            page.locator('#platformNav [data-page=settings]').click()
            page.locator('#newUsername').fill('viewer')
            page.locator('#newPassword').fill('A-test-password-123')
            page.locator('#newRole').select_option('viewer')
            with page.expect_response(lambda r: r.url == url+'/api/users' and r.request.method == 'POST') as created:
                page.locator('#createUserForm button').click()
            assert created.value.status == 201
            expect(page.locator('#message')).to_have_text('账号已创建。')
            for width in (320, 390):
                page.set_viewport_size(dict(width=width, height=844))
                assert page.locator('#settings-accounts .table-scroll').evaluate('(e)=>e.scrollWidth<=e.clientWidth')
                expect(page.locator('#usersBody button')).to_be_visible()
            page.set_viewport_size(dict(width=1440, height=1000))
            page.locator('#platformNav [data-page=cluster]').click()
            expect(page.locator('#message')).to_be_hidden()
            page.locator('#logoutButton').click()
            page.locator('#authUsername').fill('viewer')
            page.locator('#authPassword').fill('A-test-password-123')
            page.locator('#authSubmit').click()
            expect(page.locator('#page-cluster')).to_be_visible()
            expect(page.locator('#clusterAdd')).not_to_be_visible()
            expect(page.locator('[data-edit-node]')).to_have_count(0)
            expect(page.locator('[data-remove-node]')).to_have_count(0)
            expect(page.locator('[data-reconnect-node]')).to_have_count(0)
            viewer_csrf = page.evaluate('platform.csrf')
            denied = context.request.post(url + '/api/cluster/nodes/' + first['id'] + '/api/storage/workspace',
                                          headers={'X-CSRF-Token': viewer_csrf}, data={})
            assert denied.status == 403
            assert not errors, errors
            with sqlite3.connect(root / 'control' / 'platform.sqlite3') as db:
                assert not db.execute("SELECT name FROM sqlite_master WHERE name='jobs'").fetchall()
            browser.close()
        print('Cluster browser checks passed: API-only workers, central members, two-node statistics, online capacity, deferred module loading, persisted tokens, offline/auth failure dialogs and crash recovery, removal, viewer guards and mobile layout.')
    finally:
        for process in reversed(processes):
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=15)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()
        for log in logs:
            log.close()
