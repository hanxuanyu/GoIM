package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPImportHTTPAndWrapper(t *testing.T) {
	value := t.Name()
	object, _ := json.Marshal(map[string]any{"type": "http", "url": "http://127.0.0.1:5225/mcp", "headers": map[string]string{"Authorization": "Bearer " + value}})
	for _, raw := range []string{string(object), "```json\n" + string(object) + "\n```", `{"mcpServers":{"local":` + string(object) + `}}`} {
		server, values, err := ParseMCPImport(raw)
		if err != nil || server.URL != "http://127.0.0.1:5225/mcp" || len(server.Headers) != 1 || len(values) != 1 || values[0].Value != "Bearer "+value {
			t.Fatal("import failed", err)
		}
		serialized, _ := json.Marshal(server)
		if strings.Contains(string(serialized), value) {
			t.Fatal("literal header exposed in config")
		}
	}
}

func TestMCPImportRejectsUnsupportedOrAmbiguousConfiguration(t *testing.T) {
	for _, raw := range []string{`{"type":"stdio","command":"sh"}`, `{"url":"http://localhost/mcp","headers":{"x":"a","X":"b"}}`, `{"mcpServers":{"a":{},"b":{}}}`, `{"url":"http://localhost/mcp","unknown":"value"}`, `{"url":"file:///tmp/mcp"}`, `{"type":"sse","url":"https://example.invalid/sse"}`} {
		if _, _, err := ParseMCPImport(raw); err == nil {
			t.Fatal("invalid import accepted")
		}
	}
}

func TestMCPImportCommonHostConfiguration(t *testing.T) {
	raw := `{"mcpServers":{"motty":{"type":"http","url":"http://127.0.0.1:5225/mcp","headers":{"Authorization":"Bearer secret"}}}}`
	server, values, err := ParseMCPImport(raw)
	if err != nil || server.Name != "motty" || server.URL != "http://127.0.0.1:5225/mcp" || len(values) != 1 || values[0].Name != "Authorization" {
		t.Fatal("common host import failed", server, err)
	}
}
