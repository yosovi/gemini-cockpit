package account

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"gemini-cockpit/internal/config"
)

func TestTransactionalSwitchAndRollbackRecovery(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("GEMINI_COCKPIT_DATA_DIR", filepath.Join(tmp, "cockpit"))

	roaming := filepath.Join(tmp, "roaming")
	localCfg := filepath.Join(tmp, "local_config")
	_ = os.MkdirAll(filepath.Join(roaming, "Network"), 0o700)
	_ = os.MkdirAll(filepath.Join(roaming, "Cache"), 0o700)
	_ = os.MkdirAll(filepath.Join(roaming, "flags"), 0o700)
	_ = os.MkdirAll(localCfg, 0o700)

	// Populate Account A live state
	_ = os.WriteFile(filepath.Join(roaming, "Network", "Cookies"), []byte("cookie-A"), 0o600)
	_ = os.MkdirAll(filepath.Join(roaming, "Extension State"), 0o700)
	_ = os.WriteFile(filepath.Join(roaming, "Extension State", "LOCK"), []byte("locked"), 0o600)
	_ = os.WriteFile(filepath.Join(roaming, "Cache", "big.bin"), []byte("cache-should-skip"), 0o600)
	_ = os.WriteFile(filepath.Join(roaming, "flags", "active_account.json"), []byte(`{"activeAccountId":"111111111111111111111"}`), 0o600)
	_ = os.WriteFile(filepath.Join(roaming, "settings.json"), []byte(`{"shortcut":"Alt+Shift+Z","lastAccountUrl":"https://gemini.google.com/u/0/app"}`), 0o600)
	_ = os.WriteFile(filepath.Join(localCfg, "keystore"), []byte("ks-A"), 0o600)

	store, err := config.LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = store.Update(func(c *config.Config) error {
		c.GeminiRoamingDir = roaming
		c.GeminiLocalConfigDir = localCfg
		c.TargetProcesses = []string{"nonexistent-test-gemini-proc.exe"}
		c.PreservePreferencesOnSwitch = true
		return nil
	})

	mgr := NewManager(store, nil, nil)
	accA, err := mgr.ImportCurrent("Account A", "#6366f1", "primary")
	if err != nil {
		t.Fatalf("ImportCurrent A: %v", err)
	}
	// Ensure Cache and nested LOCK files were excluded from snapshot
	if _, err := os.Stat(filepath.Join(mgr.slotDir(accA.ID), "roaming", "Cache")); err == nil {
		t.Fatalf("expected Cache directory to be excluded from snapshot")
	}
	if _, err := os.Stat(filepath.Join(mgr.slotDir(accA.ID), "roaming", "Extension State", "LOCK")); err == nil {
		t.Fatalf("expected nested LOCK file to be excluded from snapshot")
	}

	// Simulate creating Account B by importing a separate state
	accBDir := filepath.Join(tmp, "fake_b")
	_ = os.MkdirAll(filepath.Join(accBDir, "Network"), 0o700)
	_ = os.MkdirAll(filepath.Join(accBDir, "flags"), 0o700)
	_ = os.WriteFile(filepath.Join(accBDir, "Network", "Cookies"), []byte("cookie-B"), 0o600)
	_ = os.WriteFile(filepath.Join(accBDir, "flags", "active_account.json"), []byte(`{"activeAccountId":"222222222222222222222"}`), 0o600)
	_ = os.WriteFile(filepath.Join(accBDir, "settings.json"), []byte(`{"shortcut":"Alt+Shift+G","lastAccountUrl":"https://gemini.google.com/u/1/app"}`), 0o600)
	_, _ = store.Update(func(c *config.Config) error {
		c.GeminiRoamingDir = accBDir
		return nil
	})
	_ = os.WriteFile(filepath.Join(localCfg, "keystore"), []byte("ks-B"), 0o600)
	accB, err := mgr.ImportCurrent("Account B", "#10b981", "work")
	if err != nil {
		t.Fatalf("ImportCurrent B: %v", err)
	}

	// Restore roaming path to live dir with Account A
	_, _ = store.Update(func(c *config.Config) error {
		c.GeminiRoamingDir = roaming
		c.ActiveAccountID = accA.ID
		return nil
	})
	_ = os.WriteFile(filepath.Join(localCfg, "keystore"), []byte("ks-A"), 0o600)

	// Switch A -> B without launching Gemini.exe
	if _, err := mgr.Switch(context.Background(), accB.ID, false); err != nil {
		t.Fatalf("Switch A->B: %v", err)
	}
	cookies, _ := os.ReadFile(filepath.Join(roaming, "Network", "Cookies"))
	ks, _ := os.ReadFile(filepath.Join(localCfg, "keystore"))
	if string(cookies) != "cookie-B" || string(ks) != "ks-B" {
		t.Fatalf("after switch A->B got cookies=%q ks=%q", cookies, ks)
	}
	// Verify shortcut preference preserved while account URL switched
	var settings map[string]any
	sb, _ := os.ReadFile(filepath.Join(roaming, "settings.json"))
	_ = json.Unmarshal(sb, &settings)
	if settings["shortcut"] != "Alt+Shift+Z" || settings["lastAccountUrl"] != "https://gemini.google.com/u/1/app" {
		t.Fatalf("settings merge failed: %v", settings)
	}

	// Switch back B -> A
	if _, err := mgr.Switch(context.Background(), accA.ID, false); err != nil {
		t.Fatalf("Switch B->A: %v", err)
	}
	cookies, _ = os.ReadFile(filepath.Join(roaming, "Network", "Cookies"))
	ks, _ = os.ReadFile(filepath.Join(localCfg, "keystore"))
	if string(cookies) != "cookie-A" || string(ks) != "ks-A" {
		t.Fatalf("after switch B->A got cookies=%q ks=%q", cookies, ks)
	}

	// Verify export/import roundtrip
	zipPath := filepath.Join(tmp, "export-a.zip")
	if err := mgr.ExportArchive(accA.ID, zipPath); err != nil {
		t.Fatalf("ExportArchive: %v", err)
	}
	imp, err := mgr.ImportArchive(zipPath, "Restored A")
	if err != nil || imp.Label != "Restored A" {
		t.Fatalf("ImportArchive: %v, meta=%+v", err, imp)
	}
}
