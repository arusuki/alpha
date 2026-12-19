"""Online storage requires no previous record and stays navigable on narrow screens."""
import json
from browser_support import NodeHandler, NODE_PATH, launch_options, start_server, check_guide
from playwright.sync_api import sync_playwright, expect

calls = []
long_name = 'checkpoint-' + 'a'*180
volume = dict(mount='/data', fs='ext4', total=10000, used=6800, available=3000)
usage = dict(revision='1', disks=[dict(volume, groups=[], difference=volume['used'])])
targets = [dict(id=name, owner='owner-'+name[-14:], sources=[dict(destination='/', alias='/mnt/rootfs'), dict(destination='/workspace', alias='/mnt/workspace')])
           for name in ['training-'+'a'*100, 'other']]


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
        if body['action'] in ('open', 'sync'):
            return self.respond(dict(targets=targets, session='live', changed=False, usage=usage))
        if body['action'] == 'usage':
            assert body == dict(action='usage', session='live', after='1')
            return self.respond(usage)
        assert body['action'] == 'list'
        if body.get('after'):
            return self.respond(dict(changed=True))
        if body.get('expand') and not body['path']:
            return self.respond(dict(entries=rows, revision='building', measuring=True, observed_at=1800000000))
        if body.get('offset'):
            return self.respond(dict(entries=[dict(name='last.bin',kind='file')], observed_at=1800000000, more=False))
        if body['source'] or body['path']:
            return self.respond(dict(entries=[dict(name='model.bin',kind='file',allocated=64)], observed_at=1800000000))
        result = dict(measurement=dict(entries=rows, allocated=40960))
        result.update(entries=rows, more=True, observed_at=1800000000, can_expand=True)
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
        page.locator('[data-slot=target]').select_option(targets[0]['id'])
        expect(page.locator('.usage-ring')).to_contain_text('40 KiB')
        expect(page.locator('.usage-keys')).to_contain_text('60%')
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
        check_chart_updates(page)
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
        expect(page.locator('[data-slot=progress]')).to_contain_text('变化时自动更新',timeout=6500)
        assert any(q['action']=='list' and q.get('after')=='building' for q in calls)
        page.locator('[data-source="1"]').click()
        expect(page.locator('.live-list')).to_contain_text('model.bin')
        assert not page.locator('.usage-ring').count()
        page.locator('[data-slot=target]').select_option('other')
        expect(page.locator('.usage-ring')).to_be_visible()
        assert calls[-1]['container']=='other'
        page.locator('[data-slot=actions] summary').click()
        page.once('dialog',lambda dialog:dialog.accept())
        page.locator('[data-sync]').click()
        expect(page.locator('[data-slot=chart] .usage-ring')).to_be_visible()
        assert [q['action'] for q in calls[-2:]]==['sync','list']
        assert calls[-1]['container']=='other'
        assert not errors, errors
        browser.close()
finally:
    server.shutdown()
