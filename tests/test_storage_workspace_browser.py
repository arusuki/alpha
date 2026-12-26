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
args = [{root.name!r}+'-ops' if a=='project-alpha-ops' else a for a in sys.argv[1:]]
if 'ps' in args:
    args.extend(['--filter', 'label='+{label!r}])
os.execv(cmd, [cmd]+args)
""")
        cli.chmod(0o700)
        control, _ = start(stack, binary, root, 'control')

        def workload(name):
            data = root / name
            (data / 'models').mkdir(parents=True)
            (data / 'models' / ('weights-'+name)).write_bytes(b'a' * 32768)
            deep = data / 'models' / 'archive'
            deep.mkdir()
            (deep / 'hidden.bin').write_bytes(b'z'*1048576)
            (data / (name+'.txt')).write_text('test')
            cid = docker('run', '--rm', '--detach', '--pull', 'never', '--network', 'none',
                         '--name', root.name+'-'+name, '--label', label, '--mount',
                         f'type=bind,src={data},dst=/workspace', 'alpine:latest', 'sleep', '660')
            stack.callback(docker, 'rm', '-f', cid)
            return cid

        target, other = workload('alpha'), workload('beta')
        worker, token = start(stack, binary, root, 'worker')
        with sqlite3.connect(root / 'worker' / 'platform.sqlite3') as db:
            owner = db.execute("SELECT instance_id FROM service_identity WHERE id=1").fetchone()[0]

        def sessions():
            return docker('ps', '--no-trunc', '--filter', 'label=project-alpha.storage-workspace='+owner, '-q').split()

        def cleanup_workspace():
            for session in sessions():
                docker('rm', '-f', session)

        stack.callback(cleanup_workspace)
        for _ in range(80):
            if sessions():
                break
            time.sleep(.1)
        initial, = sessions()
        def listener(session):
            procs = docker('top', session, '-eo', 'pid,args').splitlines()[1:]
            assert len(procs)==1 and 'workspace-helper index' in procs[0], procs
            return procs[0].split()[0]
        pid = listener(initial)
        def watches(session):
            result = docker('exec',session,'sh','-c',
                'for f in /proc/1/fd/*; do if [ "$(readlink "$f")" = anon_inode:inotify ]; then grep -c "^inotify" /proc/1/fdinfo/"${f##*/}" || :; fi; done')
            return sum(map(int, result.split()))
        assert watches(initial)==0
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
        page.goto(control+'/#members')
        page.locator('#memberCreateInvitation').click()
        expect(page.locator('#memberInvitationDialog')).to_be_visible()
        registered = context.request.post(control+'/api/members/register',data=dict(
            username='alice',password='Member-password-123',schema_revision=1,profile={},
            invitation_code=page.locator('#memberInvitationCode').input_value(),
            containers=[dict(node_id=node,mode='skip')],
            ssh_public_key='ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f'))
        assert registered.ok,registered.text()
        with sqlite3.connect(root/'worker'/'platform.sqlite3') as db:
            db.execute("INSERT INTO owners VALUES(?, 'alice')",(target,))
        page.goto(control+'/nodes/'+node+'/#overview')
        files = page.locator('.live-list')
        picker = page.locator('[data-slot=target]')
        expect(page.locator('[data-slot=heading]')).to_contain_text('按归属')
        owner_button=page.get_by_role('button',name='设置容器归属')
        refresh=page.get_by_role('button',name='刷新容器列表')
        update=page.get_by_role('button',name='更新挂载')
        expect(refresh).to_be_visible()
        expect(owner_button).to_have_count(0)
        expect(update).to_have_count(0)
        expect(page.locator('[data-slot=overview]')).to_contain_text('Host')
        expect(picker).not_to_contain_text(root.name)
        expect(page.locator('[data-slot=overview]')).to_contain_text('alice')
        page.locator('[data-tune]').click()
        dial=page.get_by_role('slider', name='整盘同步周期（分钟）')
        expect(dial).to_have_value('60')
        expect(page.locator('[data-recheck]')).to_be_enabled(timeout=25000)
        expect(page.locator('.poll-timing')).to_contain_text('预计下轮完成')
        page.set_viewport_size(dict(width=360, height=780))
        assert page.locator('#onlineStorage').evaluate('(e)=>e.scrollWidth<=e.clientWidth')
        page.set_viewport_size(dict(width=1330, height=940))
        dial.press('ArrowLeft')
        expect(dial).to_have_value('55')
        page.locator('[data-apply]').click()
        expect(page.locator('[data-apply]')).to_be_disabled()
        assert any(a.get('interval_minutes')==55 for a in actions)
        expect(page.locator('[data-recheck]')).to_be_enabled()
        page.locator('[data-recheck]').click()
        expect(page.locator('.poll-setting [role=status]')).to_contain_text('同步已开始')
        cold = time.monotonic()
        page.locator('.usage-key').filter(has_text='alice').click()
        page.locator('button.usage-key').filter(has_text='/workspace').click()
        expect(files).to_contain_text('models/', timeout=12000)
        live, = sessions()
        assert live == initial
        assert set(docker('exec', live, 'ls', '/mnt').split()) == {root.name+'-alpha',root.name+'-beta'}
        expect(page.locator('.usage-keys')).to_contain_text('models',timeout=30000)
        print('First view ms',round((time.monotonic()-cold)*1000),flush=True)
        expect(page.locator('[data-slot=chart] .usage-ring')).to_contain_text('MiB',timeout=20000)
        expect(page.locator('[data-slot=coverage]')).to_be_empty()
        route = control+'/api/cluster/nodes/'+node+'/api/storage/workspace'
        def view(path='',session=live):
            res=context.request.post(route,headers={'X-CSRF-Token':setup.json()['csrf']},
                data=dict(action='list',session=session,container=target,source=1,path=path))
            assert res.ok,res.text()
            return res.json()
        def reconcile():
            res=context.request.post(route,headers={'X-CSRF-Token':setup.json()['csrf']},
                                     data=dict(action='recheck',session=live))
            assert res.ok,res.text()
        before=view()
        assert before['measurement']['pending']==0
        (root/'alpha'/'models'/'archive'/'before-open.bin').write_bytes(b'x'*2097152)
        reconcile()
        expect(page.locator('[data-slot=chart] .usage-ring')).to_contain_text('3.0',timeout=12000)
        assert view()['measurement']['allocated']==before['measurement']['allocated']+2097152
        (root/'alpha'/'models'/'archive'/'before-open.bin').unlink()
        reconcile()
        expect(page.locator('[data-slot=chart] .usage-ring')).to_contain_text('1.0',timeout=12000)
        after_delete=view()
        assert after_delete['measurement']['allocated']==before['measurement']['allocated']
        warm=time.monotonic()
        models=view('models')
        print('Cached child ms',round((time.monotonic()-warm)*1000),flush=True)
        assert models['measurement']['observed_at']<=after_delete['measurement']['observed_at']
        assert not models['measuring']
        page.locator('.usage-key[data-dir=models]').click()
        expect(page.locator('.usage-ring')).to_contain_text('MiB')
        expect(files).to_contain_text('weights-alpha')
        assert view()['measurement']['pending']==0
        personal=browser.new_page()
        personal.on('pageerror',lambda exc:errors.append(str(exc)))
        personal.goto(control+'/status/alice')
        personal.locator('#loginPassword').fill('Member-password-123')
        personal.locator('#loginSubmit').click()
        personal.locator('#memberNav [data-page=disk]').click(timeout=12000)
        personal.locator('[data-action=mine]').click(timeout=12000)
        expect(personal.locator('[data-source="1"]')).to_have_attribute('aria-pressed','true')
        expect(personal.locator('.usage-ring')).to_contain_text('MiB')
        expect(personal.locator('select[data-slot=target]')).to_have_count(0)
        personal.locator('.usage-key[data-dir=models]').click()
        expect(personal.locator('.live-list')).to_contain_text('weights-alpha')
        assert not personal.locator('.poll-setting,[data-tune],[data-owner],[data-sync]').count()
        (root/'alpha'/'models'/'manual.bin').write_bytes(b'test')
        page.locator('[data-action=reload]').click()
        expect(files).to_contain_text('manual.bin',timeout=4000)
        assert any(a.get('refresh') for a in actions)
        started=time.monotonic()
        docker('exec',target,'sh','-c','dd if=/dev/zero of=/workspace/models/new.ckpt bs=4096 count=512 2>/dev/null; touch /tmp/new.ckpt')
        expect(files).to_contain_text('new.ckpt',timeout=12000)
        expect(personal.locator('.live-list')).to_contain_text('new.ckpt')
        expect(personal.locator('.usage-keys')).to_contain_text('2 MiB')
        print('Write to both UIs ms',round((time.monotonic()-started)*1000),flush=True)
        assert any(a.get('after') for a in actions)
        docker('exec',target,'mv','/workspace/models/archive','/workspace/models/renamed')
        reconcile()
        expect(files).to_contain_text('renamed/',timeout=12000)
        expect(page.locator('.usage-keys')).to_contain_text('1 MiB')
        page.locator('.live-list [data-dir=renamed]').click()
        expect(files).to_contain_text('hidden.bin')
        docker('exec',target,'touch','/workspace/models/renamed/event-after-rename')
        expect(files).to_contain_text('event-after-rename',timeout=75000)
        assert view()['measurement']['pending']==0
        picker.select_option(other)
        page.locator('[data-source="1"]').click()
        expect(files).to_contain_text('beta.txt')
        expect(files).not_to_contain_text('new.ckpt')
        assert sessions() == [live]
        picker.select_option(target)
        page.locator('.live-list [data-dir=tmp]').click()
        expect(files).to_contain_text('new.ckpt',timeout=75000)
        assert listener(live)==pid and watches(live)==0
        assert not page.locator('#onlineStorage details:not(.usage-difference), #onlineStorage [data-copy]').count()
        expect(page.locator('#onlineStorage .usage-difference')).to_be_hidden()
        expect(update).to_have_count(0)
        owner_button.click()
        expect(page.locator('#ownerContainer')).to_contain_text(target[:8])
        expect(page.locator('#ownerInput')).to_have_value('alice')
        page.locator('#closeOwner').click()
        third = workload('gamma')
        refresh.click()
        expect(page.locator('.live-mounts')).to_contain_text('容器、挂载或归属配置已变化')
        page.once('dialog',lambda d:d.dismiss())
        update.click()
        assert sessions() == [live]
        assert not any(a['action']=='sync' for a in actions)
        page.locator('[data-action=home]').click()
        expect(owner_button).to_have_count(0)
        page.once('dialog',lambda d:d.accept())
        update.click()
        picker.select_option(third,timeout=12000)
        expect(update).to_have_count(0)
        page.locator('[data-source="1"]').click()
        expect(files).to_contain_text('gamma.txt')
        rebuilt, = sessions()
        for _ in range(60):
            restored=view(session=rebuilt)
            if restored.get('measurement'):
                break
            time.sleep(.1)
        assert restored['measurement']['pending']==0
        docker('exec',target,'touch','/workspace/models/after-sync')
        expect(personal.locator('.live-list')).to_contain_text('after-sync',timeout=75000)
        personal.close()
        stable=restored['revision']
        pid=listener(rebuilt)
        assert rebuilt != live and sum(a['action']=='sync' for a in actions) == 1
        page.set_viewport_size(dict(width=390, height=844))
        assert page.locator('#onlineStorage').evaluate('(e)=>e.scrollWidth<=e.clientWidth')
        page.goto('about:blank')
        assert sessions()==[rebuilt]
        docker('exec',target,'touch','/workspace/models/renamed/while-closed')
        time.sleep(65)
        assert listener(rebuilt)==pid and watches(rebuilt)==0
        page.goto(control+'/nodes/'+node+'/#overview')
        expect(page.locator('[data-slot=target] option')).to_have_count(4)
        page.locator('[data-tune]').click()
        expect(dial).to_have_value('55')
        reopened,=sessions()
        cached = view('models/renamed',reopened)
        assert any(row['name']=='while-closed' for row in cached['entries'])
        assert cached['revision'].split('/')[0]==stable.split('/')[0]
        assert reopened==rebuilt
        picker.select_option(target)
        page.locator('[data-source="1"]').click()
        expect(files).to_contain_text('alpha.txt')
        expect(page.locator('.usage-keys')).to_contain_text('models')
        docker('kill',rebuilt)
        for _ in range(100):
            if sessions() and sessions()!=[rebuilt]:
                break
            time.sleep(.1)
        recovered,=sessions()
        assert recovered!=rebuilt and listener(recovered)!=pid and watches(recovered)==0
        docker('exec',target,'touch','/workspace/after-recovery')
        expect(files).to_contain_text('after-recovery',timeout=75000)
        untouched=view('models/renamed',recovered)
        assert untouched.get('measurement')
        def listener_cpu():
            stats=docker('exec',recovered,'sh','-c','cat /proc/1/task/*/schedstat')
            return sum(int(line.split()[0]) for line in stats.splitlines())/1e6
        cpu=listener_cpu()
        started=time.monotonic()
        for n in range(64):
            (root/'alpha'/f'burst-{n:02d}').write_bytes(b'x'*4096)
        expect(files).to_contain_text('burst-63',timeout=75000)
        elapsed=time.monotonic()-started
        print('64 writes to browser ms',round(elapsed*1000),
              'listener CPU ms',round(listener_cpu()-cpu,2),flush=True)
        entries=view(session=recovered)['entries']
        assert sum(row['name'].startswith('burst-') for row in entries)==64
        assert view('models/renamed',recovered)['revision']==untouched['revision']
        assert not errors, errors
        print('Node workspace passed: one instance, three workload aliases, merged root, bind, reuse and explicit sync.')


if __name__ == '__main__' and os.environ.get('PROJECT_ALPHA_TEST_WORKSPACE') == '1':
    check()
