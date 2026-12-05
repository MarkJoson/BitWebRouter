const by = id => document.getElementById(id);
const prefix = '/api/v1/';
let csrf = '', current = {}, busy = false, pending = false;
const query = new URLSearchParams(location.search);
let auto = query.has('fas') || query.get('login') === '1';
const labels = {WAITING:'等待自动分配校园网出口…', DISCONNECTED:'当前设备已断开校园网', ALLOCATING:'正在准备校园网出口…',
  CHECKING:'正在验证出口…', AUTH_REQUIRED:'请在校园网官方页面登录', ACTIVE:'校园网已连接',
  DEGRADED:'暂时无法验证校园网出口', ERROR:'校园网出口准备失败，正在清理', CLAIM_REQUIRED:'历史绑定已失效，需要重新纳管', CAPACITY_FULL:'出口容量已满，等待空位',
  RELEASING:'正在回收出口'};
const errors = {WAN_CHANGED:'出口已变化，请刷新后重试。',DEVICE_NOT_VERIFIED:'正在等待网关确认本机的接入信息。', DEVICE_NOT_AVAILABLE:'未找到该设备的有效接入记录。',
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
  try { render(await api(path,method,value)); }
  catch(e) { by('message').textContent=e.message; }
  finally { busy=false; }
}
function render(body) {
  current=body.data||{};
  const list=by('list'), incoming=by('incoming');
  list.replaceChildren(); incoming.replaceChildren();
  by('status').textContent=(labels[current.status]||current.status)+(current.maintenance?' · 使用维护出口':current.shared?' · 使用共享出口':'');
  const hasWAN=['ALLOCATING','CHECKING','ACTIVE','AUTH_REQUIRED','DEGRADED'].includes(current.status);
  show('connect',!current.maintenance&&!current.portal&&['DISCONNECTED','CLAIM_REQUIRED','AUTH_REQUIRED','DEGRADED','CHECKING','ALLOCATING'].includes(current.status)&&!current.attempt);
  show('disconnect',!current.shared&&hasWAN);
  show('leave',current.shared&&!current.maintenance);
  show('check',!!current.attempt&&['AUTH_REQUIRED','DEGRADED','CHECKING'].includes(current.status));
  show('members',!current.shared&&(hasWAN||!!current.members?.length));
  document.body.dataset.state=current.status||'';
  const devices=by('devices');
  devices.replaceChildren();
  const peers=[...(current.devices||[])].sort((a,b)=>Number(b.mac===current.device?.mac)-Number(a.mac===current.device?.mac));
  for(const d of peers){
    const li=document.createElement('li'), ip=document.createElement('span'), tag=document.createElement('span'), mac=document.createElement('small');
    ip.className=d.hostname?'device-name':'device-ip'; ip.textContent=d.hostname || d.ip || '地址未知';
    tag.className='device-tag'; tag.textContent=[d.mac===current.device?.mac?'本机':'', d.online?'在线':'离线'].filter(Boolean).join(' · ');
    mac.className='mono'; mac.textContent='MAC '+d.mac;
    li.append(ip,tag);
    if(d.hostname && d.ip) {
      const address=document.createElement('small'); address.className='mono';
      address.textContent='IP '+d.ip; li.append(address);
    }
    li.append(mac); devices.append(li);
  }
  by('exit-ip').textContent=current.exit_ip||'待分配 IP';
  by('exit-mac').textContent=current.exit_mac?'MAC '+current.exit_mac:'尚未分配出口';
  const links={ACTIVE:['已联网','出口探测通过'],AUTH_REQUIRED:['需要登录','等待校园网认证'],DEGRADED:['上联异常','暂时无法验证联网'],ERROR:['出口异常','网关正在重试'],DISCONNECTED:['已断开','等待重新连接'],CAPACITY_FULL:['等待出口','已达到 WAN 数量上限']};
  const [link,detail]=current.probe_unknown?['检测异常','上次未能确认校园网连通性']:(links[current.status]||['正在检测','等待出口就绪']);
  by('link').textContent=link; by('link-detail').textContent=detail;
  const owner=!current.shared&&!current.maintenance;
  const ps=current.proxy||'off';
  show('proxy',owner);
  by('proxy-state').textContent=({off:'已关闭 · 本组直连校园网',saved:'已关闭 · 配置已保存',starting:'正在启动 Mihomo 内核',waiting:'已开启 · 等待校园网认证',error:'内核启动失败，正在重试',running:'运行中 · 本组流量按 Clash 规则转发'})[ps];
  by('proxy-toggle').setAttribute('aria-checked',String(!!current.proxy_enabled));
  by('proxy-toggle').disabled=!hasWAN;
  by('dashboard').setAttribute('aria-disabled',String(ps!=='running'||!owner));
  show('retain',owner);
  by('retain-toggle').setAttribute('aria-checked',String(!!current.retained));
  by('retain-toggle').disabled=!hasWAN&&!current.retained;
  by('retain-state').textContent=current.retained
    ? (current.retain_until?'当前保留至 '+new Date(current.retain_until*1000).toLocaleString('zh-CN',{year:'numeric',month:'short',day:'numeric',hour:'2-digit',minute:'2-digit'}):'已开启 · 联网验证通过后开始计时')
    : '已关闭 · 全组离线 10 分钟后释放出口';
  show('reset',owner&&!!current.exit_mac&&hasWAN);
  show('official',!!current.portal);
  if(current.portal){
    by('official').href=current.portal;
    const marker='opened-'+current.attempt;
    if(auto&&current.attempt&&!sessionStorage.getItem(marker)&&!current.incoming?.length) {
      sessionStorage.setItem(marker,'1'); location.assign(current.portal);
    }
  }
  for(const m of current.members||[]) {
    const name=peers.find(d=>d.mac===m.mac)?.hostname;
    row(list,[name,m.ip,m.mac,!m.valid?'需要重新纳管':''].filter(Boolean).join(' · '),[button('解除',()=>change('device/members',m.mac,'DELETE'))]);
  }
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
    } else {const result=await api('device/status'); if(!busy)render(result);}
  } catch(e) {
    if(e.code==='SESSION_REQUIRED') csrf='';
    else by('message').textContent=e.message;
  } finally {pending=false;}
}
  by('connect').onclick=()=>{auto=true;change('device/connect');};
  by('disconnect').onclick=()=>{auto=false;change('device/disconnect');};
  by('check').onclick=()=>change('auth-attempts/check', current.attempt);
  by('leave').onclick=()=>change('device/members',current.device.mac,'DELETE');
  by('proxy-toggle').onclick=()=>change(current.proxy_enabled?'device/proxy/disable':'device/proxy/enable');
  by('retain-toggle').onclick=()=>change('device/retention','',current.retained?'DELETE':'POST');
  let resetMAC='';
  by('rotate').onclick=()=>{resetMAC=current.exit_mac;by('confirm-reset').returnValue='cancel';by('confirm-reset').showModal();};
  by('confirm-reset').onclose=()=>{if(by('confirm-reset').returnValue==='rotate')change('device/rotate',resetMAC);};
  by('dashboard').onclick=e=>{
    if(by('dashboard').getAttribute('aria-disabled')==='true'){
      e.preventDefault();
      by('message').textContent=current.shared?'由本组组主管理 Clash。':current.proxy_enabled?'内核就绪后可以打开面板。':'请先开启 Clash 分流。';
    }
  };
  by('claim').onsubmit=e=>{e.preventDefault();const t=by('target');change('device/claims',t.value);t.value='';};
refresh();
setInterval(()=>{if(!busy)refresh();},2500);
