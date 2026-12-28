"""Control statistics distinguish registered members, unassigned containers and unknown nodes."""
import copy
from browser_support import BrowserHandler, launch_options, start_server
from playwright.sync_api import sync_playwright, expect

node_id = 'e' * 32
containers = [dict(id=f'{i:064x}', name=f'container-{i:02d}', owner='alice' if i == 0 else '',
                   managed=True, state='running', observed_at='2026-10-07T08:00:00Z') for i in range(19)]
containers[-1]['managed'] = False
node = dict(id=node_id, name='GPU 01', kind='worker', url='http://10.0.0.11:8765',
            internal_ip='10.0.0.11', online=True, compatible=True,
            inventory=dict(host='gpu-01', containers=containers, observed_at='2026-10-07T08:00:00Z',
                           filesystems=[], gpu=dict(at=1791360000, stale=False, error='', warning='', devices=[])))
data = dict(nodes=[node], members=[
    dict(id='a'*32, username='alice', registered=True, count=1,
         nodes=[dict(id=node_id, name='GPU 01', containers=containers[:1])]),
    dict(username='', registered=False, count=18,
         nodes=[dict(id=node_id, name='GPU 01', containers=containers[1:])])],
    online=1, container_count=19, partial=False, checked_at=1791360000)
role = 'admin'
failure = False


def check_motion(page, toggle):
    page.emulate_media(reduced_motion='no-preference')
    toggle.focus()
    result = toggle.evaluate("""button => {
        const row = button.closest('details') || button.closest('[data-flow]');
        const panel = row.querySelector('.fold-clip');
        const height = () => panel.getBoundingClientRect().height;
        function reverse() {
            button.click();
            const a = panel.getAnimations().find(a => a.id === 'alpha-fold');
            a.pause();
            a.currentTime = 0;
            return a;
        }
        const top = button.getBoundingClientRect().top;
        const entering = reverse();
        entering.currentTime = entering.effect.getTiming().duration / 4;
        const full = panel.firstElementChild.getBoundingClientRect().height, opened = height();
        const leaving = reverse(), start = height();
        leaving.currentTime = leaving.effect.getTiming().duration / 4;
        const closed = height(), inert = panel.inert;
        reverse();
        return {full, opened, start, closed, inert, current:height(),
                shift:button.getBoundingClientRect().top - top};
    }""")
    assert 0 < result['closed'] < result['opened'] < result['full'], result
    assert abs(result['opened'] - result['start']) < 1 and abs(result['closed'] - result['current']) < 1, result
    assert result['inert'] and abs(result['shift']) < 1, result
    expect(toggle).to_be_focused()
    page.emulate_media(reduced_motion='reduce')
    page.wait_for_function("!document.getAnimations().some(a => a.id === 'alpha-fold')")
    toggle.press('Enter')
    assert toggle.evaluate("e=>!(e.closest('details')||e.closest('[data-flow]')).querySelector('.fold-clip').getAnimations().length")


def check_columns(page):
    next_sites = page.get_by_role('button', name='下一组节点')
    titles = page.locator('#allocationRows .site-title')
    for count in (1, 4, 8, 16):
        workers = [dict(node, id=f'{index:032x}', name=f'节点 {index:02d} ' + 'long-label-' * 8) for index in range(count)]
        workers[0]['name'] = '计算节点 · 北京'
        if count > 1:
            workers[1].update(online=False, inventory=None)
        slots = [dict(id=n['id'], name=n['name'], containers=containers[:1]) for n in workers if n['online']]
        if count == 4:
            workers[2]['inventory'] = dict(node['inventory'], docker_error='清单不全')
            slots = slots[:1]
        data.update(nodes=workers, partial=count > 1, members=[
            dict(username='alice', registered=True, count=len(slots), nodes=slots),
            dict(username='bob', registered=True, count=0, nodes=[])])
        for width, size in ((1440, 4), (320, 3)):
            page.set_viewport_size(dict(width=width, height=880))
            page.locator('#allocationSearch').fill('no matches')
            page.locator('#allocationSearch').fill('')
            page.evaluate('ClusterUI.refresh()')
            expect(titles).to_have_count(min(count, size))
            if count == 4:
                key = page.locator('.site-key')
                expect(key).to_contain_text('空白无匹配')
                assert key.evaluate("el => el.lastElementChild.offsetTop === el.firstElementChild.offsetTop")
                row = page.locator('details[data-owner="alice"]')
                unknown = row.locator('.site-unknown')
                expect(unknown).to_have_count(2)
                for i, reason in enumerate(('不可用', '清单不全')):
                    expect(unknown.nth(i)).to_have_attribute('aria-label', workers[i+1]['name']+' · '+reason+'，容器待确认')
                expect(row.locator('.site-slot:empty')).to_have_count(1 if width == 1440 else 0)
            if width == 320:
                expect(page.locator('.site-axis .tap-hint')).to_be_visible()
                assert titles.first.locator('b').evaluate('''el => {
                    const word = document.createRange();
                    word.setStart(el.firstChild, 0);
                    word.setEnd(el.firstChild, 4);
                    return word.getClientRects().length === 1;
                }'''), '计算节点 should fit on one line'
            if count > 1:
                expect(titles.nth(1)).to_contain_text('不可用')
                expect(page.locator('details[data-owner="bob"] summary')).to_contain_text('尚未确认')
            for start in range(0, count, size):
                if start:
                    next_sites.click()
                expect(titles.first).to_have_attribute('title', workers[start]['name'])
                assert page.evaluate('document.documentElement.scrollWidth<=innerWidth')
            if count > size:
                expect(next_sites).to_be_disabled()
                page.evaluate('ClusterUI.refresh()')
                expect(titles.last).to_have_attribute('title', workers[-1]['name'])
                expect(page.get_by_role('button', name='上一组节点')).to_be_focused()
            else:
                expect(next_sites).to_have_count(0)
            expect(page.locator('#allocationRows [data-delete-member]')).to_have_count(0)
            if count >= 8:
                row = page.locator('details[data-owner="alice"]')
                slot = row.locator('.site-pin').last
                slot.click()
                selector = row.get_by_label('切换明细节点')
                expect(selector).to_have_value(workers[-1]['id'])
                selector.select_option(workers[0]['id'])
                page.evaluate('ClusterUI.refresh()')
                expect(selector).to_have_value(workers[0]['id'])
                expect(row.locator('tbody:visible')).to_have_count(1)
                expect(row.locator('tbody:visible')).to_have_attribute('data-node', workers[0]['id'])


def follow_gpu_link(page, index):
    slot = page.locator('.node-gpu-icon').nth(index)
    link = page.locator('.node-gpu-info').nth(index).locator('a')
    slot.hover()
    expect(link).to_be_visible()
    box = link.bounding_box()
    page.mouse.move(box['x'] + box['width']/2, box['y'] + box['height']/2, steps=18)
    expect(link).to_be_visible()
    expect(link).to_have_attribute('href', slot.get_attribute('href'))
    assert link.evaluate("a=>a.matches(':hover')"), 'moving from the slot changed the GPU target'
    return link


def check_gpu_hover_poll(page, service):
    search = page.locator('#clusterSearch')
    search.focus()
    link = follow_gpu_link(page, 0)
    panel = page.locator('.node-gpu-info').first
    gpu = node['inventory']['gpu']
    original = gpu['devices'][0]

    def poll():
        page.evaluate('ClusterUI.refresh()')
        page.evaluate('() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))')
        expect(link).to_be_visible()
        expect(link).to_have_attribute('href', f'/nodes/{node_id}/?gpu=0#gpus')
        assert link.evaluate("a=>a.matches(':hover')")
        expect(page.locator('.flow-canvas g:first-child.linked')).to_have_count(1)
        expect(search).to_be_focused()

    poll()
    service['checked_at'] += 60
    poll()
    gpu['devices'][0] = dict(original, memory_used_mib=1024, memory_total_mib=4096)
    poll()
    expect(panel).to_contain_text('剩余 3.0 GiB')
    gpu['devices'][0].update(state='busy', process_count=1, owners=['alice'], memory_used_mib=2048)
    poll()
    expect(panel).to_contain_text('1 个进程 · alice')
    expect(panel).to_contain_text('剩余 2.0 GiB')
    gpu['stale'] = True
    poll()
    expect(panel).to_contain_text('显存 未知')
    expect(panel).not_to_contain_text('alice')
    gpu['stale'] = False
    gpu['devices'][0] = original
    poll()
    gpu['devices'][0] = dict(original, uuid='replacement')
    page.evaluate('ClusterUI.refresh()')
    expect(page.locator('.node-gpu-info:visible')).to_have_count(0)
    expect(page.locator('.flow-canvas .linked')).to_have_count(0)
    expect(search).to_be_focused()
    gpu['devices'][0] = original
    page.evaluate('ClusterUI.refresh()')
    link = follow_gpu_link(page, 0)
    page.mouse.move(0, 0)
    expect(link).to_be_hidden()
    expect(page.locator('.flow-canvas .linked')).to_have_count(0)


def check_phone_routes(page):
    slots = page.locator('.node-gpu-icon')
    wires = page.locator('.flow-canvas .bundle .wire')
    expect(slots).to_have_count(10)
    expect(wires).to_have_count(4)
    assert slots.evaluate_all("""cards => cards.every(card => {
        const box = card.getBoundingClientRect();
        return box.width >= 40 && box.height >= 44 &&
            parseFloat(getComputedStyle(card.querySelector('.port-value')).fontSize) >= 14;
    })""")
    page.wait_for_function("""() => {
        const racks = document.querySelectorAll('.node-gpu-icons');
        const shown = [...document.querySelectorAll('.flow-canvas g')].filter(g=>getComputedStyle(g).display!=='none');
        return shown.length===4 && shown.every((g,i)=>{
            const path=g.querySelector('.wire'), rack=racks[Math.floor(i/2)].getBoundingClientRect();
            const target=document.querySelector('[data-highlight="'+g.dataset.state+'"]').getBoundingClientRect();
            const point=s=>path.getPointAtLength(s).matrixTransform(path.getScreenCTM());
            const a=point(0), b=point(path.getTotalLength());
            return Math.abs(a.x-rack.right)<1 && a.y>rack.top && a.y<rack.bottom &&
                   Math.abs(b.x-target.left)<1 && b.y>target.top && b.y<target.bottom;
        });
    }""", timeout=3000)
    widths = page.locator('.flow-canvas .bundle[data-state="busy"] .wire').evaluate_all(
        "lines => lines.map(line=>parseFloat(getComputedStyle(line).strokeWidth))")
    assert widths[0] > widths[1] > 0, widths
    slots.nth(7).focus()
    expect(page.locator('.flow-canvas .linked:visible')).to_have_attribute('data-state', 'busy')
    device = data['nodes'][1]['inventory']['gpu']['devices'][0]
    device['memory_used_mib'] = 4096 - device['memory_used_mib']
    page.evaluate('ClusterUI.refresh()')
    expect(slots.nth(8).locator('.port-value')).to_have_text('0.0' if device['memory_used_mib'] else '4.0')
    expect(slots.nth(7)).to_be_focused()
    expect(page.locator('.node-gpu-info:visible a')).to_have_attribute('href', slots.nth(7).get_attribute('href'))
    page.locator('#clusterSearch').fill('GPU 02')
    expect(wires).to_have_count(2)
    expect(page.locator('[data-highlight="idle"] strong')).to_have_text('1')
    page.locator('#clusterSearch').fill('')
    expect(wires).to_have_count(4)


def check_gpu_map(page):
    toggle = page.locator('.node-toggle')
    summary = page.locator('.flow-total').first
    top = summary.bounding_box()['y']
    toggle.click()
    assert abs(summary.bounding_box()['y'] - top) < 1, 'GPU totals shifted into the expanded details'
    follow_gpu_link(page, 5)
    page.mouse.move(0, 0)
    toggle.click()

    extra = copy.deepcopy(node)
    extra.update(id='f'*32, name='GPU 02')
    extra['inventory'].update(containers=[], filesystems=[])
    extra['inventory']['gpu']['devices'] = extra['inventory']['gpu']['devices'][:2]
    service = dict(name='tetragon', state='running', checked_at=1791360000)
    extra['inventory']['services'] = [service]
    data['nodes'].append(extra)
    data['online'] = 2
    page.evaluate('ClusterUI.refresh()')
    expect(page.locator('.node-service-status').last).to_have_text('1 运行 · 2 未知')
    check_gpu_hover_poll(page, service)
    idle = page.locator('[data-highlight="idle"]')
    expect(idle.locator('strong')).to_have_text('2')
    expect(page.locator('[data-highlight="busy"] strong')).to_have_text('8')
    idle.press('Enter')
    expect(idle).to_have_attribute('aria-pressed', 'true')
    expect(page.locator('#gpuSelection')).to_have_text('空闲 · GPU 01 #0 · GPU 02 #0')
    expect(page.locator('#gpuClear')).to_be_visible()
    extra['inventory']['gpu']['devices'][0].update(memory_used_mib=4096, memory_total_mib=4096)
    page.evaluate('ClusterUI.refresh()')
    expect(idle).to_be_focused()
    expect(page.locator('.port-value').nth(8)).to_have_text('0.0')
    expect(page.locator('.port-value').first).to_have_text('—')
    expect(page.locator('.port-value').nth(1)).to_have_text('3.0')
    page.locator('#gpuClear').click()
    expect(idle).to_have_attribute('aria-pressed', 'false')
    expect(page.locator('#gpuSelection')).to_be_empty()
    expect(page.locator('#gpuClear')).to_be_hidden()
    for width in (1280, 390, 860, 320, 1440):
        page.set_viewport_size(dict(width=width, height=844))
        if width <= 390:
            check_phone_routes(page)
            continue
        page.wait_for_function("""() => {
            const slots = document.querySelectorAll('.node-gpu-icon');
            const wires = document.querySelectorAll('.flow-canvas .wire');
            return slots.length === wires.length && [...wires].every((wire,i) => {
                const slot = slots[i].getBoundingClientRect();
                const point = wire.getPointAtLength(0).matrixTransform(wire.getScreenCTM());
                return Math.abs(point.y - slot.top - slot.height / 2) < 1;
            });
        }""", timeout=3000)
    data['nodes'].pop()
    data['online'] = 1
    page.evaluate('ClusterUI.refresh()')


class Handler(BrowserHandler):
    def do_GET(self):
        if self.path == '/api/session':
            return self.respond(dict(user=dict(id='b'*32, username=role, role=role), csrf='test', setup_required=False))
        if self.path == '/api/cluster/overview':
            if failure:
                return self.respond(dict(error='统计刷新失败'), 503)
            return self.respond(data)
        self.serve_asset()


server = start_server(Handler)
try:
    with sync_playwright() as p:
        browser = p.chromium.launch(**launch_options())
        page = browser.new_page(viewport=dict(width=1440, height=1080), reduced_motion='reduce')
        errors = []
        page.on('pageerror', lambda e: errors.append(str(e)))
        url = f'http://127.0.0.1:{server.server_port}/'
        page.goto(url)
        expect(page.locator('#clusterContainers')).to_have_text('19')
        expect(page.locator('#clusterOwners')).to_have_text('1')
        expect(page.locator('#clusterUnassigned')).to_have_text('18')
        expect(page.locator('.node-metrics strong').nth(1)).to_have_text('1')
        health = page.locator('.node-service-status')
        expect(health).to_have_text('状态未知')
        expect(health).to_have_attribute('data-health', 'unknown')
        node['inventory']['services'] = [dict(name=k, state='unknown')
                                         for k in ('tetragon', 'dram-bw', 'rootless-docker')]
        page.evaluate('ClusterUI.refresh()')
        expect(health).to_have_text('状态未知')
        for service in node['inventory']['services']:
            service['state'] = 'missing'
        page.evaluate('ClusterUI.refresh()')
        expect(health).to_have_text('0 / 3 运行')
        expect(health).to_have_attribute('data-health', 'partial')
        toggle = page.locator('.node-toggle')
        expect(page.locator('.node-extra')).to_be_hidden()
        expect(page.locator('[data-remove-node]')).to_be_hidden()
        check_motion(page, toggle)
        toggle.press('Enter')
        expect(page.locator('.node-details')).to_be_visible()
        expect(page.locator('.node-details')).to_contain_text('未关联成员的容器18')
        page.evaluate('ClusterUI.refresh()')
        expect(toggle).to_be_focused()
        expect(toggle).to_have_attribute('aria-expanded','true')
        toggle.click()
        expect(page.locator('.node-extra')).to_be_hidden()
        expect(page.locator('.node-disks')).to_have_count(0)
        expect(page.locator('.node-gpus')).to_contain_text('未检测到 GPU')
        node['inventory']['filesystems'] = [dict(mount='/', fs='overlay', used=750, total=1000),
            dict(mount='/data', fs='xfs', used=0, total=2000), dict(mount='/tmp', fs='tmpfs', used=100, total=200),
            dict(mount='/unknown', fs='xfs', used=None, total=None)]
        gpu = node['inventory']['gpu']
        gpu['devices'] = [dict(uuid=f'GPU-{i}', index=i, name='Test GPU', process_count=0 if i == 0 else 2,
                               owners=[] if i == 0 else ['alice', 'host:root'], state='idle' if i == 0 else 'busy') for i in range(8)]
        gpu['devices'][1].update(memory_used_mib=1024, memory_total_mib=4096)
        gpu['devices'][2]['owners'] = ['<img src=x onerror=alert(1)>']
        page.locator('#clusterRefresh').click()
        expect(page.locator('.node-disk')).to_have_count(3)
        expect(page.locator('.node-disk-track')).to_have_count(2)
        expect(page.locator('.node-disk-track').first).to_have_attribute('aria-valuenow', '75.0')
        expect(page.locator('.node-disk-track').nth(1)).to_have_attribute('aria-valuenow', '0.0')
        expect(page.locator('.node-disks')).to_contain_text('容量未知')
        expect(page.locator('.node-gpu-icon[data-state="idle"]')).to_have_count(1)
        expect(page.locator('.node-gpu-icon[data-state="busy"]')).to_have_count(7)
        expect(page.locator('.node-gpu-icon').nth(1)).to_have_attribute('aria-label', 'GPU 1 · Test GPU · 有进程使用 · 2 个进程 · alice、宿主机 · root')
        expect(page.locator('.node-gpu-icon').first).to_have_attribute('href', f'/nodes/{node_id}/?gpu=0#gpus')
        expect(page.locator('.node-gpus img')).to_have_count(0)
        assert page.locator('.node-card').bounding_box()['height'] < 160
        check_gpu_map(page)
        page.screenshot(path='/tmp/project-alpha-node-resources-desktop.png', full_page=True)
        page.locator('.node-gpu-icon').nth(1).hover()
        card = page.locator('.node-gpu-info').nth(1)
        expect(card).to_be_visible()
        expect(card).to_contain_text('alice、宿主机 · root')
        expect(card).to_contain_text('1 GiB / 4 GiB')
        page.mouse.move(0, 0)
        page.locator('.node-gpu-icon').first.focus()
        expect(page.locator('.node-gpu-info').first).to_contain_text('显存 未知')
        page.set_viewport_size(dict(width=390, height=844))
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth'), 'node resources mobile overflow'
        expect(page.locator('.node-color-key')).to_be_visible()
        expect(page.locator('.node-color-key')).to_contain_text('空闲')
        expect(page.locator('.node-color-key')).to_contain_text('使用中')
        page.screenshot(path='/tmp/project-alpha-node-resources-mobile.png', full_page=True)
        page.locator('.node-gpu-icon').nth(1).click()
        expect(card.locator('a')).to_be_visible()
        expect(card.locator('a')).to_have_attribute('href', f'/nodes/{node_id}/?gpu=1#gpus')
        page.set_viewport_size(dict(width=1440, height=1080))
        page.locator('.node-gpu-icon').nth(1).focus()
        node['inventory']['filesystems'].append(dict(mount='/almost-full', fs='ext4', used=950, total=1000, available=36))
        node['inventory']['filesystems'][0].update(used=898,available=62)
        gpu['stale'] = True
        for device in gpu['devices']:
            device['state'] = 'unknown'
        page.evaluate('ClusterUI.refresh()')
        expect(page.locator('.node-gpu-icon[data-state="unknown"]')).to_have_count(8)
        expect(page.locator('[data-highlight="idle"]')).to_have_count(0)
        expect(page.locator('[data-highlight="unknown"] strong')).to_have_text('8')
        expect(page.locator('.node-gpus')).to_contain_text('GPU 数据已过期')
        expect(page.locator('.node-disk[data-pressure=high]')).to_contain_text('/almost-full')
        expect(page.locator('.node-disk[data-pressure=high]')).to_contain_text('95.0%')
        expect(page.locator('.node-disk[data-pressure=high]')).to_contain_text('可用 36 B')
        expect(page.locator('.node-disk[data-pressure=elevated]')).to_contain_text('可用 62 B')
        expect(page.locator('.node-disks')).to_contain_text('另有 1 个分区')
        expect(page.locator('.node-gpu-icon').nth(1)).to_be_focused()
        expect(card).to_contain_text('显存 未知')
        expect(card).not_to_contain_text('alice')
        node['inventory']['filesystems'][0].update(used=8995,total=10000,available=905)
        page.evaluate('ClusterUI.refresh()')
        near_full=page.locator('.node-disk[data-pressure=high]').filter(has_text='可用 905 B')
        expect(near_full).to_contain_text('90.0%')
        assert near_full.locator('i').evaluate('e=>Math.abs(parseFloat(e.style.width)-89.95)<.001')
        node['inventory']['filesystems'][0].update(used=9999,available=1)
        page.evaluate('ClusterUI.refresh()')
        expect(page.locator('.node-disk[data-pressure=high]').filter(has_text='可用 1 B')).to_contain_text('>99.9%')
        gpu.update(stale=True, error='采集失败')
        page.locator('#clusterRefresh').click()
        expect(page.locator('.node-gpu-icon[data-state="unknown"]')).to_have_count(8)
        expect(page.locator('.node-gpus')).to_contain_text('采集失败')
        gpu.update(stale=False, error='')
        for device in gpu['devices']:
            device['state'] = 'busy' if device['process_count'] else 'idle'
        page.locator('#clusterRefresh').click()
        expect(page.locator('.node-gpu-icon[data-state="idle"]')).to_have_count(1)
        failure = True
        page.locator('#clusterRefresh').click()
        expect(page.locator('.node-gpu-icon[data-state="unknown"]')).to_have_count(8)
        expect(page.locator('.node-gpus')).to_contain_text('刷新失败，状态待确认')
        failure = False
        page.locator('#clusterRefresh').click()
        expect(page.locator('.node-gpu-icon[data-state="busy"]')).to_have_count(7)
        page.locator('.platform-nav [data-page="allocations"]').click()
        expect(page.locator('#allocationContainerCount')).to_have_text('19')
        expect(page.locator('#allocationOwnerCount')).to_have_text('1')
        expect(page.locator('#allocationUnassignedCount')).to_have_text('18')
        expect(page.locator('.allocation-metrics')).to_contain_text('未关联成员')
        expect(page.locator('#allocationNodeCount')).to_have_text('1')
        expect(page.locator('#allocationResultCount')).to_have_text('1 名使用者')
        expect(page.locator('#allocationRows > details')).to_have_count(2)
        expect(page.locator('#allocationRows')).not_to_contain_text('未登记使用者')
        expect(page.locator('#allocationAssigned')).to_have_text('1')
        expect(page.locator('#allocationAssigned + small')).to_have_text('个容器')
        expect(page.locator('#allocationUnassignedCount + small')).to_have_text('个容器')
        expect(page.locator('#allocationOwnerCount + small')).to_have_text('人')
        expect(page.locator('#allocationStatus')).to_contain_text('计算节点统计完整')
        alice = page.locator('details[data-owner="alice"]')
        expect(alice.locator('summary')).to_contain_text('运行中')
        expect(alice.locator('summary')).to_contain_text('GPU 01')
        expect(alice.locator('summary button')).to_have_count(0)
        expect(alice).to_have_attribute('open', '')
        expect(alice.locator('.site-pin [data-state="running"]')).to_be_visible()
        page.emulate_media(reduced_motion='no-preference')
        alice.locator('summary').press('ArrowDown')
        expect(page.locator('details[data-owner=""] summary')).to_be_focused()
        expect(page.locator('details[data-owner=""][open]')).to_have_count(1)
        assert alice.evaluate('el=>!el.open')
        page.set_viewport_size(dict(width=390, height=844))
        check_motion(page, alice.locator('summary'))
        alice.locator('summary').press('Enter')
        page.set_viewport_size(dict(width=1440, height=1080))
        expect(alice.locator('[data-delete-member]')).to_be_visible()
        node_url = f'/nodes/{node_id}/'
        expect(alice.locator('[data-open-node]')).to_have_attribute('href', node_url + '?container=' + containers[0]['id'] + '#containers')
        page.evaluate('AlphaClipboard.writeText = async text => {window.lastCopy=text}')
        alice.locator('[data-copy-id]').click()
        assert page.evaluate('window.lastCopy') == containers[0]['id']
        alice.locator('summary').focus()
        page.evaluate('ClusterUI.refresh()')
        expect(alice.locator('summary')).to_be_focused()
        expect(alice).to_have_attribute('open', '')
        alice.locator('[data-reset-member]').focus()
        page.evaluate('ClusterUI.refresh()')
        expect(alice.locator('[data-reset-member]')).to_be_focused()
        unassigned = page.locator('details[data-owner=""]')
        expect(unassigned.locator('summary')).to_contain_text('18 个容器 · 1 个节点')
        page.locator('#allocationUnassignedJump').click()
        expect(page.locator('#allocationFilter [value=unassigned]')).to_be_checked()
        expect(page.locator('#allocationRows > details')).to_have_count(1)
        expect(unassigned).to_have_attribute('open', '')
        expect(unassigned.locator('tbody tr:not(.allocation-pagination)')).to_have_count(10)
        expect(unassigned).not_to_contain_text('Invalid Date')
        expect(unassigned.locator('tbody tr:not(.allocation-pagination)').first).to_contain_text('2026')
        expect(unassigned.locator('tbody time')).to_have_count(1)
        expect(unassigned.locator('[data-open-node]')).to_have_attribute('href', node_url + '#containers')
        unassigned.get_by_role('button', name='下一页').click()
        expect(unassigned.locator('tbody tr:not(.allocation-pagination)')).to_have_count(8)
        expect(unassigned.locator('tbody tr:not(.allocation-pagination)').last).to_contain_text('container-18')
        page.locator('#allocationsRefresh').click()
        expect(page.locator('#allocationsRefresh')).to_be_enabled()
        expect(unassigned.locator('tbody tr:not(.allocation-pagination)')).to_have_count(8)
        expect(unassigned).to_have_attribute('open', '')
        page.get_by_label('按归属筛选').get_by_text('全部', exact=True).click()
        expect(unassigned.locator('td strong').first).not_to_be_visible()
        # A container-name match must be visible without expanding a hidden outer group.
        page.locator('#allocationSearch').fill('container-18')
        expect(page.locator('#allocationRows > details')).to_have_count(1)
        expect(unassigned.locator('td strong')).to_have_text('container-18')
        expect(unassigned.locator('tbody')).to_contain_text('未接管')
        expect(unassigned.locator('[data-open-node]')).to_have_attribute('href', node_url + '#containers')
        expect(unassigned.locator('[data-open-node]')).to_have_attribute('title', '查看节点全部已接管容器')
        expect(unassigned.locator('.directory-pager')).to_be_hidden()
        expect(page.locator('#allocationResultCount')).to_have_text('1 个容器')
        page.locator('#allocationSearch').fill('')
        page.set_viewport_size(dict(width=390, height=844))
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth'), 'allocation mobile overflow'
        assert page.locator('#allocationRows').bounding_box()['y'] <= 305
        expect(page.locator('#allocationResultCount')).to_be_hidden()
        page.screenshot(path='/tmp/project-alpha-statistics-mobile.png', full_page=True)
        page.set_viewport_size(dict(width=1440, height=1080))
        page.screenshot(path='/tmp/project-alpha-statistics.png', full_page=True)
        failure = True
        page.locator('#allocationsRefresh').click()
        expect(page.locator('#allocationStatus')).to_contain_text('上次结果')
        expect(page.locator('#allocationOwnerCount')).to_have_text('1')
        page.locator('#allocationSearch').fill('alice')
        expect(page.locator('#allocationStatus')).to_contain_text('上次结果')
        page.locator('#allocationSearch').fill('')
        failure = False
        page.locator('#allocationsRefresh').click()
        expect(page.locator('#allocationStatus')).to_contain_text('计算节点统计完整')
        # Both roles see the same statistics; only admins get management actions.
        role = 'viewer'
        page.reload()
        expect(page.locator('#allocationOwnerCount')).to_have_text('1')
        expect(page.locator('#allocationUnassignedCount')).to_have_text('18')
        expect(page.locator('[data-delete-member]')).to_have_count(0)
        role = 'admin'
        page.reload()
        # A connected worker with no readable inventory is unavailable, with unknown totals.
        bad = copy.deepcopy(node)
        bad.update(id='f'*32, name='GPU 02', error='容器详情读取失败')
        del bad['inventory']
        data['nodes'].append(bad)
        data.update(online=2, partial=True)
        data['members'].append(dict(id='c'*32, username='unused', registered=True, count=0, nodes=[]))
        page.locator('#allocationsRefresh').click()
        expect(page.locator('#allocationStatus')).to_contain_text('统计不完整')
        expect(page.locator('#allocationNodeCount')).to_have_text('1')
        expect(page.locator('#allocationOwnerCount')).to_have_text('1')
        expect(page.locator('details[data-owner="unused"]')).to_contain_text('其他节点尚未确认')
        page.locator('.platform-nav [data-page="cluster"]').click()
        expect(page.locator('#clusterOnline')).to_have_text('2 / 2')
        expect(page.locator('#clusterHealth')).to_have_text('1 个节点暂时不可用')
        expect(page.locator('#clusterPartial')).to_contain_text('1 / 2 台计算节点')
        expect(page.locator('#clusterPartial')).to_contain_text('GPU 02')
        expect(page.locator('#clusterCountLabel')).to_have_text('已读取容器')
        page.locator('#clusterSearch').fill('GPU 02')
        expect(page.locator('#clusterNodeCount')).to_have_text('1 / 2')
        page.locator('#clusterSearch').fill('no such node')
        expect(page.locator('#clusterNodeCount')).to_have_text('0 / 2')
        page.locator('[data-clear-nodes]').click()
        expect(page.locator('#clusterNodeCount')).to_have_text('2')
        page.emulate_media(reduced_motion='no-preference')
        positions = page.locator('[data-node-filter="offline"]').evaluate("""button=>{
            const old = document.querySelector('.node-offline').getBoundingClientRect().top;
            button.click();
            const row = document.querySelector('.node-offline'), top=()=>row.getBoundingClientRect().top;
            const animation = row.getAnimations().find(a=>a.id==='alpha-flow');
            animation.pause();
            animation.currentTime=0;
            const start = top();
            animation.currentTime=animation.effect.getTiming().duration/3;
            const middle = top();
            animation.finish();
            return [old,start,middle,top()];
        }""")
        assert abs(positions[0] - positions[1]) < 1 and positions[1] > positions[2] > positions[3], positions
        page.wait_for_function("!document.getAnimations().some(a => a.id==='alpha-flow' && a.playState==='running')")
        page.evaluate('ClusterUI.refresh()')
        assert not page.evaluate("document.getAnimations().some(a => a.id==='alpha-flow' && a.playState==='running')")
        page.emulate_media(reduced_motion='reduce')
        expect(page.locator('#clusterNodeCount')).to_have_text('1 / 2')
        expect(page.locator('.node-card')).to_have_count(1)
        expect(page.locator('.node-status')).to_have_text('详情不可用')
        expect(page.locator('.node-metrics strong').nth(1)).to_have_text('—')
        expect(page.locator('[data-reconnect-node]')).to_be_visible()
        page.locator('[data-node-filter="online"]').click()
        expect(page.locator('.node-card')).to_have_count(1)
        expect(page.locator('.node-card h3')).to_have_text('GPU 01')
        page.set_viewport_size(dict(width=390, height=844))
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth'), 'cluster mobile overflow'
        # An offline registry affects connection health but not worker statistics.
        data['nodes'][1] = dict(id='f'*32, name='Registry', kind='registry', online=False,
                                url='https://register.example', connection=dict(state='disconnected'))
        data.update(online=1, partial=False)
        page.locator('#clusterRefresh').click()
        expect(page.locator('#clusterPartial')).to_be_hidden()
        expect(page.locator('#clusterCountLabel')).to_have_text('容器总数')
        expect(page.locator('#clusterHealth')).to_have_text('1 个节点暂时不可用')
        expect(page.locator('#clusterInvite')).to_be_visible()
        page.locator('#controlMenu').click()
        expect(page.locator('#platformNav')).to_be_visible()
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth'), 'menu mobile overflow'
        data['members'].extend(dict(username=f'member{i:02}', registered=True, count=0, nodes=[]) for i in range(19))
        page.locator('.platform-nav [data-page="allocations"]').click()
        expect(page.locator('#platformNav')).to_be_hidden()
        expect(page.locator('#allocationRows > details')).to_have_count(10)
        page.locator('#allocationPager [data-next]').click()
        expect(page.locator('#allocationPager span')).to_have_text('第 2 / 3 页')
        page.get_by_label('按归属筛选').get_by_text('未关联成员', exact=True).click()
        expect(unassigned.locator('td strong').first).to_be_visible()
        expect(page.locator('#allocationPager')).to_be_hidden()
        assert unassigned.evaluate('(el) => el.scrollWidth <= el.clientWidth'), 'unassigned mobile clipping'
        page.get_by_label('按归属筛选').get_by_text('全部', exact=True).click()
        expect(page.locator('#allocationPager [data-prev]')).to_be_disabled()
        page.locator('#allocationSearch').fill('MEMBER18')
        expect(page.locator('#allocationRows > details')).to_have_count(1)
        expect(page.locator('#allocationRows')).to_contain_text('member18')
        page.locator('#allocationSearch').fill('')
        expect(page.locator('#allocationPager [data-prev]')).to_be_disabled()
        members = [dict(username=f'member{i:02}', id=f'{i:032x}', created_at=1791360000,
                        profile=dict(group=f'课题组{i:02}'), schema=dict(fields=[dict(key='group', label='组别')]),
                        node_permissions=dict(all_nodes=True, node_ids=[])) for i in range(21)]
        page.route('**/api/members', lambda route: route.fulfill(json=dict(members=members)))
        page.route('**/api/members/registration-schema', lambda route: route.fulfill(json=dict(fields=[], revision=1)))
        page.route('**/api/cluster/nodes', lambda route: route.fulfill(json=dict(nodes=data['nodes'])))
        page.route('**/admin/member-invitations', lambda route: route.fulfill(body='', content_type='text/html'))
        page.locator('#controlMenu').click()
        page.locator('.platform-nav [data-page="members"]').click()
        expect(page.locator('#membersBody tr')).to_have_count(10)
        expect(page.locator('#page-members h2').first).to_have_text('注册邀请码')
        expect(page.locator('#page-members h2').last).to_contain_text('机器使用者')
        page.locator('#membersPager [data-next]').click()
        page.locator('#membersPager [data-next]').click()
        expect(page.locator('#membersBody tr')).to_have_count(1)
        expect(page.locator('#membersPager [data-next]')).to_be_disabled()
        members.pop()
        page.locator('#membersRefresh').click()
        expect(page.locator('#membersPager span')).to_have_text('第 2 / 2 页')
        page.locator('#membersSearch').fill('课题组01')
        expect(page.locator('#membersBody tr')).to_have_count(1)
        expect(page.locator('#membersBody')).to_contain_text('member01')
        page.locator('#membersSearch').fill('missing')
        expect(page.locator('#membersBody')).to_contain_text('没有匹配')
        page.locator('#membersSearch').fill('')
        expect(page.locator('#membersPager [data-prev]')).to_be_disabled()
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth'), 'members mobile overflow'
        assert page.locator('#membersBody').evaluate('(el) => el.scrollWidth <= el.clientWidth')
        expect(page.locator('#membersBody [data-member-permissions]').first).to_be_visible()
        page.locator('#controlMenu').click()
        page.locator('.platform-nav [data-page="allocations"]').click()
        role = 'viewer'
        page.reload()
        expect(page.locator('#allocationRows > details')).to_have_count(10)
        expect(page.locator('#clusterInvite')).to_be_hidden()
        expect(page.locator('[data-share-registry]')).to_have_count(0)
        sample = dict(id='1'*64,name='dev-2-16',state='running',managed=True)
        data['members'] = [dict(username='', registered=False, count=32, nodes=[
            dict(id=node_id,name='GPU 01',containers=[dict(sample,id=f'{i:064x}',name=f'dev-2-{i}') for i in range(32)])])]
        data['container_count'] = 32
        page.evaluate('ClusterUI.refresh()')
        page.get_by_label('按归属筛选').get_by_text('未关联成员',exact=True).click()
        result = page.locator('#allocationResultCount')
        expect(result).to_have_text('32 个容器')
        page.locator('#allocationSearch').fill('dev-2-16')
        expect(result).to_have_text('1 个容器')
        page.locator('#allocationSearch').fill('')
        expect(result).to_have_text('32 个容器')
        page.get_by_label('按归属筛选').get_by_text('使用者',exact=True).click()
        expect(page.locator('#allocationRows')).to_contain_text('暂无使用者容器记录')
        expect(result).to_have_text('0 名使用者')
        page.evaluate('ClusterUI.refresh()')
        expect(result).to_have_text('0 名使用者')
        data['members']=[dict(username='alice',registered=True,count=2,nodes=[
            dict(id=f'{i:032x}',name=f'GPU {i}',containers=[dict(sample,id=f'{i:064x}')]) for i in range(2)])]
        data['container_count']=2
        page.evaluate('ClusterUI.refresh()')
        alice.locator('summary').click()
        expect(alice.locator('caption')).to_contain_text('dev-2-16')
        assert alice.inner_text().count('dev-2-16') == 1
        expect(alice.locator('[data-copy-id]')).to_have_count(2)
        check_columns(page)
        assert not errors, errors
        browser.close()
    print('Cluster statistics browser checks passed: 19 containers / 1 member / 18 unassigned, both roles, search, dates, failed details, stale results and mobile layouts.')
finally:
    server.shutdown()
    server.server_close()
