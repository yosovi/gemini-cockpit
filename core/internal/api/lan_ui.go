package api

const lanControlHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>Gemini Cockpit LAN</title>
<style>
  :root { color-scheme: dark; }
  * { box-sizing: border-box; }
  body { margin:0; font-family: system-ui,-apple-system,sans-serif; background:#0d1117; color:#e6edf3; padding:16px; }
  .wrap { max-width:520px; margin:0 auto; display:flex; flex-direction:column; gap:14px; }
  .card { background:#161b22; border:1px solid #30363d; border-radius:12px; padding:14px; }
  h1 { font-size:18px; margin:0 0 6px; }
  h2 { font-size:14px; margin:0 0 10px; color:#8b949e; }
  .row { display:flex; align-items:center; justify-content:space-between; gap:8px; margin:6px 0; }
  .btn { background:#238636; color:#fff; border:none; border-radius:8px; padding:8px 12px; font-weight:600; cursor:pointer; }
  .btn.sec { background:#21262d; border:1px solid #30363d; color:#e6edf3; }
  .btn.warn { background:#9e6a03; }
  input { width:100%; background:#0d1117; border:1px solid #30363d; color:#e6edf3; border-radius:8px; padding:10px; font-size:16px; }
  .pill { font-size:12px; padding:2px 8px; border-radius:999px; background:#1f6feb33; color:#58a6ff; }
  .pill.on { background:#23863633; color:#3fb950; }
  .pill.off { background:#f8514933; color:#ff7b72; }
  .acc { display:flex; align-items:center; justify-content:space-between; padding:10px; border:1px solid #30363d; border-radius:10px; margin-bottom:8px; }
  .dot { width:10px; height:10px; border-radius:50%; display:inline-block; margin-right:8px; }
  .err { color:#ff7b72; font-size:13px; }
</style>
</head>
<body>
<div class="wrap">
  <div class="card">
    <h1>Gemini Cockpit 局域网控台</h1>
    <div id="statusText" style="font-size:13px;color:#8b949e;">请输入访问 PIN</div>
  </div>
  <div id="authCard" class="card">
    <div class="row"><input id="pinInput" type="password" inputmode="numeric" placeholder="输入 Cockpit LAN PIN" /></div>
    <button class="btn" style="width:100%;margin-top:8px" onclick="login()">解锁控制台</button>
    <div id="authErr" class="err" style="margin-top:8px"></div>
  </div>
  <div id="app" style="display:none;flex-direction:column;gap:14px;">
    <div class="card">
      <h2>运行状态</h2>
      <div class="row"><span>Gemini 客户端</span><span id="gemPill" class="pill off">未运行</span></div>
      <div class="row"><span>单进程透明代理</span><span id="pxPill" class="pill off">未开启</span></div>
      <div class="row" style="margin-top:10px;flex-wrap:wrap">
        <button class="btn sec" onclick="ctrl('start')">启动 Gemini</button>
        <button class="btn sec" onclick="ctrl('restart')">重启 Gemini</button>
        <button class="btn warn" onclick="ctrl('stop')">关闭 Gemini</button>
      </div>
      <div class="row" style="margin-top:8px">
        <button class="btn" onclick="proxyToggle('start')">开启代理</button>
        <button class="btn sec" onclick="proxyToggle('stop')">关闭代理</button>
        <button class="btn sec" onclick="loadAll()">刷新</button>
      </div>
    </div>
    <div class="card">
      <h2>账号切换</h2>
      <div id="accList"></div>
    </div>
  </div>
</div>
<script>
let pin = sessionStorage.getItem('cockpit_pin') || '';
function hdrs() { return {'Content-Type':'application/json','X-Cockpit-Pin':pin}; }
async function api(path, opt={}) {
  const res = await fetch(path, {...opt, headers: {...hdrs(), ...(opt.headers||{})}});
  if (res.status === 401) { showAuth('PIN 无效或已更新'); throw new Error('unauthorized'); }
  return res.json();
}
function showAuth(msg) {
  document.getElementById('authCard').style.display='block';
  document.getElementById('app').style.display='none';
  document.getElementById('authErr').textContent=msg||'';
}
async function login() {
  pin = document.getElementById('pinInput').value.trim();
  sessionStorage.setItem('cockpit_pin', pin);
  try { await loadAll(); } catch {}
}
async function loadAll() {
  const st = await api('/api/status');
  const accs = await api('/api/accounts');
  document.getElementById('authCard').style.display='none';
  document.getElementById('app').style.display='flex';
  const running = st.gemini_processes && st.gemini_processes.length > 0;
  const gp = document.getElementById('gemPill');
  gp.textContent = running ? ('运行中 (' + st.gemini_processes.length + ')') : '未运行';
  gp.className = 'pill ' + (running ? 'on' : 'off');
  const pp = document.getElementById('pxPill');
  pp.textContent = st.proxy.running ? ('已接管 -> ' + st.proxy.active_upstream) : '未开启';
  pp.className = 'pill ' + (st.proxy.running ? 'on' : 'off');
  document.getElementById('statusText').textContent = '客户端版本: ' + (st.install.version || '未知');
  const el = document.getElementById('accList');
  el.innerHTML = (accs.accounts||[]).map(a =>
    '<div class="acc"><div><span class="dot" style="background:'+(a.color||'#6366f1')+'"></span><strong>'+esc(a.label)+'</strong>' +
    (a.is_active ? ' <span class="pill on">当前</span>' : '') +
    '<div style="font-size:12px;color:#8b949e">'+(a.gaia_id||a.id)+'</div></div>' +
    (a.is_active ? '' : '<button class="btn" onclick="sw(\''+a.id+'\')">切换</button>') +
    '</div>'
  ).join('') || '<div style="color:#8b949e;font-size:13px">暂无账号槽位</div>';
}
function esc(s){return String(s).replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));}
async function sw(id){ await api('/api/accounts/'+encodeURIComponent(id)+'/switch',{method:'POST',body:JSON.stringify({restart:true})}); await loadAll(); }
async function ctrl(action){ await api('/api/gemini/'+action,{method:'POST'}); await loadAll(); }
async function proxyToggle(action){ const r=await api('/api/proxy/'+action,{method:'POST'}); if(r.error) alert(r.error); await loadAll(); }
if (pin) loadAll().catch(()=>{});
</script>
</body>
</html>`
