"""GPU observatory: navigation, rolling replacement, zoom, stale/empty states and layout."""
import copy
import math
import time
from datetime import datetime, timezone
from pathlib import Path
from urllib.parse import urlsplit, parse_qs
from browser_support import NodeHandler, NODE_PATH, PROXY_PATH, launch_options, start_server
from playwright.sync_api import sync_playwright

calls=[]
mode='normal'
server_time=datetime(2026,12,26,20,tzinfo=timezone.utc).timestamp()
unowned_name='training-<unowned>&experiment'
unowned_label='未归属容器 · '+unowned_name
past_unowned_label='未归属容器 · completed-training'


def overview(query):
    now=server_time if mode=='clock' else time.time()
    hours=float(query.get('hours',['6'])[0])
    end=min(float(query.get('end',[now])[0]),now)
    start=max(now-72*3600,end-hours*3600)
    step=max(float(query.get('step',['60'])[0]),math.ceil(hours*3600/864/15)*15)
    devices=[]
    series=[]
    for i,name in enumerate(['NVIDIA RTX 4090','NVIDIA RTX 4090','NVIDIA A100 80GB','NVIDIA A100 80GB']):
        process=[] if i==3 else [dict(pid=18920+i,name='python train.py' if i!=2 else '<img src=x onerror=alert(1)>',kind='C',memory_mib=12480,container_id='a'*64,container='research-alice' if i==0 else 'finetune-bob',owner='alice' if i==0 else 'bob',started_at=now-7260)]
        if i==2:process[0].update(container=unowned_name,owner='未归属容器')
        if i==1:
            process.append(dict(pid=21900,name='python evaluate.py',kind='C',memory_mib=4320,container_id='b'*64,container='research-alice',owner='alice',started_at=now-425))
            process.append(dict(pid=21901,name='python train.py',kind='C',memory_mib=1024,container_id='c'*64,container='rootless-training',owner='rootless Docker',started_at=now-300))
        devices.append(dict(uuid=f'GPU-test-{i}',index=i,name=name,utilization=[86,63,98,0][i],memory_used_mib=[18340,14840,61250,128][i],memory_total_mib=24576 if i<2 else 81920,temperature=[62,57,68,34][i],compute_mode='Default',mig=False,processes=process,process_count=len(process),owners=sorted(set(p['owner'] for p in process)),state='unknown' if mode in ('stale','expired') else 'busy' if process else 'idle'))
        if i==2:devices[-1]['owners']=[unowned_label]
        points=[]
        for n in range(min(864,math.ceil((end-start)/step))):
            if 70<n<80:continue
            users={} if i==3 else {('alice' if n%100<55 else 'bob'):step}
            if 110<n<155 and i==1:users={'alice':step,'bob':step}
            if i==1:users['rootless Docker']=step
            if i==2:users={unowned_label if n%100<55 else past_unowned_label:step}
            points.append(dict(at=start+n*step,utilization=0 if i==3 else round(max(0,min(100,60+22*math.sin(n/9+i)+12*math.sin(n/3)))),observed_seconds=step,owners=users))
        series.append(dict(uuid=f'GPU-test-{i}',name=name,points=points))
    if mode=='first-idle':
        devices[0].update(state='idle',processes=[],process_count=0,owners=[],memory_used_mib=4,utilization=0)
    if mode=='missing':
        devices[0].update(memory_used_mib=None,memory_total_mib=None,utilization=None)
    if mode in ('clock','past') and end<=now-58*3600:series=[]
    if mode=='past':devices=[]
    if mode=='empty':devices=[];series=[]
    if mode=='eight':
        for i in range(4,8):
            device=copy.deepcopy(devices[0])
            device.update(index=i,uuid=f'GPU-test-{i}',owners=['very-long-owner-'+'A'*90])
            devices.append(device)
            series.append(dict(uuid=device['uuid'],name=device['name'],points=[]))
    if mode=='single':
        devices=devices[:1]
        series=series[:1]
        for p in series[0]['points']:p['utilization']=None
    return dict(now=now,sample_seconds=15,current=dict(at=now-100 if mode in ('stale','expired') else now,stale=mode in ('stale','expired'),devices=devices,error='nvidia-smi 暂时不可用' if mode=='stale' else '',warning=''),history=dict(from_=start,to=end,step=step,series=series,users=[] if mode=='empty' else [dict(owner='alice',seconds=41.25*3600),dict(owner='bob',seconds=29.78*3600),dict(owner=unowned_label,seconds=10*3600),dict(owner=past_unowned_label,seconds=5*3600),dict(owner='rootless Docker',seconds=3*3600),dict(owner='host:root',seconds=2.41*3600)],since=None if mode=='empty' else now-58*3600))

class Handler(NodeHandler):
    def do_GET(self):
        if self.control_request():return
        path=urlsplit(self.path).path
        if path=='/api/session':return self.respond(dict(user=dict(id='admin',username='admin',role='admin'),csrf='test',setup_required=False))
        if path=='/api/gpu/overview':
            request_path=self.requestline.split()[1]
            calls.append(request_path)
            if urlsplit(request_path).path!=PROXY_PATH+'/api/gpu/overview':
                return self.respond(dict(error='接口不存在，请先选择节点'),404)
            if mode=='error':return self.respond(dict(error='节点离线'),503)
            query=parse_qs(urlsplit(self.path).query)
            if mode=='clock' and 'end' in query and float(query['end'][0])<server_time-72*3600:
                return self.respond(dict(error='无效的 GPU 时间参数: end'),400)
            data=overview(query);data['history']['from']=data['history'].pop('from_')
            return self.respond(data)
        self.serve_asset()

def check_resolution(page):
    global mode
    page.set_viewport_size(dict(width=320,height=844))
    step=page.locator('#gpuStep')
    def change(action):
        with page.expect_response(lambda r:'/api/gpu/overview?' in r.url):
            action()
        page.wait_for_function("!document.querySelector('#gpuRefresh').disabled")
        return page.locator('#gpuResolution').inner_text()
    change(lambda:step.select_option('15'))
    assert '已合并' not in change(page.locator('[data-gpu-hours="1"]').click)
    for hours, actual in [(24,'105 秒'),(72,'5 分钟')]:
        text=change(page.locator(f'[data-gpu-hours="{hours}"]').click)
        assert text.endswith('已合并为 '+actual+' / 点') and step.input_value()=='15', text
        assert page.evaluate('document.documentElement.scrollWidth<=innerWidth')
    mode='error'
    assert change(lambda:step.select_option('0'))==text
    assert '节点离线' in page.locator('#gpuStatus').inner_text()
    mode='normal'
    automatic=change(page.locator('#gpuRefresh').click)
    assert '已合并' not in automatic
    mode='error'
    assert change(lambda:step.select_option('15'))==automatic
    mode='normal'


def check_clock(browser,zone,skew,oldest,last_minute):
    page=browser.new_page(timezone_id=zone,locale='zh-CN',viewport=dict(width=390,height=844),has_touch=True)
    page.clock.set_fixed_time(datetime.fromtimestamp(server_time+skew*3600,tz=timezone.utc))
    page.goto(f'http://127.0.0.1:{server.server_port}{NODE_PATH}#gpus')
    page.wait_for_selector('.gpu-card')
    pan=page.locator('#gpuPan')
    def change(action):
        with page.expect_response(lambda r:'/api/gpu/overview?' in r.url) as response:
            action()
        page.wait_for_function("!document.querySelector('#gpuRefresh').disabled")
        return parse_qs(urlsplit(response.value.url).query)
    change(lambda:page.locator('[data-gpu-hours="1"]').click())
    assert '点 GPU 查看进程' in page.locator('.gpu-monitor .gpu-footnote').inner_text()
    assert '左右键' not in page.locator('.gpu-monitor .gpu-footnote').inner_text()
    card=page.locator('.gpu-card').first
    card.press('End')
    for seconds in (30,15):
        card.press('ArrowLeft')
        assert page.locator('.gpu-ruler > span').inner_text()==f'{last_minute}:{seconds}'
        assert f'{last_minute}:{seconds} — {last_minute}:{seconds+15}' in page.locator('#gpuReading').inner_text()
    for hours in (1,3,6):
        if hours>1:change(lambda:page.locator('[data-gpu-hours="6"]').click())
        if hours==3:change(page.locator('#gpuZoomIn').click)
        q=change(lambda:pan.press('Home'))
        assert float(q['end'][0])==server_time-(72-hours)*3600
        assert pan.input_value()=='0'
        assert pan.get_attribute('aria-valuetext').startswith(oldest)
        assert page.locator('#gpuResolution').inner_text().startswith(oldest)
        assert page.locator('.gpu-missing').count()==4
        card.press('Home')
        assert '无采样' in page.locator('#gpuReading').inner_text()
        assert 'end' not in change(lambda:pan.press('End'))
    for _ in range(4):change(page.locator('#gpuZoomIn').click)
    assert pan.input_value()==pan.get_attribute('max')=='71.625'
    assert page.locator('#gpuResolution').inner_text().startswith(pan.get_attribute('aria-valuetext'))
    page.close()


def check_expiring_window(browser):
    global server_time
    page=browser.new_page()
    def set_clock():
        page.clock.set_fixed_time(datetime.fromtimestamp(server_time+7200,tz=timezone.utc))
    def change(action):
        with page.expect_response(lambda r:'/api/gpu/overview?' in r.url) as result:
            action()
        page.wait_for_function("!document.querySelector('#gpuRefresh').disabled")
        return result.value
    set_clock()
    page.goto(f'http://127.0.0.1:{server.server_port}{NODE_PATH}#gpus')
    page.wait_for_selector('.gpu-card')
    change(page.locator('[data-gpu-hours="1"]').click)
    for _ in range(2):
        change(page.locator('#gpuZoomIn').click)
    change(lambda:page.locator('#gpuPan').press('Home'))
    page.locator('#platformNav [data-page="dashboard"]').click()
    server_time+=1200
    set_clock()
    start=len(calls)
    result=change(page.locator('#platformNav [data-page="gpus"]').click)
    assert result.status==200 and len(calls)==start+1
    assert float(parse_qs(urlsplit(result.url).query)['end'][0])==server_time-71.75*3600
    assert page.locator('#gpuLive').get_attribute('aria-pressed')=='false'
    # A server-side clock jump cannot be inferred from the elapsed client time.
    server_time+=1200
    start=len(calls)
    result=change(page.locator('#gpuRefresh').click)
    assert result.status==400 and len(calls)==start+2 and 'end=' not in calls[-1]
    assert page.locator('#gpuLive').get_attribute('aria-pressed')=='true'
    assert page.locator('#gpuStatus').get_attribute('data-error')=='false'
    page.close()


server=start_server(Handler)
with sync_playwright() as p:
    browser=p.chromium.launch(**launch_options())
    page=browser.new_page(viewport=dict(width=1440,height=1100),device_scale_factor=1)
    errors=[];page.on('pageerror',lambda e:errors.append(str(e)))
    page.goto(f'http://127.0.0.1:{server.server_port}{NODE_PATH}#gpus')
    page.wait_for_selector('.gpu-card')
    for action in ('#containersRefresh','#containerCreateToggle','#allocationsRefresh','#storageTools'):
        assert page.locator(action).is_hidden(), f'{action} leaked into the GPU page'
    assert page.locator('.gpu-card').count()==4
    assert page.locator('#gpuCount').inner_text()=='4'
    assert page.locator('#gpuBusy').inner_text()=='3'
    assert page.locator('#gpuMean').inner_text()=='61.8%'
    assert page.locator('.gpu-hours h2').inner_text()=='全节点占用时长'
    assert page.locator('#gpuWindow').is_hidden()
    assert page.locator('.gpu-gap').count()==4
    assert page.locator('.gpu-gap').evaluate_all('rects=>rects.every(r=>Number(r.getAttribute("width"))>0)')
    assert page.locator('#gpuPan').get_attribute('aria-valuetext')
    assert page.locator('.gpu-chart .gpu-plot').count()==4
    assert page.locator('#gpuTrendWindow').inner_text()=='负载趋势 · 6h'
    assert page.locator('.gpu-chart').evaluate_all("""charts=>charts.every(chart=>{
      const gap=chart.querySelector('.gpu-gap').getBBox();
      return [...chart.querySelectorAll('.gpu-line, .gpu-area path')].every(p=>{
        const r=p.getBBox();
        return r.x+r.width<=gap.x+.01||r.x>=gap.x+gap.width-.01;
      });
    })"""), 'missing samples cannot be interpolated'
    assert page.locator('.gpu-summary').bounding_box()['height'] < 110
    assert page.locator('#gpuUsers').inner_text()=='4'
    assert page.locator('#gpuMemory').inner_text()=='92.3'
    assert page.locator('.gpu-meter').evaluate_all(
        'els=>els.length===4 && els.every(el=>getComputedStyle(el).maskImage==="none")')
    for field in ('gpu-vram','gpu-core','gpu-heat','gpu-trend','gpu-names','gpu-tasks'):
        assert page.locator('.gpu-chart .'+field).evaluate_all(
            'cells=>cells.length===4 && cells.every(el=>el.getBoundingClientRect().x===cells[0].getBoundingClientRect().x)'), field
    assert page.locator('.gpu-now .gpu-meter i').first.evaluate(
        'bar=>Math.abs(parseFloat(bar.style.width)-18340/24576*100)<.01')
    assert page.locator('.gpu-core b').nth(2).inner_text()=='98%'
    # Co-locate all four history plots, live memory and selected processes in the first viewport.
    assert page.locator('#gpuCharts').bounding_box()['y']+page.locator('#gpuCharts').bounding_box()['height']<850
    axis=page.locator('.gpu-axis > span')
    assert axis.first.is_visible() and axis.first.inner_text()=='当前显存'
    assert axis.last.is_visible() and axis.last.inner_text()=='当前负载'
    assert page.locator('.gpu-card').first.get_attribute('aria-label').find('利用率 86%')>=0
    assert page.locator('#gpuCapacity').inner_text()=='/ 208 GiB'
    assert page.locator('#gpuProcesses').bounding_box()['y'] < 700
    assert page.locator('.gpu-card').evaluate_all('rows=>rows.every(row=>row.offsetLeft===rows[0].offsetLeft)')
    assert page.locator('.gpu-chart').evaluate_all('charts=>charts.every((c,i)=>!i||c.offsetTop>=charts[i-1].offsetTop+charts[i-1].offsetHeight-1)')
    assert page.locator('#gpuProcesses').bounding_box()['x']>page.locator('#gpuCharts').bounding_box()['x']+page.locator('#gpuCharts').bounding_box()['width']
    assert page.locator('.gpu-chart').count()==4
    assert page.locator('#gpuProcessRows li').count()==1
    page.locator('[data-gpu-select="GPU-test-1"]').click()
    assert page.locator('#gpuProcessRows li').count()==3
    assert page.locator('#gpuUUID').is_hidden()
    page.locator('#gpuIdentity summary').click()
    assert page.locator('#gpuUUID').inner_text()=='GPU-test-1'
    page.evaluate('AlphaClipboard.writeText = async text => {window.copiedUUID=text}')
    page.locator('#gpuCopy').click()
    assert page.evaluate('window.copiedUUID')=='GPU-test-1'
    assert page.locator('.gpu-card[aria-pressed=true]').get_attribute('data-gpu-select')=='GPU-test-1'
    legend=page.locator('#gpuLegend span').evaluate_all(
        'els=>els.map(el=>[el.innerText,el.querySelector("i").style.backgroundColor])')
    assert len(set(c for _,c in legend))==len(legend)
    assert '左右键' in page.locator('.gpu-monitor .gpu-footnote').inner_text()
    for name,color in page.locator('.gpu-lane').evaluate_all(
            'els=>els.map(el=>[el.innerText,getComputedStyle(el.querySelector("svg")).fill])'):
        assert dict(legend)[name]==color
    for name,color in page.locator('#gpuProcessRows .gpu-owner').evaluate_all(
            'els=>els.map(el=>[el.innerText,el.querySelector("i").style.backgroundColor])'):
        assert dict(legend)[name]==color
    for name,color in page.locator('#gpuRanking .gpu-owner').evaluate_all(
            'els=>els.map(el=>[el.innerText,el.querySelector("i").style.backgroundColor])'):
        if name in dict(legend):
            assert dict(legend)[name]==color
    assert page.locator('.gpu-graduation i').count()==0, 'process sum exceeds device usage, split must not be drawn'
    trace=page.locator('#gpuLegend [data-trace="rootless Docker"]')
    trace.click()
    assert trace.get_attribute('aria-pressed')=='true'
    assert page.locator('.gpu-traced').count()==1
    assert page.locator('.gpu-traced').get_attribute('data-lane')=='rootless Docker'
    trace.press('Enter')
    assert page.locator('.gpu-traced').count()==0
    assert 'rootless-training' in page.locator('#gpuProcessRows').inner_text()
    for selector in ('#gpuProcessRows','[data-gpu-select="GPU-test-1"]','#gpuLegend','#gpuRanking'):
        assert 'rootless Docker' in page.locator(selector).inner_text()
    assert 'rootless Docker' in page.locator('.gpu-chart').nth(1).locator('.gpu-lanes').inner_text()
    page.locator('[data-gpu-select="GPU-test-2"]').click()
    assert page.locator('#gpuUUID').is_hidden()
    assert '<img src=x onerror=alert(1)>' in page.locator('#gpuProcessRows').inner_text()
    assert page.locator('#gpuProcessRows img').count()==0
    assert unowned_name in page.locator('#gpuProcessRows').inner_text()
    for marker in ('#gpuProcessRows .gpu-owner i','.gpu-graduation i','.gpu-card[aria-pressed=true] .gpu-names i'):
        assert page.locator(marker).evaluate('el=>getComputedStyle(el).backgroundColor')==dict(legend)[unowned_label]
    assert unowned_label in page.locator('[data-gpu-select="GPU-test-2"]').inner_text()
    for label in (unowned_label,past_unowned_label):
        assert label in page.locator('#gpuLegend').inner_text()
        assert label in page.locator('.gpu-chart').nth(2).locator('.gpu-lanes').inner_text()
        assert label in page.locator('#gpuRanking').inner_text()
        assert any(label in title for title in page.locator('.gpu-chart').nth(2).locator('.gpu-line title').all_text_contents())
    assert page.locator('#page-gpus unowned').count()==0
    page.locator('[data-gpu-select="GPU-test-0"]').click()
    assert page.locator('.gpu-graduation i').first.evaluate('e=>Math.abs(parseFloat(e.style.width)-12480/24576*100)<.01')
    assert page.locator('#gpuProcessTitle').inner_text()=='GPU 00 · 当前进程'
    point=page.locator('.gpu-gap').first.bounding_box()
    page.mouse.move(point['x']+point['width']/2,point['y']+point['height']/2)
    assert page.locator('.gpu-ruler').is_visible()
    assert abs(page.locator('.gpu-ruler').bounding_box()['x']-(point['x']+point['width']/2))<1
    assert page.locator('.gpu-reading').all_inner_texts()==['无采样']*4
    page.locator('[data-gpu-select="GPU-test-1"]').focus()
    page.keyboard.press('Home')
    assert 'GPU 01' in page.locator('#gpuReading').inner_text()
    assert '有效采样 60 秒' in page.locator('#gpuReading').inner_text()
    assert 'rootless Docker 60 秒' in page.locator('#gpuReading').inner_text()
    tick=page.locator('.gpu-ruler').inner_text()
    page.keyboard.press('ArrowRight')
    assert tick!=page.locator('.gpu-ruler').inner_text()
    assert page.locator('#gpuProcessTitle').inner_text()=='GPU 00 · 当前进程'
    with page.expect_response(lambda r:'/api/gpu/overview?' in r.url):
        page.evaluate('document.querySelector("#gpuRefresh").click()')
    page.wait_for_function("!document.querySelector('#gpuRefresh').disabled")
    assert page.evaluate("document.activeElement.dataset.gpuSelect")== 'GPU-test-1'
    assert page.locator('.gpu-ruler').is_visible()
    page.keyboard.press('Escape')
    assert page.locator('.gpu-ruler').is_hidden()
    page.mouse.move(0,0)
    screenshot=Path('/tmp/project-alpha-gpu-desktop.png')
    page.screenshot(path=str(screenshot),full_page=True)
    for _ in range(3):
        with page.expect_response(lambda r:'/api/gpu/overview?' in r.url):page.locator('#gpuRefresh').click()
        page.wait_for_function("!document.querySelector('#gpuRefresh').disabled")
    assert page.locator('.gpu-card').count()==4 and page.locator('.gpu-chart').count()==4
    with page.expect_response(lambda r:'hours=72' in r.url):page.locator('[data-gpu-hours="72"]').click()
    page.wait_for_function("!document.querySelector('#gpuRefresh').disabled")
    assert page.locator('#gpuPan').is_disabled()
    assert '72h' in page.locator('#gpuTrendWindow').inner_text()
    assert '/' in page.locator('#gpuTicks time').nth(2).text_content()
    with page.expect_response(lambda r:'hours=36' in r.url):page.locator('#gpuZoomIn').click()
    page.wait_for_function("!document.querySelector('#gpuRefresh').disabled")
    assert not page.locator('#gpuPan').is_disabled()
    with page.expect_response(lambda r:'end=' in r.url):page.locator('#gpuPan').fill('18')
    page.wait_for_function("document.querySelector('#gpuLive').getAttribute('aria-pressed')==='false'")
    with page.expect_response(lambda r:'end=' not in r.url and '/api/gpu/overview?' in r.url):page.locator('#gpuLive').click()
    with page.expect_response(lambda r:'step=300' in r.url):page.locator('#gpuStep').select_option('300')
    page.wait_for_function("!document.querySelector('#gpuRefresh').disabled")
    for width in (1024, 768, 320, 390):
        page.set_viewport_size(dict(width=width,height=844))
        page.wait_for_function('''() => {
            const plots=[...document.querySelectorAll('.gpu-plot')], ticks=document.querySelector('#gpuTicks').getBoundingClientRect();
            return plots.every(plot=>plot.viewBox.baseVal.width===1000&&Math.abs(plot.clientWidth-ticks.width)<2&&
              Math.abs(plot.getBoundingClientRect().x-ticks.x)<1);
        }''')
        assert page.evaluate('document.documentElement.scrollWidth <= innerWidth'), width
        if width in (320, 390):
            assert page.locator('.gpu-step').evaluate('''label => {
                const text = document.createRange();
                text.selectNodeContents(label.firstChild);
                const box = text.getBoundingClientRect(), picker = label.querySelector('select').getBoundingClientRect();
                return text.toString().trim()==='采样' && box.width>=22 && box.right<=picker.left &&
                    box.left>=document.querySelector('.gpu-pan').getBoundingClientRect().right;
            }'''), width
        assert page.locator('#gpuMean').is_visible()
        assert page.locator('.gpu-card,.gpu-summary').evaluate_all('els=>els.every(e=>e.scrollWidth<=e.clientWidth+1)'),width
    assert page.locator('.gpu-chart').evaluate_all('charts=>charts[0].offsetTop<charts[1].offsetTop')
    assert page.locator('#gpuCapacity span').is_hidden()
    assert page.locator('.gpu-stat small').filter(has_text='GiB').first.is_visible()
    assert page.locator('#gpuTrendWindow').bounding_box()['y']<305
    assert page.locator('.gpu-chart .gpu-trend').first.is_visible()
    page.locator('.gpu-card').first.click()
    assert page.locator('#gpuProcessTitle').bounding_box()['y']<800
    page.locator('#gpuBack').click()
    assert page.evaluate("document.activeElement.dataset.gpuSelect")== 'GPU-test-0'
    page.screenshot(path='/tmp/project-alpha-gpu-mobile.png',full_page=True)
    mode='stale'
    with page.expect_response(lambda r:'/api/gpu/overview?' in r.url):page.locator('#gpuRefresh').click()
    page.wait_for_function("document.querySelector('#gpuStatus').dataset.error==='true'")
    assert page.locator('.gpu-state').first.inner_text()=='状态未知'
    assert page.locator('#gpuMemory').inner_text()=='—'
    assert page.locator('#gpuMean').inner_text()=='—'
    assert page.locator('.gpu-card .gpu-meter[data-unknown]').count()==4
    assert page.locator('.gpu-card .gpu-core b').all_inner_texts()==['—']*4
    assert all('alice' not in text for text in page.locator('.gpu-card').all_inner_texts())
    assert '上次采集的进程' in page.locator('#gpuProcessTitle').inner_text()
    assert '上次采样 · 利用率 86%' in page.locator('.gpu-previous').first.inner_text()
    assert page.locator('.gpu-chart').evaluate_all("""charts=>charts.every(c=>
      c.querySelector('.gpu-previous').getBoundingClientRect().top>=c.querySelector('.gpu-trend').getBoundingClientRect().bottom)""")
    assert page.locator('.gpu-card .gpu-core b').first.inner_text()=='—'
    assert page.locator('#gpuCapacity').inner_text()==''
    assert page.locator('.gpu-card[data-state=unknown]').count()==4
    assert page.locator('#gpuBusy').inner_text()=='—' and page.locator('#gpuUsers').inner_text()=='—'
    assert page.locator('.gpu-state').first.evaluate('(el) => getComputedStyle(el).color')=='rgb(119, 126, 122)'
    mode='expired'
    with page.expect_response(lambda r:'/api/gpu/overview?' in r.url):page.locator('#gpuRefresh').click()
    page.wait_for_function("document.querySelector('#gpuStatus').textContent.includes('GPU 数据已过期')")
    assert page.locator('.gpu-card[data-state=unknown]').count()==4
    mode='error'
    with page.expect_response(lambda r:'/api/gpu/overview?' in r.url):page.locator('#gpuRefresh').click()
    page.wait_for_function("document.querySelector('#gpuStatus').textContent.includes('节点离线')")
    assert page.locator('.gpu-card[data-state=unknown]').count()==4
    mode='normal'
    with page.expect_response(lambda r:'/api/gpu/overview?' in r.url):page.locator('#gpuRefresh').click()
    page.wait_for_function("document.querySelector('#gpuBusy').textContent==='3'")
    assert page.locator('.gpu-card[data-state=busy]').count()==3
    assert page.locator('.gpu-card[data-state=idle]').count()==1
    assert page.locator('.gpu-card[data-state=busy] .gpu-state').first.evaluate('(el) => getComputedStyle(el).color')=='rgb(173, 85, 29)'
    assert page.locator('.gpu-card[data-state=idle] .gpu-state').first.evaluate('(el) => getComputedStyle(el).color')=='rgb(40, 115, 67)'
    mode='empty'
    with page.expect_response(lambda r:'/api/gpu/overview?' in r.url):page.locator('#gpuRefresh').click()
    page.wait_for_selector('#gpuEmpty',state='visible')
    assert page.locator('.gpu-card').count()==0
    assert page.locator('#gpuCards').is_hidden()
    assert page.locator('.gpu-inspector').is_hidden()
    assert page.locator('#gpuLive').is_hidden()
    mode='past'
    page.locator('#gpuRefresh').click()
    page.wait_for_selector('.gpu-past')
    page.locator('[data-gpu-hours="6"]').click()
    page.wait_for_function("!document.querySelector('#gpuRefresh').disabled")
    page.locator('#gpuPan').press('Home')
    page.wait_for_selector('#gpuCharts .gpu-no-data')
    assert page.locator('#gpuLive').is_visible()
    assert page.locator('.gpu-rank-row').count() > 0
    page.locator('#gpuLive').click()
    page.wait_for_selector('.gpu-past')
    assert 'end=' not in calls[-1]
    mode='first-idle'
    with page.expect_response(lambda r:'/api/gpu/overview?' in r.url):page.locator('#gpuRefresh').click()
    page.wait_for_selector('[data-gpu-select="GPU-test-1"][aria-pressed=true]')
    assert page.locator('#gpuCards').is_visible()
    assert page.locator('.gpu-inspector').is_visible()
    assert page.locator('#gpuProcessRows li').count()==3
    assert '4 MiB' in page.locator('.gpu-card .gpu-vram').first.inner_text()
    page.locator('[data-gpu-select="GPU-test-3"]').click()
    assert page.locator('#gpuProcesses').bounding_box()['y']<800
    mode='missing'
    with page.expect_response(lambda r:'/api/gpu/overview?' in r.url):page.locator('#gpuRefresh').click()
    page.wait_for_selector('.gpu-meter[data-unknown]')
    assert page.locator('#gpuMemory').inner_text()=='—'
    assert page.locator('#gpuMean').inner_text()=='—'
    assert 'NaN' not in page.locator('#gpuCards').inner_text()
    mode='eight'
    with page.expect_response(lambda r:'/api/gpu/overview?' in r.url):page.locator('#gpuRefresh').click()
    page.wait_for_selector('[data-gpu-select="GPU-test-7"]')
    assert page.locator('.gpu-card').count()==8
    assert page.locator('.gpu-missing').count()==4
    assert page.locator('.gpu-plot').last.locator('.gpu-gap').get_attribute('width')=='1000'
    assert page.evaluate('document.documentElement.scrollWidth <= innerWidth')
    page.locator('.gpu-card').last.click()
    assert 'GPU 07' in page.locator('#gpuProcessTitle').inner_text()
    mode='single'
    with page.expect_response(lambda r:'/api/gpu/overview?' in r.url):page.locator('#gpuRefresh').click()
    page.wait_for_function("document.querySelectorAll('.gpu-card').length===1")
    assert page.locator('.gpu-missing').inner_text()=='设备未提供利用率'
    assert page.locator('.gpu-lane').count()>0
    assert page.locator('.gpu-line').count()==0
    page.locator('#controlMenu').click()
    page.get_by_role('button',name='总面板',exact=True).click()
    page.wait_for_timeout(100)
    n=len(calls)
    assert page.locator('#gpuTools').is_hidden() and page.locator('#gpuRefresh').is_hidden()
    # Manual refresh cannot leak a request after leaving the module.
    page.evaluate("document.querySelector('#gpuRefresh').click()")
    page.wait_for_timeout(100)
    assert len(calls)==n
    assert calls and all(urlsplit(path).path==PROXY_PATH+'/api/gpu/overview' for path in calls)
    mode='normal'
    page.goto(f'http://127.0.0.1:{server.server_port}{NODE_PATH}?gpu=2#gpus')
    page.wait_for_selector('[data-gpu-select="GPU-test-2"][aria-pressed=true]')
    assert unowned_name in page.locator('#gpuProcessRows').inner_text()
    check_resolution(page)
    assert not errors,errors
    page.close()
    mode='clock'
    check_clock(browser,'Asia/Shanghai',2,'12/24 04:00','12/27 03:59')
    check_clock(browser,'UTC',-2,'12/23 20:00','12/26 19:59')
    check_expiring_window(browser)
    browser.close()
server.shutdown()
print('GPU browser checks passed; screenshots:',screenshot,'/tmp/project-alpha-gpu-mobile.png')
