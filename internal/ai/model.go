package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type toolDefinition struct {
	Type     string             `json:"type"`
	Function functionDefinition `json:"function"`
}

type functionDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type toolCall struct {
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Function     struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type modelMessage struct {
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	Role             string     `json:"role"`
	Content          string     `json:"content"`
	ToolCalls        []toolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
}

type modelRequest struct {
	ToolChoice          string           `json:"tool_choice,omitempty"`
	Model               string           `json:"model"`
	Messages            []modelMessage   `json:"messages"`
	Tools               []toolDefinition `json:"tools,omitempty"`
	MaxTokens           int              `json:"max_tokens,omitempty"`
	MaxCompletionTokens int              `json:"max_completion_tokens,omitempty"`
}

// Redirects are rejected to avoid forwarding model or MCP credentials to a
// different endpoint, including HTTPS-to-HTTP redirects.
func httpClient() *http.Client {
	return &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone(),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, errors.New("读取服务响应失败")
	}
	if int64(len(b)) > limit {
		return nil, errors.New("服务响应超出大小限制")
	}
	return b, nil
}

func complete(ctx context.Context, client *http.Client, endpoint, key string, request modelRequest) (modelMessage, error) {
	var empty modelMessage
	name := strings.ToLower(request.Model)
	if strings.HasPrefix(name, "gpt-5") || strings.HasPrefix(name, "o1") || strings.HasPrefix(name, "o3") || strings.HasPrefix(name, "o4") {
		request.MaxCompletionTokens, request.MaxTokens = request.MaxTokens, 0
	}
	body, err := json.Marshal(request)
	if err != nil {
		return empty, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(endpoint, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return empty, errors.New("模型地址无效")
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	response, err := client.Do(req)
	if err != nil {
		return empty, errors.New("模型连接失败或请求已取消")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return empty, fmt.Errorf("模型返回 HTTP %d", response.StatusCode)
	}
	data, err := readBounded(response.Body, 1<<20)
	if err != nil {
		return empty, err
	}
	var result struct {
		Choices []struct {
			Message      modelMessage `json:"message"`
			FinishReason string       `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &result) != nil || len(result.Choices) != 1 {
		return empty, errors.New("模型响应格式无效")
	}
	c := result.Choices[0]
	if c.FinishReason != "stop" && c.FinishReason != "tool_calls" {
		return empty, errors.New("模型未完整生成回复")
	}
	if len(c.Message.ToolCalls) > 64 || len(c.Message.Content) > 64<<10 || len(c.Message.ReasoningContent) > 128<<10 {
		return empty, errors.New("模型输出超出限制")
	}
	c.Message.Role = "assistant"
	ids := make(map[string]bool)
	for _, call := range c.Message.ToolCalls {
		if call.ID == "" || len(call.ID) > 200 || ids[call.ID] || call.Type != "function" || len(call.Function.Arguments) > 16<<10 {
			return empty, errors.New("模型工具请求无效")
		}
		ids[call.ID] = true
	}
	return c.Message, nil
}
