package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"gemini-cockpit/internal/config"
)

type ToolHandler func(ctx context.Context, name string, args map[string]any) (any, error)

type Server struct {
	handler ToolHandler
}

func NewServer(handler ToolHandler) *Server {
	return &Server{handler: handler}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func ToolDefinitions() []ToolDef {
	return []ToolDef{
		{
			Name:        "cockpit_status",
			Description: "Get Gemini Desktop Cockpit status: installed Gemini version, running PIDs, active account metadata (no secrets), per-app proxy engine status, and LAN mode status.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:        "list_accounts",
			Description: "List all managed Gemini Desktop account slots (id, label, color, gaia_id, has_session, is_active, proxy_override, last_used_at). Never returns cookies or tokens.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:        "switch_account",
			Description: "Transactionally hot-switch the official Gemini Desktop client to another saved account slot and optionally restart Gemini.exe.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"account": map[string]any{"type": "string", "description": "Account ID or label"},
					"restart": map[string]any{"type": "boolean", "description": "Whether to restart Gemini.exe after switching (default true)"},
				},
				"required": []string{"account"},
			},
		},
		{
			Name:        "control_gemini",
			Description: "Start, stop, or restart the official Gemini Windows desktop client.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{"type": "string", "enum": []string{"start", "stop", "restart"}},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "proxy_control",
			Description: "Inspect, start, stop, test, or update the WinDivert per-app proxy engine and upstream HTTP/SOCKS5 proxy settings.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{"type": "string", "enum": []string{"status", "start", "stop", "test", "set_upstream"}},
					"scheme": map[string]any{"type": "string", "enum": []string{"http", "socks5"}},
					"host":   map[string]any{"type": "string"},
					"port":   map[string]any{"type": "integer"},
				},
				"required": []string{"action"},
			},
		},
	}
}

func (s *Server) HandleJSONRPC(ctx context.Context, raw []byte) ([]byte, bool) {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		b, _ := json.Marshal(rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: "parse error"},
		})
		return b, true
	}
	isNotification := len(req.ID) == 0 || string(bytes.TrimSpace(req.ID)) == "null"
	var resp rpcResponse
	resp.JSONRPC = "2.0"
	resp.ID = req.ID

	switch req.Method {
	case "initialize":
		proto := "2025-03-26"
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "2024-11-05" || p.ProtocolVersion == "2025-03-26" {
			proto = p.ProtocolVersion
		}
		resp.Result = map[string]any{
			"protocolVersion": proto,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{
				"name":    "gemini-cockpit",
				"version": "0.1.0",
			},
		}
	case "notifications/initialized", "initialized":
		return nil, false
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": ToolDefinitions()}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = &rpcError{Code: -32602, Message: "invalid params"}
			break
		}
		if p.Arguments == nil {
			p.Arguments = map[string]any{}
		}
		result, err := s.handler(ctx, p.Name, p.Arguments)
		if err != nil {
			resp.Result = map[string]any{
				"isError": true,
				"content": []map[string]any{{"type": "text", "text": err.Error()}},
			}
			break
		}
		txt, _ := json.MarshalIndent(result, "", "  ")
		resp.Result = map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(txt)}},
		}
	default:
		if isNotification {
			return nil, false
		}
		resp.Error = &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)}
	}
	if isNotification {
		return nil, false
	}
	out, _ := json.Marshal(resp)
	return out, true
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"use POST for MCP Streamable HTTP JSON-RPC"}`))
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	out, hasResp := s.HandleJSONRPC(r.Context(), body)
	if !hasResp {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

// ServeStdio bridges stdio JSON-RPC messages either to the running local daemon HTTP /mcp
// endpoint or directly to the provided fallback local Server.
func ServeStdio(ctx context.Context, fallback *Server) error {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	client := &http.Client{Timeout: 30 * time.Second}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		// Try forwarding to active daemon first so GUI & tray stay synchronized.
		if respBytes, ok := tryForwardToDaemon(ctx, client, []byte(line)); ok {
			if len(respBytes) > 0 {
				_, _ = fmt.Fprintln(os.Stdout, string(respBytes))
			}
			continue
		}
		if fallback == nil {
			continue
		}
		out, hasResp := fallback.HandleJSONRPC(ctx, []byte(line))
		if hasResp && len(out) > 0 {
			_, _ = fmt.Fprintln(os.Stdout, string(out))
		}
	}
	return scanner.Err()
}

func tryForwardToDaemon(ctx context.Context, client *http.Client, payload []byte) ([]byte, bool) {
	rt, err := config.ReadRuntime()
	if err != nil || rt.APIPort <= 0 || rt.Token == "" {
		return nil, false
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/mcp", rt.APIPort)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+rt.Token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusAccepted {
		return nil, true
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, false
	}
	return bytes.TrimSpace(b), true
}
