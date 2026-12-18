package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"goim/internal/domain"
)

// ProviderSecrets keeps each provider in a separate native credential record.
type ProviderSecrets interface {
	LoadProvider(string) (string, error)
	StoreProvider(string, string) error
	DeleteProvider(string) error
}

func decodeCredential(raw, endpoint string) (string, error) {
	if raw == "" {
		return "", nil
	}
	var saved savedCredential
	if json.Unmarshal([]byte(raw), &saved) != nil || saved.Endpoint != endpoint {
		return "", errors.New("模型凭据与当前地址不匹配，请重新保存凭据")
	}
	return saved.Key, nil
}

func (s *Service) providerKey(id, endpoint string) (string, error) {
	if s.secrets == nil {
		return "", nil
	}
	if id == "" {
		return s.savedKey(endpoint)
	}
	if scoped, ok := s.secrets.(ProviderSecrets); ok {
		raw, err := scoped.LoadProvider(id)
		if err != nil {
			return "", errors.New("无法读取系统凭据")
		}
		if raw != "" {
			return decodeCredential(raw, endpoint)
		}
	}
	if id == "legacy" {
		return s.savedKey(endpoint)
	}
	return "", nil
}

func (s *Service) configure(c domain.AICommand) {
	if s.backend.ReadAutomation(-1).Locked {
		s.problem("应用已锁定")
		return
	}
	if err := ValidateConfig(c.Config); err != nil {
		s.problem(err.Error())
		return
	}
	if len(c.Key) > 2048 || strings.ContainsAny(c.Key, "\r\n") {
		s.problem("模型凭据无效")
		return
	}
	previous := s.AISnapshot().Config
	target := c.Config.EffectiveModel()
	targetID := c.ProviderID
	if len(c.Config.Providers) > 0 {
		if targetID == "" {
			targetID = c.Config.DefaultProviderID
		}
		found := false
		for _, p := range c.Config.Providers {
			if p.ID == targetID {
				target.Endpoint, target.Model, target.KeyEnv = p.Endpoint, p.Model, p.KeyEnv
				found = true
				break
			}
		}
		if !found {
			s.problem("提供商不存在")
			return
		}
	}
	oldEndpoint := previous.Endpoint
	for _, p := range previous.Providers {
		if p.ID == targetID {
			oldEndpoint = p.Endpoint
			break
		}
	}
	if oldEndpoint != target.Endpoint && c.Key == "" && !c.ClearKey && target.KeyEnv == "" {
		if key, err := s.providerKey(targetID, oldEndpoint); err == nil && key != "" {
			s.problem("更换模型地址时请重新输入凭据，或先清除已保存凭据")
			return
		}
	}
	if c.Key != "" || c.ClearKey {
		if s.secrets == nil {
			s.problem("系统凭据存储不可用，请使用凭据环境变量")
			return
		}
		sealed, _ := json.Marshal(savedCredential{Endpoint: target.Endpoint, Key: c.Key})
		var err error
		if targetID == "" {
			if c.ClearKey {
				err = s.secrets.Delete()
			} else {
				err = s.secrets.Store(string(sealed))
			}
		} else if scoped, ok := s.secrets.(ProviderSecrets); ok {
			if c.ClearKey {
				err = scoped.DeleteProvider(targetID)
				if targetID == "legacy" && err == nil {
					err = s.secrets.Delete()
				}
			} else {
				err = scoped.StoreProvider(targetID, string(sealed))
			}
		} else {
			err = errors.New("provider secret store unavailable")
		}
		if err != nil {
			s.problem("无法更新系统凭据存储，请使用凭据环境变量")
			return
		}
	}
	if err := s.saveMCPHeaders(c); err != nil {
		s.problem(err.Error())
		return
	}
	s.mu.Lock()
	ownership := c.Kind == "pause_conversation" || c.Kind == "resume_conversation"
	for _, j := range s.active {
		if !ownership || j.conversation == c.ID {
			j.cancel()
		}
	}
	if ownership {
		delete(s.pending, c.ID)
	} else {
		s.pending = make(map[string]domain.AutomationMessage)
	}
	s.state.Config = cloneConfig(c.Config)
	s.state.ConfigVersion++
	s.state.Problem, s.state.Notice = "", "AI 配置已保存，仅处理之后收到的消息"
	if !ownership {
		s.cursor = s.backend.ReadAutomation(-1).Cursor
	}
	persisted := s.persistLocked()
	_ = s.backend.SetAutomationPolicy(s.state.Config.AutomationPolicy())
	s.signalLocked()
	s.mu.Unlock()
	if scoped, ok := s.secrets.(ProviderSecrets); ok && persisted {
		for _, p := range previous.Providers {
			if !slices.ContainsFunc(c.Config.Providers, func(next domain.AIProvider) bool { return next.ID == p.ID }) {
				_ = scoped.DeleteProvider(p.ID)
				if p.ID == "legacy" {
					_ = s.secrets.Delete()
				}
			}
		}
	}
	if persisted {
		s.removeMCPSecrets(previous, c.Config)
	}
	s.refreshKeys()
}

func (s *Service) refreshKeys() {
	cfg := s.AISnapshot().Config
	var ids []string
	for _, p := range cfg.Providers {
		if key, err := s.providerKey(p.ID, p.Endpoint); err == nil && key != "" {
			ids = append(ids, p.ID)
		}
	}
	key, err := s.key(cfg.EffectiveModel())
	s.mu.Lock()
	s.state.ProviderKeys = ids
	s.state.HasKey = err == nil && key != ""
	s.signalLocked()
	s.mu.Unlock()
}

func (s *Service) changeOwnership(c domain.AICommand) {
	s.observe()
	cfg := s.AISnapshot().Config
	if c.Kind == "disable" {
		cfg.Enabled = false
	} else {
		if c.ID == "" {
			return
		}
		cfg.PausedConversationIDs = slices.DeleteFunc(cfg.PausedConversationIDs, func(id string) bool { return id == c.ID })
		if c.Kind == "pause_conversation" {
			cfg.PausedConversationIDs = append(cfg.PausedConversationIDs, c.ID)
		}
	}
	s.configure(domain.AICommand{Kind: c.Kind, ID: c.ID, Config: cfg})
}

func listModels(ctx context.Context, client *http.Client, p domain.AIProvider, key string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.Endpoint, "/")+"/models", nil)
	if err != nil {
		return nil, errors.New("模型地址无效")
	}
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("获取模型失败，请检查网络和服务地址")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, errors.New("服务未提供模型列表或凭据无效，可手动填写模型")
	}
	data, err := readBounded(res.Body, 1<<20)
	if err != nil {
		return nil, err
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &body) != nil || len(body.Data) > 4000 {
		return nil, errors.New("模型列表格式无效或过大")
	}
	var models []string
	for _, m := range body.Data {
		if strings.TrimSpace(m.ID) != "" && len(m.ID) <= 200 {
			models = append(models, m.ID)
		}
	}
	slices.Sort(models)
	models = slices.Compact(models)
	if len(models) == 0 {
		return nil, errors.New("服务没有返回可用模型，可手动填写模型")
	}
	return models, nil
}

func discoveryFor(c domain.AICommand) domain.AIDiscovery {
	d := domain.AIDiscovery{ID: c.ID, Kind: c.Kind, SourceID: c.Provider.ID, Endpoint: c.Provider.Endpoint}
	if c.Kind == "discover_tools" {
		d.SourceID, d.Endpoint = c.Server.Name, c.Server.URL
	}
	return d
}

func (s *Service) trimDiscoveriesLocked() {
	for len(s.state.Discoveries) >= 8 {
		i := slices.IndexFunc(s.state.Discoveries, func(d domain.AIDiscovery) bool { return !d.Busy })
		if i < 0 {
			return
		}
		s.state.Discoveries = slices.Delete(s.state.Discoveries, i, i+1)
	}
}

func (s *Service) rejectDiscovery(c domain.AICommand, message string) {
	d := discoveryFor(c)
	d.Problem = message
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trimDiscoveriesLocked()
	s.state.Discoveries = append(s.state.Discoveries, d)
	s.signalLocked()
}

func (s *Service) discover(c domain.AICommand) {
	if s.backend.ReadAutomation(-1).Locked {
		s.rejectDiscovery(c, "应用已锁定")
		return
	}
	if c.ID == "" || len(c.ID) > 100 {
		return
	}
	if c.Kind == "list_models" {
		if c.Provider.ID != "" && !serverName.MatchString(c.Provider.ID) || len(c.Provider.Endpoint) > 2048 {
			s.rejectDiscovery(c, "提供商标识或地址无效")
			return
		}
		if c.Provider.KeyEnv != "" && !envName.MatchString(c.Provider.KeyEnv) {
			s.rejectDiscovery(c, "模型凭据环境变量名称无效")
			return
		}
		if len(c.Key) > 2048 || strings.ContainsAny(c.Key, "\r\n") {
			s.rejectDiscovery(c, "模型凭据无效")
			return
		}
		if validateModelURL(c.Provider.Endpoint) != nil {
			s.rejectDiscovery(c, "模型地址无效")
			return
		}
	} else {
		config := domain.DefaultAIConfig()
		config.Servers = []domain.AIMCPServer{c.Server}
		if err := ValidateConfig(config); err != nil {
			s.rejectDiscovery(c, err.Error())
			return
		}
	}
	s.mu.Lock()
	// Keep discovery independent of task counts, with bounded concurrent work.
	busy := 0
	for _, d := range s.state.Discoveries {
		if d.Busy {
			busy++
		}
	}
	if busy >= 2 {
		s.mu.Unlock()
		s.rejectDiscovery(c, "请等待当前连接检查完成")
		return
	}
	s.trimDiscoveriesLocked()
	d := discoveryFor(c)
	d.Busy = true
	s.state.Discoveries = append(s.state.Discoveries, d)
	s.signalLocked()
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
		defer cancel()
		var err error
		if c.Kind == "list_models" {
			key := c.Key
			if key == "" && !c.ClearKey {
				key, err = s.key(domain.AIConfig{DefaultProviderID: c.Provider.ID, Endpoint: c.Provider.Endpoint, KeyEnv: c.Provider.KeyEnv})
			}
			if err == nil {
				d.Models, err = listModels(ctx, s.client, c.Provider, key)
			}
		} else {
			headers, headerErr := s.mcpHeaderValues(c.Server, c.ServerID, c.HeaderValues)
			m := &mcpClient{config: c.Server, http: s.client, auth: headers}
			defer m.close()
			var tools []availableTool
			err = headerErr
			if err == nil {
				tools, err = m.discoverCatalog(ctx)
			}
			for _, tool := range tools {
				d.Tools = append(d.Tools, domain.AIMCPTool{Name: tool.name, Description: tool.definition.Function.Description})
			}
		}
		if err != nil {
			d.Problem = err.Error()
		}
		d.Busy = false
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.backend.ReadAutomation(-1).Locked {
			d.Models = nil
			d.Tools = nil
		}
		for i := range s.state.Discoveries {
			if s.state.Discoveries[i].ID == d.ID {
				s.state.Discoveries[i] = d
			}
		}
		s.signalLocked()
	}()
}
