package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"slices"
	"strings"
)

// ParseMCPImport keeps literal headers transient. Callers must clear the source
// editor after applying the result, and save values through the secret adapter.
func ParseMCPImport(raw string) (AIMCPServer, []AIMCPHeaderValue, error) {
	var server AIMCPServer
	fail := func(message string) (AIMCPServer, []AIMCPHeaderValue, error) { return server, nil, errors.New(message) }
	if len(raw) > 32<<10 {
		return fail("MCP 配置过大，最多 32 KiB")
	}
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "```json\n") || strings.HasPrefix(raw, "```\n") {
		_, raw, _ = strings.Cut(raw, "\n")
		raw = strings.TrimSpace(strings.TrimSuffix(raw, "```"))
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &envelope) != nil {
		return fail("请粘贴有效 JSON，包含 type、url 和可选 headers")
	}
	name := ""
	if wrapped, ok := envelope["mcpServers"]; ok {
		var entries map[string]json.RawMessage
		if json.Unmarshal(wrapped, &entries) != nil || len(entries) != 1 {
			return fail("请一次导入一个 MCP 服务")
		}
		for k, v := range entries {
			name, raw = k, string(v)
		}
	}
	var config struct {
		Name       string            `json:"name"`
		Type       string            `json:"type"`
		URL        string            `json:"url"`
		Headers    map[string]string `json:"headers"`
		EnvHeaders map[string]string `json:"env_http_headers"`
	}
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&config) != nil {
		return fail("MCP 配置字段无效，支持 type、url、headers、name 和 env_http_headers")
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return fail("MCP 配置只能包含一个 JSON 对象")
	}
	switch strings.ToLower(config.Type) {
	case "", "http", "streamable-http", "streamable_http":
	default:
		return fail("当前支持 HTTP MCP 配置，stdio 和旧式 SSE 需要 HTTP 网关")
	}
	endpoint, err := url.Parse(strings.TrimSpace(config.URL))
	if err != nil || endpoint.Host == "" || endpoint.Scheme != "https" && endpoint.Scheme != "http" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return fail("MCP URL 无效，请填写完整 HTTP 地址")
	}
	if config.Name != "" {
		name = config.Name
	}
	if name == "" {
		name = "mcp"
	}
	server.Name, server.URL = name, endpoint.String()
	if len(config.Headers)+len(config.EnvHeaders) > 16 {
		return fail("最多配置 16 个 HTTP Header")
	}
	names := make([]string, 0, len(config.Headers)+len(config.EnvHeaders))
	for k := range config.Headers {
		names = append(names, k)
	}
	for k := range config.EnvHeaders {
		names = append(names, k)
	}
	slices.Sort(names)
	seen := make(map[string]bool)
	var values []AIMCPHeaderValue
	for _, key := range names {
		canonical := strings.ToLower(key)
		if seen[canonical] {
			return fail("HTTP Header 名称重复，请保留一个值来源")
		}
		seen[canonical] = true
		header := AIMCPHeader{Name: key}
		if env, ok := config.EnvHeaders[key]; ok {
			header.ValueEnv = env
		} else {
			values = append(values, AIMCPHeaderValue{Name: key, Value: config.Headers[key]})
		}
		server.Headers = append(server.Headers, header)
	}
	return server, values, nil
}
