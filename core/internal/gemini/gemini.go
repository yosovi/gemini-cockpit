package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type InstallInfo struct {
	ExePath        string `json:"exe_path"`
	VersionDir     string `json:"version_dir"`
	Version        string `json:"version"`
	Exists         bool   `json:"exists"`
	HasAsarBackup  bool   `json:"has_asar_backup"`
}

type ProcessInfo struct {
	PID        uint32 `json:"pid"`
	ParentPID  uint32 `json:"parent_pid"`
	Name       string `json:"name"`
	ImagePath  string `json:"image_path,omitempty"`
}

type ActiveAccountMeta struct {
	GaiaID         string `json:"gaia_id"`
	LastAccountURL string `json:"last_account_url"`
	HasCookies     bool   `json:"has_cookies"`
	CookiesSize    int64  `json:"cookies_size"`
	HasSession     bool   `json:"has_session"`
}

var (
	gaiaIDPattern = regexp.MustCompile(`^\d{10,}$`)
	versionRegex  = regexp.MustCompile(`^app-(\d+)\.(\d+)\.(\d+)`)
)

func DetectInstall(configuredPath string) InstallInfo {
	exe := strings.TrimSpace(configuredPath)
	if exe == "" {
		local := os.Getenv("LOCALAPPDATA")
		exe = filepath.Join(local, "Google", "Gemini", "Gemini.exe")
	}
	info := InstallInfo{ExePath: exe}
	if st, err := os.Stat(exe); err == nil && !st.IsDir() {
		info.Exists = true
	}

	root := filepath.Dir(exe)
	if strings.HasPrefix(strings.ToLower(filepath.Base(root)), "app-") {
		info.VersionDir = root
		info.Version = strings.TrimPrefix(filepath.Base(root), "app-")
		root = filepath.Dir(root)
	} else {
		entries, err := os.ReadDir(root)
		if err == nil {
			var vers []string
			for _, e := range entries {
				if e.IsDir() && strings.HasPrefix(strings.ToLower(e.Name()), "app-") {
					vers = append(vers, e.Name())
				}
			}
			sort.Slice(vers, func(i, j int) bool {
				return compareAppDirVersion(vers[i], vers[j]) > 0
			})
			if len(vers) > 0 {
				info.VersionDir = filepath.Join(root, vers[0])
				info.Version = strings.TrimPrefix(vers[0], "app-")
				if !info.Exists {
					cand := filepath.Join(info.VersionDir, "Gemini.exe")
					if st, err := os.Stat(cand); err == nil && !st.IsDir() {
						info.ExePath = cand
						info.Exists = true
					}
				}
			}
		}
	}

	if info.VersionDir != "" {
		matches, err := filepath.Glob(filepath.Join(info.VersionDir, "resources", "app.asar.bak*"))
		if err == nil && len(matches) > 0 {
			info.HasAsarBackup = true
		}
	}
	return info
}

func compareAppDirVersion(a, b string) int {
	ma := versionRegex.FindStringSubmatch(strings.ToLower(a))
	mb := versionRegex.FindStringSubmatch(strings.ToLower(b))
	if ma == nil || mb == nil {
		return strings.Compare(a, b)
	}
	for i := 1; i <= 3; i++ {
		va, _ := strconv.Atoi(ma[i])
		vb, _ := strconv.Atoi(mb[i])
		if va != vb {
			if va > vb {
				return 1
			}
			return -1
		}
	}
	return strings.Compare(a, b)
}

func ListAllProcesses() ([]ProcessInfo, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snap)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return nil, err
	}
	var out []ProcessInfo
	for {
		name := windows.UTF16ToString(entry.ExeFile[:])
		out = append(out, ProcessInfo{
			PID:       entry.ProcessID,
			ParentPID: entry.ParentProcessID,
			Name:      name,
		})
		if err := windows.Process32Next(snap, &entry); err != nil {
			break
		}
	}
	return out, nil
}

func ListTargetProcesses(targetNames []string) ([]ProcessInfo, error) {
	all, err := ListAllProcesses()
	if err != nil {
		return nil, err
	}
	nameSet := make(map[string]struct{}, len(targetNames))
	for _, n := range targetNames {
		if t := strings.ToLower(strings.TrimSpace(n)); t != "" {
			nameSet[t] = struct{}{}
		}
	}

	matchedPIDs := make(map[uint32]ProcessInfo)
	for _, p := range all {
		if _, ok := nameSet[strings.ToLower(p.Name)]; ok {
			p.ImagePath = queryImagePath(p.PID)
			matchedPIDs[p.PID] = p
		}
	}
	// Expand one level at a time to include child processes spawned by Gemini.
	changed := true
	for changed {
		changed = false
		for _, p := range all {
			if _, exists := matchedPIDs[p.PID]; exists {
				continue
			}
			if _, isParent := matchedPIDs[p.ParentPID]; isParent && p.PID != 0 && p.PID != uint32(os.Getpid()) {
				p.ImagePath = queryImagePath(p.PID)
				matchedPIDs[p.PID] = p
				changed = true
			}
		}
	}

	out := make([]ProcessInfo, 0, len(matchedPIDs))
	for _, p := range matchedPIDs {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, nil
}

func queryImagePath(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 1024)
	sz := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &sz); err != nil {
		return ""
	}
	return windows.UTF16ToString(buf[:sz])
}

func StopGraceful(ctx context.Context, targetNames []string, roamingDir string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 6 * time.Second
	}
	procs, err := ListTargetProcesses(targetNames)
	if err != nil {
		return err
	}
	if len(procs) == 0 {
		return waitLockfileFree(ctx, roamingDir, 1500*time.Millisecond)
	}

	// Graceful close via taskkill (no /F) first
	seenNames := map[string]struct{}{}
	for _, p := range procs {
		low := strings.ToLower(p.Name)
		if _, ok := seenNames[low]; ok {
			continue
		}
		seenNames[low] = struct{}{}
		cmd := exec.CommandContext(ctx, "taskkill", "/IM", p.Name)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		_ = cmd.Run()
	}

	deadline := time.Now().Add(timeout / 2)
	for time.Now().Before(deadline) {
		rem, _ := ListTargetProcesses(targetNames)
		if len(rem) == 0 {
			return waitLockfileFree(ctx, roamingDir, timeout/2)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}

	// Force terminate lingering target processes
	rem, _ := ListTargetProcesses(targetNames)
	for _, p := range rem {
		h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, p.PID)
		if err == nil {
			_ = windows.TerminateProcess(h, 1)
			_ = windows.CloseHandle(h)
		}
	}

	killDeadline := time.Now().Add(timeout / 2)
	for time.Now().Before(killDeadline) {
		left, _ := ListTargetProcesses(targetNames)
		if len(left) == 0 {
			return waitLockfileFree(ctx, roamingDir, 2*time.Second)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	return errors.New("timed out waiting for Gemini processes to exit")
}

func waitLockfileFree(ctx context.Context, roamingDir string, timeout time.Duration) error {
	if roamingDir == "" {
		return nil
	}
	lockPath := filepath.Join(roamingDir, "lockfile")
	deadline := time.Now().Add(timeout)
	for {
		_, err := os.Stat(lockPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		// Try opening exclusively to detect stale lockfile
		f, openErr := os.OpenFile(lockPath, os.O_RDWR, 0)
		if openErr == nil {
			_ = f.Close()
			_ = os.Remove(lockPath)
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("roaming lockfile still held: %s", lockPath)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func Start(exePath string, proxyURL string) error {
	info := DetectInstall(exePath)
	if !info.Exists {
		return fmt.Errorf("Gemini executable not found: %s", exePath)
	}
	cmd := exec.Command(info.ExePath)
	cmd.Dir = filepath.Dir(info.ExePath)
	env := os.Environ()
	if proxyURL != "" {
		filtered := make([]string, 0, len(env)+8)
		drop := map[string]bool{
			"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true,
			"http_proxy": true, "https_proxy": true, "all_proxy": true,
			"NO_PROXY": true, "no_proxy": true,
			"GRPC_PROXY": true, "grpc_proxy": true,
		}
		for _, kv := range env {
			k := kv
			if idx := strings.IndexByte(kv, '='); idx > 0 {
				k = kv[:idx]
			}
			if !drop[k] {
				filtered = append(filtered, kv)
			}
		}
		filtered = append(filtered,
			"HTTP_PROXY="+proxyURL,
			"HTTPS_PROXY="+proxyURL,
			"ALL_PROXY="+proxyURL,
			"http_proxy="+proxyURL,
			"https_proxy="+proxyURL,
			"all_proxy="+proxyURL,
			"NO_PROXY=localhost,127.0.0.1,::1",
			"no_proxy=localhost,127.0.0.1,::1",
		)
		cmd.Env = filtered
	}
	// Detach cleanly so stopping Cockpit never kills user's Gemini window unexpectedly
	const detachedProcess = 0x00000008
	const createNewProcessGroup = 0x00000200
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: detachedProcess | createNewProcessGroup,
	}
	return cmd.Start()
}

func ReadActiveMeta(roamingDir string) ActiveAccountMeta {
	meta := ActiveAccountMeta{}
	if roamingDir == "" {
		return meta
	}
	activeFile := filepath.Join(roamingDir, "flags", "active_account.json")
	if b, err := os.ReadFile(activeFile); err == nil {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			for _, k := range []string{"activeAccountId", "gaiaId", "active_account_id"} {
				if v, ok := m[k].(string); ok {
					v = strings.TrimSpace(v)
					if gaiaIDPattern.MatchString(v) {
						meta.GaiaID = v
						break
					}
				}
			}
		}
	}
	settingsFile := filepath.Join(roamingDir, "settings.json")
	if b, err := os.ReadFile(settingsFile); err == nil {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			if u, ok := m["lastAccountUrl"].(string); ok {
				meta.LastAccountURL = u
			}
		}
	}
	cookiesFile := filepath.Join(roamingDir, "Network", "Cookies")
	if st, err := os.Stat(cookiesFile); err == nil && !st.IsDir() {
		meta.HasCookies = true
		meta.CookiesSize = st.Size()
	}
	meta.HasSession = meta.GaiaID != "" || (meta.HasCookies && meta.CookiesSize > 24576)
	return meta
}
