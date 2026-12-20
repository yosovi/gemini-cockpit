package account

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"gemini-cockpit/internal/config"
	"gemini-cockpit/internal/gemini"
	"golang.org/x/sys/windows"
)

type AccountMeta struct {
	ID             string              `json:"id"`
	Label          string              `json:"label"`
	Color          string              `json:"color"`
	GaiaID         string              `json:"gaia_id,omitempty"`
	LastAccountURL string              `json:"last_account_url,omitempty"`
	Note           string              `json:"note,omitempty"`
	ProxyOverride  *config.ProxyConfig `json:"proxy_override,omitempty"`
	HasSession     bool                `json:"has_session"`
	SnapshotBytes  int64               `json:"snapshot_bytes"`
	CreatedAt      string              `json:"created_at"`
	LastUsedAt     string              `json:"last_used_at"`
	IsActive       bool                `json:"is_active"`
}

type LoginFlowState struct {
	Active    bool   `json:"active"`
	AccountID string `json:"account_id,omitempty"`
	Label     string `json:"label,omitempty"`
	Status    string `json:"status,omitempty"` // "waiting" | "detected" | "completed" | "cancelled"
	GaiaID    string `json:"gaia_id,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
	Message   string `json:"message,omitempty"`
}

type Journal struct {
	Op        string `json:"op"`
	FromID    string `json:"from_id,omitempty"`
	ToID      string `json:"to_id,omitempty"`
	Stage     string `json:"stage"`
	StartedAt string `json:"started_at"`
}

// Disposable Chromium caches excluded from snapshots so switches stay fast and small.
var excludedRoamingNames = map[string]bool{
	"cache":                              true,
	"code cache":                         true,
	"gpucache":                           true,
	"gpupersistentcache":                 true,
	"grshadercache":                      true,
	"shadercache":                        true,
	"dawngraphitecache":                  true,
	"dawnwebgpucache":                    true,
	"crashpad":                           true,
	"lockfile":                           true,
	"singletonlock":                      true,
	"singletoncookie":                    true,
	"singletonsocket":                    true,
}

// Transient lock files skipped at ANY directory depth (e.g. LevelDB Extension State\LOCK).
var excludedBaseNames = map[string]bool{
	"lock":            true,
	"lockfile":        true,
	"singletonlock":   true,
	"singletoncookie": true,
	"singletonsocket": true,
}

// Non-account preferences preserved across switches when preserve_preferences_on_switch is enabled.
var preservedSettingsKeys = []string{
	"shortcut",
	"stcShortcut",
	"minichatShortcut",
	"openAtLogin",
	"openAtLoginIntent",
	"disableShortcutInFullScreen",
	"themePreference",
	"windowBounds",
	"speakToWindowEnabled",
	"minichatEnabled",
	"minichatShortcutMigrated",
	"minichatShortcutNotice",
	"hasSeenCrashReportingNotice",
	"diagnosticConsent",
}

type Manager struct {
	mu           sync.Mutex
	store        *config.Store
	onEvent      func(event string, payload any)
	onSwitchDone func(proxy config.ProxyConfig)
	loginState   LoginFlowState
	loginCancel  context.CancelFunc
}

func NewManager(store *config.Store, onEvent func(event string, payload any), onSwitchDone func(proxy config.ProxyConfig)) *Manager {
	m := &Manager{
		store:        store,
		onEvent:      onEvent,
		onSwitchDone: onSwitchDone,
	}
	_ = os.MkdirAll(m.profilesDir(), 0o700)
	_ = m.RecoverIfNeeded()
	return m
}

func (m *Manager) profilesDir() string {
	return filepath.Join(config.DataDir(), "profiles")
}

func (m *Manager) slotDir(id string) string {
	return filepath.Join(m.profilesDir(), sanitizeID(id))
}

func (m *Manager) backupDir() string {
	return filepath.Join(config.DataDir(), "backup_last")
}

func (m *Manager) journalPath() string {
	return filepath.Join(config.DataDir(), "journal.json")
}

func sanitizeID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (m *Manager) RecoverIfNeeded() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := os.ReadFile(m.journalPath())
	if err != nil {
		return nil
	}
	var j Journal
	if json.Unmarshal(b, &j) != nil {
		_ = os.Remove(m.journalPath())
		return nil
	}
	// If interrupted while writing live directories, restore backup_last safely.
	if j.Stage == "applying_target" {
		cfg := m.store.Get()
		bRoaming := filepath.Join(m.backupDir(), "roaming")
		bConfig := filepath.Join(m.backupDir(), "local_config")
		if dirExists(bRoaming) {
			_ = clearSessionDirs(cfg.GeminiRoamingDir)
			_ = copyDirFiltered(bRoaming, cfg.GeminiRoamingDir, false)
		}
		if dirExists(bConfig) {
			_ = os.RemoveAll(cfg.GeminiLocalConfigDir)
			_ = copyDirFiltered(bConfig, cfg.GeminiLocalConfigDir, false)
		}
		if j.FromID != "" {
			_, _ = m.store.Update(func(c *config.Config) error {
				c.ActiveAccountID = j.FromID
				return nil
			})
		}
	}
	_ = os.Remove(m.journalPath())
	return nil
}

func (m *Manager) List() ([]AccountMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listLocked()
}

func (m *Manager) listLocked() ([]AccountMeta, error) {
	cfg := m.store.Get()
	entries, err := os.ReadDir(m.profilesDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []AccountMeta{}, nil
		}
		return nil, err
	}
	out := make([]AccountMeta, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		meta, err := m.readMetaLocked(e.Name())
		if err != nil {
			continue
		}
		meta.IsActive = (cfg.ActiveAccountID != "" && meta.ID == cfg.ActiveAccountID)
		if meta.IsActive {
			live := gemini.ReadActiveMeta(cfg.GeminiRoamingDir)
			if live.GaiaID != "" {
				meta.GaiaID = live.GaiaID
			}
			if live.LastAccountURL != "" {
				meta.LastAccountURL = live.LastAccountURL
			}
			meta.HasSession = live.HasSession
		}
		out = append(out, meta)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsActive != out[j].IsActive {
			return out[i].IsActive
		}
		return out[i].LastUsedAt > out[j].LastUsedAt
	})
	return out, nil
}

func (m *Manager) ResolveID(idOrLabel string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	list, err := m.listLocked()
	if err != nil {
		return "", err
	}
	q := strings.TrimSpace(idOrLabel)
	for _, a := range list {
		if a.ID == q {
			return a.ID, nil
		}
	}
	for _, a := range list {
		if strings.EqualFold(a.Label, q) {
			return a.ID, nil
		}
	}
	return "", fmt.Errorf("account not found: %s", idOrLabel)
}

func (m *Manager) EffectiveProxy(accountID string) config.ProxyConfig {
	cfg := m.store.Get()
	if accountID == "" {
		accountID = cfg.ActiveAccountID
	}
	if accountID != "" {
		if meta, err := m.readMetaLocked(accountID); err == nil && meta.ProxyOverride != nil {
			if meta.ProxyOverride.Validate() == nil {
				return *meta.ProxyOverride
			}
		}
	}
	return cfg.DefaultProxy
}

func (m *Manager) ImportCurrent(label, color, note string) (AccountMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.store.Get()
	if strings.TrimSpace(label) == "" {
		label = "主账号"
	}
	if strings.TrimSpace(color) == "" {
		color = "#6366f1"
	}
	wasRunning := m.stopGeminiIfRunningLocked(context.Background(), cfg)
	id := fmt.Sprintf("acc-%s", config.GenerateToken(6))
	slot := m.slotDir(id)
	roamDst := filepath.Join(slot, "roaming")
	cfgDst := filepath.Join(slot, "local_config")
	if err := os.MkdirAll(roamDst, 0o700); err != nil {
		return AccountMeta{}, err
	}
	if dirExists(cfg.GeminiRoamingDir) {
		if err := copyDirFiltered(cfg.GeminiRoamingDir, roamDst, true); err != nil {
			_ = os.RemoveAll(slot)
			if wasRunning {
				m.restartGeminiLocked(cfg, cfg.DefaultProxy)
			}
			return AccountMeta{}, err
		}
	}
	if dirExists(cfg.GeminiLocalConfigDir) {
		if err := copyDirFiltered(cfg.GeminiLocalConfigDir, cfgDst, false); err != nil {
			_ = os.RemoveAll(slot)
			if wasRunning {
				m.restartGeminiLocked(cfg, cfg.DefaultProxy)
			}
			return AccountMeta{}, err
		}
	}
	live := gemini.ReadActiveMeta(cfg.GeminiRoamingDir)
	now := time.Now().Format(time.RFC3339)
	meta := AccountMeta{
		ID:             id,
		Label:          strings.TrimSpace(label),
		Color:          color,
		GaiaID:         live.GaiaID,
		LastAccountURL: live.LastAccountURL,
		Note:           strings.TrimSpace(note),
		HasSession:     live.HasSession,
		SnapshotBytes:  dirSize(slot),
		CreatedAt:      now,
		LastUsedAt:     now,
		IsActive:       true,
	}
	if err := m.writeMetaLocked(meta); err != nil {
		if wasRunning {
			m.restartGeminiLocked(cfg, cfg.DefaultProxy)
		}
		return AccountMeta{}, err
	}
	_, err := m.store.Update(func(c *config.Config) error {
		c.ActiveAccountID = id
		return nil
	})
	if err != nil {
		if wasRunning {
			m.restartGeminiLocked(cfg, cfg.DefaultProxy)
		}
		return AccountMeta{}, err
	}
	if wasRunning {
		m.restartGeminiLocked(cfg, cfg.DefaultProxy)
	}
	m.emit("accounts_updated", nil)
	return meta, nil
}

func (m *Manager) UpdateMeta(id string, label, color, note *string, proxyOverride *config.ProxyConfig, clearProxyOverride bool) (AccountMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	meta, err := m.readMetaLocked(id)
	if err != nil {
		return AccountMeta{}, err
	}
	if label != nil && strings.TrimSpace(*label) != "" {
		meta.Label = strings.TrimSpace(*label)
	}
	if color != nil && strings.TrimSpace(*color) != "" {
		meta.Color = strings.TrimSpace(*color)
	}
	if note != nil {
		meta.Note = strings.TrimSpace(*note)
	}
	if clearProxyOverride {
		meta.ProxyOverride = nil
	} else if proxyOverride != nil {
		if err := proxyOverride.Validate(); err != nil {
			return AccountMeta{}, err
		}
		cp := *proxyOverride
		meta.ProxyOverride = &cp
	}
	if err := m.writeMetaLocked(meta); err != nil {
		return AccountMeta{}, err
	}
	meta.IsActive = (m.store.Get().ActiveAccountID == meta.ID)
	m.emit("accounts_updated", nil)
	return meta, nil
}

func (m *Manager) Delete(id string, force bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.store.Get()
	if cfg.ActiveAccountID == id && !force {
		return errors.New("cannot delete active account without force=true; switch to another account first")
	}
	slot := m.slotDir(id)
	if !dirExists(slot) {
		return fmt.Errorf("account not found: %s", id)
	}
	if err := os.RemoveAll(slot); err != nil {
		return err
	}
	if cfg.ActiveAccountID == id {
		_, _ = m.store.Update(func(c *config.Config) error {
			c.ActiveAccountID = ""
			return nil
		})
	}
	m.emit("accounts_updated", nil)
	return nil
}

func (m *Manager) Switch(ctx context.Context, targetID string, restart bool) (AccountMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelLoginLocked()

	cfg := m.store.Get()
	targetMeta, err := m.readMetaLocked(targetID)
	if err != nil {
		return AccountMeta{}, fmt.Errorf("target account %s not found: %w", targetID, err)
	}
	// Stop running Gemini processes cleanly before touching live profile dirs
	if err := gemini.StopGraceful(ctx, cfg.TargetProcesses, cfg.GeminiRoamingDir, 8*time.Second); err != nil {
		return AccountMeta{}, err
	}

	fromID := cfg.ActiveAccountID
	_ = m.writeJournalLocked(Journal{Op: "switch", FromID: fromID, ToID: targetID, Stage: "saving_current", StartedAt: time.Now().Format(time.RFC3339)})

	// 1) Snapshot live directory to backup_last (crash rollback safety)
	_ = m.saveLiveToDirLocked(cfg, m.backupDir())

	// 2) Extract non-account preferences from live settings.json if configured
	var preservedPrefs map[string]any
	if cfg.PreservePreferencesOnSwitch {
		preservedPrefs = readPreservedSettings(filepath.Join(cfg.GeminiRoamingDir, "settings.json"))
	}

	// 3) Save live directory back into the outgoing active slot
	if fromID != "" && fromID != targetID && dirExists(m.slotDir(fromID)) {
		if err := m.saveLiveIntoSlotLocked(cfg, fromID); err != nil {
			_ = os.Remove(m.journalPath())
			return AccountMeta{}, fmt.Errorf("save outgoing account %s: %w", fromID, err)
		}
	}

	// 4) Apply target slot into live directories
	_ = m.writeJournalLocked(Journal{Op: "switch", FromID: fromID, ToID: targetID, Stage: "applying_target", StartedAt: time.Now().Format(time.RFC3339)})
	targetSlot := m.slotDir(targetID)
	if err := m.applySlotToLiveLocked(cfg, targetSlot, preservedPrefs); err != nil {
		// Rollback from backup_last
		_ = m.applySlotToLiveLocked(cfg, m.backupDir(), nil)
		_ = os.Remove(m.journalPath())
		return AccountMeta{}, fmt.Errorf("apply target account %s (rolled back): %w", targetID, err)
	}

	// 5) Update metadata & active id
	targetMeta.LastUsedAt = time.Now().Format(time.RFC3339)
	targetMeta.SnapshotBytes = dirSize(targetSlot)
	targetMeta.IsActive = true
	if err := m.writeMetaLocked(targetMeta); err != nil {
		return AccountMeta{}, err
	}
	_, _ = m.store.Update(func(c *config.Config) error {
		c.ActiveAccountID = targetID
		return nil
	})
	_ = os.Remove(m.journalPath())

	proxy := m.effectiveProxyLocked(targetMeta)
	if m.onSwitchDone != nil {
		m.onSwitchDone(proxy)
	}

	if restart {
		proxyURL := ""
		if proxy.Enabled {
			proxyURL = proxy.URL()
		}
		if err := gemini.Start(cfg.GeminiExePath, proxyURL); err != nil {
			m.emit("accounts_updated", nil)
			return targetMeta, fmt.Errorf("account switched, but failed to launch Gemini: %w", err)
		}
	}
	m.emit("accounts_updated", nil)
	return targetMeta, nil
}

func (m *Manager) BeginLoginFlow(ctx context.Context, label, color, note string, proxyOverride *config.ProxyConfig, existingID string) (AccountMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelLoginLocked()

	cfg := m.store.Get()
	if err := gemini.StopGraceful(ctx, cfg.TargetProcesses, cfg.GeminiRoamingDir, 8*time.Second); err != nil {
		return AccountMeta{}, err
	}

	// Save outgoing account if present
	if cfg.ActiveAccountID != "" && cfg.ActiveAccountID != existingID && dirExists(m.slotDir(cfg.ActiveAccountID)) {
		_ = m.saveLiveToDirLocked(cfg, m.backupDir())
		_ = m.saveLiveIntoSlotLocked(cfg, cfg.ActiveAccountID)
	}

	var preservedPrefs map[string]any
	if cfg.PreservePreferencesOnSwitch {
		preservedPrefs = readPreservedSettings(filepath.Join(cfg.GeminiRoamingDir, "settings.json"))
	}

	now := time.Now().Format(time.RFC3339)
	var meta AccountMeta
	if existingID != "" {
		existing, err := m.readMetaLocked(existingID)
		if err != nil {
			return AccountMeta{}, err
		}
		meta = existing
		meta.HasSession = false
		meta.LastUsedAt = now
		if proxyOverride != nil {
			cp := *proxyOverride
			meta.ProxyOverride = &cp
		}
	} else {
		if strings.TrimSpace(label) == "" {
			label = fmt.Sprintf("账号 %s", time.Now().Format("1504"))
		}
		if strings.TrimSpace(color) == "" {
			color = "#10b981"
		}
		meta = AccountMeta{
			ID:            fmt.Sprintf("acc-%s", config.GenerateToken(6)),
			Label:         strings.TrimSpace(label),
			Color:         color,
			Note:          strings.TrimSpace(note),
			ProxyOverride: proxyOverride,
			CreatedAt:     now,
			LastUsedAt:    now,
		}
	}
	slot := m.slotDir(meta.ID)
	_ = os.RemoveAll(filepath.Join(slot, "roaming"))
	_ = os.RemoveAll(filepath.Join(slot, "local_config"))
	_ = os.MkdirAll(filepath.Join(slot, "roaming"), 0o700)
	_ = os.MkdirAll(filepath.Join(slot, "local_config"), 0o700)
	if err := m.writeMetaLocked(meta); err != nil {
		return AccountMeta{}, err
	}

	// Clear live session directories while optionally keeping shortcuts/window preferences
	_ = clearSessionDirs(cfg.GeminiRoamingDir)
	_ = os.RemoveAll(cfg.GeminiLocalConfigDir)
	_ = os.MkdirAll(cfg.GeminiRoamingDir, 0o700)
	_ = os.MkdirAll(cfg.GeminiLocalConfigDir, 0o700)
	if len(preservedPrefs) > 0 {
		_ = config.WriteJSONAtomic(filepath.Join(cfg.GeminiRoamingDir, "settings.json"), preservedPrefs, 0o600)
	}
	_, _ = m.store.Update(func(c *config.Config) error {
		c.ActiveAccountID = meta.ID
		return nil
	})
	meta.IsActive = true

	proxy := m.effectiveProxyLocked(meta)
	if m.onSwitchDone != nil {
		m.onSwitchDone(proxy)
	}
	proxyURL := ""
	if proxy.Enabled {
		proxyURL = proxy.URL()
	}
	if err := gemini.Start(cfg.GeminiExePath, proxyURL); err != nil {
		return meta, fmt.Errorf("prepared clean login slot, but failed to launch Gemini: %w", err)
	}

	wctx, cancel := context.WithCancel(context.Background())
	m.loginCancel = cancel
	m.loginState = LoginFlowState{
		Active:    true,
		AccountID: meta.ID,
		Label:     meta.Label,
		Status:    "waiting",
		StartedAt: now,
		Message:   "请在弹出的官方 Gemini 窗口中完成 Google 登录...",
	}
	m.emit("login_state", m.loginState)
	m.emit("accounts_updated", nil)

	go m.watchLogin(wctx, meta.ID, cfg.GeminiRoamingDir)
	return meta, nil
}

func (m *Manager) watchLogin(ctx context.Context, accountID, roamingDir string) {
	ticker := time.NewTicker(1500 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(10 * time.Minute)
	defer timeout.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timeout.C:
			m.mu.Lock()
			if m.loginState.Active && m.loginState.AccountID == accountID {
				m.loginState.Active = false
				m.loginState.Status = "cancelled"
				m.loginState.Message = "登录监听已超时，可手动点击「保存当前登录态」"
				m.emit("login_state", m.loginState)
			}
			m.mu.Unlock()
			return
		case <-ticker.C:
			live := gemini.ReadActiveMeta(roamingDir)
			if live.GaiaID != "" {
				m.mu.Lock()
				if meta, err := m.readMetaLocked(accountID); err == nil {
					meta.GaiaID = live.GaiaID
					meta.LastAccountURL = live.LastAccountURL
					meta.HasSession = true
					_ = m.writeMetaLocked(meta)
				}
				m.loginState.Active = false
				m.loginState.Status = "detected"
				m.loginState.GaiaID = live.GaiaID
				m.loginState.Message = "已检测到新账号登录完成，点击确认或随时切换即可归档！"
				st := m.loginState
				m.mu.Unlock()
				m.emit("login_state", st)
				m.emit("accounts_updated", nil)
				return
			}
		}
	}
}

func (m *Manager) CompleteLoginFlow() (AccountMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelLoginLocked()
	cfg := m.store.Get()
	id := cfg.ActiveAccountID
	if id == "" {
		return AccountMeta{}, errors.New("no active account slot")
	}
	wasRunning := m.stopGeminiIfRunningLocked(context.Background(), cfg)
	if err := m.saveLiveIntoSlotLocked(cfg, id); err != nil {
		if wasRunning {
			if meta, mErr := m.readMetaLocked(id); mErr == nil {
				m.restartGeminiLocked(cfg, m.effectiveProxyLocked(meta))
			}
		}
		return AccountMeta{}, err
	}
	meta, err := m.readMetaLocked(id)
	if err != nil {
		return AccountMeta{}, err
	}
	if wasRunning {
		m.restartGeminiLocked(cfg, m.effectiveProxyLocked(meta))
	}
	meta.IsActive = true
	m.loginState = LoginFlowState{Active: false, AccountID: id, Label: meta.Label, Status: "completed", GaiaID: meta.GaiaID, Message: "已保存账号快照"}
	m.emit("login_state", m.loginState)
	m.emit("accounts_updated", nil)
	return meta, nil
}

func (m *Manager) CancelLoginFlow() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelLoginLocked()
	m.loginState = LoginFlowState{Active: false, Status: "cancelled"}
	m.emit("login_state", m.loginState)
}

func (m *Manager) GetLoginState() LoginFlowState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loginState
}

func (m *Manager) SaveActiveSnapshot() (AccountMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.store.Get()
	if cfg.ActiveAccountID == "" {
		return AccountMeta{}, errors.New("no active account")
	}
	wasRunning := m.stopGeminiIfRunningLocked(context.Background(), cfg)
	if err := m.saveLiveIntoSlotLocked(cfg, cfg.ActiveAccountID); err != nil {
		if wasRunning {
			if meta, mErr := m.readMetaLocked(cfg.ActiveAccountID); mErr == nil {
				m.restartGeminiLocked(cfg, m.effectiveProxyLocked(meta))
			}
		}
		return AccountMeta{}, err
	}
	meta, err := m.readMetaLocked(cfg.ActiveAccountID)
	if err != nil {
		return AccountMeta{}, err
	}
	if wasRunning {
		m.restartGeminiLocked(cfg, m.effectiveProxyLocked(meta))
	}
	meta.IsActive = true
	m.emit("accounts_updated", nil)
	return meta, nil
}

func (m *Manager) stopGeminiIfRunningLocked(ctx context.Context, cfg config.Config) bool {
	procs, err := gemini.ListTargetProcesses(cfg.TargetProcesses)
	if err != nil || len(procs) == 0 {
		return false
	}
	_ = gemini.StopGraceful(ctx, cfg.TargetProcesses, cfg.GeminiRoamingDir, 8*time.Second)
	return true
}

func (m *Manager) restartGeminiLocked(cfg config.Config, proxy config.ProxyConfig) {
	proxyURL := ""
	if proxy.Enabled {
		proxyURL = proxy.URL()
	}
	_ = gemini.Start(cfg.GeminiExePath, proxyURL)
}

func (m *Manager) ExportArchive(id, dstZip string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.store.Get()
	if cfg.ActiveAccountID == id {
		_ = m.saveLiveIntoSlotLocked(cfg, id)
	}
	slot := m.slotDir(id)
	if !dirExists(slot) {
		return fmt.Errorf("account not found: %s", id)
	}
	if err := os.MkdirAll(filepath.Dir(dstZip), 0o700); err != nil {
		return err
	}
	f, err := os.Create(dstZip)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	defer zw.Close()
	return filepath.Walk(slot, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, err := filepath.Rel(slot, path)
		if err != nil {
			return err
		}
		w, err := zw.Create(filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(w, src)
		return err
	})
}

func (m *Manager) ImportArchive(srcZip, label string) (AccountMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	zr, err := zip.OpenReader(srcZip)
	if err != nil {
		return AccountMeta{}, err
	}
	defer zr.Close()
	id := fmt.Sprintf("acc-%s", config.GenerateToken(6))
	slot := m.slotDir(id)
	if err := os.MkdirAll(slot, 0o700); err != nil {
		return AccountMeta{}, err
	}
	cleanSlot := filepath.Clean(slot) + string(os.PathSeparator)
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		target := filepath.Join(slot, filepath.FromSlash(f.Name))
		if !strings.HasPrefix(filepath.Clean(target), cleanSlot) {
			_ = os.RemoveAll(slot)
			return AccountMeta{}, fmt.Errorf("unsafe zip entry: %s", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return AccountMeta{}, err
		}
		rc, err := f.Open()
		if err != nil {
			return AccountMeta{}, err
		}
		out, err := os.Create(target)
		if err != nil {
			_ = rc.Close()
			return AccountMeta{}, err
		}
		_, err = io.Copy(out, rc)
		_ = out.Close()
		_ = rc.Close()
		if err != nil {
			return AccountMeta{}, err
		}
	}
	meta, err := m.readMetaLocked(id)
	if err != nil {
		now := time.Now().Format(time.RFC3339)
		meta = AccountMeta{ID: id, Label: "导入账号", Color: "#f59e0b", CreatedAt: now, LastUsedAt: now}
	}
	meta.ID = id
	if strings.TrimSpace(label) != "" {
		meta.Label = strings.TrimSpace(label)
	}
	meta.SnapshotBytes = dirSize(slot)
	meta.IsActive = false
	if err := m.writeMetaLocked(meta); err != nil {
		return AccountMeta{}, err
	}
	m.emit("accounts_updated", nil)
	return meta, nil
}

func (m *Manager) cancelLoginLocked() {
	if m.loginCancel != nil {
		m.loginCancel()
		m.loginCancel = nil
	}
}

func (m *Manager) effectiveProxyLocked(meta AccountMeta) config.ProxyConfig {
	if meta.ProxyOverride != nil && meta.ProxyOverride.Validate() == nil {
		return *meta.ProxyOverride
	}
	return m.store.Get().DefaultProxy
}

func (m *Manager) saveLiveIntoSlotLocked(cfg config.Config, id string) error {
	slot := m.slotDir(id)
	staging := slot + ".staging"
	_ = os.RemoveAll(staging)
	if err := m.saveLiveToDirLocked(cfg, staging); err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	// Replace roaming & local_config atomically while keeping meta.json
	for _, sub := range []string{"roaming", "local_config"} {
		dst := filepath.Join(slot, sub)
		src := filepath.Join(staging, sub)
		_ = os.RemoveAll(dst)
		if dirExists(src) {
			if err := os.Rename(src, dst); err != nil {
				if err := copyDirFiltered(src, dst, false); err != nil {
					_ = os.RemoveAll(staging)
					return err
				}
			}
		}
	}
	_ = os.RemoveAll(staging)
	meta, err := m.readMetaLocked(id)
	if err == nil {
		live := gemini.ReadActiveMeta(cfg.GeminiRoamingDir)
		if live.GaiaID != "" {
			meta.GaiaID = live.GaiaID
		}
		if live.LastAccountURL != "" {
			meta.LastAccountURL = live.LastAccountURL
		}
		meta.HasSession = live.HasSession
		meta.SnapshotBytes = dirSize(slot)
		meta.LastUsedAt = time.Now().Format(time.RFC3339)
		_ = m.writeMetaLocked(meta)
	}
	return nil
}

func (m *Manager) saveLiveToDirLocked(cfg config.Config, dstRoot string) error {
	_ = os.RemoveAll(dstRoot)
	roamDst := filepath.Join(dstRoot, "roaming")
	cfgDst := filepath.Join(dstRoot, "local_config")
	if err := os.MkdirAll(roamDst, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(cfgDst, 0o700); err != nil {
		return err
	}
	if dirExists(cfg.GeminiRoamingDir) {
		if err := copyDirFiltered(cfg.GeminiRoamingDir, roamDst, true); err != nil {
			return err
		}
	}
	if dirExists(cfg.GeminiLocalConfigDir) {
		if err := copyDirFiltered(cfg.GeminiLocalConfigDir, cfgDst, false); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) applySlotToLiveLocked(cfg config.Config, slotDir string, preservedPrefs map[string]any) error {
	if err := clearSessionDirs(cfg.GeminiRoamingDir); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.GeminiRoamingDir, 0o700); err != nil {
		return err
	}
	roamSrc := filepath.Join(slotDir, "roaming")
	if dirExists(roamSrc) {
		if err := copyDirFiltered(roamSrc, cfg.GeminiRoamingDir, false); err != nil {
			return err
		}
	}
	if len(preservedPrefs) > 0 {
		settingsPath := filepath.Join(cfg.GeminiRoamingDir, "settings.json")
		merged := map[string]any{}
		if b, err := os.ReadFile(settingsPath); err == nil {
			_ = json.Unmarshal(b, &merged)
		}
		for k, v := range preservedPrefs {
			merged[k] = v
		}
		_ = config.WriteJSONAtomic(settingsPath, merged, 0o600)
	}
	_ = os.RemoveAll(cfg.GeminiLocalConfigDir)
	if err := os.MkdirAll(cfg.GeminiLocalConfigDir, 0o700); err != nil {
		return err
	}
	cfgSrc := filepath.Join(slotDir, "local_config")
	if dirExists(cfgSrc) {
		if err := copyDirFiltered(cfgSrc, cfg.GeminiLocalConfigDir, false); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) readMetaLocked(id string) (AccountMeta, error) {
	var meta AccountMeta
	b, err := os.ReadFile(filepath.Join(m.slotDir(id), "meta.json"))
	if err != nil {
		return meta, err
	}
	err = json.Unmarshal(b, &meta)
	return meta, err
}

func (m *Manager) writeMetaLocked(meta AccountMeta) error {
	return config.WriteJSONAtomic(filepath.Join(m.slotDir(meta.ID), "meta.json"), meta, 0o600)
}

func (m *Manager) writeJournalLocked(j Journal) error {
	return config.WriteJSONAtomic(m.journalPath(), j, 0o600)
}

func (m *Manager) emit(event string, payload any) {
	if m.onEvent != nil {
		m.onEvent(event, payload)
	}
}

func clearSessionDirs(roamingDir string) error {
	entries, err := os.ReadDir(roamingDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		low := strings.ToLower(e.Name())
		// Preserve heavy GPU/Shader caches on disk to keep cold launch fast
		if low == "gpucache" || low == "grshadercache" || low == "shadercache" || low == "dawngraphitecache" || low == "dawnwebgpucache" {
			continue
		}
		_ = os.RemoveAll(filepath.Join(roamingDir, e.Name()))
	}
	return nil
}

func readPreservedSettings(path string) map[string]any {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	out := make(map[string]any)
	for _, k := range preservedSettingsKeys {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

func copyDirFiltered(src, dst string, filterCaches bool) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // tolerate vanished temp files
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return nil
		}
		if filterCaches {
			firstSeg := strings.ToLower(strings.Split(filepath.ToSlash(rel), "/")[0])
			if excludedRoamingNames[firstSeg] {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		if !info.IsDir() && excludedBaseNames[strings.ToLower(info.Name())] {
			return nil
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		err = copyFile(path, target)
		if err != nil && isTransientLockErr(err) && isTransientFileName(info.Name()) {
			return nil
		}
		return err
	})
}

func isTransientLockErr(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == windows.ERROR_LOCK_VIOLATION || errno == windows.ERROR_SHARING_VIOLATION
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "another process has locked") || strings.Contains(msg, "being used by another process")
}

func isTransientFileName(name string) bool {
	low := strings.ToLower(name)
	return low == "log" || low == "log.old" || strings.HasSuffix(low, ".log") || strings.HasSuffix(low, "-journal") || strings.HasSuffix(low, "-wal") || strings.HasSuffix(low, "-shm")
}

func openSharedRead(path string) (*os.File, error) {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(
		p16,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := openSharedRead(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func dirSize(root string) int64 {
	var total int64
	_ = filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}
