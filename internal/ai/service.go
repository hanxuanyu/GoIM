package ai

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"goim/internal/domain"
)

// Secrets is supplied by the composition root. Production uses the native
// secret store. Tests provide memory storage and never access the user's store.
type Secrets interface {
	Load() (string, error)
	Store(string) error
	Delete() error
}

type Options struct {
	DataDir string
	Backend domain.AutomationBackend
	Secrets Secrets
}

type job struct {
	id, conversation, trigger string
	ctx                       context.Context
	cancel                    context.CancelFunc
	answer                    chan bool
}

type Service struct {
	mu        sync.Mutex
	backend   domain.AutomationBackend
	secrets   Secrets
	dir       string
	state     domain.AIState
	active    map[string]*job
	commands  chan domain.AICommand
	updates   chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
	client    *http.Client
	cursor    int
	pending   map[string]domain.AutomationMessage
	work      chan struct{}
}

var _ domain.AIService = (*Service)(nil)

func New(opts Options) (*Service, error) {
	if opts.Backend == nil || opts.DataDir == "" {
		return nil, errors.New("AI 缺少后端或独立数据目录")
	}
	dir := filepath.Join(opts.DataDir, "ai")
	disk, err := loadState(dir)
	if err != nil {
		return nil, errors.New("无法读取 AI 配置，请检查独立 AI 数据目录")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{backend: opts.Backend, secrets: opts.Secrets, dir: dir,
		state:  domain.AIState{Config: disk.Config, Tasks: disk.Tasks, ConfigVersion: 1},
		active: make(map[string]*job), pending: make(map[string]domain.AutomationMessage), work: make(chan struct{}, 1), commands: make(chan domain.AICommand, 16),
		updates: make(chan struct{}, 1), ctx: ctx, cancel: cancel, client: httpClient()}
	if err := opts.Backend.SetAutomationPolicy(disk.Config.AutomationPolicy()); err != nil {
		cancel()
		return nil, err
	}
	// Subscribe before taking a baseline so notifications cannot be stolen from
	// the desktop. Startup deliberately never replays old requests or tool calls.
	changes, unsubscribe := opts.Backend.SubscribeAutomation()
	s.cursor = opts.Backend.ReadAutomation(-1).Cursor
	s.wg.Add(1)
	go func() { defer s.wg.Done(); defer unsubscribe(); s.loop(changes) }()
	return s, nil
}

func (s *Service) AIUpdates() <-chan struct{} { return s.updates }

func (s *Service) AISnapshot() domain.AIState {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.state
	v.Config = cloneConfig(v.Config)
	v.Tasks = slices.Clone(v.Tasks)
	v.Approvals = slices.Clone(v.Approvals)
	v.ProviderKeys = slices.Clone(v.ProviderKeys)
	v.Discoveries = slices.Clone(v.Discoveries)
	for i := range v.Discoveries {
		v.Discoveries[i].Models = slices.Clone(v.Discoveries[i].Models)
		v.Discoveries[i].Tools = slices.Clone(v.Discoveries[i].Tools)
	}
	return v
}

func (s *Service) SubmitAI(c domain.AICommand) {
	c.Config = cloneConfig(c.Config)
	c.Server.Headers = slices.Clone(c.Server.Headers)
	c.HeaderValues = slices.Clone(c.HeaderValues)
	c.Server.AllowedTools = slices.Clone(c.Server.AllowedTools)
	c.Server.AutoApprove = slices.Clone(c.Server.AutoApprove)
	select {
	case <-s.ctx.Done():
	case s.commands <- c:
	default:
		if c.Kind == "list_models" || c.Kind == "discover_tools" {
			s.rejectDiscovery(c, "AI 操作队列已满")
		} else {
			s.problem("AI 操作队列已满")
		}
	}
}

func (s *Service) Close() {
	s.closeOnce.Do(s.close)
}

func (s *Service) close() {
	s.cancel()
	s.wg.Wait()
	_ = s.backend.SetAutomationPolicy(domain.AutomationPolicy{})
	if s.backend.ReadAutomation(-1).ResetPending && s.secrets != nil {
		_ = s.secrets.Delete()
		if scoped, ok := s.secrets.(MCPSecrets); ok {
			for _, server := range s.state.Config.Servers {
				_ = scoped.DeleteMCP(server.Name)
			}
		}
		if scoped, ok := s.secrets.(ProviderSecrets); ok {
			for _, p := range s.state.Config.Providers {
				_ = scoped.DeleteProvider(p.ID)
			}
		}
	}
	s.client.CloseIdleConnections()
}

func (s *Service) signalLocked() {
	s.state.Busy = len(s.active) > 0
	select {
	case s.updates <- struct{}{}:
	default:
	}
}

func (s *Service) problem(message string) {
	s.mu.Lock()
	s.state.Problem, s.state.Notice = message, ""
	s.signalLocked()
	s.mu.Unlock()
}

func (s *Service) persistLocked() bool {
	if err := saveState(s.dir, diskState{Version: 1, Config: s.state.Config, Tasks: s.state.Tasks}); err != nil {
		s.state.Problem = "保存 AI 状态失败，已暂停自动回复"
		s.state.Config.Enabled = false
		s.state.Notice = ""
		_ = s.backend.SetAutomationPolicy(domain.AutomationPolicy{})
		for _, j := range s.active {
			j.cancel()
		}
		return false
	}
	return true
}

func (s *Service) loop(changes <-chan struct{}) {
	// Secret-store access is performed away from startup and painting.
	if s.secrets != nil {
		s.refreshKeys()
	}
	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-s.ctx.Done():
			s.mu.Lock()
			for _, j := range s.active {
				j.cancel()
			}
			s.mu.Unlock()
			return
		case c := <-s.commands:
			s.command(c)
		case <-changes:
			s.observe()
		case <-s.work:
		case <-timerC:
			timerC = nil
		}
		delay := s.drainPending()
		if timer != nil {
			timer.Stop()
		}
		timerC = nil
		if delay > 0 {
			timer = time.NewTimer(delay)
			timerC = timer.C
		}
	}
}

func (s *Service) command(c domain.AICommand) {
	switch c.Kind {
	case "configure":
		s.configure(c)
	case "list_models", "discover_tools":
		s.discover(c)
	case "pause_conversation", "resume_conversation", "disable":
		s.changeOwnership(c)
	case "cancel":
		s.mu.Lock()
		for conversation, m := range s.pending {
			if c.ID == "" || c.ID == m.ID {
				delete(s.pending, conversation)
			}
		}
		for _, j := range s.active {
			if c.ID == "" || c.ID == j.id {
				j.cancel()
			}
		}
		s.mu.Unlock()
	case "approve", "deny":
		s.mu.Lock()
		for _, a := range s.state.Approvals {
			if a.ID == c.ID {
				if j := s.active[a.TaskID]; j != nil {
					select {
					case j.answer <- c.Kind == "approve":
					default:
					}
				}
				break
			}
		}
		s.mu.Unlock()
	case "clear_records":
		s.mu.Lock()
		if len(s.active) == 0 {
			s.state.Tasks = nil
			s.persistLocked()
			s.signalLocked()
		}
		s.mu.Unlock()
	case "test":
		if s.backend.ReadAutomation(-1).Locked {
			s.problem("应用已锁定")
			return
		}
		s.mu.Lock()
		if len(s.active) > 0 {
			s.mu.Unlock()
			return
		}
		cfg := cloneConfig(s.state.Config).EffectiveModel()
		if c.ProviderID != "" {
			for _, p := range cfg.Providers {
				if p.ID == c.ProviderID {
					cfg.Endpoint, cfg.Model, cfg.KeyEnv = p.Endpoint, p.Model, p.KeyEnv
					cfg.DefaultProviderID = p.ID
					break
				}
			}
		}
		ctx, cancel := context.WithTimeout(s.ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
		j := &job{id: "connection-test", ctx: ctx, cancel: cancel}
		s.active[j.id] = j
		s.signalLocked()
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			defer cancel()
			key, err := s.key(cfg)
			if err == nil {
				_, err = complete(ctx, s.client, cfg.Endpoint, key, modelRequest{Model: cfg.Model, MaxTokens: 16, Messages: []modelMessage{{Role: "user", Content: "Reply OK."}}})
			}
			s.mu.Lock()
			delete(s.active, j.id)
			if err != nil {
				s.state.Problem = "模型测试失败，请检查模型、凭据和服务地址"
			} else {
				s.state.Problem, s.state.Notice = "", "模型连接成功，工具调用将在实际任务中校验"
			}
			s.signalLocked()
			s.mu.Unlock()
		}()
	}
}

func (s *Service) key(cfg domain.AIConfig) (string, error) {
	if cfg.KeyEnv != "" {
		key := os.Getenv(cfg.KeyEnv)
		if key == "" {
			return "", errors.New("模型凭据环境变量未设置")
		}
		return key, nil
	}
	if s.secrets == nil {
		return "", nil
	}
	return s.providerKey(cfg.DefaultProviderID, cfg.Endpoint)
}

func (s *Service) observe() {
	for {
		batch := s.backend.ReadAutomation(s.cursor)
		s.cursor = batch.Cursor
		s.mu.Lock()
		for _, j := range s.active {
			if j.trigger == "" {
				continue
			}
			view := s.backend.AutomationContext(j.conversation, j.trigger, 1)
			policy, _ := domain.CompileAutomationPolicy(s.state.Config.AutomationPolicy())
			if batch.Locked || batch.ResetPending || !view.Valid || !policy.Matches(view.ConversationID, view.PeerID, view.Title) {
				j.cancel()
			}
		}
		cfg := cloneConfig(s.state.Config).EffectiveModel()
		s.mu.Unlock()
		policy, _ := domain.CompileAutomationPolicy(cfg.AutomationPolicy())
		trigger, _ := domain.CompileAITrigger(cfg.Trigger, cfg.Prefix)
		if !batch.Locked && !batch.ResetPending && cfg.Enabled {
			// Coalesced notifications can contain many messages. Only the latest
			// eligible request in each conversation should produce a reply.
			for _, m := range batch.Messages {
				if m.SenderID == batch.SelfID || m.Automated || m.Deleted || m.Recalled || m.Kind != "text" || strings.TrimSpace(m.Text) == "" {
					continue
				}
				if !trigger.Matches(m.Text) {
					continue
				}
				view := s.backend.AutomationContext(m.ConversationID, m.ID, cfg.ContextMessages)
				if !view.Valid || !policy.Matches(view.ConversationID, view.PeerID, view.Title) {
					continue
				}
				s.pending[m.ConversationID] = m
			}
		}
		if !batch.More {
			return
		}
	}
}

func (s *Service) drainPending() time.Duration {
	if s.ctx.Err() != nil {
		clear(s.pending)
		return 0
	}
	if len(s.pending) == 0 {
		return 0
	}
	s.mu.Lock()
	cfg := cloneConfig(s.state.Config).EffectiveModel()
	s.mu.Unlock()
	if !cfg.Enabled {
		clear(s.pending)
		return 0
	}
	delay := time.Duration(0)
	for conversation, m := range s.pending {
		view := s.backend.AutomationContext(conversation, m.ID, cfg.ContextMessages)
		if !view.Valid || view.Locked || view.ResetPending {
			delete(s.pending, conversation)
			continue
		}
		s.mu.Lock()
		busy := len(s.active) >= 2
		for _, j := range s.active {
			busy = busy || j.conversation == conversation
		}
		wait := time.Duration(0)
		for _, t := range s.state.Tasks {
			if t.ConversationID == conversation {
				remaining := time.Until(t.UpdatedAt.Add(time.Duration(cfg.CooldownSeconds) * time.Second))
				if remaining > wait {
					wait = remaining
				}
			}
		}
		s.mu.Unlock()
		if busy {
			continue
		}
		if wait > 0 {
			if delay == 0 || wait < delay {
				delay = wait
			}
			continue
		}
		delete(s.pending, conversation)
		s.start(cfg, m, view)
	}
	return delay
}

func (s *Service) start(cfg domain.AIConfig, m domain.AutomationMessage, view domain.AutomationContext) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.state.Config.Enabled || len(s.active) >= 2 {
		return
	}
	for _, j := range s.active {
		if j.conversation == m.ConversationID {
			return
		}
	}
	now := time.Now()
	sum := sha256.Sum256([]byte(view.SelfID + "/" + m.ConversationID + "/" + m.ID))
	id := fmt.Sprintf("ai-%x", sum[:16])
	hourly := 0
	for _, task := range s.state.Tasks {
		if task.ID == id {
			return
		}
		if now.Sub(task.UpdatedAt) < time.Hour {
			hourly++
		}
		if task.ConversationID == m.ConversationID && now.Sub(task.UpdatedAt) < time.Duration(cfg.CooldownSeconds)*time.Second {
			return
		}
	}
	if hourly >= 30 {
		s.state.Notice = "已达到每小时 30 个自动回复任务的限制"
		s.signalLocked()
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
	j := &job{id: id, conversation: m.ConversationID, trigger: m.ID, ctx: ctx, cancel: cancel}
	s.active[id] = j
	s.state.Problem = ""
	if len(s.state.Tasks) >= 100 {
		s.state.Tasks = slices.Clone(s.state.Tasks[len(s.state.Tasks)-99:])
	}
	s.state.Tasks = append(s.state.Tasks, domain.AITask{ID: id, ConversationID: m.ConversationID, TriggerID: m.ID, Status: "running", UpdatedAt: now})
	if !s.persistLocked() {
		delete(s.active, id)
		cancel()
		s.signalLocked()
		return
	}
	s.signalLocked()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		defer func() {
			select {
			case s.work <- struct{}{}:
			default:
			}
		}()
		err := s.run(j, cfg, view)
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.active, id)
		s.state.Approvals = slices.DeleteFunc(s.state.Approvals, func(a domain.AIApproval) bool { return a.TaskID == id })
		for i := range s.state.Tasks {
			t := &s.state.Tasks[i]
			if t.ID != id {
				continue
			}
			t.Status = "submitted"
			if err != nil {
				t.Status = "failed"
				if ctx.Err() != nil || errors.Is(err, context.Canceled) {
					t.Status = "cancelled"
				} else {
					s.state.Problem = err.Error()
				}
			}
			t.UpdatedAt = time.Now()
		}
		s.persistLocked()
		s.signalLocked()
	}()
}

func (s *Service) valid(j *job) bool {
	if j.ctx.Err() != nil {
		return false
	}
	v := s.backend.AutomationContext(j.conversation, j.trigger, 1)
	s.mu.Lock()
	policy, _ := domain.CompileAutomationPolicy(s.state.Config.AutomationPolicy())
	s.mu.Unlock()
	return v.Valid && !v.Locked && !v.ResetPending && policy.Matches(v.ConversationID, v.PeerID, v.Title)
}

func (s *Service) taskStatus(j *job, status string, tool bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Tasks {
		if t := &s.state.Tasks[i]; t.ID == j.id {
			t.Status = status
			if tool {
				t.ToolCalls++
			}
			t.UpdatedAt = time.Now()
		}
	}
	ok := s.persistLocked()
	s.signalLocked()
	return ok
}

func (s *Service) approve(j *job, t availableTool, call toolCall, sequence int) error {
	if !s.valid(j) {
		return context.Canceled
	}
	if t.auto {
		// Compatibility identities do not grant unattended tool authority.
		if s.backend.AutomationContext(j.conversation, j.trigger, 1).Trusted {
			return nil
		}
	}
	answer := make(chan bool, 1)
	s.mu.Lock()
	j.answer = answer
	id := fmt.Sprintf("%s-%d", j.id, sequence)
	s.state.Approvals = append(s.state.Approvals, domain.AIApproval{ID: id, TaskID: j.id,
		ConversationID: j.conversation, Server: t.server.config.Name, Tool: t.name, Arguments: call.Function.Arguments})
	s.signalLocked()
	s.mu.Unlock()
	s.taskStatus(j, "waiting", false)
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.state.Approvals = slices.DeleteFunc(s.state.Approvals, func(a domain.AIApproval) bool { return a.ID == id })
		s.signalLocked()
	}()
	select {
	case <-j.ctx.Done():
		return j.ctx.Err()
	case allowed := <-answer:
		if !allowed {
			return errors.New("工具操作已拒绝")
		}
	}
	if !s.valid(j) {
		return context.Canceled
	}
	return nil
}

func (s *Service) run(j *job, cfg domain.AIConfig, view domain.AutomationContext) error {
	key, err := s.key(cfg)
	if err != nil {
		return err
	}
	request := modelRequest{Model: cfg.Model, MaxTokens: cfg.MaxOutputTokens,
		Messages: []modelMessage{{Role: "system", Content: cfg.SystemPrompt}}}
	remaining := 48 << 10
	var history []modelMessage
	for i := len(view.Messages) - 1; i >= 0; i-- {
		m := view.Messages[i]
		if len(m.Text) > remaining {
			break
		}
		remaining -= len(m.Text)
		role := "user"
		if m.SenderID == view.SelfID {
			role = "assistant"
		}
		history = append(history, modelMessage{Role: role, Content: m.Text})
	}
	if len(history) == 0 {
		return errors.New("消息超出 AI 上下文限制")
	}
	slices.Reverse(history)
	request.Messages = append(request.Messages, history...)
	tools := make(map[string]availableTool)
	for _, serverConfig := range cfg.Servers {
		if serverConfig.Disabled {
			continue
		}
		if cfg.MaxToolCalls == 0 {
			break
		}
		cfg := serverConfig
		if len(cfg.AllowedTools) == 0 {
			continue
		}
		headers, err := s.mcpHeaderValues(cfg, "", nil)
		if err != nil {
			return err
		}
		m := &mcpClient{config: cfg, http: s.client, auth: headers}
		defer m.close()
		list, err := m.discover(j.ctx)
		if err != nil {
			return err
		}
		for _, t := range list {
			tools[t.definition.Function.Name] = t
			request.Tools = append(request.Tools, t.definition)
		}
	}
	if len(request.Tools) > 32 {
		return errors.New("单次任务最多开放 32 个工具")
	}
	used := 0
	for {
		if !s.valid(j) {
			return context.Canceled
		}
		message, err := complete(j.ctx, s.client, cfg.Endpoint, key, request)
		if err != nil {
			return err
		}
		request.Messages = append(request.Messages, message)
		if len(message.ToolCalls) == 0 {
			if strings.TrimSpace(message.Content) == "" {
				return errors.New("模型未返回文字回复")
			}
			if !s.valid(j) {
				return context.Canceled
			}
			if !s.taskStatus(j, "sending", false) {
				return errors.New("无法保存发送任务")
			}
			done := make(chan error, 1)
			s.backend.Submit(domain.Command{Kind: domain.SendAutomaticReply,
				AutomaticReply: &domain.AutomaticReply{RequestID: j.id, ConversationID: j.conversation, TriggerID: j.trigger, Text: message.Content, Context: j.ctx},
				OnResult:       func(err error) { done <- err }})
			select {
			case <-j.ctx.Done():
				return j.ctx.Err()
			case err := <-done:
				return err
			}
		}
		if used+len(message.ToolCalls) > cfg.MaxToolCalls {
			return errors.New("模型工具调用次数超出限制，已停止任务")
		}
		for _, call := range message.ToolCalls {
			used++
			t, exists := tools[call.Function.Name]
			if !exists {
				return errors.New("模型请求了未授权的工具")
			}
			if err := validateArguments(t.definition.Function.Parameters, []byte(call.Function.Arguments)); err != nil {
				// Validation failures are safe to report to the model because no
				// external operation has started. This lets it correct malformed
				// arguments and still produce a user-facing answer. Actual MCP
				// execution errors remain terminal because their outcome may be
				// uncertain and must not be retried automatically.
				request.Messages = append(request.Messages, modelMessage{
					Role: "tool", ToolCallID: call.ID,
					Content: "工具参数校验失败，工具未执行。请根据提供的 inputSchema 修正参数后重试。",
				})
				continue
			}
			if err := s.approve(j, t, call, used); err != nil {
				return err
			}
			if !s.valid(j) {
				return context.Canceled
			}
			if !s.taskStatus(j, "running", true) {
				return errors.New("无法保存工具执行记录")
			}
			result, err := t.call(j.ctx, call.Function.Arguments)
			if err != nil {
				return err
			} // uncertain operations are never retried automatically
			request.Messages = append(request.Messages, modelMessage{Role: "tool", Content: result, ToolCallID: call.ID})
		}
	}
}

// Binding keys to their configured endpoint also protects recovery after a
// configuration write fails after the operating system saved a new key.
type savedCredential struct{ Endpoint, Key string }

func (s *Service) savedKey(endpoint string) (string, error) {
	raw, err := s.secrets.Load()
	if err != nil || raw == "" {
		return "", err
	}
	var saved savedCredential
	if json.Unmarshal([]byte(raw), &saved) != nil || saved.Endpoint != endpoint {
		return "", errors.New("模型凭据与当前地址不匹配，请重新保存凭据")
	}
	return saved.Key, nil
}
