package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"gemini-cockpit/internal/account"
	"gemini-cockpit/internal/config"
	"gemini-cockpit/internal/netproxy"
)

func TestMCPAndLANAuth(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("GEMINI_COCKPIT_DATA_DIR", filepath.Join(tmp, "cockpit"))

	store, err := config.LoadStore()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = store.Update(func(c *config.Config) error {
		c.LAN.Enabled = true
		c.LAN.PIN = "654321"
		return nil
	})
	cfg := store.Get()
	proxy := netproxy.NewEngine(store, nil)
	mgr := account.NewManager(store, nil, nil)
	srv := NewServer(store, mgr, proxy)

	// 1) Local MCP requires Bearer token
	mcpPayload := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(mcpPayload))
	w := httptest.NewRecorder()
	srv.LocalHandler().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", w.Code)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(mcpPayload))
	req2.Header.Set("Authorization", "Bearer "+cfg.APIToken)
	w2 := httptest.NewRecorder()
	srv.LocalHandler().ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid Bearer token, got %d (%s)", w2.Code, w2.Body.String())
	}
	var rpc struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &rpc); err != nil {
		t.Fatal(err)
	}
	if len(rpc.Result.Tools) != 5 {
		t.Fatalf("expected 5 MCP tools, got %d", len(rpc.Result.Tools))
	}

	// 2) MCP tools/call cockpit_status works
	callPayload := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cockpit_status","arguments":{}}}`
	req3 := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(callPayload))
	req3.Header.Set("Authorization", "Bearer "+cfg.APIToken)
	w3 := httptest.NewRecorder()
	srv.LocalHandler().ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK || !bytes.Contains(w3.Body.Bytes(), []byte("windivert_ready")) {
		t.Fatalf("unexpected cockpit_status MCP reply: code=%d body=%s", w3.Code, w3.Body.String())
	}

	// 3) LAN handler rejects wrong PIN, accepts valid PIN, forbids delete
	lanBad := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	lanBad.Header.Set("X-Cockpit-Pin", "000000")
	wb := httptest.NewRecorder()
	srv.LANHandler().ServeHTTP(wb, lanBad)
	if wb.Code != http.StatusUnauthorized {
		t.Fatalf("LAN should reject bad PIN, got %d", wb.Code)
	}

	lanOK := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	lanOK.Header.Set("X-Cockpit-Pin", "654321")
	wo := httptest.NewRecorder()
	srv.LANHandler().ServeHTTP(wo, lanOK)
	if wo.Code != http.StatusOK {
		t.Fatalf("LAN should accept valid PIN, got %d", wo.Code)
	}

	lanDel := httptest.NewRequest(http.MethodDelete, "/api/accounts/acc-123", nil)
	lanDel.Header.Set("X-Cockpit-Pin", "654321")
	wd := httptest.NewRecorder()
	srv.LANHandler().ServeHTTP(wd, lanDel)
	if wd.Code != http.StatusForbidden {
		t.Fatalf("LAN should forbid account delete, got %d", wd.Code)
	}
}
