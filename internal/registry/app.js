(() => {
  'use strict';
  const $ = id => document.getElementById(id);
  const base = document.body.dataset.base;
  let csrf = '', schema, stream, nodeChoices = null, optionsRequest = 0, optionsLoading = false;
  const message = text => { $('message').textContent = text; };
  let errorField, progressError = '';
  function showError(text, field) {
    message(text);
    $('errorMessage').textContent = text;
    errorField = field;
    if (!$('errorDialog').open) $('errorDialog').showModal();
  }
  $('errorDialog').addEventListener('close', () => { errorField?.focus(); errorField = null; });
  $('registration').addEventListener('invalid', event => {
    event.preventDefault();
    if (!$('errorDialog').open) {
      const field = event.target;
      const label = field.labels?.[0]?.textContent.trim() || '注册信息';
      showError(`${label}：${field.validationMessage}`, field);
    }
  }, true);
  async function api(action, body) {
    const response = await fetch(`${base}/api/${action}`, {
      method: body === undefined ? 'GET' : 'POST', credentials: 'same-origin', cache: 'no-store',
      headers: body === undefined ? {} : { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf },
      body: body === undefined ? undefined : JSON.stringify(body)
    });
    const result = await response.json();
    if (!response.ok) { const error = new Error(result.error || '请求失败'); error.status = response.status; throw error; }
    return result;
  }
  function showFields() {
    $('fields').replaceChildren();
    for (const field of schema.fields) {
      const label = document.createElement('label');
      label.append(document.createTextNode(field.label + (field.required ? '' : '（选填）')));
      const input = document.createElement(field.type === 'select' ? 'select' : 'input');
      input.dataset.key = field.key;
      input.required = field.required;
      if (field.type === 'select') {
        for (const value of ['', ...field.options]) {
          const option = document.createElement('option'); option.value = value; option.textContent = value || '请选择'; input.append(option);
        }
      } else { input.maxLength = 512; }
      label.append(input); $('fields').append(label);
    }
  }
  function choiceOption(node, value, title, detail, claimed = false) {
    const label = document.createElement('label'); label.className = 'container-option';
    const input = document.createElement('input');
    input.type = 'radio'; input.name = 'container-' + node.node_id; input.dataset.node = node.node_id;
    input.value = value; input.required = true; input.disabled = claimed;
    const content = document.createElement('span'); content.className = 'option-content';
    const heading = document.createElement('span'); heading.className = 'option-title'; heading.textContent = title;
    const description = document.createElement('span'); description.className = 'option-detail'; description.textContent = detail;
    content.append(heading, description); label.append(input, content);
    if (claimed) { const badge = document.createElement('span'); badge.className = 'claimed-badge'; badge.textContent = '已领养'; label.append(badge); }
    return label;
  }
  function updateChoiceSummary() {
    const selected = $('nodeChoices').querySelectorAll('input:checked').length;
    $('choiceSummary').textContent = nodeChoices?.length ? `已选择 ${selected} / ${nodeChoices.length} 个节点` : '';
    for (const card of $('nodeChoices').querySelectorAll('.choice-node')) {
      const input = card.querySelector('input:checked');
      card.querySelector('.choice-state').textContent = input ? input.value === 'skip' ? '暂不创建' : input.value === 'create' ? '将新建' : '将领养' : '待选择';
      card.classList.toggle('has-choice', !!input);
    }
  }
  $('nodeChoices').addEventListener('change', updateChoiceSummary);
  async function loadNodes() {
    const request = ++optionsRequest;
    optionsLoading = true; $('submit').disabled = true; $('reloadNodes').disabled = true;
    const previous = new Map(Array.from($('nodeChoices').querySelectorAll('input:checked')).map(el => [el.dataset.node, el.value]));
    try {
      const value = await api('options', {username:$('registration').elements.username.value});
      if (request !== optionsRequest) return;
      nodeChoices = value.nodes;
      $('nodeChoices').replaceChildren();
      for (const [index, node] of nodeChoices.entries()) {
        const card = document.createElement('fieldset'); card.className = 'choice-node';
        const legend = document.createElement('legend'); legend.textContent = node.node_name;
        const heading = document.createElement('div'); heading.className = 'choice-node-heading';
        const number = document.createElement('span'); number.className = 'choice-index'; number.textContent = `NODE / ${String(index + 1).padStart(2, '0')}`;
        const status = document.createElement('span'); status.className = 'choice-state';
        heading.append(number, status); card.append(legend, heading);
        card.append(choiceOption(node, 'skip', '暂不创建', '完成注册后，可随时在此授权节点申请容器'));
        card.append(choiceOption(node, 'create', '新建一个', '使用默认环境，创建专属容器'));
        const caption = document.createElement('p'); caption.className = 'candidate-heading';
        caption.textContent = `领养已有容器 · ${node.containers.filter(c => !c.claimed).length} 个可选`; card.append(caption);
        const list = document.createElement('div'); list.className = 'candidate-list';
        for (const c of [...node.containers].sort((a, b) => Number(a.claimed) - Number(b.claimed))) list.append(choiceOption(node, c.id, c.name, `${c.id.slice(0,12)}${(c.claimed_by||c.owner)?' · '+(c.claimed_by||c.owner):''}`, c.claimed));
        if (!node.containers.length) { const empty = document.createElement('p'); empty.className = 'choice-empty'; empty.textContent = node.error ? '暂时无法读取已有容器' : '暂无已接管容器，可新建或暂不创建'; list.append(empty); }
        card.append(list);
        const old = previous.get(node.node_id);
        for (const input of card.querySelectorAll('input')) input.checked = input.value === old && !input.disabled;
        if (node.error) {const hint=document.createElement('p'); hint.className='choice-error'; hint.textContent='暂不能查询已有容器：'+node.error+'。可选择新建并在节点恢复后重试。'; card.append(hint);}
        $('nodeChoices').append(card);
      }
      if (!nodeChoices.length) $('nodeChoices').textContent='此邀请暂未授权可用的计算节点，可以直接完成注册。';
      updateChoiceSummary();
    } catch (error) { if(request===optionsRequest){nodeChoices=null; showError(error.message);} }
    finally {if(request===optionsRequest){optionsLoading=false; $('submit').disabled=nodeChoices===null; $('reloadNodes').disabled=false;}}
  }
  $('reloadNodes').onclick = loadNodes;
  $('registration').elements.username.addEventListener('change',loadNodes);
  const labels = { pending:'等待分配', running:'正在分配', ready:'已就绪', invited:'链接已生成', accepted:'已接受', creating:'正在生成链接', unknown:'需管理员核对', failed:'分配失败', unallocated:'尚未分配', deleting:'正在回收', deleted:'已回收' };
  function renderProgress(access, nodes) {
    const rows = [ {name:'注册信息', state:'ready'},
      {name:'Tailscale 网络分享', state:access.invite_state, error:access.error},
      {name:'SSH 公钥与跳板访问', state:access.key_state, error:access.error},
      ...nodes.filter(node => node.state !== 'unallocated').map(node => ({name:`${node.node_name} · 容器`, state:node.state, error:node.error})) ];
    $('steps').replaceChildren();
    let done = 0;
    const problems = [];
    for (const row of rows) {
      const ready = ['ready','invited','accepted'].includes(row.state);
      const problem = !ready && (!!row.error || ['failed','unknown'].includes(row.state));
      if (ready) done++;
      if (problem) problems.push(`${row.name}：${row.error || labels[row.state]}`);
      const li = document.createElement('li'); li.className = ready ? 'ready' : problem ? 'failed' : 'pending';
      const title = document.createElement('strong'); title.textContent = row.name;
      const state = document.createElement('span'); state.textContent = labels[row.state] || '等待分配';
      li.append(title, state);
      if (problem && row.error) { const detail = document.createElement('p'); detail.textContent = row.error; li.append(detail); }
      $('steps').append(li);
    }
    const failed = problems.length > 0;
    const percent = Math.round(done / rows.length * 100);
    $('bar').value = percent; $('percent').textContent = `${percent}%`;
    $('summary').textContent = `${done} / ${rows.length} 项已完成`;
    $('progressTitle').textContent = percent === 100 ? '你的工作空间已就绪' : failed ? '部分资源需要处理' : '正在准备你的工作空间';
    $('retry').hidden = !failed;
    message(failed ? '已分配的资源会保留。分享结果未知时请管理员核对，其余失败项可重试。' : percent === 100 ? '注册与资源分配已完成。' : '注册已完成，资源分配进度会自动更新。');
    const detail = problems.join('\n');
    if (detail && detail !== progressError) showError(`${detail}\n\n注册信息和已完成的资源会保留，请处理后重试未完成项。`);
    progressError = detail;
  }
  function webLink(value) {
    try {
      const url = new URL(value);
      if (['http:', 'https:'].includes(url.protocol) && !url.username && !url.password) return url;
    } catch (_) { /* The address hasn't been assigned yet. */ }
  }
  function render(value) {
    const access = value.access || {};
    renderProgress(access, value.nodes || []);
    const invited = ['invited', 'accepted'].includes(access.invite_state);
    const link = webLink(access.invite_url);
    $('share').hidden = !(invited && link?.origin === 'https://login.tailscale.com');
    if (!$('share').hidden) {
      $('shareLink').href = link.href;
      $('shareState').textContent = access.invite_state === 'accepted' ? '已接受邀请。请检查本机客户端是否已连接。' : '打开链接接受邀请。已接受可跳到下一步。';
    } else {
      $('shareLink').removeAttribute('href');
      $('shareState').textContent = '';
    }
    const statusURL = webLink(value.control?.status_url);
    const guideReady = access.key_state === 'ready' && invited && !!statusURL;
    $('controlGuide').hidden = !guideReady;
    $('proxyFix').hidden = !guideReady;
    $('pageTitle').textContent = '注册已提交，继续连接总控';
    $('pageIntro').textContent = '用接受邀请的账号连接本机 Tailscale，再登录总控。';
    $('journeyRegister').removeAttribute('aria-current');
    $('journeyNetwork').setAttribute('aria-current', 'step');
    $('registrationFooter').textContent = guideReady ? '登录总控后可关闭本页，在状态页查看分配进度。' : '资源分配中。刷新可恢复进度，无需重新注册。';
    if (guideReady) {
      $('controlStatusLink').href = statusURL.href;
      $('controlAddress').textContent = statusURL.href;
      const bypassHost = statusURL.hostname.replace(/^\[|\]$/g, '');
      if ($('proxyBypassHost').textContent !== bypassHost) $('proxyCopyStatus').textContent = '';
      $('proxyBypassHost').textContent = bypassHost;
    } else {
      $('controlStatusLink').removeAttribute('href');
      $('controlAddress').textContent = '';
      $('proxyBypassHost').textContent = '';
      $('proxyCopyStatus').textContent = '';
    }
  }
  function watch() {
    $('registration').hidden = true; $('resume').hidden = true; $('progress').hidden = false;
    if (stream) stream.close();
    stream = new EventSource(`${base}/api/events`);
    stream.addEventListener('progress', event => { render(JSON.parse(event.data)); });
    stream.addEventListener('problem', event => { showError(JSON.parse(event.data).error); });
    stream.onerror = () => message('正在重连。注册仍在处理中。');
  }
  async function register(body) {
    $('submit').disabled = true; $('resume').hidden = true;
    message('正在提交注册…');
    try { await api('register', body); $('registration').elements.password.value = ''; $('registration').elements.password_confirm.value = ''; watch(); }
    catch (error) {
      showError(error.status === 409 ? `${error.message}。若注册字段已更新，请刷新页面。` : error.message);
      if (error.status >= 400 && error.status < 500) {
        $('registration').hidden = false;
      } else { $('registration').hidden = true; $('resume').hidden = false; }
    } finally { $('submit').disabled = optionsLoading || nodeChoices === null; }
  }
  $('registration').addEventListener('submit', event => {
    event.preventDefault();
    const form = $('registration');
    if (form.elements.password.value !== form.elements.password_confirm.value) { showError('两次输入的密码不一致。', form.elements.password_confirm); return; }
    if (optionsLoading || nodeChoices === null) { showError('请先载入节点与容器列表。'); return; }
    const containers = Array.from($('nodeChoices').querySelectorAll('input:checked')).map(input => ({node_id:input.dataset.node,mode:['create','skip'].includes(input.value)?input.value:'adopt',container_id:['create','skip'].includes(input.value)?'':input.value}));
    if (containers.length !== nodeChoices.length) {showError('请为每个授权节点选择领养、新建或暂不创建。');return;}
    const profile = Object.create(null);
    for (const input of $('fields').querySelectorAll('[data-key]')) profile[input.dataset.key] = input.value;
    register({password:$('registration').elements.password.value, username:$('registration').elements.username.value, ssh_public_key:$('registration').elements.ssh_public_key.value, schema_revision:schema.revision, profile, containers});
  });
  $('resume').onclick = () => register({});
  $('retry').onclick = async () => {
    $('retry').disabled = true;
    try { await api('retry', {}); message('已请求重试，正在等待分配结果。'); } catch (error) { showError(error.message); }
    finally { $('retry').disabled = false; }
  };
  $('copy').onclick = async () => {
    try { await AlphaClipboard.writeText($('shareLink').href); message('分享链接已复制。'); }
    catch (_) { showError('浏览器未允许复制，请长按或右键上方分享链接复制。'); }
  };
  $('copyControl').onclick = async () => {
    try { await AlphaClipboard.writeText($('controlStatusLink').href); message('总控地址已复制。登录成功后请收藏此地址，以后无需再打开注册页。'); }
    catch (_) { showError('浏览器未允许复制，请手动复制下方显示的总控地址。'); }
  };
  $('copyProxyBypass').onclick = async () => {
    try {
      await AlphaClipboard.writeText($('proxyBypassHost').textContent);
      $('proxyCopyStatus').textContent = '绕过地址已复制。粘贴到 Clash Verge，点击「新建」后再「保存」。';
    } catch (_) {
      $('proxyCopyStatus').textContent = '浏览器未允许复制，请选中上方地址手动复制。';
    }
  };
  addEventListener('pagehide', () => stream?.close());
  async function load() {
    try {
      const value = await api('session'); csrf = value.csrf; schema = value.schema;
      showFields();
      if (value.registered) watch();
      else if (value.submitted) await register({});
      else { $('registration').hidden = false; message('邀请码已验证，请填写注册信息并选择各节点的容器。'); await loadNodes(); }
    } catch (error) { showError(`${error.message}，请刷新页面重试。`); }
  }
  load();
})();
