export interface ProxyConfig {
  enabled: boolean;
  scheme: 'http' | 'socks5';
  host: string;
  port: number;
  username?: string;
  password?: string;
}

export interface LANConfig {
  enabled: boolean;
  port: number;
  pin: string;
}

export interface AppConfig {
  gemini_exe_path: string;
  gemini_roaming_dir: string;
  gemini_local_config_dir: string;
  default_proxy: ProxyConfig;
  proxy_auto_start: boolean;
  preserve_preferences_on_switch: boolean;
  target_processes: string[];
  api_port: number;
  api_token: string;
  lan: LANConfig;
  windivert_dir: string;
  active_account_id: string;
}

export interface AccountMeta {
  id: string;
  label: string;
  color: string;
  gaia_id?: string;
  last_account_url?: string;
  note?: string;
  proxy_override?: ProxyConfig;
  has_session: boolean;
  snapshot_bytes: number;
  created_at: string;
  last_used_at: string;
  is_active: boolean;
}

export interface ProxyStatus {
  running: boolean;
  is_admin: boolean;
  windivert_ready: boolean;
  windivert_dir: string;
  active_upstream: string;
  active_conns: number;
  total_conns: number;
  dropped_quic: number;
  fake_dns_count: number;
  last_error?: string;
}

export interface ConnLog {
  id: number;
  timestamp: string;
  process: string;
  host: string;
  port: number;
  protocol: string;
  upstream: string;
  status: 'ok' | 'error' | 'blocked_quic' | 'fake_dns';
  latency_ms: number;
  error?: string;
}

export interface LoginFlowState {
  active: boolean;
  account_id?: string;
  label?: string;
  status?: 'waiting' | 'detected' | 'completed' | 'cancelled';
  gaia_id?: string;
  started_at?: string;
  message?: string;
}

export interface StatusSnapshot {
  install: {
    exe_path: string;
    version_dir: string;
    version: string;
    exists: boolean;
    has_asar_backup: boolean;
  };
  gemini_processes: { pid: number; parent_pid: number; name: string; image_path?: string }[];
  live_account: {
    gaia_id: string;
    last_account_url: string;
    has_cookies: boolean;
    cookies_size: number;
    has_session: boolean;
  };
  active_account_id: string;
  proxy: ProxyStatus;
  login_state: LoginFlowState;
  lan: { enabled: boolean; port: number; ips: string[] };
  api_port: number;
}

export interface TestResult {
  target: string;
  ok: boolean;
  status?: number;
  latency_ms: number;
  error?: string;
}

export interface ConnectionInfo {
  baseUrl: string;
  token: string;
  port: number;
  isAdmin: boolean;
}

declare global {
  interface Window {
    cockpitBridge: {
      getConnectionInfo: () => Promise<ConnectionInfo>;
      startElevatedProxy: () => Promise<ConnectionInfo>;
      restartCoreNormal: () => Promise<ConnectionInfo>;
      openExternal: (url: string) => Promise<void>;
      pickExe: () => Promise<string | null>;
      pickSaveZip: (defaultName?: string) => Promise<string | null>;
      pickOpenZip: () => Promise<string | null>;
      getCoreExePath: () => Promise<string>;
      onNavigateTab: (cb: (tab: string) => void) => () => void;
      onCoreUpdated: (cb: (info: ConnectionInfo) => void) => () => void;
    };
  }
}
