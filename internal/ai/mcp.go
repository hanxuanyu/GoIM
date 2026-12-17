package ai

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"goim/internal/domain"
)

type mcpClient struct {
	config            domain.AIMCPServer
	auth              http.Header
	http              *http.Client
	session, protocol string
	sequence          uint64
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      uint64          `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code int `json:"code"`
	} `json:"error"`
}

type availableTool struct {
	definition toolDefinition
	server     *mcpClient
	name       string
	auto       bool
}

func (m *mcpClient) headers(req *http.Request) error {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if m.protocol != "" {
		req.Header.Set("MCP-Protocol-Version", m.protocol)
	}
	if m.session != "" {
		req.Header.Set("Mcp-Session-Id", m.session)
	}
	headers := m.auth
	if headers == nil {
		var err error
		headers, err = (&Service{}).mcpHeaderValues(m.config, "", nil)
		if err != nil {
			return err
		}
	}
	for name, values := range headers {
		req.Header[name] = slices.Clone(values)
	}

	return nil
}

func (m *mcpClient) rpc(ctx context.Context, method string, params any, notification bool) (json.RawMessage, error) {
	m.sequence++
	request := struct {
		JSONRPC string  `json:"jsonrpc"`
		ID      *uint64 `json:"id,omitempty"`
		Method  string  `json:"method"`
		Params  any     `json:"params,omitempty"`
	}{JSONRPC: "2.0", Method: method, Params: params}
	if !notification {
		request.ID = &m.sequence
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.config.URL, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("MCP 地址无效")
	}
	if err = m.headers(req); err != nil {
		return nil, err
	}
	res, err := m.http.Do(req)
	// FastMCP deployments may canonicalize /mcp to /mcp/. Only initialize
	// follows this exact same-origin path adjustment, retaining POST semantics.
	if err == nil && method == "initialize" && (res.StatusCode == 307 || res.StatusCode == 308) {
		target, parseErr := req.URL.Parse(res.Header.Get("Location"))
		if parseErr == nil && sameMCPEndpoint(req.URL, target) {
			res.Body.Close()
			m.config.URL = target.String()
			req.URL = target
			req.Body, _ = req.GetBody()
			res, err = m.http.Do(req)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("MCP %s 请求已取消或超时", method)
		}
		return nil, fmt.Errorf("MCP %s 连接失败，请检查地址、网络和 TLS 证书", method)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, mcpHTTPError(method, res.StatusCode, m.session != "")
	}
	if notification {
		return nil, nil
	}
	if method == "initialize" {
		m.session = res.Header.Get("Mcp-Session-Id")
	}
	var reply rpcResponse
	mediaType, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if strings.EqualFold(mediaType, "text/event-stream") {
		// POST response streams may contain notifications before the result.
		data, err := readMCPEvent(res.Body, m.sequence)
		if err != nil {
			return nil, err
		}
		reply = data
	} else {
		data, err := readBounded(res.Body, 1<<20)
		if err != nil {
			return nil, err
		}
		if json.Unmarshal(data, &reply) != nil {
			return nil, fmt.Errorf("MCP %s 响应格式无效，请确认地址指向 Streamable HTTP MCP 端点", method)
		}
	}
	if reply.JSONRPC != "2.0" || reply.ID != m.sequence {
		return nil, errors.New("MCP 响应标识不匹配")
	}
	if reply.Error != nil {
		return nil, fmt.Errorf("MCP %s RPC 错误 %d", method, reply.Error.Code)
	}
	if len(reply.Result) == 0 {
		return nil, errors.New("MCP 未返回结果")
	}
	return reply.Result, nil
}

func readMCPEvent(reader interface{ Read([]byte) (int, error) }, id uint64) (rpcResponse, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	var data strings.Builder
	total := 0
	for scanner.Scan() {
		line := scanner.Text()
		total += len(line) + 1
		if total > 1<<20 {
			break
		}
		if line == "" && data.Len() > 0 {
			var response rpcResponse
			if json.Unmarshal([]byte(data.String()), &response) == nil && response.ID == id {
				return response, nil
			}
			data.Reset()
		} else if strings.HasPrefix(line, "data:") {
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			data.WriteByte('\n')
		}
	}
	if scanner.Err() == nil && total <= 1<<20 && data.Len() > 0 {
		var response rpcResponse
		if json.Unmarshal([]byte(data.String()), &response) == nil && response.ID == id {
			return response, nil
		}
	}
	if scanner.Err() != nil {
		return rpcResponse{}, errors.New("读取 MCP 事件流失败或超出限制")
	}
	return rpcResponse{}, errors.New("MCP 事件流缺少完整响应或超出限制")
}

func (m *mcpClient) discover(ctx context.Context) ([]availableTool, error) {
	return m.discoverTools(ctx, false)
}
func (m *mcpClient) discoverCatalog(ctx context.Context) ([]availableTool, error) {
	return m.discoverTools(ctx, true)
}
func (m *mcpClient) discoverTools(ctx context.Context, catalog bool) ([]availableTool, error) {
	params := struct {
		Protocol     string   `json:"protocolVersion"`
		Capabilities struct{} `json:"capabilities"`
		ClientInfo   struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"clientInfo"`
	}{Protocol: "2025-11-25"}
	params.ClientInfo.Name, params.ClientInfo.Version = "goim-ai", "1"
	data, err := m.rpc(ctx, "initialize", params, false)
	if err != nil {
		return nil, err
	}
	var init struct {
		Protocol     string `json:"protocolVersion"`
		Capabilities struct {
			Tools json.RawMessage `json:"tools"`
		} `json:"capabilities"`
	}
	if json.Unmarshal(data, &init) != nil || !slices.Contains([]string{"2025-03-26", "2025-06-18", "2025-11-25"}, init.Protocol) {
		return nil, errors.New("MCP 协议版本不受支持")
	}
	m.protocol = init.Protocol
	if _, err = m.rpc(ctx, "notifications/initialized", nil, true); err != nil {
		return nil, err
	}
	if len(init.Capabilities.Tools) == 0 || string(init.Capabilities.Tools) == "null" {
		return nil, errors.New("MCP 服务未提供工具能力")
	}
	var tools []availableTool
	cursor := ""
	seen := make(map[string]bool)
	for range 4 {
		data, err := m.rpc(ctx, "tools/list", struct {
			Cursor string `json:"cursor,omitempty"`
		}{cursor}, false)
		if err != nil {
			return nil, err
		}
		var list struct {
			Tools []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Schema      json.RawMessage `json:"inputSchema"`
			} `json:"tools"`
			Next string `json:"nextCursor"`
		}
		if json.Unmarshal(data, &list) != nil || len(list.Tools) > 256 {
			return nil, errors.New("MCP 工具目录无效")
		}
		for _, tool := range list.Tools {
			if !catalog && !slices.Contains(m.config.AllowedTools, tool.Name) {
				continue
			}
			if len(tool.Name) == 0 || len(tool.Name) > 128 || len(tools) >= 256 || seen[tool.Name] || len(tool.Schema) > 32<<10 || len(tool.Description) > 4096 {
				return nil, errors.New("MCP 工具定义无效")
			}
			if len(tool.Schema) == 0 || string(tool.Schema) == "null" {
				tool.Schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			seen[tool.Name] = true
			sum := sha256.Sum256([]byte(m.config.Name + "/" + tool.Name))
			tools = append(tools, availableTool{name: tool.Name, server: m,
				auto: slices.Contains(m.config.AutoApprove, tool.Name),
				definition: toolDefinition{Type: "function", Function: functionDefinition{
					Name: fmt.Sprintf("tool_%x", sum[:12]), Description: m.config.Name + "/" + tool.Name + "\n" + tool.Description, Parameters: tool.Schema}}})
		}
		if list.Next == "" {
			return tools, nil
		}
		cursor = list.Next
	}
	return nil, errors.New("MCP 工具目录分页超出限制")
}

func (t availableTool) call(ctx context.Context, args string) (string, error) {
	if err := validateArguments(t.definition.Function.Parameters, []byte(args)); err != nil {
		return "", err
	}
	data, err := t.server.rpc(ctx, "tools/call", struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}{t.name, json.RawMessage(args)}, false)
	if err != nil {
		return "", err
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		IsError    bool            `json:"isError"`
	}
	if json.Unmarshal(data, &result) != nil {
		return "", errors.New("MCP 工具结果无效")
	}
	var text strings.Builder
	for _, c := range result.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
			text.WriteByte('\n')
		}
	}
	if len(result.Structured) > 0 {
		text.Write(result.Structured)
	}
	if text.Len() > 32<<10 {
		return "", errors.New("工具输出超出限制，请缩小查询范围")
	}
	if result.IsError {
		return "工具报告执行失败\n" + text.String(), nil
	}
	if text.Len() == 0 {
		return "工具未返回文本结果", nil
	}
	return text.String(), nil
}

func (m *mcpClient) close() {
	if m.session == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, m.config.URL, nil)
	if err != nil || m.headers(req) != nil {
		return
	}
	if res, err := m.http.Do(req); err == nil {
		res.Body.Close()
	}
}

func sameMCPEndpoint(from, to *url.URL) bool {
	return from.Scheme == to.Scheme && strings.EqualFold(from.Host, to.Host) && to.User == nil && to.RawQuery == "" && to.Fragment == "" && (to.Path == strings.TrimRight(from.Path, "/")+"/" && to.Path != from.Path)
}

func mcpHTTPError(method string, status int, session bool) error {
	hint := "请检查 MCP 服务状态"
	switch status {
	case 301, 302, 303, 307, 308:
		hint = "地址发生重定向，请填写最终 MCP 地址"
	case 400:
		hint = "请检查 MCP 协议版本与 HTTP Header 配置"
	case 401, 403:
		hint = "认证失败，请检查 HTTP Headers 的名称、值和权限"
	case 404:
		if session {
			hint = "MCP 会话已过期，请重新连接。工具操作不会自动重试"
		} else {
			hint = "端点不存在，请确认完整 MCP 地址"
		}
	case 405:
		hint = "端点不支持 POST，请使用 Streamable HTTP MCP 地址"
	case 406, 415:
		hint = "服务不接受 MCP JSON 或 SSE 格式，请确认传输方式"
	case 429:
		hint = "服务限流，请稍后重新连接"
	}
	return fmt.Errorf("MCP %s 返回 HTTP %d，%s", method, status, hint)
}
