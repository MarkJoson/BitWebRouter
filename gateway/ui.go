package main

const shellHead = `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<link rel="stylesheet" href="/ui.css"><script defer src="/ui.js"></script>`

const portalPage = shellHead + `<title>校园网</title></head><body><main>
<header><span>校园网</span><h1>当前设备</h1></header>
<p id="status" role="status">正在识别设备…</p>
<div id="actions" class="actions"><a id="official" hidden rel="noreferrer">打开校园网登录页</a>
<button id="connect" hidden>连接校园网</button><button id="check" hidden>检查认证状态</button>
<button id="disconnect" hidden class="secondary">断开</button><button id="leave" hidden class="secondary">退出共享</button></div>
<section id="members" hidden><h2>纳管设备</h2><ul id="list"></ul>
<form id="claim"><label for="target">设备 IP 或 MAC</label><input id="target" required maxlength="45" spellcheck="false" autocomplete="off" placeholder="192.168.30.21"><button>纳管</button></form></section>
<section id="proxy" hidden><h2>我的 WAN · 代理与分流</h2>
<p id="proxy-state" role="status"></p>
<form id="proxy-form"><label for="profile">HTTPS 订阅地址或 Clash YAML</label>
<textarea id="profile" rows="4" maxlength="1048576" required autocomplete="off" spellcheck="false"></textarea>
<input id="profile-file" type="file" accept=".yaml,.yml,.json,text/yaml" aria-label="选择本地配置文件">
<button>保存配置</button></form>
<div class="actions"><button id="proxy-on" hidden>启用分流</button><button id="proxy-off" hidden class="secondary">关闭分流并直连</button><button id="proxy-forget" hidden class="secondary">删除已保存配置</button><a id="dashboard" href="/dashboard/" hidden>打开代理面板</a></div></section>
<section id="requests" hidden><h2>纳管请求</h2><ul id="incoming"></ul></section>
<p id="message" role="status"></p></main></body></html>`

const portalCSS = `
:root{color-scheme:light;--ink:#102b2a;--accent:#036651;--line:#c4d8cf;--bg:#edf6ee;font:16px system-ui,sans-serif}
body{margin:0;background:var(--bg);color:var(--ink);padding:clamp(14px,5vw,52px)}
main{margin:auto;max-width:620px;background:white;border:1px solid var(--line);border-radius:20px;padding:clamp(19px,5vw,42px)}
header span{color:var(--accent);font-weight:650}
h1{margin:.3em 0 .5em;font-size:clamp(28px,6vw,46px);line-height:1.1}
h2{font-size:20px;margin:0 0 13px}
section{border-top:1px solid var(--line);padding:22px 0 0;margin:24px 0}
button,a#official{display:inline-flex;align-items:center;padding:.69em 1em;border:1px solid var(--accent);border-radius:8px;background:var(--accent);color:#fff;font-weight:600;text-decoration:none;cursor:pointer}
button.secondary{background:white;color:var(--ink);border-color:var(--line)}
[hidden]{display:none!important}.actions,form{display:flex;align-items:center;flex-wrap:wrap;gap:9px}label{width:100%;font-weight:600}
textarea{box-sizing:border-box;width:100%;font:inherit;padding:8px}#proxy .actions{margin-top:12px}input{min-width:0;flex:1;border-radius:8px;border:1px solid #829b94;padding:10px;font:inherit}
ul{padding:0;list-style:none}li{display:flex;align-items:center;gap:.5em;flex-wrap:wrap;margin:9px 0}li span{flex:1}
#message{color:#83341c}#status{min-height:1.5em}button:disabled{opacity:.6}
`

const portalJS = `
const by = id => document.getElementById(id);
const prefix = '/api/v1/';
let csrf = '', current = {}, busy = false, pending = false, auto = true;
const labels = {DISCONNECTED:'当前设备尚未连接校园网', ALLOCATING:'正在准备校园网出口…',
  CHECKING:'正在验证出口…', AUTH_REQUIRED:'请在校园网官方页面登录', ACTIVE:'校园网已连接',
  DEGRADED:'暂时无法验证校园网出口', ERROR:'校园网出口准备失败，正在清理', CLAIM_REQUIRED:'设备地址已变化，需要重新纳管',
  RELEASING:'正在回收出口'};
const errors = {DEVICE_NOT_VERIFIED:'正在等待网关确认本机的接入信息。', DEVICE_NOT_AVAILABLE:'未找到该设备的有效接入记录。',
  DEVICE_ALREADY_BOUND:'目标设备需要先退出当前共享。', TARGET_HAS_MEMBERS:'目标设备需要先解除已有成员。',
  RATE_LIMITED:'操作过于频繁，请稍后再试。', SERVICE_UNAVAILABLE:'网关暂时不可用。',
  WAN_CAPACITY_EXCEEDED:'校园网出口容量已满。', WAN_PENDING_CAPACITY_EXCEEDED:'正在认证的设备较多，请稍候。',
  ACCESS_DENIED:'访问被拒绝。', CLAIM_NOT_FOUND:'请求已过期或目标地址已变化。',
  MAINTENANCE_DEVICE:'该设备属于维护组，请联系管理员调整。', WAN_NOT_READY:'请先连接本机校园网。', INVALID_FAS_CONTEXT:'认证入口已过期，请手动打开本地 Portal。'};
function show(id, visible) { const el = by(id); if (el) el.hidden = !visible; }
async function api(path, method='GET', value='', extra={}) {
  const headers = {'Content-Type':'application/json','X-CSRF-Token':csrf};
  const result = await fetch(prefix + path, {method,headers,body:method==='GET'?undefined:JSON.stringify({value,...extra})});
  const body = await result.json();
  if(body.csrf) csrf = body.csrf;
  if(body.error) throw Object.assign(new Error(body.detail || errors[body.error] || body.error),{code:body.error});
  return body;
}
function button(text, action) {
  const btn = document.createElement('button'); btn.type='button'; btn.className='secondary'; btn.textContent=text;
  btn.onclick=action; return btn;
}
function row(list, label, buttons) {
  const li = document.createElement('li'), span=document.createElement('span');
  span.textContent=label; li.append(span,...buttons); list.append(li);
}
async function change(path, value='', method='POST') {
  if (busy) return;
  busy=true; by('message').textContent='';
  try { await api(path,method,value); await refresh(); }
  catch(e) { by('message').textContent=e.message; }
  finally { busy=false; }
}
function render(body) {
  current=body.data||{};
  const list=by('list'), incoming=by('incoming');
  list.replaceChildren(); incoming.replaceChildren();
  by('status').textContent=(labels[current.status]||current.status)+(current.maintenance?' · 使用维护出口':current.login_pending?' · 组内另一台设备正在认证':current.shared?' · 使用共享出口':'');
  const hasWAN=['ALLOCATING','CHECKING','ACTIVE','AUTH_REQUIRED','DEGRADED'].includes(current.status);
  show('connect',!current.maintenance&&!current.login_pending&&!current.portal&&['DISCONNECTED','CLAIM_REQUIRED','AUTH_REQUIRED','DEGRADED','CHECKING','ALLOCATING'].includes(current.status)&&!current.attempt);
  show('disconnect',!current.shared&&hasWAN);
  show('leave',current.shared&&!current.maintenance);
  show('check',!!current.attempt&&['AUTH_REQUIRED','DEGRADED','CHECKING'].includes(current.status));
  show('members',!current.shared&&(hasWAN||!!current.members?.length));
  const ps=current.proxy;
  show('proxy',!!ps && !current.shared);
  const proxyLabels={off:'当前直连',saved:'配置已保存，当前直连',starting:'正在启动分流',waiting:'分流已启用，等待认证或重试',running:'分流已运行，同组设备共享当前规则'};
  by('proxy-state').textContent=proxyLabels[ps]||'';
  show('proxy-on',ps==='saved'); show('proxy-forget',ps==='saved');
  show('proxy-off',['running','starting','waiting'].includes(ps));
  show('dashboard',ps==='running');
  show('official',!!current.portal);
  if(current.portal){
    by('official').href=current.portal;
    const marker='opened-'+current.attempt;
    if(auto&&current.attempt&&!sessionStorage.getItem(marker)&&!current.incoming?.length) {
      sessionStorage.setItem(marker,'1'); location.assign(current.portal);
    }
  }
  for(const m of current.members||[]) row(list,m.ip+' · '+m.mac+(!m.valid?' · 需要重新纳管':''),[button('解除',()=>change('device/members',m.mac,'DELETE'))]);
  for(const c of current.pending||[]) row(list,c.target.ip+' · 等待'+(c.approval==='target'?'目标设备确认':'管理员确认'),[]);
  for(const c of current.incoming||[]) row(incoming,'有设备请求将本机切换到共享出口',[button('确认切换',()=>change('device/claims/accept',c.id)),button('拒绝',()=>change('device/claims/reject',c.id))]);
  show('requests',incoming.children.length>0);
}
async function refresh() {
  if(pending)return;
  pending=true;
  try {
    if(!csrf) {
      const fas=new URLSearchParams(location.search).get('fas')||'';
      render(await api('device/session','POST','',{fas,auto}));
      if(fas) history.replaceState(null,'','/portal');
    } else render(await api('device/status'));
  } catch(e) {
    if(e.code==='SESSION_REQUIRED') csrf='';
    else by('message').textContent=e.message;
  } finally {pending=false;}
}
  by('connect').onclick=()=>{auto=true;change('device/connect');};
  by('disconnect').onclick=()=>{auto=false;change('device/disconnect');};
  by('check').onclick=()=>change('auth-attempts/check', current.attempt);
  by('leave').onclick=()=>change('device/members',current.device.mac,'DELETE');
  by('proxy-form').onsubmit=async e=>{e.preventDefault();if(busy)return;await change('device/proxy/import',by('profile').value);if(!by('message').textContent){by('profile').value='';by('profile-file').value='';}};
  by('profile-file').onchange=async e=>{const f=e.target.files[0];if(!f)return;if(f.size>1048576){by('message').textContent='配置超过 1 MiB';return;}by('profile').value=await f.text();};
  by('proxy-on').onclick=()=>change('device/proxy/enable');
  by('proxy-forget').onclick=()=>change('device/proxy','','DELETE');
  by('proxy-off').onclick=()=>change('device/proxy/disable');
  by('claim').onsubmit=e=>{e.preventDefault();const t=by('target');change('device/claims',t.value);t.value='';};
refresh();
setInterval(()=>{if(!busy)refresh();},2500);
`
