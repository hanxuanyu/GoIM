// Package ai provides optional message automation without importing core or
// desktop. Model and MCP operations are bounded and only run for explicit work.
package ai

import (
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"goim/internal/domain"
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var serverName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)

func validateURL(raw string) error {
	if len(raw) > 2048 {
		return errors.New("服务地址过长")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("服务地址须为不含凭据、查询参数或片段的 HTTP 地址")
	}
	if u.Scheme == "https" {
		return nil
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme == "http" && (u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()) {
		return nil
	}
	return errors.New("远程服务须使用 HTTPS，本机回环地址可使用 HTTP")
}

// Model providers may use HTTP for compatibility with remote services that do
// not offer TLS. Keep the same URL restrictions and never allow credentials,
// query strings, or fragments in the configured base address.
func validateModelURL(raw string) error {
	if len(raw) > 2048 {
		return errors.New("模型服务地址过长")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("模型服务地址须为不含凭据、查询参数或片段的 HTTP 或 HTTPS 地址")
	}
	return nil
}

func ValidateConfig(c domain.AIConfig) error {
	if len(c.Providers) > 20 {
		return errors.New("最多添加 20 个提供商")
	}
	ids := make(map[string]bool)
	for _, p := range c.Providers {
		if !serverName.MatchString(p.ID) || ids[p.ID] || strings.TrimSpace(p.Name) == "" || len(p.Name) > 80 || len(p.Model) > 200 {
			return errors.New("提供商标识、名称或模型无效")
		}
		ids[p.ID] = true
		if err := validateModelURL(p.Endpoint); err != nil {
			return err
		}
		if p.KeyEnv != "" && !envName.MatchString(p.KeyEnv) {
			return errors.New("模型凭据环境变量名称无效")
		}
	}
	if len(c.Providers) > 0 && !ids[c.DefaultProviderID] {
		return errors.New("请选择默认提供商")
	}
	if _, err := domain.CompileAutomationPolicy(c.AutomationPolicy()); err != nil {
		return err
	}
	if _, err := domain.CompileAITrigger(c.Trigger, c.Prefix); err != nil {
		return err
	}
	if c.DirectWithoutTrigger && (c.Trigger.Mode == "all" || c.Trigger.Mode == "" && c.Prefix == "") {
		return errors.New("私聊无需触发词时，请为群聊设置触发规则")
	}
	if len(c.PeerIDs) > 1000 || len(c.PausedConversationIDs) > 1000 {
		return errors.New("联系人或手动接管列表过长")
	}
	c = c.EffectiveModel()

	if err := validateModelURL(c.Endpoint); err != nil {
		return err
	}
	if c.Enabled && (strings.TrimSpace(c.Model) == "" || len(c.ConversationIDs) == 0 && len(c.PeerIDs) == 0 && c.TitlePattern == "") {
		return errors.New("开启前请填写模型并选择允许自动回复的会话")
	}
	if len(c.Model) > 200 || len(c.SystemPrompt) > 16000 || len(c.Prefix) > 100 || len(c.ConversationIDs) > 200 {
		return errors.New("AI 配置超出长度限制")
	}
	if c.KeyEnv != "" && !envName.MatchString(c.KeyEnv) {
		return errors.New("模型凭据环境变量名称无效")
	}
	if c.ContextMessages < 1 || c.ContextMessages > 40 || c.TimeoutSeconds < 5 || c.TimeoutSeconds > domain.AIMaxTimeoutSeconds || c.CooldownSeconds < 1 || c.CooldownSeconds > 3600 || c.MaxOutputTokens < 1 || c.MaxOutputTokens > 8192 || c.MaxToolCalls < 0 || c.MaxToolCalls > domain.AIMaxToolCalls {
		return errors.New("AI 限额超出允许范围")
	}
	if len(c.Servers) > 8 {
		return errors.New("最多配置 8 个 MCP 服务")
	}
	names := make(map[string]bool)
	for _, s := range c.Servers {
		if !serverName.MatchString(s.Name) || names[s.Name] {
			return errors.New("MCP 名称须唯一，并由字母开头的字母、数字、下划线或连字符组成")
		}
		names[s.Name] = true
		if err := validateURL(s.URL); err != nil {
			return err
		}
		if err := validateMCPHeaders(s.Headers); err != nil {
			return err
		}
		if s.TokenEnv != "" && !envName.MatchString(s.TokenEnv) {
			return errors.New("MCP 凭据环境变量名称无效")
		}
		if len(s.AllowedTools) > 64 || len(s.AutoApprove) > 64 {
			return errors.New("MCP 工具授权过多")
		}
		for _, tool := range s.AllowedTools {
			if len(tool) == 0 || len(tool) > 128 {
				return errors.New("MCP 工具名称无效")
			}
		}
		for _, tool := range s.AutoApprove {
			if !slices.Contains(s.AllowedTools, tool) {
				return errors.New("自动执行的工具必须同时出现在允许列表中")
			}
		}
	}
	return nil
}

type diskState struct {
	Version int
	Config  domain.AIConfig
	Tasks   []domain.AITask
}

// Summary records exclude interaction bodies. Selected task traces are stored separately.
func loadState(dir string) (diskState, error) {
	d := diskState{Version: 1, Config: domain.DefaultAIConfig()}
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	if len(data) > 2<<20 {
		return d, errors.New("AI 配置文件过大")
	}
	if err = json.Unmarshal(data, &d); err != nil {
		return d, err
	}
	if d.Version != 1 {
		return d, errors.New("AI 配置版本不受支持")
	}
	if len(d.Config.Providers) == 0 && d.Config.Model != "" {
		d.Config.Providers = []domain.AIProvider{{ID: "legacy", Kind: "custom", Name: "现有配置", Endpoint: d.Config.Endpoint, Model: d.Config.Model, KeyEnv: d.Config.KeyEnv}}
		d.Config.DefaultProviderID = "legacy"
	}
	if err := ValidateConfig(d.Config); err != nil {
		return d, err
	}
	if len(d.Tasks) > 100 {
		d.Tasks = d.Tasks[len(d.Tasks)-100:]
	}
	for i := range d.Tasks {
		switch d.Tasks[i].Status {
		case "running", "waiting", "sending":
			d.Tasks[i].Status = "interrupted"
		}
	}
	return d, nil
}

func saveState(dir string, d diskState) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(dir, "state.json"))
}

func cloneConfig(c domain.AIConfig) domain.AIConfig {
	c.Providers = slices.Clone(c.Providers)
	c.PeerIDs = slices.Clone(c.PeerIDs)
	c.PausedConversationIDs = slices.Clone(c.PausedConversationIDs)
	c.Trigger.Values = slices.Clone(c.Trigger.Values)
	c.ConversationIDs = slices.Clone(c.ConversationIDs)
	c.Servers = slices.Clone(c.Servers)
	for i := range c.Servers {
		c.Servers[i].Headers = slices.Clone(c.Servers[i].Headers)
		c.Servers[i].AllowedTools = slices.Clone(c.Servers[i].AllowedTools)
		c.Servers[i].AutoApprove = slices.Clone(c.Servers[i].AutoApprove)
	}
	return c
}
