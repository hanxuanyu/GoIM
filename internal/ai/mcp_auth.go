package ai

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"

	"goim/internal/domain"
)

type MCPSecrets interface {
	LoadMCP(string) (string, error)
	StoreMCP(string, string) error
	DeleteMCP(string) error
}

type mcpCredential struct {
	Endpoint string
	Headers  map[string]string
}

func validateMCPHeaders(headers []domain.AIMCPHeader) error {
	if len(headers) > 16 {
		return errors.New("最多配置 16 个 HTTP Header")
	}
	seen := make(map[string]bool)
	for _, h := range headers {
		name := http.CanonicalHeaderKey(h.Name)
		if len(name) == 0 || len(name) > 100 || seen[name] {
			return errors.New("HTTP Header 名称为空、重复或过长")
		}
		for _, r := range name {
			if r > 127 || !strings.ContainsRune("!#$%&'*+-.^_`|~0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ", r) {
				return errors.New("HTTP Header 名称无效")
			}
		}
		seen[name] = true
		switch name {
		case "Host", "Content-Type", "Accept", "Content-Length", "Transfer-Encoding", "Connection", "Upgrade", "Trailer", "Te", "Keep-Alive", "Proxy-Authorization", "Proxy-Authenticate", "Mcp-Session-Id", "Mcp-Protocol-Version":
			return errors.New("HTTP Header 不能覆盖传输或 MCP 协议字段")
		}
		if h.ValueEnv != "" && !envName.MatchString(h.ValueEnv) {
			return errors.New("HTTP Header 环境变量名称无效")
		}
		if !validHeaderValue(h.Prefix) {
			return errors.New("HTTP Header 前缀无效")
		}
	}
	return nil
}

func validHeaderValue(value string) bool {
	if len(value) > 4096 {
		return false
	}
	for _, c := range []byte(value) {
		if c == 127 || c < 32 && c != '\t' {
			return false
		}
	}
	return true
}

func (s *Service) mcpHeaderValues(server domain.AIMCPServer, oldID string, edits []domain.AIMCPHeaderValue) (http.Header, error) {
	if err := validateMCPHeaders(server.Headers); err != nil {
		return nil, err
	}
	saved := make(map[string]string)
	if oldID == "" {
		oldID = server.Name
	}
	needsSaved := false
	for _, h := range server.Headers {
		if h.ValueEnv == "" {
			needsSaved = true
			break
		}
	}
	if store, ok := s.secrets.(MCPSecrets); ok && needsSaved {
		raw, err := store.LoadMCP(oldID)
		if err != nil {
			return nil, errors.New("无法读取 MCP Header 凭据")
		}
		if raw != "" {
			var credential mcpCredential
			if json.Unmarshal([]byte(raw), &credential) != nil {
				return nil, errors.New("MCP Header 凭据格式无效，请重新保存")
			}
			if credential.Endpoint == server.URL {
				if credential.Headers != nil {
					saved = credential.Headers
				}
			}
		}
	}
	if len(edits) > 16 {
		return nil, errors.New("HTTP Header 值过多")
	}
	for _, edit := range edits {
		if !validHeaderValue(edit.Value) {
			return nil, errors.New("HTTP Header 值包含无效字符或过长")
		}
		if edit.Value != "" {
			saved[http.CanonicalHeaderKey(edit.Name)] = edit.Value
		}
	}
	result := make(http.Header)
	for _, h := range server.Headers {
		name := http.CanonicalHeaderKey(h.Name)
		value := saved[name]
		if h.ValueEnv != "" {
			value = os.Getenv(h.ValueEnv)
		}
		if value == "" {
			return nil, errors.New("HTTP Header 缺少值，请填写凭据或检查环境变量")
		}
		value = h.Prefix + value
		if !validHeaderValue(value) {
			return nil, errors.New("HTTP Header 值包含无效字符或过长")
		}
		result.Set(name, value)
	}
	// Compatibility for existing configuration, overridden by an explicit header.
	if server.TokenEnv != "" && result.Get("Authorization") == "" {
		token := os.Getenv(server.TokenEnv)
		if token == "" || !validHeaderValue(token) {
			return nil, errors.New("MCP 凭据环境变量未设置或无效")
		}
		result.Set("Authorization", "Bearer "+token)
	}
	return result, nil
}

func (s *Service) saveMCPHeaders(c domain.AICommand) error {
	if c.Server.Name == "" {
		return nil
	}
	server := c.Server
	if !slices.ContainsFunc(c.Config.Servers, func(v domain.AIMCPServer) bool { return v.Name == server.Name && v.URL == server.URL }) {
		return errors.New("MCP Header 配置与服务不匹配")
	}
	literalsOnly := server
	literalsOnly.TokenEnv = ""
	literalsOnly.Headers = slices.DeleteFunc(slices.Clone(server.Headers), func(h domain.AIMCPHeader) bool { return h.ValueEnv != "" })
	headers, err := s.mcpHeaderValues(literalsOnly, c.ServerID, c.HeaderValues)
	if err != nil {
		return err
	}
	literals := make(map[string]string)
	for _, h := range server.Headers {
		if h.ValueEnv == "" {
			literals[http.CanonicalHeaderKey(h.Name)] = strings.TrimPrefix(headers.Get(h.Name), h.Prefix)
		}
	}
	if len(literals) == 0 {
		if store, ok := s.secrets.(MCPSecrets); ok {
			return store.DeleteMCP(server.Name)
		}
		return nil
	}
	store, ok := s.secrets.(MCPSecrets)
	if !ok {
		return errors.New("系统凭据存储不可用，请为 HTTP Header 使用环境变量")
	}
	data, _ := json.Marshal(mcpCredential{Endpoint: server.URL, Headers: literals})
	if err := store.StoreMCP(server.Name, string(data)); err != nil {
		return errors.New("无法保存 MCP Header 凭据，请使用环境变量")
	}
	return nil
}

func (s *Service) removeMCPSecrets(previous, next domain.AIConfig) {
	if store, ok := s.secrets.(MCPSecrets); ok {
		for _, server := range previous.Servers {
			if !slices.ContainsFunc(next.Servers, func(v domain.AIMCPServer) bool { return v.Name == server.Name }) {
				_ = store.DeleteMCP(server.Name)
			}
		}
	}
}
