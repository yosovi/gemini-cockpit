import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Activity,
  Check,
  Copy,
  Download,
  Edit3,
  FolderOpen,
  Globe,
  KeyRound,
  Network,
  Play,
  Plus,
  RefreshCw,
  RotateCw,
  Settings,
  Shield,
  ShieldAlert,
  Sparkles,
  Square,
  Trash2,
  Upload,
  Users,
  Wifi,
} from 'lucide-react';
import type {
  AccountMeta,
  AppConfig,
  ConnectionInfo,
  ConnLog,
  ProxyConfig,
  StatusSnapshot,
  TestResult,
} from './types';

type Tab = 'accounts' | 'proxy' | 'mcp' | 'settings';

const SWATCHES = ['#6366f1', '#10b981', '#0ea5e9', '#f59e0b', '#ec4899', '#8b5cf6'];

function fmtBytes(n: number) {
  if (!n) return '0 B';
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1024 / 1024).toFixed(1)} MB`;
}

function fmtTime(iso?: string) {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' });
}

export default function App() {
  const [tab, setTab] = useState<Tab>('accounts');
  const [conn, setConn] = useState<ConnectionInfo | null>(null);
  const [coreExePath, setCoreExePath] = useState<string>('');
  const [status, setStatus] = useState<StatusSnapshot | null>(null);
  const [accounts, setAccounts] = useState<AccountMeta[]>([]);
  const [cfg, setCfg] = useState<AppConfig | null>(null);
  const [logs, setLogs] = useState<ConnLog[]>([]);
  const [testResults, setTestResults] = useState<TestResult[]>([]);
  const [testing, setTesting] = useState(false);
  const [busy, setBusy] = useState<string>('');
  const [toast, setToast] = useState<{ msg: string; kind: 'ok' | 'error' } | null>(null);

  // Proxy draft form
  const [proxyDraft, setProxyDraft] = useState<ProxyConfig>({
    enabled: true,
    scheme: 'http',
    host: '127.0.0.1',
    port: 7890,
  });

  // Modals
  const [loginModalOpen, setLoginModalOpen] = useState(false);
  const [loginForm, setLoginForm] = useState({
    label: '',
    color: SWATCHES[1],
    note: '',
    useCustomProxy: false,
    proxyScheme: 'http' as 'http' | 'socks5',
    proxyHost: '127.0.0.1',
    proxyPort: 7890,
  });

  const [editTarget, setEditTarget] = useState<AccountMeta | null>(null);
  const [editForm, setEditForm] = useState({
    label: '',
    color: SWATCHES[0],
    note: '',
    useCustomProxy: false,
    proxyScheme: 'http' as 'http' | 'socks5',
    proxyHost: '127.0.0.1',
    proxyPort: 7890,
  });

  const [importLabel, setImportLabel] = useState('主账号');
  const [copiedKey, setCopiedKey] = useState<string>('');
  const esRef = useRef<EventSource | null>(null);

  const showToast = useCallback((msg: string, kind: 'ok' | 'error' = 'ok') => {
    setToast({ msg, kind });
    window.setTimeout(() => {
      setToast((prev) => (prev && prev.msg === msg ? null : prev));
    }, 3200);
  }, []);

  const apiFetch = useCallback(
    async <T,>(path: string, opts: RequestInit = {}, overrideConn?: ConnectionInfo): Promise<T> => {
      const c = overrideConn || conn;
      if (!c) throw new Error('核心引擎尚未连接');
      const res = await fetch(`${c.baseUrl}${path}`, {
        ...opts,
        headers: {
          Authorization: `Bearer ${c.token}`,
          'Content-Type': 'application/json',
          ...(opts.headers || {}),
        },
      });
      const text = await res.text();
      const data = text ? JSON.parse(text) : {};
      if (!res.ok) {
        throw new Error(data.error || `HTTP ${res.status}`);
      }
      return data as T;
    },
    [conn],
  );

  const refreshAll = useCallback(
    async (overrideConn?: ConnectionInfo) => {
      const c = overrideConn || conn;
      if (!c) return;
      const [st, accRes, cfgRes, logRes] = await Promise.all([
        apiFetch<StatusSnapshot>('/api/status', {}, c),
        apiFetch<{ accounts: AccountMeta[] }>('/api/accounts', {}, c),
        apiFetch<AppConfig>('/api/config', {}, c),
        apiFetch<{ logs: ConnLog[] }>('/api/proxy/logs', {}, c),
      ]);
      setStatus(st);
      setAccounts(accRes.accounts || []);
      setCfg(cfgRes);
      setProxyDraft(cfgRes.default_proxy);
      setLogs((logRes.logs || []).slice().reverse());
    },
    [apiFetch, conn],
  );

  useEffect(() => {
    let mounted = true;
    (async () => {
      try {
        const [info, exe] = await Promise.all([
          window.cockpitBridge.getConnectionInfo(),
          window.cockpitBridge.getCoreExePath(),
        ]);
        if (!mounted) return;
        setConn(info);
        setCoreExePath(exe);
        await refreshAll(info);
      } catch (e) {
        showToast(String((e as Error).message || e), 'error');
      }
    })();

    const offNav = window.cockpitBridge.onNavigateTab((t) => {
      if (['accounts', 'proxy', 'mcp', 'settings'].includes(t)) setTab(t as Tab);
    });
    const offCore = window.cockpitBridge.onCoreUpdated((info) => {
      setConn(info);
      refreshAll(info).catch(() => {});
    });
    return () => {
      mounted = false;
      offNav();
      offCore();
    };
  }, []);

  // Real-time SSE updates from Go core
  useEffect(() => {
    if (!conn) return;
    if (esRef.current) esRef.current.close();
    const es = new EventSource(`${conn.baseUrl}/api/events?token=${encodeURIComponent(conn.token)}`);
    esRef.current = es;
    es.onmessage = (evt) => {
      try {
        const msg = JSON.parse(evt.data);
        if (msg.event === 'proxy_log' && msg.data) {
          setLogs((prev) => [msg.data as ConnLog, ...prev].slice(0, 200));
        } else if (msg.event === 'proxy_status' && msg.data) {
          setStatus((prev) => (prev ? { ...prev, proxy: msg.data } : prev));
        } else if (msg.event === 'login_state' && msg.data) {
          setStatus((prev) => (prev ? { ...prev, login_state: msg.data } : prev));
          if (msg.data.status === 'detected') {
            showToast('检测到官方客户端登录完成，点击“保存归档”即可入库', 'ok');
          }
        } else if (msg.event === 'accounts_updated') {
          apiFetch<{ accounts: AccountMeta[] }>('/api/accounts', {}, conn)
            .then((r) => setAccounts(r.accounts || []))
            .catch(() => {});
          apiFetch<StatusSnapshot>('/api/status', {}, conn)
            .then((st) => setStatus(st))
            .catch(() => {});
        }
      } catch {}
    };
    const timer = window.setInterval(() => {
      apiFetch<StatusSnapshot>('/api/status', {}, conn)
        .then((st) => setStatus(st))
        .catch(() => {});
    }, 5000);
    return () => {
      es.close();
      window.clearInterval(timer);
    };
  }, [conn, apiFetch, showToast]);

  const activeAccount = useMemo(() => accounts.find((a) => a.is_active) || null, [accounts]);
  const geminiRunning = (status?.gemini_processes || []).length > 0;

  const copyText = (key: string, value: string) => {
    navigator.clipboard.writeText(value).then(() => {
      setCopiedKey(key);
      showToast('已复制到剪贴板');
      window.setTimeout(() => setCopiedKey(''), 1600);
    });
  };

  const withBusy = async (id: string, fn: () => Promise<void>) => {
    setBusy(id);
    try {
      await fn();
    } catch (e) {
      showToast(String((e as Error).message || e), 'error');
    } finally {
      setBusy('');
    }
  };

  const handleImportCurrent = () =>
    withBusy('import-current', async () => {
      await apiFetch('/api/accounts/import-current', {
        method: 'POST',
        body: JSON.stringify({ label: importLabel || '主账号', color: SWATCHES[0] }),
      });
      await refreshAll();
      showToast('已将当前 Gemini 客户端登录态纳管为账号槽位');
    });

  const handleStartLoginFlow = () =>
    withBusy('login-start', async () => {
      const proxyOverride = loginForm.useCustomProxy
        ? {
            enabled: true,
            scheme: loginForm.proxyScheme,
            host: loginForm.proxyHost,
            port: Number(loginForm.proxyPort) || 7890,
          }
        : undefined;
      await apiFetch('/api/accounts/login/start', {
        method: 'POST',
        body: JSON.stringify({
          label: loginForm.label.trim() || undefined,
          color: loginForm.color,
          note: loginForm.note.trim(),
          proxy_override: proxyOverride,
        }),
      });
      setLoginModalOpen(false);
      await refreshAll();
      showToast('已拉起官方 Gemini 登录窗，请完成 Google 登录');
    });

  const handleReLogin = (acc: AccountMeta) =>
    withBusy(`relogin-${acc.id}`, async () => {
      await apiFetch('/api/accounts/login/start', {
        method: 'POST',
        body: JSON.stringify({ existing_id: acc.id, proxy_override: acc.proxy_override }),
      });
      await refreshAll();
      showToast(`已为「${acc.label}」打开重新登录窗口`);
    });

  const handleSwitch = (acc: AccountMeta) =>
    withBusy(`sw-${acc.id}`, async () => {
      await apiFetch(`/api/accounts/${encodeURIComponent(acc.id)}/switch`, {
        method: 'POST',
        body: JSON.stringify({ restart: true }),
      });
      await refreshAll();
      showToast(`已切换到「${acc.label}」`);
    });

  const handleSaveEdit = () => {
    if (!editTarget) return;
    return withBusy('save-edit', async () => {
      const payload: Record<string, unknown> = {
        label: editForm.label.trim(),
        color: editForm.color,
        note: editForm.note.trim(),
      };
      if (editForm.useCustomProxy) {
        payload.proxy_override = {
          enabled: true,
          scheme: editForm.proxyScheme,
          host: editForm.proxyHost.trim(),
          port: Number(editForm.proxyPort) || 7890,
        };
      } else {
        payload.clear_proxy_override = true;
      }
      await apiFetch(`/api/accounts/${encodeURIComponent(editTarget.id)}`, {
        method: 'PATCH',
        body: JSON.stringify(payload),
      });
      setEditTarget(null);
      await refreshAll();
      showToast('账号设置已保存');
    });
  };

  const handleDelete = (acc: AccountMeta) => {
    if (!window.confirm(`确定删除账号槽位「${acc.label}」吗？${acc.is_active ? '（这是当前激活账号，仅删除 Cockpit 备份槽位）' : ''}`)) return;
    return withBusy(`del-${acc.id}`, async () => {
      await apiFetch(`/api/accounts/${encodeURIComponent(acc.id)}?force=${acc.is_active ? 'true' : 'false'}`, {
        method: 'DELETE',
      });
      await refreshAll();
      showToast(`已删除「${acc.label}」`);
    });
  };

  const handleExportZip = async (acc: AccountMeta) => {
    const dst = await window.cockpitBridge.pickSaveZip(`gemini-${acc.label}.zip`);
    if (!dst) return;
    await withBusy(`exp-${acc.id}`, async () => {
      await apiFetch(`/api/accounts/${encodeURIComponent(acc.id)}/export`, {
        method: 'POST',
        body: JSON.stringify({ path: dst }),
      });
      showToast('快照备份导出成功（限同机同 Windows 用户恢复）');
    });
  };

  const handleImportZip = async () => {
    const src = await window.cockpitBridge.pickOpenZip();
    if (!src) return;
    await withBusy('imp-zip', async () => {
      await apiFetch('/api/accounts/import-zip', {
        method: 'POST',
        body: JSON.stringify({ path: src }),
      });
      await refreshAll();
      showToast('已导入账号快照包');
    });
  };

  const handleGeminiAction = (action: 'start' | 'stop' | 'restart') =>
    withBusy(`gem-${action}`, async () => {
      await apiFetch(`/api/gemini/${action}`, { method: 'POST' });
      await new Promise((r) => setTimeout(r, 600));
      await refreshAll();
      showToast(action === 'stop' ? '已关闭 Gemini 客户端' : action === 'start' ? '已启动 Gemini 客户端' : '已重启 Gemini 客户端');
    });

  const handleToggleProxy = () =>
    withBusy('proxy-toggle', async () => {
      if (status?.proxy.running) {
        await apiFetch('/api/proxy/stop', { method: 'POST' });
        await refreshAll();
        showToast('已停止单进程透明分流');
      } else if (status?.proxy.is_admin) {
        await apiFetch('/api/proxy/start', { method: 'POST' });
        await refreshAll();
        showToast('已开启 WinDivert 单进程透明分流');
      } else {
        const info = await window.cockpitBridge.startElevatedProxy();
        setConn(info);
        await refreshAll(info);
        showToast('已通过 UAC 提权开启单进程透明分流');
      }
    });

  const handleSaveProxy = () =>
    withBusy('proxy-save', async () => {
      await apiFetch('/api/config', {
        method: 'PATCH',
        body: JSON.stringify({ default_proxy: { ...proxyDraft, port: Number(proxyDraft.port) || 7890 } }),
      });
      await refreshAll();
      showToast('上游代理配置已保存并热生效');
    });

  const handleTestProxy = async () => {
    setTesting(true);
    try {
      const res = await apiFetch<{ results: TestResult[] }>('/api/proxy/test', {
        method: 'POST',
        body: JSON.stringify({ proxy: { ...proxyDraft, port: Number(proxyDraft.port) || 7890 } }),
      });
      setTestResults(res.results || []);
    } catch (e) {
      showToast(String((e as Error).message || e), 'error');
    } finally {
      setTesting(false);
    }
  };

  const updateCfg = (patch: Record<string, unknown>, msg = '设置已更新') =>
    withBusy('cfg-update', async () => {
      const res = await apiFetch<{ config: AppConfig; lan_error?: string }>('/api/config', {
        method: 'PATCH',
        body: JSON.stringify(patch),
      });
      setCfg(res.config);
      await refreshAll();
      if (res.lan_error) {
        showToast(`局域网监听失败: ${res.lan_error}`, 'error');
      } else {
        showToast(msg);
      }
    });

  const mcpStdioSnippet = useMemo(() => {
    return JSON.stringify(
      {
        mcpServers: {
          'gemini-cockpit': {
            command: coreExePath || 'C:\\path\\to\\gemini-cockpit\\bin\\gemini-cockpit-core.exe',
            args: ['mcp'],
          },
        },
      },
      null,
      2,
    );
  }, [coreExePath]);

  const mcpHttpSnippet = useMemo(() => {
    return JSON.stringify(
      {
        mcpServers: {
          'gemini-cockpit-http': {
            url: `http://127.0.0.1:${cfg?.api_port || 19840}/mcp`,
            headers: {
              Authorization: `Bearer ${cfg?.api_token || '<token>'}`,
            },
          },
        },
      },
      null,
      2,
    );
  }, [cfg]);

  return (
    <div className="layout">
      <aside className="sidebar">
        <div className="brand">
          <div className="brand-icon">
            <Sparkles size={18} />
          </div>
          <div>
            <div className="brand-title">Gemini Cockpit</div>
            <div className="brand-sub">Desktop Control v0.1</div>
          </div>
        </div>

        <nav className="nav">
          <button className={`nav-btn ${tab === 'accounts' ? 'active' : ''}`} onClick={() => setTab('accounts')}>
            <Users size={16} /> 账号中心
          </button>
          <button className={`nav-btn ${tab === 'proxy' ? 'active' : ''}`} onClick={() => setTab('proxy')}>
            <Network size={16} /> 网络分流
          </button>
          <button className={`nav-btn ${tab === 'mcp' ? 'active' : ''}`} onClick={() => setTab('mcp')}>
            <Globe size={16} /> MCP 与局域网
          </button>
          <button className={`nav-btn ${tab === 'settings' ? 'active' : ''}`} onClick={() => setTab('settings')}>
            <Settings size={16} /> 客户端设置
          </button>
        </nav>

        <div className="sidebar-foot">
          <div className="status-line">
            <span>官方客户端</span>
            <span className="pill neutral" style={{ padding: '1px 7px' }}>
              <span className={`dot ${geminiRunning ? 'ok' : 'off'}`} />
              {geminiRunning ? '运行中' : '未运行'}
            </span>
          </div>
          <div className="status-line">
            <span>单进程代理</span>
            <span className="pill neutral" style={{ padding: '1px 7px' }}>
              <span className={`dot ${status?.proxy.running ? 'ok' : 'off'}`} />
              {status?.proxy.running ? '已接管' : '未开启'}
            </span>
          </div>
          <div className="status-line">
            <span>提权状态</span>
            <span className="mono" style={{ color: status?.proxy.is_admin ? '#4ade80' : '#fbbf24' }}>
              {status?.proxy.is_admin ? 'ADMIN' : 'USER'}
            </span>
          </div>
        </div>
      </aside>

      <main className="main">
        {tab === 'accounts' && (
          <>
            <div className="header">
              <div>
                <h1>账号中心</h1>
                <p>事务性快照热切换官方 Gemini.exe 登录态，自动排除大缓存并保留全局快捷键</p>
              </div>
              <div className="btn-row">
                <button className="btn" onClick={handleImportZip} disabled={!!busy}>
                  <Upload size={14} /> 导入快照
                </button>
                <button
                  className="btn"
                  onClick={() => handleGeminiAction(geminiRunning ? 'restart' : 'start')}
                  disabled={!!busy}
                >
                  {geminiRunning ? <RotateCw size={14} /> : <Play size={14} />}
                  {geminiRunning ? '重启 Gemini' : '启动 Gemini'}
                </button>
                <button
                  className="btn primary"
                  onClick={() => {
                    setLoginForm({
                      label: '',
                      color: SWATCHES[accounts.length % SWATCHES.length],
                      note: '',
                      useCustomProxy: false,
                      proxyScheme: cfg?.default_proxy.scheme || 'http',
                      proxyHost: cfg?.default_proxy.host || '127.0.0.1',
                      proxyPort: cfg?.default_proxy.port || 7890,
                    });
                    setLoginModalOpen(true);
                  }}
                >
                  <Plus size={14} /> 登录新账号
                </button>
              </div>
            </div>

            <div className="kpi-grid">
              <div className="kpi">
                <div className="kpi-label">当前激活账号</div>
                <div className="kpi-value">{activeAccount ? activeAccount.label : '未纳管'}</div>
                <div className="kpi-sub">{activeAccount?.gaia_id || status?.live_account.gaia_id || '点击下方按钮纳管'}</div>
              </div>
              <div className="kpi">
                <div className="kpi-label">已管理槽位</div>
                <div className="kpi-value">{accounts.length} 个</div>
                <div className="kpi-sub">含 Roaming 与 Config 完整快照</div>
              </div>
              <div className="kpi">
                <div className="kpi-label">单进程透明代理</div>
                <div className="kpi-value">
                  <span className={`dot ${status?.proxy.running ? 'ok' : 'off'}`} />
                  {status?.proxy.running ? '运行中' : '未开启'}
                </div>
                <div className="kpi-sub">{status?.proxy.active_upstream || '—'}</div>
              </div>
              <div className="kpi">
                <div className="kpi-label">官方客户端版本</div>
                <div className="kpi-value">{status?.install.version || '未检测到'}</div>
                <div className="kpi-sub">
                  {status?.install.has_asar_backup ? '检测到历史 asar 备份' : '原版未篡改状态'}
                </div>
              </div>
            </div>

            {status?.login_state?.active && (
              <div className="banner info">
                <div>
                  <strong>正在等待新账号「{status.login_state.label}」登录…</strong>
                  <div className="muted" style={{ fontSize: 12, marginTop: 2 }}>
                    {status.login_state.message}
                  </div>
                </div>
                <div className="btn-row">
                  <button
                    className="btn success sm"
                    onClick={() =>
                      withBusy('login-complete', async () => {
                        await apiFetch('/api/accounts/login/complete', { method: 'POST' });
                        await refreshAll();
                        showToast('已保存当前登录态');
                      })
                    }
                  >
                    <Check size={13} /> 已登录，立即归档
                  </button>
                  <button
                    className="btn sm"
                    onClick={() =>
                      apiFetch('/api/accounts/login/cancel', { method: 'POST' }).then(() => refreshAll())
                    }
                  >
                    取消
                  </button>
                </div>
              </div>
            )}

            {status?.login_state?.status === 'detected' && (
              <div className="banner success">
                <div>
                  <strong>已检测到新账号登录完成！</strong>
                  <div className="muted" style={{ fontSize: 12, marginTop: 2 }}>
                    Gaia ID: <span className="mono">{status.login_state.gaia_id}</span>
                  </div>
                </div>
                <button
                  className="btn success sm"
                  onClick={() =>
                    withBusy('login-archive', async () => {
                      await apiFetch('/api/accounts/login/complete', { method: 'POST' });
                      await refreshAll();
                      showToast('账号快照已归档入库');
                    })
                  }
                >
                  <Check size={13} /> 确认保存快照
                </button>
              </div>
            )}

            {accounts.length === 0 ? (
              <div className="card">
                <div className="empty-state">
                  <Users size={30} style={{ opacity: 0.5, marginBottom: 8 }} />
                  <div style={{ fontSize: 15, fontWeight: 600, color: 'var(--text)', marginBottom: 6 }}>
                    尚未纳管任何 Gemini 账号
                  </div>
                  <div style={{ marginBottom: 14 }}>
                    {status?.live_account.has_session
                      ? '检测到当前电脑的官方 Gemini 客户端已有登录会话，可直接一键纳管为首个槽位。'
                      : '你可以点击「一键纳管当前状态」，或直接点右上角「登录新账号」开始引导登录。'}
                  </div>
                  <div style={{ maxWidth: 320, margin: '0 auto 12px' }}>
                    <input
                      type="text"
                      value={importLabel}
                      onChange={(e) => setImportLabel(e.target.value)}
                      placeholder="给当前账号起个名字（如：主号）"
                    />
                  </div>
                  <button className="btn primary" onClick={handleImportCurrent} disabled={!!busy}>
                    <Download size={14} /> 一键纳管当前客户端状态
                  </button>
                </div>
              </div>
            ) : (
              <div className="account-grid">
                {accounts.map((acc) => (
                  <div className={`acc-card ${acc.is_active ? 'active' : ''}`} key={acc.id}>
                    <div className="acc-head">
                      <div className="acc-identity">
                        <div className="acc-avatar" style={{ background: acc.color || '#6366f1' }}>
                          {acc.label.slice(0, 1).toUpperCase()}
                        </div>
                        <div style={{ minWidth: 0 }}>
                          <div className="acc-name">{acc.label}</div>
                          <div className="acc-meta">{acc.gaia_id ? `ID: ${acc.gaia_id}` : acc.id}</div>
                        </div>
                      </div>
                      {acc.is_active ? (
                        <span className="pill active">当前使用</span>
                      ) : acc.has_session ? (
                        <span className="pill ok">已存会话</span>
                      ) : (
                        <span className="pill warn">待登录</span>
                      )}
                    </div>

                    <div className="acc-details">
                      {acc.note && <div>备注：{acc.note}</div>}
                      <div>
                        代理：
                        <span className="mono">
                          {acc.proxy_override
                            ? `${acc.proxy_override.scheme}://${acc.proxy_override.host}:${acc.proxy_override.port}`
                            : `默认 (${cfg?.default_proxy.scheme}://${cfg?.default_proxy.host}:${cfg?.default_proxy.port})`}
                        </span>
                      </div>
                      <div>
                        快照：{fmtBytes(acc.snapshot_bytes)} · 最近使用：{fmtTime(acc.last_used_at)}
                      </div>
                    </div>

                    <div className="acc-actions">
                      {!acc.is_active ? (
                        <button
                          className="btn primary sm"
                          onClick={() => handleSwitch(acc)}
                          disabled={!!busy}
                        >
                          <RefreshCw size={12} /> {busy === `sw-${acc.id}` ? '切换中…' : '一键切换'}
                        </button>
                      ) : (
                        <button
                          className="btn sm"
                          onClick={() =>
                            withBusy(`save-${acc.id}`, async () => {
                              await apiFetch('/api/accounts/save-active', { method: 'POST' });
                              await refreshAll();
                              showToast('已同步最新会话快照');
                            })
                          }
                          disabled={!!busy}
                        >
                          <Check size={12} /> 更新快照
                        </button>
                      )}
                      <button className="btn sm" onClick={() => handleReLogin(acc)} disabled={!!busy} title="重新登录">
                        <KeyRound size={12} />
                      </button>
                      <button
                        className="btn sm"
                        title="编辑备注/代理"
                        onClick={() => {
                          setEditTarget(acc);
                          setEditForm({
                            label: acc.label,
                            color: acc.color || SWATCHES[0],
                            note: acc.note || '',
                            useCustomProxy: !!acc.proxy_override,
                            proxyScheme: acc.proxy_override?.scheme || cfg?.default_proxy.scheme || 'http',
                            proxyHost: acc.proxy_override?.host || cfg?.default_proxy.host || '127.0.0.1',
                            proxyPort: acc.proxy_override?.port || cfg?.default_proxy.port || 7890,
                          });
                        }}
                      >
                        <Edit3 size={12} />
                      </button>
                      <button className="btn sm" title="导出备份 zip" onClick={() => handleExportZip(acc)}>
                        <Download size={12} />
                      </button>
                      <button className="btn danger sm" title="删除槽位" onClick={() => handleDelete(acc)}>
                        <Trash2 size={12} />
                      </button>
                    </div>
                  </div>
                ))}
              </div>
            )}
          </>
        )}

        {tab === 'proxy' && (
          <>
            <div className="header">
              <div>
                <h1>单进程透明分流</h1>
                <p>通过 WinDivert + gVisor 仅接管 Gemini 进程树，免开 Windows 系统代理与全局 TUN</p>
              </div>
              <div className="btn-row">
                <button
                  className={`btn ${status?.proxy.running ? 'danger' : 'primary'}`}
                  onClick={handleToggleProxy}
                  disabled={!!busy}
                >
                  {status?.proxy.running ? <Square size={14} /> : <Shield size={14} />}
                  {status?.proxy.running
                    ? '停止分流引擎'
                    : status?.proxy.is_admin
                      ? '开启单进程代理'
                      : 'UAC 提权开启代理'}
                </button>
              </div>
            </div>

            {!status?.proxy.windivert_ready && (
              <div className="banner error">
                <div>
                  <ShieldAlert size={15} style={{ verticalAlign: -3, marginRight: 6 }} />
                  未找到 WinDivert 驱动文件（<span className="mono">{status?.proxy.windivert_dir}</span>）
                </div>
              </div>
            )}

            {status?.proxy.windivert_ready && !status?.proxy.is_admin && !status?.proxy.running && (
              <div className="banner warn">
                <div>
                  当前核心以普通权限运行。点击右上角 <strong>「UAC 提权开启代理」</strong> 将自动重启核心并加载官方签名驱动{' '}
                  <span className="mono">WinDivert64.sys</span>，不影响其他任何软件。
                </div>
              </div>
            )}

            {status?.proxy.last_error && (
              <div className="banner error">
                <span>引擎错误：{status.proxy.last_error}</span>
              </div>
            )}

            <div className="kpi-grid">
              <div className="kpi">
                <div className="kpi-label">活跃连接</div>
                <div className="kpi-value">{status?.proxy.active_conns ?? 0}</div>
                <div className="kpi-sub">累计接管 {status?.proxy.total_conns ?? 0} 次</div>
              </div>
              <div className="kpi">
                <div className="kpi-label">QUIC 阻断回落</div>
                <div className="kpi-value">{status?.proxy.dropped_quic ?? 0}</div>
                <div className="kpi-sub">促使 Chromium 回落 TCP/TLS SNI</div>
              </div>
              <div className="kpi">
                <div className="kpi-label">FakeIP DNS</div>
                <div className="kpi-value">{status?.proxy.fake_dns_count ?? 0}</div>
                <div className="kpi-sub">防本地 DNS 污染兜底</div>
              </div>
              <div className="kpi">
                <div className="kpi-label">当前上游出口</div>
                <div className="kpi-value" style={{ fontSize: 13.5, fontFamily: 'var(--mono)' }}>
                  {status?.proxy.active_upstream || '—'}
                </div>
                <div className="kpi-sub">可按账号覆盖绑定</div>
              </div>
            </div>

            <div className="card">
              <div className="card-title">
                <span>默认上游代理（如 Clash Verge / v2rayN 本地端口）</span>
                <div className="btn-row">
                  <button className="btn sm" onClick={handleTestProxy} disabled={testing}>
                    <Activity size={13} /> {testing ? '测速中…' : '连通性测速'}
                  </button>
                  <button className="btn primary sm" onClick={handleSaveProxy} disabled={!!busy}>
                    保存并应用
                  </button>
                </div>
              </div>
              <div className="form-grid">
                <div className="field">
                  <label>协议</label>
                  <select
                    value={proxyDraft.scheme}
                    onChange={(e) => setProxyDraft({ ...proxyDraft, scheme: e.target.value as 'http' | 'socks5' })}
                  >
                    <option value="http">HTTP CONNECT</option>
                    <option value="socks5">SOCKS5</option>
                  </select>
                </div>
                <div className="field">
                  <label>端口</label>
                  <input
                    type="number"
                    value={proxyDraft.port}
                    onChange={(e) => setProxyDraft({ ...proxyDraft, port: Number(e.target.value) })}
                  />
                </div>
                <div className="field full">
                  <label>主机地址</label>
                  <input
                    type="text"
                    value={proxyDraft.host}
                    onChange={(e) => setProxyDraft({ ...proxyDraft, host: e.target.value })}
                    placeholder="127.0.0.1"
                  />
                </div>
              </div>

              {testResults.length > 0 && (
                <div style={{ marginTop: 12, display: 'flex', flexDirection: 'column', gap: 6 }}>
                  {testResults.map((r) => (
                    <div
                      key={r.target}
                      style={{
                        display: 'flex',
                        justifyContent: 'space-between',
                        fontSize: 12.5,
                        padding: '6px 10px',
                        background: '#0f141e',
                        borderRadius: 7,
                      }}
                    >
                      <span className="mono">{r.target}</span>
                      {r.ok ? (
                        <span className="pill ok">
                          HTTP {r.status} · {r.latency_ms} ms
                        </span>
                      ) : (
                        <span className="pill err">{r.error || '失败'}</span>
                      )}
                    </div>
                  ))}
                </div>
              )}
            </div>

            <div className="card">
              <div className="card-title">
                <span>实时连接日志（脱敏，仅记录目标域名与进程名）</span>
                <button
                  className="btn sm"
                  onClick={() => apiFetch('/api/proxy/logs/clear', { method: 'POST' }).then(() => setLogs([]))}
                >
                  清空
                </button>
              </div>
              <div className="log-scroll">
                <table className="log-table">
                  <thead>
                    <tr>
                      <th>时间</th>
                      <th>进程</th>
                      <th>目标域名 / IP</th>
                      <th>协议</th>
                      <th>状态 / 耗时</th>
                    </tr>
                  </thead>
                  <tbody>
                    {logs.length === 0 ? (
                      <tr>
                        <td colSpan={5} style={{ textAlign: 'center', color: 'var(--muted)', padding: 20 }}>
                          开启分流并启动 Gemini 客户端后，连接轨迹将实时显示在此
                        </td>
                      </tr>
                    ) : (
                      logs.map((l) => (
                        <tr key={l.id}>
                          <td className="mono muted">{l.timestamp}</td>
                          <td className="mono">{l.process}</td>
                          <td className="mono">
                            {l.host}:{l.port}
                          </td>
                          <td>
                            <span className="pill neutral">{l.protocol}</span>
                          </td>
                          <td>
                            {l.status === 'ok' && <span className="pill ok">已转发 {l.latency_ms}ms</span>}
                            {l.status === 'fake_dns' && <span className="pill active">FakeIP</span>}
                            {l.status === 'error' && <span className="pill err" title={l.error}>失败</span>}
                          </td>
                        </tr>
                      ))
                    )}
                  </tbody>
                </table>
              </div>
            </div>
          </>
        )}

        {tab === 'mcp' && (
          <>
            <div className="header">
              <div>
                <h1>MCP 接入与 L1 局域网控台</h1>
                <p>让 AI Agent 直接管理 Gemini 桌面账号，或通过局域网 PIN 安全控制本机客户端</p>
              </div>
            </div>

            <div className="card">
              <div className="card-title">
                <span>MCP 接入配置（双传输：stdio + Streamable HTTP）</span>
              </div>
              <div className="tool-grid" style={{ marginBottom: 14 }}>
                {[
                  ['cockpit_status', '查询版本、运行 PID、活跃账号与代理状态'],
                  ['list_accounts', '列出账号槽位（不含 Cookie/密钥）'],
                  ['switch_account', '按 ID 或备注名热切换账号并重启'],
                  ['control_gemini', '启动 / 关闭 / 重启官方客户端'],
                  ['proxy_control', '启停分流、测速或切换上游代理'],
                ].map(([n, d]) => (
                  <div className="tool-item" key={n}>
                    <div className="mono" style={{ fontWeight: 600, color: '#a5b4fc', marginBottom: 3 }}>
                      {n}
                    </div>
                    <div className="muted" style={{ fontSize: 12 }}>
                      {d}
                    </div>
                  </div>
                ))}
              </div>

              <div style={{ marginBottom: 12 }}>
                <div className="status-line" style={{ marginBottom: 6 }}>
                  <strong>stdio 模式（推荐写入 mcp_config.json）</strong>
                  <button className="btn sm" onClick={() => copyText('stdio', mcpStdioSnippet)}>
                    {copiedKey === 'stdio' ? <Check size={12} /> : <Copy size={12} />} 复制
                  </button>
                </div>
                <pre className="code-box">{mcpStdioSnippet}</pre>
              </div>

              <div>
                <div className="status-line" style={{ marginBottom: 6 }}>
                  <strong>Streamable HTTP 模式（需保持 Cockpit 运行）</strong>
                  <button className="btn sm" onClick={() => copyText('http', mcpHttpSnippet)}>
                    {copiedKey === 'http' ? <Check size={12} /> : <Copy size={12} />} 复制
                  </button>
                </div>
                <pre className="code-box">{mcpHttpSnippet}</pre>
              </div>
            </div>

            <div className="card">
              <div className="card-title">
                <span>
                  <Wifi size={15} style={{ verticalAlign: -2, marginRight: 6 }} />
                  L1 局域网远程控台 & 局域网 MCP
                </span>
                <button
                  className={`btn sm ${cfg?.lan.enabled ? 'danger' : 'primary'}`}
                  onClick={() =>
                    cfg && updateCfg({ lan: { ...cfg.lan, enabled: !cfg.lan.enabled } }, cfg.lan.enabled ? '已关闭局域网访问' : '已开启局域网访问')
                  }
                >
                  {cfg?.lan.enabled ? '关闭局域网监听' : '开启局域网监听'}
                </button>
              </div>

              <div className="form-grid" style={{ marginBottom: 12 }}>
                <div className="field">
                  <label>监听端口</label>
                  <input
                    type="number"
                    value={cfg?.lan.port || 19841}
                    onChange={(e) => cfg && setCfg({ ...cfg, lan: { ...cfg.lan, port: Number(e.target.value) } })}
                    onBlur={() => cfg && updateCfg({ lan: cfg.lan }, '局域网端口已更新')}
                  />
                </div>
                <div className="field">
                  <label>访问 PIN（手机/网页登录鉴权）</label>
                  <div style={{ display: 'flex', gap: 6 }}>
                    <input type="text" readOnly value={cfg?.lan.pin || ''} className="mono" />
                    <button className="btn sm" onClick={() => copyText('pin', cfg?.lan.pin || '')}>
                      <Copy size={12} />
                    </button>
                    <button className="btn sm" onClick={() => updateCfg({ regenerate_pin: true }, '已重置 PIN')}>
                      <RefreshCw size={12} />
                    </button>
                  </div>
                </div>
              </div>

              {cfg?.lan.enabled ? (
                <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                  <div className="muted" style={{ fontSize: 12 }}>
                    局域网其他设备可在浏览器打开以下地址（输入 PIN 即可远程切号/启停 Gemini/开关代理；MCP 端点为 <span className="mono">/mcp</span>）：
                  </div>
                  {(status?.lan.ips || []).map((ip) => {
                    const url = `http://${ip}:${cfg.lan.port}`;
                    return (
                      <div
                        key={ip}
                        style={{
                          display: 'flex',
                          justifyContent: 'space-between',
                          alignItems: 'center',
                          background: '#0f141e',
                          padding: '8px 12px',
                          borderRadius: 8,
                        }}
                      >
                        <span className="mono">{url}</span>
                        <div className="btn-row">
                          <button className="btn sm" onClick={() => copyText(url, url)}>
                            <Copy size={12} /> 复制
                          </button>
                          <button className="btn sm" onClick={() => window.cockpitBridge.openExternal(url)}>
                            打开
                          </button>
                        </div>
                      </div>
                    );
                  })}
                </div>
              ) : (
                <div className="muted" style={{ fontSize: 12.5 }}>
                  默认仅监听 <span className="mono">127.0.0.1</span>。开启后将绑定 <span className="mono">0.0.0.0</span> 并强制要求 PIN 或 Bearer Token 鉴权。
                </div>
              )}

              <div style={{ marginTop: 14, paddingTop: 12, borderTop: '1px solid var(--border-soft)' }}>
                <div className="status-line">
                  <span className="muted">API / MCP Bearer Token</span>
                  <button
                    className="btn warning sm"
                    onClick={() => {
                      if (window.confirm('重置 Token 后需要同步更新已接入的 MCP 客户端配置，确认重置？')) {
                        updateCfg({ regenerate_token: true }, '已重置 Bearer Token');
                      }
                    }}
                  >
                    重置 Token
                  </button>
                </div>
              </div>
            </div>
          </>
        )}

        {tab === 'settings' && cfg && (
          <>
            <div className="header">
              <div>
                <h1>客户端设置</h1>
                <p>官方客户端路径、切换偏好与驱动环境状态</p>
              </div>
            </div>

            <div className="card">
              <div className="card-title">官方 Gemini 客户端</div>
              <div className="field" style={{ marginBottom: 12 }}>
                <label>Gemini.exe 路径</label>
                <div style={{ display: 'flex', gap: 8 }}>
                  <input type="text" readOnly value={cfg.gemini_exe_path} className="mono" />
                  <button
                    className="btn sm"
                    onClick={async () => {
                      const picked = await window.cockpitBridge.pickExe();
                      if (picked) updateCfg({ gemini_exe_path: picked }, '已更新 Gemini.exe 路径');
                    }}
                  >
                    <FolderOpen size={13} /> 浏览
                  </button>
                </div>
              </div>
              <div className="switch-row">
                <div>
                  <div style={{ fontWeight: 500 }}>切换账号时保留全局快捷键与窗口位置</div>
                  <div className="muted" style={{ fontSize: 12 }}>保留 Alt+G / Alt+Shift+G、主题、窗体尺寸等非账号配置</div>
                </div>
                <input
                  type="checkbox"
                  checked={cfg.preserve_preferences_on_switch}
                  onChange={(e) => updateCfg({ preserve_preferences_on_switch: e.target.checked })}
                />
              </div>
              <div className="switch-row">
                <div>
                  <div style={{ fontWeight: 500 }}>默认以管理员模式（UAC）启动核心并开启透明分流</div>
                  <div className="muted" style={{ fontSize: 12 }}>打开 Cockpit 时自动请求一次 UAC 提权加载 WinDivert（取消 UAC 仍可打开界面）</div>
                </div>
                <input
                  type="checkbox"
                  checked={cfg.proxy_auto_start}
                  onChange={(e) => updateCfg({ proxy_auto_start: e.target.checked })}
                />
              </div>
            </div>

            <div className="card">
              <div className="card-title">环境与目录信息</div>
              <div className="acc-details" style={{ gap: 8, fontSize: 12.5 }}>
                <div>
                  目标拦截进程：<span className="mono">{cfg.target_processes.join(', ')}</span>
                </div>
                <div>
                  Roaming 状态目录：<span className="mono">{cfg.gemini_roaming_dir}</span>
                </div>
                <div>
                  Native Config 目录：<span className="mono">{cfg.gemini_local_config_dir}</span>
                </div>
                <div>
                  WinDivert 驱动目录：<span className="mono">{cfg.windivert_dir}</span>{' '}
                  {status?.proxy.windivert_ready ? (
                    <span className="pill ok">就绪</span>
                  ) : (
                    <span className="pill err">缺失</span>
                  )}
                </div>
              </div>
            </div>
          </>
        )}
      </main>

      {loginModalOpen && (
        <div className="modal-backdrop" onClick={() => setLoginModalOpen(false)}>
          <div className="modal" onClick={(e) => e.stopPropagation()}>
            <h3>添加并登录新账号</h3>
            <p>
              Cockpit 会先安全保存当前账号快照，随后以干净环境拉起官方 Gemini.exe 登录窗；完成登录后自动捕获 Gaia ID 归档入库。
            </p>
            <div className="form-grid">
              <div className="field full">
                <label>账号名称 / 备注别名</label>
                <input
                  type="text"
                  value={loginForm.label}
                  onChange={(e) => setLoginForm({ ...loginForm, label: e.target.value })}
                  placeholder="例如：工作号 / Pro 美区号"
                  autoFocus
                />
              </div>
              <div className="field full">
                <label>颜色标识</label>
                <div className="color-row">
                  {SWATCHES.map((c) => (
                    <div
                      key={c}
                      className={`color-swatch ${loginForm.color === c ? 'selected' : ''}`}
                      style={{ background: c }}
                      onClick={() => setLoginForm({ ...loginForm, color: c })}
                    />
                  ))}
                </div>
              </div>
              <div className="field full">
                <label>补充说明（可选）</label>
                <input
                  type="text"
                  value={loginForm.note}
                  onChange={(e) => setLoginForm({ ...loginForm, note: e.target.value })}
                  placeholder="如订阅到期日、地区等"
                />
              </div>
              <div className="field full">
                <label style={{ display: 'flex', alignItems: 'center', gap: 8, cursor: 'pointer' }}>
                  <input
                    type="checkbox"
                    checked={loginForm.useCustomProxy}
                    onChange={(e) => setLoginForm({ ...loginForm, useCustomProxy: e.target.checked })}
                  />
                  为此账号绑定独立代理端口（可选）
                </label>
              </div>
              {loginForm.useCustomProxy && (
                <>
                  <div className="field">
                    <label>协议</label>
                    <select
                      value={loginForm.proxyScheme}
                      onChange={(e) =>
                        setLoginForm({ ...loginForm, proxyScheme: e.target.value as 'http' | 'socks5' })
                      }
                    >
                      <option value="http">HTTP</option>
                      <option value="socks5">SOCKS5</option>
                    </select>
                  </div>
                  <div className="field">
                    <label>端口</label>
                    <input
                      type="number"
                      value={loginForm.proxyPort}
                      onChange={(e) => setLoginForm({ ...loginForm, proxyPort: Number(e.target.value) })}
                    />
                  </div>
                  <div className="field full">
                    <label>主机</label>
                    <input
                      type="text"
                      value={loginForm.proxyHost}
                      onChange={(e) => setLoginForm({ ...loginForm, proxyHost: e.target.value })}
                    />
                  </div>
                </>
              )}
            </div>
            <div className="btn-row" style={{ justifyContent: 'flex-end', marginTop: 18 }}>
              <button className="btn" onClick={() => setLoginModalOpen(false)}>
                取消
              </button>
              <button className="btn primary" onClick={handleStartLoginFlow} disabled={!!busy}>
                <Play size={13} /> 开始登录
              </button>
            </div>
          </div>
        </div>
      )}

      {editTarget && (
        <div className="modal-backdrop" onClick={() => setEditTarget(null)}>
          <div className="modal" onClick={(e) => e.stopPropagation()}>
            <h3>编辑账号「{editTarget.label}」</h3>
            <p>调整备注名称、颜色标签及该账号绑定的独立上游代理</p>
            <div className="form-grid">
              <div className="field full">
                <label>名称</label>
                <input
                  type="text"
                  value={editForm.label}
                  onChange={(e) => setEditForm({ ...editForm, label: e.target.value })}
                />
              </div>
              <div className="field full">
                <label>颜色</label>
                <div className="color-row">
                  {SWATCHES.map((c) => (
                    <div
                      key={c}
                      className={`color-swatch ${editForm.color === c ? 'selected' : ''}`}
                      style={{ background: c }}
                      onClick={() => setEditForm({ ...editForm, color: c })}
                    />
                  ))}
                </div>
              </div>
              <div className="field full">
                <label>备注</label>
                <input
                  type="text"
                  value={editForm.note}
                  onChange={(e) => setEditForm({ ...editForm, note: e.target.value })}
                />
              </div>
              <div className="field full">
                <label style={{ display: 'flex', alignItems: 'center', gap: 8, cursor: 'pointer' }}>
                  <input
                    type="checkbox"
                    checked={editForm.useCustomProxy}
                    onChange={(e) => setEditForm({ ...editForm, useCustomProxy: e.target.checked })}
                  />
                  绑定独立代理端口
                </label>
              </div>
              {editForm.useCustomProxy && (
                <>
                  <div className="field">
                    <label>协议</label>
                    <select
                      value={editForm.proxyScheme}
                      onChange={(e) => setEditForm({ ...editForm, proxyScheme: e.target.value as 'http' | 'socks5' })}
                    >
                      <option value="http">HTTP</option>
                      <option value="socks5">SOCKS5</option>
                    </select>
                  </div>
                  <div className="field">
                    <label>端口</label>
                    <input
                      type="number"
                      value={editForm.proxyPort}
                      onChange={(e) => setEditForm({ ...editForm, proxyPort: Number(e.target.value) })}
                    />
                  </div>
                  <div className="field full">
                    <label>主机</label>
                    <input
                      type="text"
                      value={editForm.proxyHost}
                      onChange={(e) => setEditForm({ ...editForm, proxyHost: e.target.value })}
                    />
                  </div>
                </>
              )}
            </div>
            <div className="btn-row" style={{ justifyContent: 'flex-end', marginTop: 18 }}>
              <button className="btn" onClick={() => setEditTarget(null)}>
                取消
              </button>
              <button className="btn primary" onClick={handleSaveEdit} disabled={!!busy}>
                保存
              </button>
            </div>
          </div>
        </div>
      )}

      {toast && <div className={`toast ${toast.kind}`}>{toast.msg}</div>}
    </div>
  );
}
