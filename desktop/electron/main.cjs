const { app, BrowserWindow, Tray, Menu, ipcMain, dialog, nativeImage, shell } = require('electron');
const path = require('node:path');
const fs = require('node:fs');
const zlib = require('node:zlib');
const { spawn } = require('node:child_process');

let mainWindow = null;
let tray = null;
let coreProcess = null;
let isQuitting = false;
let shutdownDone = false;
let connInfo = null; // { baseUrl, token, isAdmin, port }
let trayPollTimer = null;

function getDataDir() {
  if (process.env.GEMINI_COCKPIT_DATA_DIR) return process.env.GEMINI_COCKPIT_DATA_DIR;
  const local = process.env.LOCALAPPDATA || path.join(app.getPath('home'), 'AppData', 'Local');
  return path.join(local, 'GeminiCockpit');
}

function getRuntimePath() {
  return path.join(getDataDir(), 'runtime.json');
}

function getCoreExePath() {
  const candidates = [
    path.join(process.resourcesPath || '', 'core', 'gemini-cockpit-core.exe'),
    path.join(__dirname, '..', '..', 'bin', 'gemini-cockpit-core.exe'),
    path.join(process.cwd(), 'bin', 'gemini-cockpit-core.exe'),
  ];
  for (const c of candidates) {
    if (c && fs.existsSync(c)) return path.resolve(c);
  }
  return path.resolve(__dirname, '..', '..', 'bin', 'gemini-cockpit-core.exe');
}

function readRuntime() {
  try {
    const raw = fs.readFileSync(getRuntimePath(), 'utf8');
    const rt = JSON.parse(raw);
    if (rt && rt.api_port && rt.token) {
      return {
        pid: rt.pid || 0,
        port: rt.api_port,
        baseUrl: `http://127.0.0.1:${rt.api_port}`,
        token: rt.token,
        isAdmin: !!rt.is_admin,
      };
    }
  } catch {}
  return null;
}

async function pingHealth(baseUrl) {
  try {
    const ctrl = new AbortController();
    const t = setTimeout(() => ctrl.abort(), 1000);
    const res = await fetch(`${baseUrl}/api/health`, { signal: ctrl.signal });
    clearTimeout(t);
    return res.ok;
  } catch {
    return false;
  }
}

async function waitForCore(timeoutMs = 15000, requireAdmin = false) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const rt = readRuntime();
    if (rt && (!requireAdmin || rt.isAdmin)) {
      if (await pingHealth(rt.baseUrl)) {
        connInfo = rt;
        return rt;
      }
    }
    await new Promise((r) => setTimeout(r, 250));
  }
  return null;
}

function shouldAutoElevate() {
  try {
    const raw = fs.readFileSync(path.join(getDataDir(), 'config.json'), 'utf8');
    const cfg = JSON.parse(raw);
    if (typeof cfg.proxy_auto_start === 'boolean') return cfg.proxy_auto_start;
  } catch {}
  return true; // Default: launch core elevated so WinDivert proxy works immediately
}

async function ensureCoreRunning() {
  const existing = readRuntime();
  if (existing && (await pingHealth(existing.baseUrl))) {
    if (!existing.isAdmin && shouldAutoElevate()) {
      try {
        return await startElevatedCoreWithProxy();
      } catch {
        connInfo = existing;
        return existing;
      }
    }
    connInfo = existing;
    return existing;
  }
  const exe = getCoreExePath();
  if (!fs.existsSync(exe)) {
    throw new Error(`未找到核心引擎: ${exe}\n请先运行构建脚本编译 Go 核心。`);
  }
  if (shouldAutoElevate()) {
    try {
      return await startElevatedCoreWithProxy();
    } catch {
      // User canceled UAC or elevation failed — fall back to non-admin core so UI still opens
    }
  }
  coreProcess = spawn(exe, [], {
    cwd: path.dirname(exe),
    windowsHide: true,
    stdio: 'ignore',
  });
  coreProcess.on('exit', () => {
    coreProcess = null;
  });
  const ready = await waitForCore(12000, false);
  if (!ready) {
    throw new Error('启动 gemini-cockpit-core 超时');
  }
  return ready;
}

async function shutdownCurrentCore() {
  const rt = readRuntime() || connInfo;
  if (rt) {
    try {
      await fetch(`${rt.baseUrl}/api/shutdown`, {
        method: 'POST',
        headers: { Authorization: `Bearer ${rt.token}` },
      });
    } catch {}
    const deadline = Date.now() + 4000;
    while (Date.now() < deadline) {
      if (!(await pingHealth(rt.baseUrl))) break;
      await new Promise((r) => setTimeout(r, 150));
    }
  }
  if (coreProcess) {
    try {
      coreProcess.kill();
    } catch {}
    coreProcess = null;
  }
}

async function startElevatedCoreWithProxy() {
  const exe = getCoreExePath();
  if (!fs.existsSync(exe)) {
    throw new Error(`未找到核心引擎: ${exe}`);
  }
  await shutdownCurrentCore();
  // Remove stale runtime.json so waitForCore strictly detects the newly elevated instance
  try {
    fs.unlinkSync(getRuntimePath());
  } catch {}
  const psCmd = `Start-Process -FilePath '${exe.replace(/'/g, "''")}' -ArgumentList '--auto-proxy' -WorkingDirectory '${path.dirname(exe).replace(/'/g, "''")}' -Verb RunAs -WindowStyle Hidden`;
  await new Promise((resolve, reject) => {
    const child = spawn('powershell.exe', ['-NoProfile', '-NonInteractive', '-Command', psCmd], {
      windowsHide: true,
      stdio: 'ignore',
    });
    child.on('exit', (code) => (code === 0 ? resolve() : reject(new Error('UAC 授权被取消或启动失败'))));
    child.on('error', reject);
  });
  const elevated = await waitForCore(15000, true);
  if (!elevated) {
    // Fallback to normal core so UI stays usable
    await ensureCoreRunning();
    throw new Error('未检测到提权核心上线（可能取消了 UAC）');
  }
  if (mainWindow && !mainWindow.isDestroyed()) {
    mainWindow.webContents.send('core:updated', elevated);
  }
  await refreshTrayMenu();
  return elevated;
}

async function apiCall(apiPath, opts = {}) {
  const rt = connInfo || readRuntime();
  if (!rt) throw new Error('核心未连接');
  const res = await fetch(`${rt.baseUrl}${apiPath}`, {
    ...opts,
    headers: {
      Authorization: `Bearer ${rt.token}`,
      'Content-Type': 'application/json',
      ...(opts.headers || {}),
    },
  });
  const text = await res.text();
  let json = null;
  try {
    json = JSON.parse(text);
  } catch {}
  if (!res.ok) {
    throw new Error((json && json.error) || `HTTP ${res.status}`);
  }
  return json;
}

function createTrayIcon() {
  // Minimal pure-JS 32x32 RGBA PNG (obsidian badge with glowing Gemini diamond)
  const w = 32;
  const h = 32;
  const raw = Buffer.alloc((w * 4 + 1) * h);
  for (let y = 0; y < h; y++) {
    const rowOff = y * (w * 4 + 1);
    raw[rowOff] = 0; // filter none
    for (let x = 0; x < w; x++) {
      const px = rowOff + 1 + x * 4;
      const cx = x - 15.5;
      const cy = y - 15.5;
      const dist = Math.hypot(cx, cy);
      // Rounded obsidian circle background
      if (dist <= 14.5) {
        // 4-point star diamond shape
        const nx = Math.abs(cx) / 10.5;
        const ny = Math.abs(cy) / 10.5;
        const star = Math.pow(nx, 0.62) + Math.pow(ny, 0.62);
        if (star <= 0.92) {
          // Gradient indigo -> cyan
          const t = Math.min(1, Math.max(0, (x + y) / 62));
          raw[px] = Math.round(99 * (1 - t) + 56 * t);
          raw[px + 1] = Math.round(102 * (1 - t) + 189 * t);
          raw[px + 2] = Math.round(241 * (1 - t) + 248 * t);
          raw[px + 3] = 255;
        } else {
          raw[px] = 15;
          raw[px + 1] = 23;
          raw[px + 2] = 42;
          raw[px + 3] = 255;
        }
      } else {
        raw[px + 3] = 0;
      }
    }
  }
  function crc32(buf) {
    let c = 0xffffffff;
    for (const b of buf) {
      c ^= b;
      for (let i = 0; i < 8; i++) c = (c >>> 1) ^ (0xedb88320 & -(c & 1));
    }
    return (c ^ 0xffffffff) >>> 0;
  }
  function chunk(type, data) {
    const len = Buffer.alloc(4);
    len.writeUInt32BE(data.length, 0);
    const t = Buffer.from(type, 'ascii');
    const crcBuf = Buffer.alloc(4);
    crcBuf.writeUInt32BE(crc32(Buffer.concat([t, data])), 0);
    return Buffer.concat([len, t, data, crcBuf]);
  }
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(w, 0);
  ihdr.writeUInt32BE(h, 4);
  ihdr[8] = 8; // bit depth
  ihdr[9] = 6; // RGBA
  const png = Buffer.concat([
    Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]),
    chunk('IHDR', ihdr),
    chunk('IDAT', zlib.deflateSync(raw)),
    chunk('IEND', Buffer.alloc(0)),
  ]);
  return nativeImage.createFromBuffer(png);
}

async function refreshTrayMenu() {
  if (!tray) return;
  let statusText = '状态: 连接中...';
  let proxyRunning = false;
  let isAdmin = false;
  let accounts = [];
  let activeLabel = '未绑定';
  try {
    const [st, accRes] = await Promise.all([apiCall('/api/status'), apiCall('/api/accounts')]);
    proxyRunning = !!(st.proxy && st.proxy.running);
    isAdmin = !!(st.proxy && st.proxy.is_admin);
    accounts = accRes.accounts || [];
    const active = accounts.find((a) => a.is_active);
    if (active) activeLabel = active.label;
    const gemCount = (st.gemini_processes || []).length;
    statusText = `账号: ${activeLabel} | 代理: ${proxyRunning ? '已接管' : '未开启'} | 客户端: ${gemCount > 0 ? '运行中' : '未运行'}`;
  } catch {
    statusText = '状态: 核心离线';
  }
  tray.setToolTip(`Gemini Cockpit — ${statusText}`);
  const switchItems = accounts.map((a) => ({
    label: `${a.is_active ? '● ' : '   '}${a.label}${a.gaia_id ? ` (${a.gaia_id.slice(-4)})` : ''}`,
    enabled: !a.is_active,
    click: async () => {
      try {
        await apiCall(`/api/accounts/${encodeURIComponent(a.id)}/switch`, {
          method: 'POST',
          body: JSON.stringify({ restart: true }),
        });
        await refreshTrayMenu();
      } catch (e) {
        dialog.showErrorBox('切换账号失败', String(e.message || e));
      }
    },
  }));
  const menu = Menu.buildFromTemplate([
    { label: statusText, enabled: false },
    { type: 'separator' },
    {
      label: '快速切换账号',
      submenu: switchItems.length > 0 ? switchItems : [{ label: '暂无账号槽位', enabled: false }],
    },
    {
      label: proxyRunning ? '关闭单进程透明代理' : isAdmin ? '开启单进程透明代理' : 'UAC 提权开启透明代理',
      click: async () => {
        try {
          if (proxyRunning) {
            await apiCall('/api/proxy/stop', { method: 'POST' });
          } else if (isAdmin) {
            await apiCall('/api/proxy/start', { method: 'POST' });
          } else {
            await startElevatedCoreWithProxy();
          }
          await refreshTrayMenu();
        } catch (e) {
          dialog.showErrorBox('代理操作失败', String(e.message || e));
        }
      },
    },
    { type: 'separator' },
    { label: '启动 / 唤醒 Gemini', click: () => apiCall('/api/gemini/start', { method: 'POST' }).catch(() => {}) },
    { label: '重启 Gemini', click: () => apiCall('/api/gemini/restart', { method: 'POST' }).catch(() => {}) },
    { label: '关闭 Gemini', click: () => apiCall('/api/gemini/stop', { method: 'POST' }).catch(() => {}) },
    { type: 'separator' },
    {
      label: '打开 Cockpit 控制台',
      click: () => showWindow(),
    },
    {
      label: '退出 Cockpit',
      click: () => {
        isQuitting = true;
        app.quit();
      },
    },
  ]);
  tray.setContextMenu(menu);
}

function showWindow() {
  if (!mainWindow || mainWindow.isDestroyed()) {
    createWindow();
    return;
  }
  if (mainWindow.isMinimized()) mainWindow.restore();
  mainWindow.show();
  mainWindow.focus();
}

function createWindow() {
  mainWindow = new BrowserWindow({
    width: 1120,
    height: 760,
    minWidth: 900,
    minHeight: 620,
    backgroundColor: '#0b0e14',
    autoHideMenuBar: true,
    icon: createTrayIcon(),
    title: 'Gemini Cockpit',
    webPreferences: {
      preload: path.join(__dirname, 'preload.cjs'),
      contextIsolation: true,
      nodeIntegration: false,
    },
  });

  const devUrl = process.env.VITE_DEV_SERVER_URL;
  if (devUrl) {
    mainWindow.loadURL(devUrl);
  } else {
    mainWindow.loadFile(path.join(__dirname, '..', 'dist', 'index.html'));
  }

  mainWindow.on('close', (e) => {
    if (!isQuitting) {
      e.preventDefault();
      mainWindow.hide();
    }
  });
}

function registerIPC() {
  ipcMain.handle('core:connection-info', async () => {
    if (!connInfo) connInfo = await ensureCoreRunning();
    return connInfo;
  });
  ipcMain.handle('core:elevate-proxy', async () => {
    return await startElevatedCoreWithProxy();
  });
  ipcMain.handle('core:restart', async () => {
    await shutdownCurrentCore();
    const info = await ensureCoreRunning();
    if (mainWindow && !mainWindow.isDestroyed()) {
      mainWindow.webContents.send('core:updated', info);
    }
    return info;
  });
  ipcMain.handle('core:exe-path', () => getCoreExePath());
  ipcMain.handle('shell:open-external', async (_evt, url) => {
    if (typeof url === 'string' && (url.startsWith('http://') || url.startsWith('https://'))) {
      await shell.openExternal(url);
    }
  });
  ipcMain.handle('dialog:pick-exe', async () => {
    const res = await dialog.showOpenDialog(mainWindow, {
      title: '选择 Gemini.exe',
      filters: [{ name: 'Executable', extensions: ['exe'] }],
      properties: ['openFile'],
    });
    return res.canceled ? null : res.filePaths[0];
  });
  ipcMain.handle('dialog:pick-save-zip', async (_evt, defaultName) => {
    const res = await dialog.showSaveDialog(mainWindow, {
      title: '导出账号快照包',
      defaultPath: defaultName || 'gemini-account-backup.zip',
      filters: [{ name: 'Zip Archive', extensions: ['zip'] }],
    });
    return res.canceled ? null : res.filePath;
  });
  ipcMain.handle('dialog:pick-open-zip', async () => {
    const res = await dialog.showOpenDialog(mainWindow, {
      title: '导入账号快照包',
      filters: [{ name: 'Zip Archive', extensions: ['zip'] }],
      properties: ['openFile'],
    });
    return res.canceled ? null : res.filePaths[0];
  });
}

const gotLock = app.requestSingleInstanceLock();
if (!gotLock) {
  app.quit();
} else {
  app.on('second-instance', () => showWindow());
  app.whenReady().then(async () => {
    registerIPC();
    try {
      await ensureCoreRunning();
    } catch (e) {
      dialog.showErrorBox('Gemini Cockpit 启动失败', String(e.message || e));
    }
    tray = new Tray(createTrayIcon());
    tray.on('double-click', () => showWindow());
    tray.on('click', () => showWindow());
    await refreshTrayMenu();
    trayPollTimer = setInterval(() => refreshTrayMenu().catch(() => {}), 5000);
    createWindow();
  });

  app.on('before-quit', (e) => {
    isQuitting = true;
    if (trayPollTimer) clearInterval(trayPollTimer);
    if (!shutdownDone) {
      e.preventDefault();
      shutdownDone = true;
      shutdownCurrentCore().finally(() => app.exit(0));
    }
  });
}
