"""Online storage requires no previous record and stays navigable on narrow screens."""
import json
from browser_support import NodeHandler, NODE_PATH, launch_options, start_server, check_guide
from playwright.sync_api import sync_playwright, expect

calls = []
long_name = 'checkpoint-' + 'a'*180
volume = dict(mount='/data', fs='ext4', total=10000, used=6800, available=3000)
targets = [dict(id=name, owner='owner-'+name[-14:], sources=[dict(destination='/'), dict(destination='/workspace')])
           for name in ['training-'+'a'*100, 'other']]
poll = dict(interval_minutes=60, started=1798311600, finished=1798312800,
            last_seconds=1200, estimated_finish=1798312800, queued_seconds=0)
overview = dict(revision='1', disks=[dict(volume, groups=[], difference=volume['used'])], poll=poll)


class Handler(NodeHandler):
    filesystems = [volume]

    def do_GET(self):
        if self.control_request():
            return
        if self.path == '/api/session':
            return self.respond(dict(user=dict(id='admin', username='admin', role='admin'), csrf='test'))
        return self.serve_asset()

    def do_POST(self):
        if self.path != '/api/storage/workspace':
            return self.send_error(404)
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        calls.append(body)
        if body['action'] == 'open':
            return self.respond(dict(targets=targets, session='live', changed=False, usage=overview))
        if body['action'] == 'usage':
            assert set(body)=={'action','session','after'} and body['session']=='live'
            return self.respond(overview)
        if body['action'] == 'poll':
            assert body['session'] == 'live'
            poll['interval_minutes'] = body['interval_minutes']
            return self.respond(poll)
        if body['action'] == 'recheck':
            assert body['session'] == 'live'
            poll['finished'] = 0
            return self.respond(poll)
        assert body['action'] == 'list'
        if body.get('after'):
            return self.respond(dict(changed=True))
        if body.get('expand') and not body['path']:
            return self.respond(dict(entries=rows, revision='building', measuring=True, observed_at=1800000000))
        if body.get('offset'):
            return self.respond(dict(entries=[dict(name='last.bin',kind='file')], observed_at=1800000000, more=False))
        if body['source'] or body['path']:
            return self.respond(dict(entries=[dict(name='model.bin',kind='file',allocated=64)], observed_at=1800000000))
        result = dict(measurement=dict(entries=rows, allocated=40960, observed_at=4102444700))
        result.update(entries=rows, more=True, observed_at=1800000000,can_expand=True)
        self.respond(result)


rows = [dict(name=long_name,kind='directory',allocated=24576),
        dict(name='models',kind='directory', allocated=8192),
        dict(name='weights<n>.bin',kind='file',allocated=4096)]


def check_chart_updates(page):
    frame = page.evaluate("""() => {
        const figure = document.createElement('div');
        figure.className = 'usage-figure';
        document.querySelector('.live-panel').append(figure);
        const entries=Array.from({length:100},(_,i)=>({name:'dir'+i,kind:'directory',allocated:i+1}));
        Usage.drawChart(figure,{entries,allocated:6000});
        const labels=figure.querySelectorAll('.usage-key');
        const grouped=labels.length===7 && labels[0].dataset.dir==='dir99' && labels[5].dataset.dir==='dir94'
            && labels[6].textContent.includes('其他及目录自身') && labels[6].textContent.includes('5.29 KiB');
        figure.replaceChildren();
        const name = '"><b>&';
        const draw = size => Usage.drawChart(figure, {allocated:100, entries:[
            {name, kind:'directory', allocated:size},
            {name:'fixed', kind:'directory', allocated:10}
        ]});
        draw(50);
        const key = figure.querySelector('.usage-key'), arc = figure.querySelector('[data-arc]');
        const width = () => parseFloat(getComputedStyle(key,'::after').width);
        const first = width(), safe = key.dataset.dir===name && !key.querySelector('b') &&
            key.querySelector('span').textContent===name+' /' && key.textContent.includes('50%');
        key.focus({preventScroll:true});
        draw(75);
        const transition = key.getAnimations({subtree:true}).find(a=>a.transitionProperty==='width');
        transition.pause();
        transition.currentTime = transition.effect.getTiming().duration/2;
        const middle = width();
        transition.finish();
        const last = width();
        draw(75);
        const stable = !key.getAnimations({subtree:true}).some(a=>a.transitionProperty==='width' && a.playState!=='finished');
        draw(25);
        const shrink = key.getAnimations({subtree:true}).find(a=>a.transitionProperty==='width');
        shrink.pause();
        shrink.currentTime = shrink.effect.getTiming().duration/2;
        const shrinking = width();
        shrink.finish();
        const smaller = width();
        draw(5);
        const second = figure.querySelector('[data-arc="1"]');
        const same = key===figure.querySelector('[data-item="1"]') && key===document.activeElement &&
            arc===figure.querySelector('[data-arc="0"]') && arc.dataset.dir==='fixed' &&
            second.dataset.dir===name && second.classList.contains('linked') && !arc.classList.contains('linked');
        const focused = figure.querySelector('.usage-focus strong').textContent;
        Usage.drawChart(figure,{allocated:0,entries:[]});
        const empty = !figure.querySelector('[data-arc],.usage-key') && !figure.innerHTML.includes('NaN');
        figure.remove();
        return {first,middle,last,shrinking,smaller,safe,stable,same,focused,empty,grouped};
    }""")
    assert 0 < frame['first'] < frame['middle'] < frame['last'],frame
    assert 0 < frame['smaller'] < frame['shrinking'] < frame['last'],frame
    assert frame['safe'] and frame['stable'] and frame['same'] and frame['empty'],frame
    assert frame['grouped'] and frame['focused']=='5 B',frame


def check_pressure(page):
    colors=page.evaluate("""() => {
        const meter=document.createElement('aside');
        meter.className='online-disks';
        document.querySelector('.online-browser').append(meter);
        meter.innerHTML=DiskCapacity.cards([7994,7995,7996,8000,8994,8995,8996,9000].map(
          used=>({mount:'/',fs:'ext4',used,total:10000,available:300})));
        const result=[...meter.children].map(row=>[
          row.dataset.pressure,row.querySelector('b').textContent,getComputedStyle(row.querySelector('i')).backgroundColor]);
        meter.remove();
        return result;
    }""")
    assert [c[0] for c in colors]==['normal','elevated','elevated','elevated','elevated','high','high','high']
    assert [c[1] for c in colors]==['79.9% 已用','80% 已用','80% 已用','80% 已用','89.9% 已用','90% 已用','90% 已用','90% 已用']
    assert len({c[2] for c in colors})==3
    nav=page.locator('[data-part="0"]')
    root=overview['disks'][0]
    root.update(used=8996,available=900,difference=8996)
    expect(nav).to_have_attribute('data-pressure','high')
    expect(nav).to_contain_text('90% 已用')
    expect(nav).to_contain_text('保留 104 B')
    assert nav.locator('u').evaluate('e=>getComputedStyle(e).backgroundColor')==colors[-1][2]
    assert nav.locator('u').evaluate('e=>Math.abs(parseFloat(e.style.width)-89.96)<.001')
    root.update(volume,difference=volume['used'])
    expect(nav).to_have_attribute('data-pressure','normal')


def check_reconciliation(page):
    used=2**53-1
    disk=dict(volume,total=used,used=used,available=0,difference=1,
              groups=[dict(name='Host',kind='host',allocated=used-1,lines=[])])
    overview.update(disks=[disk],poll=poll)
    page.reload()
    expect(page.locator('[data-slot=fraction]')).to_have_text('占已用 >99.9%')
    details=page.locator('.usage-difference')
    details.locator('summary').click()
    expect(details.locator('dd')).to_have_text([f'{used} B',f'{used-1} B','1 B'])
    for width in (320,390):
        page.set_viewport_size(dict(width=width,height=760))
        assert details.evaluate('e=>e.scrollWidth<=e.clientWidth && document.documentElement.scrollWidth<=innerWidth')
        expect(page.get_by_role('button',name='立即同步')).to_be_visible()
    disk.update(total=used+1,used=used+1)
    disk['groups'][0]['allocated']=used
    expect(details.locator('dd')).to_have_text(['—','—','1 B'])
    page.evaluate('showAuth(false)')
    expect(details.locator('dd')).to_have_text(['','',''])
    expect(details.locator('dl')).to_be_hidden()


def check_source_branches(page,disk):
    page.set_viewport_size(dict(width=1280,height=940))
    page.mouse.move(1,1)
    keys=page.locator('.usage-key')
    center=page.locator('.usage-focus')
    host=keys.filter(has_text='Host')
    expect(page.locator('[data-branch]')).to_have_count(4)
    expect(page.locator('.usage-scope')).to_be_visible()
    host.focus()
    check_guide(page)
    expect(center.locator('strong')).to_have_text('600 B')
    expect(center.locator('span')).to_have_text('60%')
    page.keyboard.press('ArrowRight')
    expect(center.locator('small')).to_have_text('镜像与卷')
    expect(center.locator('span')).to_have_text('组内 83.3%')
    expect(page.locator('.usage-spoken')).to_contain_text('镜像与卷 · 500 B')
    # Keep the actual source, not the angular slot, when fresh measurements change the order.
    lines=disk['groups'][0]['lines']
    lines[0]['allocated'],lines[2]['allocated']=545,50
    expect(center.locator('strong')).to_have_text('50 B')
    expect(center.locator('small')).to_have_text('镜像与卷')
    expect(center.locator('span')).to_have_text('组内 8.3%')
    expect(host).to_be_focused()
    page.keyboard.press('Enter')
    expect(page.locator('[data-slot=heading]')).to_have_text('Host · 用量明细')
    expect(page.locator('.usage-scope')).to_be_hidden()
    source=keys.filter(has_text='镜像与卷')
    expect(source).to_be_focused()
    expect(source.locator('strong')).to_have_text('50 B')
    lines[0]['allocated'],lines[2]['allocated']=95,500
    expect(source.locator('strong')).to_have_text('500 B')
    expect(center.locator('strong')).to_have_text('500 B')
    expect(center.locator('small')).to_have_text('镜像与卷')
    check_guide(page)
    page.locator('[data-action=all]').click()
    expect(host).to_contain_text('600 B')
    host.focus()
    page.keyboard.press('ArrowLeft')
    expect(center.locator('small')).to_have_text('应用交换文件')
    page.keyboard.press('Escape')
    expect(center.locator('small')).to_have_text('Host')
    expect(center.locator('strong')).to_have_text('600 B')


def check_touch_source(browser,url):
    page=browser.new_page(viewport=dict(width=390,height=844),has_touch=True,is_mobile=True,reduced_motion='reduce')
    try:
        page.goto(url)
        branch=page.locator('[data-branch][data-name="旧系统交换文件"]')
        expect(branch).to_have_count(1)
        page.locator('.usage-ring').scroll_into_view_if_needed()
        point=branch.evaluate("""el=>{
            const offset=-parseFloat(el.getAttribute('stroke-dashoffset'));
            const width=parseFloat(el.getAttribute('stroke-dasharray'));
            const p=el.getPointAtLength(el.getTotalLength()*(offset+width/2)/100).matrixTransform(el.getScreenCTM());
            return [p.x,p.y,document.elementFromPoint(p.x,p.y)===el];
        }""")
        assert point[2],point
        expect(page.locator('.usage-scope')).to_be_in_viewport()
        page.touchscreen.tap(point[0],point[1])
        expect(page.locator('[data-slot=heading]')).to_have_text('Host · 用量明细')
        expect(page.locator('.usage-key').filter(has_text='旧系统交换文件')).to_be_focused()
        expect(page.locator('.usage-focus strong')).to_have_text('95 B')
        assert page.evaluate('document.documentElement.scrollWidth<=innerWidth')
    finally:
        page.close()


server = start_server(Handler)
try:
    with sync_playwright() as p:
        browser = p.chromium.launch(**launch_options())
        page = browser.new_page()
        errors, requests = [], []
        page.on('pageerror',lambda err:errors.append(str(err)))
        page.on('request',lambda req:requests.append(req.url))
        page.goto('http://127.0.0.1:'+str(server.server_port)+NODE_PATH+'#overview')
        expect(page.locator('[data-slot=partitions]')).to_contain_text('68% 已用')
        expect(page.locator('[data-slot=browser]')).to_be_hidden()
        assert not any(q['action']=='list' for q in calls)
        expect(page.locator('[data-slot=gapValue]')).to_have_text('6.64 KiB')
        check_pressure(page)
        page.locator('.usage-difference summary').click()
        expect(page.locator('.usage-difference')).to_contain_text('采样时差')
        page.locator('.usage-difference summary').click()
        dial=page.locator('.poll-value input')
        expect(dial).to_be_hidden()
        page.set_viewport_size(dict(width=390,height=844))
        expect(page.get_by_role('button',name='立即同步')).to_be_visible()
        expect(page.get_by_role('button',name='刷新容器列表')).to_be_visible()
        page.set_viewport_size(dict(width=1280,height=720))
        page.locator('[data-tune]').click()
        expect(dial).to_be_focused()
        dial.press('ArrowLeft')
        expect(dial).to_have_value('55')
        expect(page.locator('[data-recheck]')).to_be_disabled()
        page.locator('[data-apply]').click()
        expect(page.locator('.poll-setting [role=status]')).to_have_text('周期已保存')
        assert poll['interval_minutes'] == 55
        page.locator('[data-recheck]').click()
        expect(page.locator('[data-recheck]')).to_be_disabled()
        expect(page.locator('.poll-setting [role=status]')).to_have_text('同步已开始')
        page.locator('[data-tune]').click()
        page.locator('[data-slot=target]').select_option(targets[0]['id'])
        expect(page.locator('.usage-ring')).to_contain_text('40 KiB')
        expect(page.locator('.usage-keys')).to_contain_text('60%')
        check_chart_updates(page)
        assert not page.locator('dialog[open]').count()
        assert page.locator('[data-slot=target]').bounding_box()['height'] < 60
        assert not any('/api/jobs' in url or '/api/settings' in url for url in requests)
        for width in [1440,1024,851,768,390,320]:
            page.set_viewport_size(dict(width=width,height=650))
            assert page.evaluate('document.documentElement.scrollWidth<=innerWidth'),width
            assert page.locator('.live-panel,.usage-key,.live-list li,.live-list button,.usage-ring').evaluate_all(
                'els=>els.every(el=>el.scrollWidth<=el.clientWidth+1 && el.scrollHeight<=el.clientHeight+1)'),width
        expect(page.locator('.live-target-name')).to_have_text(targets[0]['owner'])
        assert page.locator('[data-slot=target]').evaluate('e=>getComputedStyle(e).whiteSpace')=='nowrap'
        page.emulate_media(reduced_motion='reduce')
        page.set_viewport_size(dict(width=1160,height=820))
        ring=page.locator('.usage-ring').bounding_box()
        page.mouse.move(ring['x']+ring['width']*.084,ring['y']+ring['height']*.5)
        center=page.locator('.usage-focus')
        expect(center).to_have_css('opacity','1')
        expect(center).to_contain_text('60%')
        expect(page.locator('.usage-key.linked')).to_contain_text(long_name)
        check_guide(page)
        page.mouse.move(1,1)
        expect(page.locator('.usage-guide.active')).to_have_count(0)
        expect(page.locator('.usage-total')).to_have_css('opacity','1')
        page.locator('.usage-key[data-dir=models]').focus()
        expect(page.locator('[data-arc="1"]')).to_have_class('linked')
        expect(center).to_contain_text('models')
        expect(center).to_contain_text('8 KiB')
        check_guide(page)
        page.locator('.usage-key[data-dir=models]').blur()
        expect(page.locator('.linked')).to_have_count(0)
        expect(page.locator('.usage-guide.active')).to_have_count(0)
        assert page.locator('.usage-ring svg').evaluate('el=>getComputedStyle(el).animationName')=='none'
        page.locator('.usage-key[data-dir="'+long_name+'"]').click()
        expect(page.locator('.live-list')).to_contain_text('model.bin')
        assert page.evaluate('document.documentElement.scrollWidth<=innerWidth')
        page.locator('[data-crumb="0"]').click()
        page.locator('[data-action=next]').click()
        expect(page.locator('.live-list')).to_contain_text('last.bin')
        page.locator('[data-action=prev]').click()
        page.locator('[data-action=expand]').click()
        expect(page.locator('[data-slot=progress]')).to_contain_text('正在建立')
        expect(page.locator('[data-slot=progress]')).to_contain_text('后台定期复查',timeout=6500)
        assert any(q.get('after') for q in calls)
        page.locator('[data-source="1"]').click()
        expect(page.locator('.live-list')).to_contain_text('model.bin')
        assert not page.locator('.usage-ring').count()
        page.locator('[data-slot=target]').select_option('other')
        expect(page.locator('.usage-ring')).to_be_visible()
        assert calls[-1]['container']=='other'

        groups=[dict(name=f'user-{i:02d}',kind='owner',allocated=46-i,lines=[]) for i in range(1,46)]
        groups[15]['lines']=[dict(name='source-'+str(i),allocated=1,container='other',source=1) for i in range(30)]
        disk=dict(volume,used=1035,groups=groups,difference=0,pending=0,gaps=0)
        overview=dict(revision='one',disks=[disk,dict(disk,mount='/small',used=45,groups=groups[:1])])
        page.reload()
        expect(page.locator('.usage-key')).to_have_count(8)
        expect(page.locator('.usage-rank')).to_have_count(0)
        for width in (1220,390,320,950):
            page.set_viewport_size(dict(width=width,height=1300))
            for index in (0,3,7):
                key=page.locator('.usage-key').nth(index)
                key.focus()
                check_guide(page)
            assert page.locator('[data-slot=distribution]').evaluate('e=>e.scrollWidth<=e.clientWidth+1'),width
        more=page.locator('.usage-key[data-pick=more]')
        keys=page.locator('.usage-key')
        back=page.locator('[data-action=all]')
        heading=page.locator('[data-slot=heading]')
        total=page.locator('.usage-total strong')
        rank_mode=page.locator('[data-mode=rank]')
        chart_mode=page.locator('[data-mode=chart]')
        ranks=page.locator('.usage-rank')
        search=page.get_by_role('searchbox',name='搜索用量排行')
        expect(more).to_contain_text('38 项合计')
        more.click()
        expect(page.locator('.usage-guide.active')).to_have_count(0)
        expect(chart_mode).to_have_attribute('aria-pressed','true')
        expect(search).to_be_visible()
        expect(heading).to_have_text('其余 38 项')
        expect(total).to_have_text('741 B')
        expect(page.locator('[data-slot=share]')).to_have_text('占分区已用 71.6%')
        expect(keys.first).to_contain_text('user-08')
        expect(keys.first).to_contain_text('5.1%')
        expect(back).to_contain_text('上一级')
        # The SVG slice and its legend drill into the same group.
        page.mouse.move(1,1)
        more.hover()
        check_guide(page)
        point=page.locator('.usage-guide.active path').evaluate("""line=>{
          const {x,y}=line.getPointAtLength(0).matrixTransform(line.getScreenCTM());
          return [x,y];
        }""")
        page.mouse.click(*point)
        expect(heading).to_have_text('其余 31 项')
        expect(total).to_have_text('496 B')
        expect(keys.first).to_contain_text('user-15')
        keys.filter(has_text='user-16').click()
        expect(heading).to_contain_text('user-16')
        more.click()
        expect(heading).to_contain_text('其余 23 项')
        expect(total).to_have_text('23 B')
        back.click()
        expect(total).to_have_text('30 B')
        back.click()
        expect(heading).to_have_text('其余 31 项')
        back.click()
        expect(heading).to_have_text('其余 38 项')
        # Reordering across the cut must not swap out the selected members.
        groups[15]['allocated']=60
        expect(total).to_have_text('771 B')
        expect(keys.first).to_contain_text('user-16')
        groups[15]['allocated']=30
        expect(total).to_have_text('741 B')
        rank_mode.click()
        assert not page.locator('[data-skip]').count()
        expect(back).to_be_hidden()
        expect(ranks).to_have_count(8)
        expect(ranks.first).to_contain_text('user-01')
        expect(ranks.last).to_contain_text('3.7%')
        expect(page.locator('.rank-tools [role=status]')).to_contain_text('45 项')
        chart_mode.click()
        expect(heading).to_have_text('其余 38 项')
        back.click()
        expect(heading).to_have_text('按归属查看')
        expect(back).to_be_hidden()
        rank_mode.click()
        page.locator('[data-step="1"]').click()
        expect(ranks.last).to_contain_text('user-16')
        ranks.last.click()
        more.click()
        rank_mode.click()
        expect(page.locator('.rank-tools [role=status]')).to_contain_text('30 项')
        search.fill('source-24')
        expect(ranks).to_have_count(1)
        ranks.first.click()
        expect(page.locator('.live-list')).to_contain_text('model.bin')
        page.locator('[data-action=home]').click()
        expect(search).to_have_value('source-24')
        back.click()
        expect(ranks.last).to_contain_text('user-16')
        search.fill('no-match')
        expect(ranks).to_have_count(0)
        search.fill('USER-01')
        expect(ranks).to_have_count(1)
        search.fill('other')
        expect(ranks.first).to_contain_text('user-16')
        row_bar=ranks.first.locator('b').element_handle()
        disk_bar=page.locator('[data-part="0"] u').element_handle()
        overview['revision']='two'
        disk['used']=3000
        groups[15]['allocated']=31
        groups[15]['lines'][0]['allocated']=2
        expect(ranks.first.locator('strong')).to_have_text('31 B',timeout=5000)
        assert row_bar.evaluate('el=>el===document.querySelector(".usage-rank b")')
        assert disk_bar.evaluate('el=>el===document.querySelector(".usage-volumes u") && el.style.width==="30%"')
        assert disk_bar.evaluate('el=>getComputedStyle(el).transitionDuration==="0s"')
        expect(search).to_be_focused()
        expect(search).to_have_value('other')
        search.fill('')
        page.locator('[data-mode=chart]').click()
        page.locator('[data-mode=rank]').click()
        expect(ranks.first).to_contain_text('user-01')
        for width in (1040,768,390,320):
            page.set_viewport_size(dict(width=width,height=760))
            assert page.locator('.usage-ranking').evaluate('el=>el.scrollWidth<=el.clientWidth'),width
        page.locator('[data-part="1"]').click()
        expect(page.locator('.usage-difference dd')).to_have_text(['45 B','45 B','0 B'])
        expect(page.locator('.usage-modes')).to_be_visible()
        expect(search).to_be_visible()
        expect(page.locator('.usage-key')).to_have_count(1)
        page.locator('[data-part="0"]').click()
        more.click()
        expect(heading).to_have_text('其余 38 项')
        disk.update(difference=1,used=1036)
        page.locator('[data-action=all]').click()
        expect(more).to_contain_text('含未识别差额')
        more.click()
        expect(heading).to_have_text('其余 39 项')
        disk['difference']=0
        disk['groups']=groups[:7]
        expect(heading).to_have_text('按归属查看')
        expect(keys).to_have_count(7)
        expect(back).to_be_hidden()
        targets[1].pop('owner')
        targets[1]['accounting']='旧项目'
        disk.update(used=1000, difference=100, missing=3, gaps=6,
                    gap_reasons=dict(mount=1,access=2,path=1,read=1,changed=1),vanished_directories=42,
                    unavailable=['宿主路径 · 未挂载'],
                    groups=[dict(name='Host',kind='host',allocated=600,
                                 lines=[dict(name='旧系统交换文件',source=-1,allocated=95),
                                        dict(name='应用交换文件',source=-1,allocated=5),
                                        dict(name='镜像与卷',source=-1,allocated=500)]),
                            dict(name='旧项目',kind='group',allocated=300,
                                 lines=[dict(name='宿主路径',source=-1,allocated=300)])])
        page.reload()
        expect(page.locator('[data-slot=target]')).to_contain_text('旧项目 · 仅统计 · other')
        expect(page.locator('[data-slot=measured]')).to_have_text('900 B')
        expect(page.locator('[data-slot=fraction]')).to_have_text('占已用 90%')
        expect(page.locator('[data-slot=gapValue]')).to_have_text('100 B')
        limits=page.locator('[data-slot=issues]')
        expect(limits).to_contain_text('3 个挂载源已不存在')
        expect(limits).to_contain_text('宿主路径 · 未挂载')
        for reason in ('6 处无法完整核验','挂载不可用 1','权限不足 2','路径或类型变化 1','读取失败 1','挂载待更新 1'):
            expect(limits).to_contain_text(reason)
        notes=page.locator('[data-slot=limits]')
        expect(notes).to_contain_text('42 个目录在扫描前已消失')
        disk.update(gap_reasons={},gaps=0,unavailable=[],vanished_directories=0)
        expect(limits).not_to_contain_text('无法完整核验')
        expect(notes).not_to_contain_text('已消失')
        check_source_branches(page,disk)
        check_touch_source(browser,page.url)
        page.set_viewport_size(dict(width=390,height=844))
        rank_mode.click()
        expect(page.locator('.rank-tools [role=status]')).to_contain_text('含差额 100 B')
        search.fill('交换')
        expect(ranks.first.locator('strong')).to_have_text('100 B')
        expect(ranks.first.locator('.rank-match')).to_contain_text('整组 600 B')
        expect(page.locator('.rank-tools [role=status]')).to_contain_text('命中 100 B')
        expect(ranks.first.locator('.rank-match')).to_contain_text('旧系统交换文件')
        disk['groups'][0]['lines'].reverse()
        disk['missing']=2
        expect(limits).to_contain_text('2 个挂载源已不存在')
        expect(ranks.first.locator('.rank-match')).to_contain_text('旧系统交换文件')
        search.fill('系统交换')
        expect(ranks.first.locator('strong')).to_have_text('95 B')
        expect(ranks.first.locator('small').last).to_have_text('9.5%')
        assert ranks.first.locator('b').evaluate('el=>el.style.width')=='9.5%'
        expect(ranks).to_have_count(1)
        expect(ranks.first).to_contain_text('Host')
        expect(ranks.first.locator('.rank-match')).to_contain_text('旧系统交换文件')
        ranks.first.click()
        expect(search).to_have_value('系统交换')
        expect(search).to_have_attribute('placeholder','搜索来源名称')
        expect(ranks).to_have_count(1)
        expect(ranks).to_contain_text('旧系统交换文件')
        expect(page.locator('button.usage-rank')).to_have_count(0)
        back.click()
        chart_mode.click()
        keys.filter(has_text='Host').click()
        expect(keys).to_have_count(3)
        expect(keys.filter(has_text='旧系统交换文件')).to_contain_text('95 B')
        expect(page.locator('button.usage-key')).to_have_count(0)
        back.click()
        keys.filter(has_text='旧项目').click()
        expect(keys).to_contain_text('宿主路径')
        expect(page.locator('button.usage-key')).to_have_count(0)
        back.click()
        keys.filter(has_text='未识别差额').click()
        expect(page.locator('[data-slot=breakdown]')).to_contain_text('分区已用减去已识别量')
        back.click()
        assert page.evaluate('document.documentElement.scrollWidth<=innerWidth')
        disk.update(difference=-50, groups=[dict(name='仅统计',kind='group',allocated=1050,
                  lines=[dict(name='归档',source=-1,container='ABCD01234567',allocated=1050)])])
        expect(page.locator('[data-slot=gapLabel]')).to_have_text('已识别量超出当前已用')
        expect(page.locator('[data-slot=gapValue]')).to_have_text('50 B')
        expect(page.locator('[data-slot=measured]')).to_have_text('1.03 KiB')
        expect(page.locator('.usage-difference dd')).to_have_text(['1000 B','1050 B','-50 B'])
        search.fill('abcd01234567')
        expect(ranks).to_have_count(1)
        expect(ranks.first.locator('.rank-match')).to_contain_text('归档')
        ranks.first.click()
        expect(ranks.first).to_contain_text('归档')
        expect(page.locator('button.usage-rank')).to_have_count(0)
        overview['disks']=[]
        expect(heading).to_have_text('没有可用分区')
        expect(keys).to_have_count(0)
        expect(page.locator('[data-part]')).to_have_count(0)
        expect(page.locator('.usage-difference dd')).to_have_text(['','',''])
        check_reconciliation(page)
        assert not errors, errors
        browser.close()
finally:
    server.shutdown()
