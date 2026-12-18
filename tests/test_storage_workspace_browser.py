"""Opt-in end-to-end check with a disposable worker, control and Docker workload."""
import os
import re
import shutil
import sqlite3
import subprocess
import tempfile
import time
from contextlib import ExitStack
from pathlib import Path

from browser_support import launch_options
from playwright.sync_api import expect, sync_playwright


def docker(*args):
    return subprocess.check_output(['docker', '--host', 'unix:///var/run/docker.sock', *args], text=True).strip()


def start(stack, binary, root, role):
    log = stack.enter_context((root / (role + '.log')).open('w+'))
    env = dict(os.environ, PROJECT_ALPHA_WORKER_TOKEN='')
    if role == 'worker':
        env['PATH'] = str(root)+os.pathsep+env['PATH']
    process = subprocess.Popen([str(binary), '--' + role, '--data-dir', str(root / role), '--port', '0',
                                '--tetragon-socket', str(root / 'unused.sock')], stdout=log, stderr=log, env=env)
    stack.callback(process.wait, timeout=15)
    stack.callback(process.terminate)
    for _ in range(100):
        log.seek(0)
        output = log.read()
        url = re.search(r'project alpha: (http://127\.0\.0\.1:\d+)', output)
        token = re.search(r'worker token .*: ([a-f0-9]{64})', output)
        if url and (role == 'control' or token):
            return url[1], token[1] if token else ''
        time.sleep(.1)
    raise AssertionError('Test ' + role + ' failed to start')


def check():
    with ExitStack() as stack:
        root = Path(stack.enter_context(tempfile.TemporaryDirectory(prefix='storage-live-')))
        binary = root / 'project-alpha'
        subprocess.run(['go', 'build', '-o', str(binary), './cmd/project-alpha'], check=True)
        # Only expose our own disposable workloads to discovery on a shared test host.
        label = 'alpha.workspace-test='+root.name
        cli = root / 'docker'
        cli.write_text(f"""#!/usr/bin/python3
import os,sys
cmd = {shutil.which('docker')!r}
args = sys.argv[1:]
if 'ps' in args:
    args.extend(['--filter', 'label='+{label!r}])
os.execv(cmd, [cmd]+args)
""")
        cli.chmod(0o700)
        control, _ = start(stack, binary, root, 'control')
        worker, token = start(stack, binary, root, 'worker')

        def workload(name):
            data = root / name
            (data / 'models').mkdir(parents=True)
            (data / 'models' / ('weights-'+name)).write_bytes(b'a' * 32768)
            (data / (name+'.txt')).write_text('test')
            cid = docker('run', '--rm', '--detach', '--pull', 'never', '--network', 'none',
                         '--name', root.name+'-'+name, '--label', label, '--mount',
                         f'type=bind,src={data},dst=/workspace', 'alpine:latest', 'sleep', '200')
            stack.callback(docker, 'rm', '-f', cid)
            return cid

        target, other = workload('alpha'), workload('beta')
        with sqlite3.connect(root / 'worker' / 'platform.sqlite3') as db:
            owner = db.execute("SELECT instance_id FROM service_identity WHERE id=1").fetchone()[0]

        def sessions():
            return docker('ps', '--no-trunc', '--filter', 'label=project-alpha.storage-workspace='+owner, '-q').split()

        def cleanup_workspace():
            for session in sessions():
                docker('rm', '-f', session)

        stack.callback(cleanup_workspace)
        p = stack.enter_context(sync_playwright())
        browser = p.chromium.launch(**launch_options())
        stack.callback(browser.close)
        context = browser.new_context(viewport=dict(width=1330, height=940))
        setup = context.request.post(control+'/api/setup', data=dict(username='operator', password='A-test-password-123'))
        assert setup.ok, setup.status
        add = context.request.post(control+'/api/cluster/nodes', headers={'X-CSRF-Token': setup.json()['csrf']},
                                   data=dict(name='Storage test', kind='worker', url=worker, token=token, internal_ip='10.0.0.11'))
        assert add.ok, add.status
        node = context.request.get(control+'/api/cluster/nodes').json()['nodes'][0]['id']
        page = context.new_page()
        errors = []
        page.on('pageerror', lambda exc: errors.append(str(exc)))
        actions = []
        page.on('request', lambda r: actions.append(r.post_data_json)
                if r.url.endswith('/storage/workspace') and r.method == 'POST' else None)
        page.goto(control+'/nodes/'+node+'/#overview')
        page.locator('#openLiveStorage').click()
        expect(page.locator('#livePlan')).to_contain_text('2 个可挂载')
        page.locator('#liveStart').click()
        expect(page.locator('#liveFiles')).to_contain_text('models/', timeout=12000)
        expect(page.locator('#liveAlias')).to_contain_text('/'+root.name+'-alpha/workspace')
        live, = sessions()
        assert set(docker('exec', live, 'ls', '/mnt').split()) == {root.name+'-alpha', root.name+'-beta'}
        try:
            expect(page.locator('#liveMap')).to_contain_text('models/', timeout=12000)
        except AssertionError:
            print(page.locator('#liveNote').inner_text(), page.locator('#liveError').inner_text(), errors)
            raise
        assert '%' in page.locator('#liveMap').inner_text()
        assert sum(bool(a.get('refresh_usage')) for a in actions) == 1
        assert any(a.get('usage_only') for a in actions) and all(a['action']!='measure' for a in actions)
        page.locator('#liveAuto').uncheck()
        page.locator('#liveMap button').filter(has_text='models').click()
        expect(page.locator('#liveFiles')).to_contain_text('weights')
        docker('exec', target, 'touch', '/workspace/models/new.ckpt', '/tmp/new.ckpt')
        page.locator('#liveReload').click()
        expect(page.locator('#liveFiles')).to_contain_text('new.ckpt')
        page.locator('#liveMeasure').click()
        expect(page.locator('#liveMap')).to_contain_text('weights', timeout=10000)
        assert sum(bool(a.get('refresh_usage')) for a in actions) == 2
        page.locator('#liveTarget').select_option(other)
        expect(page.locator('#liveFiles')).to_contain_text('beta.txt')
        expect(page.locator('#liveAlias')).to_contain_text('/'+root.name+'-beta/workspace')
        page.locator('#liveFiles button').filter(has_text='models/').click()
        expect(page.locator('#liveFiles')).to_contain_text('weights-beta')
        expect(page.locator('#liveFiles')).not_to_contain_text('new.ckpt')
        expect(page.locator('#liveMap')).not_to_be_visible()
        assert sessions() == [live]
        page.locator('#liveTarget').select_option(target)
        expect(page.locator('#liveFiles')).to_contain_text('alpha.txt')
        page.locator('#liveHide').click()
        page.locator('#openLiveStorage').click()
        expect(page.locator('#liveFiles')).to_contain_text('models/')
        assert sum(a['action']=='open' for a in actions) == 1
        page.locator('#liveSources button').filter(has_text='合并视图').click()
        page.locator('#liveFiles button').filter(has_text='tmp/').click()
        expect(page.locator('#liveFiles')).to_contain_text('new.ckpt')
        third = workload('gamma')
        page.locator('#liveSync').click()
        expect(page.locator('#liveChanges')).to_be_visible()
        assert sessions() == [live]
        page.once('dialog', lambda d: d.accept())
        page.locator('#liveSync').click()
        expect(page.locator('#liveChanges')).not_to_be_visible(timeout=12000)
        page.locator('#liveTarget').select_option(third)
        expect(page.locator('#liveFiles')).to_contain_text('gamma.txt')
        rebuilt, = sessions()
        assert rebuilt != live and sum(a['action']=='sync' for a in actions) == 1
        page.set_viewport_size(dict(width=390, height=844))
        assert page.locator('#liveStorage').evaluate('(e)=>e.scrollWidth<=e.clientWidth')
        page.once('dialog', lambda d: d.accept())
        page.locator('#liveStop').click()
        expect(page.locator('#liveChoose')).to_be_visible()
        assert not sessions()
        assert not errors, errors
        print('Node workspace passed: one instance, three workload aliases, merged root, bind, reuse and explicit sync.')


if __name__ == '__main__' and os.environ.get('PROJECT_ALPHA_TEST_WORKSPACE') == '1':
    check()
