package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	DefaultAPIPort = 19840
	DefaultLANPort = 19841
)

type ProxyConfig struct {
	Enabled  bool   `json:"enabled"`
	Scheme   string `json:"scheme"` // "http" or "socks5"
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

func (p ProxyConfig) Validate() error {
	scheme := strings.ToLower(strings.TrimSpace(p.Scheme))
	if scheme != "http" && scheme != "socks5" {
		return fmt.Errorf("unsupported proxy scheme %q (expected http or socks5)", p.Scheme)
	}
	if strings.TrimSpace(p.Host) == "" {
		return errors.New("proxy host is required")
	}
	if p.Port < 1 || p.Port > 65535 {
		return fmt.Errorf("invalid proxy port %d", p.Port)
	}
	return nil
}

func (p ProxyConfig) URL() string {
	scheme := strings.ToLower(strings.TrimSpace(p.Scheme))
	if scheme == "" {
		scheme = "http"
	}
	host := strings.TrimSpace(p.Host)
	if host == "" {
		host = "127.0.0.1"
	}
	port := p.Port
	if port <= 0 {
		port = 7890
	}
	if p.Username != "" {
		return fmt.Sprintf("%s://%s:%s@%s:%d", scheme, p.Username, p.Password, host, port)
	}
	return fmt.Sprintf("%s://%s:%d", scheme, host, port)
}

func (p ProxyConfig) SafeURL() string {
	scheme := strings.ToLower(strings.TrimSpace(p.Scheme))
	if scheme == "" {
		scheme = "http"
	}
	host := strings.TrimSpace(p.Host)
	if host == "" {
		host = "127.0.0.1"
	}
	port := p.Port
	if port <= 0 {
		port = 7890
	}
	return fmt.Sprintf("%s://%s:%d", scheme, host, port)
}

type LANConfig struct {
	Enabled bool   `json:"enabled"`
	Port    int    `json:"port"`
	PIN     string `json:"pin"`
}

type Config struct {
	GeminiExePath              string      `json:"gemini_exe_path"`
	GeminiRoamingDir           string      `json:"gemini_roaming_dir"`
	GeminiLocalConfigDir       string      `json:"gemini_local_config_dir"`
	DefaultProxy               ProxyConfig `json:"default_proxy"`
	ProxyAutoStart             bool        `json:"proxy_auto_start"`
	PreservePreferencesOnSwitch bool       `json:"preserve_preferences_on_switch"`
	TargetProcesses            []string    `json:"target_processes"`
	APIPort                    int         `json:"api_port"`
	APIToken                   string      `json:"api_token"`
	LAN                        LANConfig   `json:"lan"`
	WinDivertDir               string      `json:"windivert_dir"`
	ActiveAccountID            string      `json:"active_account_id"`
}

type RuntimeInfo struct {
	PID     int    `json:"pid"`
	APIPort int    `json:"api_port"`
	Token   string `json:"token"`
	DataDir string `json:"data_dir"`
	IsAdmin bool   `json:"is_admin"`
}

func DataDir() string {
	if custom := strings.TrimSpace(os.Getenv("GEMINI_COCKPIT_DATA_DIR")); custom != "" {
		return custom
	}
	local := os.Getenv("LOCALAPPDATA")
	if local == "" {
		home, _ := os.UserHomeDir()
		local = filepath.Join(home, "AppData", "Local")
	}
	return filepath.Join(local, "GeminiCockpit")
}

func ConfigPath() string {
	return filepath.Join(DataDir(), "config.json")
}

func RuntimePath() string {
	return filepath.Join(DataDir(), "runtime.json")
}

func DefaultWinDivertDir() string {
	// 1) next to executable: <exeDir>\windivert\
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates := []string{
			filepath.Join(exeDir, "windivert"),
			filepath.Join(exeDir, "resources", "windivert"),
			filepath.Join(exeDir, "..", "assets", "windivert", "WinDivert-2.2.2-A", "x64"),
			filepath.Join(exeDir, "..", "..", "assets", "windivert", "WinDivert-2.2.2-A", "x64"),
		}
		for _, c := range candidates {
			if fileExists(filepath.Join(c, "WinDivert.dll")) && fileExists(filepath.Join(c, "WinDivert64.sys")) {
				abs, _ := filepath.Abs(c)
				return abs
			}
		}
	}
	// 2) working directory fallback for `go run`
	if wd, err := os.Getwd(); err == nil {
		candidates := []string{
			filepath.Join(wd, "assets", "windivert", "WinDivert-2.2.2-A", "x64"),
			filepath.Join(wd, "..", "assets", "windivert", "WinDivert-2.2.2-A", "x64"),
		}
		for _, c := range candidates {
			if fileExists(filepath.Join(c, "WinDivert.dll")) && fileExists(filepath.Join(c, "WinDivert64.sys")) {
				abs, _ := filepath.Abs(c)
				return abs
			}
		}
	}
	return filepath.Join(DataDir(), "windivert")
}

func DefaultConfig() Config {
	local := os.Getenv("LOCALAPPDATA")
	appData := os.Getenv("APPDATA")
	if local == "" {
		home, _ := os.UserHomeDir()
		local = filepath.Join(home, "AppData", "Local")
	}
	if appData == "" {
		home, _ := os.UserHomeDir()
		appData = filepath.Join(home, "AppData", "Roaming")
	}
	return Config{
		GeminiExePath:               filepath.Join(local, "Google", "Gemini", "Gemini.exe"),
		GeminiRoamingDir:            filepath.Join(appData, "Gemini"),
		GeminiLocalConfigDir:        filepath.Join(local, "Google", "Gemini", "Config"),
		DefaultProxy:                ProxyConfig{Enabled: true, Scheme: "http", Host: "127.0.0.1", Port: 7890},
		ProxyAutoStart:              true,
		PreservePreferencesOnSwitch: true,
		TargetProcesses:             []string{"Gemini.exe", "GeminiConnector.exe", "GeminiAppLauncher.exe"},
		APIPort:                     DefaultAPIPort,
		APIToken:                    GenerateToken(32),
		LAN:                         LANConfig{Enabled: false, Port: DefaultLANPort, PIN: GeneratePIN(6)},
		WinDivertDir:                DefaultWinDivertDir(),
	}
}

func GenerateToken(numBytes int) string {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("fallback-%d", os.Getpid())
	}
	return hex.EncodeToString(b)
}

func GeneratePIN(digits int) string {
	if digits < 4 {
		digits = 6
	}
	b := make([]byte, digits)
	if _, err := rand.Read(b); err != nil {
		return "246810"[:digits]
	}
	out := make([]byte, digits)
	for i := 0; i < digits; i++ {
		out[i] = '0' + (b[i] % 10)
	}
	return string(out)
}

type Store struct {
	mu   sync.RWMutex
	path string
	cfg  Config
}

func LoadStore() (*Store, error) {
	dir := DataDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	p := ConfigPath()
	cfg := DefaultConfig()
	if data, err := os.ReadFile(p); err == nil {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", p, err)
		}
		if cfg.APIToken == "" {
			cfg.APIToken = GenerateToken(32)
		}
		if cfg.APIPort <= 0 || cfg.APIPort > 65535 {
			cfg.APIPort = DefaultAPIPort
		}
		if cfg.LAN.Port <= 0 || cfg.LAN.Port > 65535 {
			cfg.LAN.Port = DefaultLANPort
		}
		if len(cfg.TargetProcesses) == 0 {
			cfg.TargetProcesses = []string{"Gemini.exe", "GeminiConnector.exe", "GeminiAppLauncher.exe"}
		}
		if cfg.WinDivertDir == "" || !fileExists(filepath.Join(cfg.WinDivertDir, "WinDivert.dll")) {
			cfg.WinDivertDir = DefaultWinDivertDir()
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	s := &Store{path: p, cfg: cfg}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.cfg
	cp.TargetProcesses = append([]string(nil), s.cfg.TargetProcesses...)
	return cp
}

func (s *Store) Update(fn func(*Config) error) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.cfg
	cp.TargetProcesses = append([]string(nil), s.cfg.TargetProcesses...)
	if err := fn(&cp); err != nil {
		return s.cfg, err
	}
	s.cfg = cp
	if err := s.saveLocked(); err != nil {
		return s.cfg, err
	}
	return cp, nil
}

func (s *Store) saveLocked() error {
	return WriteJSONAtomic(s.path, s.cfg, 0o600)
}

func WriteRuntime(info RuntimeInfo) error {
	if err := os.MkdirAll(DataDir(), 0o700); err != nil {
		return err
	}
	return WriteJSONAtomic(RuntimePath(), info, 0o600)
}

func ReadRuntime() (RuntimeInfo, error) {
	var info RuntimeInfo
	data, err := os.ReadFile(RuntimePath())
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return info, err
	}
	return info, nil
}

func RemoveRuntime() {
	_ = os.Remove(RuntimePath())
}

func WriteJSONAtomic(path string, v any, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
