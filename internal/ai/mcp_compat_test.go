package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"goim/internal/domain"
)

func TestMCPHTTPHeadersAndTrailingSlashSSECompatibility(t *testing.T) {
	token, session := unique(), unique()
	var calls, deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-Api-Key") != token {
			t.Error("missing authentication headers")
		}
		if r.URL.Path == "/mcp" {
			http.Redirect(w, r, "/mcp/", http.StatusTemporaryRedirect)
			return
		}
		if r.Method == http.MethodDelete {
			deletes.Add(1)
			w.WriteHeader(204)
			return
		}
		var request struct {
			ID     uint64          `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Error("invalid RPC")
			return
		}
		result := any(map[string]any{})
		switch request.Method {
		case "initialize":
			if !strings.Contains(string(request.Params), "2025-11-25") {
				t.Error("outdated initialization")
			}
			w.Header().Set("Mcp-Session-Id", session)
			result = map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}}}
		case "notifications/initialized":
			if r.Header.Get("Mcp-Protocol-Version") != "2025-11-25" || r.Header.Get("Mcp-Session-Id") != session {
				t.Error("missing negotiated session headers")
			}
			w.WriteHeader(202)
			return
		case "tools/list":
			w.Header().Set("Content-Type", "Text/Event-Stream; charset=utf-8")
			reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{"tools": []any{map[string]any{"name": "inspect"}}}})
			fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\nevent: message\ndata: %s", reply)
			return
		case "tools/call":
			calls.Add(1)
			result = map[string]any{"content": []any{map[string]string{"type": "text", "text": "done"}}}
		default:
			t.Error("unexpected method", request.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	defer server.Close()
	client := httpClient()
	defer client.CloseIdleConnections()
	m := &mcpClient{http: client, config: domain.AIMCPServer{Name: "compat", URL: server.URL + "/mcp"}, auth: http.Header{"Authorization": []string{"Bearer " + token}, "X-Api-Key": []string{token}}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tools, err := m.discoverCatalog(ctx)
	if err != nil || len(tools) != 1 {
		t.Fatal("discovery", err)
	}
	if calls.Load() != 0 || tools[0].auto {
		t.Fatal("discovery executed or authorized tool")
	}
	result, err := tools[0].call(ctx, "{}")
	if err != nil || !strings.Contains(result, "done") || calls.Load() != 1 {
		t.Fatal("tool continuation", err)
	}
	m.close()
	if deletes.Load() != 1 {
		t.Fatal("session not cleaned")
	}
}

func TestMCPHTTPDiagnosticsAndRedirectIsolation(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Store(true) }))
	defer target.Close()
	client := httpClient()
	defer client.CloseIdleConnections()
	for _, status := range []int{400, 401, 403, 404, 405, 406, 415, 429, 500, 307} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if status == 307 {
					w.Header().Set("Location", target.URL)
				}
				w.WriteHeader(status)
			}))
			defer server.Close()
			m := &mcpClient{http: client, config: domain.AIMCPServer{URL: server.URL}, auth: http.Header{"Authorization": []string{unique()}}}
			_, err := m.rpc(context.Background(), "initialize", nil, false)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprint(status)) || leaked.Load() {
				t.Fatal("diagnostics or redirect isolation failed", err)
			}
		})
	}
}

func TestMCPHeaderCredentialsStayOutOfConfigAndBindEndpoint(t *testing.T) {
	p := setupPair(t, "http://127.0.0.1:1")
	p.service.Close()
	secrets := &providerMemorySecrets{}
	replacement, err := New(Options{DataDir: p.receiver.DataDir(), Backend: p.receiver, Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	p.service = replacement
	t.Cleanup(replacement.Close)
	token := unique()
	server := domain.AIMCPServer{Name: "secured", URL: "https://tools.example.invalid/mcp", Headers: []domain.AIMCPHeader{{Name: "Authorization"}}}
	cfg := p.config
	cfg.Servers = []domain.AIMCPServer{server}
	version := replacement.AISnapshot().ConfigVersion
	replacement.SubmitAI(domain.AICommand{Kind: "configure", Config: cfg, Server: server, HeaderValues: []domain.AIMCPHeaderValue{{Name: "Authorization", Value: "Bearer " + token}}})
	await(t, "header saved", func() bool { return replacement.AISnapshot().ConfigVersion > version })
	headers, err := replacement.mcpHeaderValues(server, "", nil)
	if err != nil || headers.Get("Authorization") != "Bearer "+token {
		t.Fatal("header load", err)
	}
	data, err := os.ReadFile(filepath.Join(p.receiver.DataDir(), "ai", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, _ := json.Marshal(replacement.AISnapshot())
	if strings.Contains(string(data), token) || strings.Contains(string(snapshot), token) {
		t.Fatal("header leaked into disk state or snapshot")
	}
	server.URL = "https://other.example.invalid/mcp"
	if _, err := replacement.mcpHeaderValues(server, "", nil); err == nil {
		t.Fatal("credential forwarded to changed endpoint")
	}
	cfg.Servers = nil
	version = replacement.AISnapshot().ConfigVersion
	replacement.SubmitAI(domain.AICommand{Kind: "configure", Config: cfg})
	await(t, "server removed", func() bool {
		raw, _ := secrets.LoadMCP("secured")
		return replacement.AISnapshot().ConfigVersion > version && raw == ""
	})
}

func TestMCPHeaderValidationAndEnvironment(t *testing.T) {
	for _, name := range []string{"Host", "Accept", "Mcp-Session-Id", "MCP-Protocol-Version", "Bad Name", "Authorization\r\nX"} {
		if validateMCPHeaders([]domain.AIMCPHeader{{Name: name}}) == nil {
			t.Fatal("invalid header accepted", name)
		}
	}
	if validateMCPHeaders([]domain.AIMCPHeader{{Name: "x-key"}, {Name: "X-Key"}}) == nil {
		t.Fatal("duplicate headers")
	}
	t.Setenv("GOIM_TEST_MCP_HEADER", unique())
	s := &Service{}
	server := domain.AIMCPServer{Headers: []domain.AIMCPHeader{{Name: "Authorization", ValueEnv: "GOIM_TEST_MCP_HEADER", Prefix: "Bearer "}}}
	headers, err := s.mcpHeaderValues(server, "", nil)
	if err != nil || headers.Get("Authorization") != "Bearer "+os.Getenv("GOIM_TEST_MCP_HEADER") {
		t.Fatal("environment header", err)
	}
	t.Setenv("GOIM_TEST_MCP_HEADER", "bad\r\nheader")
	if _, err := s.mcpHeaderValues(server, "", nil); err == nil {
		t.Fatal("header injection accepted")
	}
}
