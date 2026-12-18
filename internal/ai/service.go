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
	detail                    domain.AITaskDetail
	traceSecrets              []string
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
	v.TaskDetail = cloneTaskDetail(v.TaskDetail)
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
	case "task_detail":
		if view := s.backend.ReadAutomation(-1); view.Locked || view.ResetPending {
			return
		}
		s.mu.Lock()
		s.state.TaskDetail = nil
		for _, task := range s.state.Tasks {
			if task.ID != c.ID {
				continue
			}
			if j := s.active[c.ID]; j != nil {
				s.state.TaskDetail = cloneTaskDetail(&j.detail)
			} else {
				detail, err := loadTaskDetail(s.dir, c.ID)
				if err != nil {
					detail = domain.AITaskDetail{TaskID: c.ID, Problem: "此任务没有可用的执行详情，旧版本记录不包含交互内容。"}
				}
				s.state.TaskDetail = &detail
			}
			break
		}
		s.signalLocked()
		s.mu.Unlock()
	case "close_task_detail":
		s.mu.Lock()
		s.state.TaskDetail = nil
		s.signalLocked()
		s.mu.Unlock()
	case "clear_records":
		s.mu.Lock()
		if len(s.active) == 0 {
			s.state.Tasks = nil
			s.state.TaskDetail = nil
			if err := pruneTaskDetails(s.dir, nil); err != nil {
				s.state.Problem = "清理任务详情失败，请检查数据目录权限"
			}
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
		if batch.Locked || batch.ResetPending {
			s.state.TaskDetail = nil
			s.signalLocked()
		}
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
				view := s.backend.AutomationContext(m.ConversationID, m.ID, cfg.ContextMessages)
				if !view.Valid || !policy.Matches(view.ConversationID, view.PeerID, view.Title) {
					continue
				}
				if !(cfg.DirectWithoutTrigger && view.Kind == "direct") && !trigger.Matches(m.Text) {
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
	j := &job{id: id, conversation: m.ConversationID, trigger: m.ID, ctx: ctx, cancel: cancel, detail: domain.AITaskDetail{TaskID: id}}
	s.active[id] = j
	s.state.Problem = ""
	if len(s.state.Tasks) >= 100 {
		s.state.Tasks = slices.Clone(s.state.Tasks[len(s.state.Tasks)-99:])
	}
	s.state.Tasks = append(s.state.Tasks, domain.AITask{ID: id, ConversationID: m.ConversationID, TriggerID: m.ID, Status: "running", UpdatedAt: now, StartedAt: now, Provider: cfg.DefaultProviderID, Model: cfg.Model, MaxToolCalls: cfg.MaxToolCalls})
	if !s.persistLocked() {
		delete(s.active, id)
		cancel()
		s.signalLocked()
		return
	}
	_ = pruneTaskDetails(s.dir, s.state.Tasks)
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
		s.trace(j, domain.AITaskEvent{Kind: "task", Status: "running", Content: "任务已开始"})
		err := s.run(j, cfg, view)
		event := domain.AITaskEvent{Kind: "task", Status: "submitted", Content: "回复已提交可靠投递链路"}
		if err != nil {
			event.Status, event.Content = "failed", err.Error()
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				event.Status = "cancelled"
			}
		}
		s.trace(j, event)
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
				t.Error = redactTaskText(err.Error(), j.traceSecrets)
				if ctx.Err() != nil || errors.Is(err, context.Canceled) {
					t.Status = "cancelled"
				} else {
					s.state.Problem = t.Error
				}
			}
			t.UpdatedAt = time.Now()
			t.FinishedAt = t.UpdatedAt
		}
		if err := saveTaskDetail(s.dir, j.detail); err != nil {
			s.state.Problem = "保存任务详情失败"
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

func (s *Service) approve(j *job, t availableTool, call toolCall, sequence int) (err error) {
	automatic := false
	defer func() {
		status := "allowed"
		content := "已允许工具操作"
		if err != nil {
			status, content = "denied", err.Error()
		} else if automatic {
			content = "根据工具配置自动允许"
		}
		s.trace(j, domain.AITaskEvent{Kind: "approval", Status: status, Server: t.server.config.Name, Tool: t.name, CallID: call.ID, Content: content})
	}()
	if !s.valid(j) {
		return context.Canceled
	}
	if t.auto {
		automatic = true
		return nil
	}
	answer := make(chan bool, 1)
	s.mu.Lock()
	j.answer = answer
	id := fmt.Sprintf("%s-%d", j.id, sequence)
	s.state.Approvals = append(s.state.Approvals, domain.AIApproval{ID: id, TaskID: j.id,
		ConversationID: j.conversation, Server: t.server.config.Name, Tool: t.name, Arguments: call.Function.Arguments})
	s.signalLocked()
	s.mu.Unlock()
	s.trace(j, domain.AITaskEvent{Kind: "approval", Status: "waiting", Server: t.server.config.Name, Tool: t.name, CallID: call.ID, Content: "等待人工确认"})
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
	s.addTraceSecrets(j, key)
	request := modelRequest{Model: cfg.Model, MaxTokens: cfg.MaxOutputTokens,
		Messages: []modelMessage{{Role: "system", Content: cfg.SystemPrompt}}}
	remaining := 48 << 10
	var history []modelMessage
	for i := len(view.Messages) - 1; i >= 0; i-- {
		m := view.Messages[i]
		role := "user"
		content := m.Text
		if m.SenderID == view.SelfID {
			role = "assistant"
		} else if view.Kind == "group" {
			content = "[" + m.SenderID + "] " + content
		}
		if len(content) > remaining {
			break
		}
		remaining -= len(content)
		history = append(history, modelMessage{Role: role, Content: content})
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
		for _, values := range headers {
			s.addTraceSecrets(j, values...)
		}
		m := &mcpClient{config: cfg, http: s.client, auth: headers}
		defer m.close()
		list, err := m.discover(j.ctx)
		if err != nil {
			return err
		}
		s.trace(j, domain.AITaskEvent{Kind: "discovery", Status: "completed", Server: cfg.Name, Content: traceJSON(listDefinitions(list))})
		for _, t := range list {
			tools[t.definition.Function.Name] = t
			request.Tools = append(request.Tools, t.definition)
		}
	}
	if len(request.Tools) > 32 {
		return errors.New("单次任务最多开放 32 个工具")
	}
	used, round := 0, 0
	tracedMessages := 0
	lastResult := ""
	for {
		if !s.valid(j) {
			return context.Canceled
		}
		finalizing := used >= cfg.MaxToolCalls
		if finalizing {
			request.Tools, request.ToolChoice = nil, "none"
		}
		if finalizing && cfg.MaxToolCalls > 0 {
			request.Messages = append(request.Messages, modelMessage{Role: "system", Content: fmt.Sprintf("本次任务已达到 %d 次工具调用尝试的上限。所有未执行的调用均不得视为成功。请根据已有结果给出最终文字回复，明确已完成内容及尚未完成的部分，不再调用工具。", cfg.MaxToolCalls)})
			s.trace(j, domain.AITaskEvent{Kind: "limit", Status: "reached", Content: fmt.Sprintf("已达到 %d 次工具调用尝试上限，开始总结已有结果。", cfg.MaxToolCalls)})
		}
		round++
		traceRequest := request
		traceRequest.Messages = request.Messages[tracedMessages:]
		if round > 1 {
			traceRequest.Tools = nil
		}
		s.trace(j, domain.AITaskEvent{Kind: "model_request", Status: "running", Round: round, Content: traceJSON(traceRequest)})
		compactModelContext(&request)
		tracedMessages = len(request.Messages)
		s.mu.Lock()
		for i := range s.state.Tasks {
			if t := &s.state.Tasks[i]; t.ID == j.id {
				t.ModelCalls++
				t.UpdatedAt = time.Now()
			}
		}
		s.signalLocked()
		s.mu.Unlock()
		started := time.Now()
		message, err := complete(j.ctx, s.client, cfg.Endpoint, key, request)
		if err != nil {
			s.trace(j, domain.AITaskEvent{Kind: "model_response", Status: "failed", Round: round, Content: err.Error(), DurationMillis: time.Since(started).Milliseconds()})
			if finalizing && s.valid(j) {
				return s.sendReply(j, budgetFallback(used, lastResult))
			}
			return err
		}
		s.trace(j, domain.AITaskEvent{Kind: "model_response", Status: "completed", Role: "assistant", Round: round, Content: traceJSON(message), DurationMillis: time.Since(started).Milliseconds()})
		request.Messages = append(request.Messages, message)
		if finalizing {
			if len(message.ToolCalls) != 0 || strings.TrimSpace(message.Content) == "" {
				message.Content = budgetFallback(used, lastResult)
			}
			return s.sendReply(j, message.Content)
		}
		if len(message.ToolCalls) == 0 {
			if strings.TrimSpace(message.Content) == "" {
				return errors.New("模型未返回文字回复")
			}
			return s.sendReply(j, message.Content)
		}
		for _, call := range message.ToolCalls {
			t, exists := tools[call.Function.Name]
			event := domain.AITaskEvent{Kind: "tool_request", Status: "requested", Tool: call.Function.Name, CallID: call.ID, Content: call.Function.Arguments, Round: round}
			if exists {
				event.Server, event.Tool = t.server.config.Name, t.name
			}
			s.trace(j, event)
			if used >= cfg.MaxToolCalls {
				result := "已达到本次任务的工具调用尝试上限，此调用未执行。请根据已有结果总结。"
				request.Messages = append(request.Messages, modelMessage{Role: "tool", ToolCallID: call.ID, Content: result})
				event.Kind, event.Status, event.Content = "tool_result", "skipped", result
				s.trace(j, event)
				continue
			}
			used++
			if !exists {
				return errors.New("模型请求了未授权的工具")
			}
			if err := validateArguments(t.definition.Function.Parameters, []byte(call.Function.Arguments)); err != nil {
				result := "工具参数校验失败，工具未执行。请根据提供的 inputSchema 修正参数后重试。"
				request.Messages = append(request.Messages, modelMessage{Role: "tool", ToolCallID: call.ID, Content: result})
				event.Kind, event.Status, event.Content = "tool_result", "invalid", result+"\n"+err.Error()
				s.trace(j, event)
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
			started := time.Now()
			result, err := t.call(j.ctx, call.Function.Arguments)
			event.Kind, event.Status, event.Content, event.DurationMillis = "tool_result", "completed", result, time.Since(started).Milliseconds()
			if err != nil {
				event.Status, event.Content = "failed", err.Error()
			}
			s.trace(j, event)
			if err != nil {
				return err
			} // Uncertain operations are never retried automatically.
			lastResult = result
			request.Messages = append(request.Messages, modelMessage{Role: "tool", Content: result, ToolCallID: call.ID})
		}
	}
}

func (s *Service) sendReply(j *job, text string) error {
	if !s.valid(j) {
		return context.Canceled
	}
	if !s.taskStatus(j, "sending", false) {
		return errors.New("无法保存发送任务")
	}
	s.trace(j, domain.AITaskEvent{Kind: "reply", Status: "sending", Role: "assistant", Content: text})
	done := make(chan error, 1)
	s.backend.Submit(domain.Command{Kind: domain.SendAutomaticReply,
		AutomaticReply: &domain.AutomaticReply{RequestID: j.id, ConversationID: j.conversation, TriggerID: j.trigger, Text: text, Context: j.ctx},
		OnResult:       func(err error) { done <- err }})
	select {
	case <-j.ctx.Done():
		return j.ctx.Err()
	case err := <-done:
		return err
	}
}

func budgetFallback(used int, result string) string {
	text := fmt.Sprintf("本次任务已达到 %d 次工具调用尝试的上限，已停止继续调用工具。最终总结暂不可用，任务可能尚未全部完成。", used)
	if result != "" {
		text += "\n\n最后一次工具返回的原始结果（不代表整个任务已完成）\n" + boundedText(result, 8<<10)
	}
	return text
}

// Preserve protocol call/result pairs while shortening older large tool payloads.
// Full local events remain available up to the separate trace storage limits.
func compactModelContext(request *modelRequest) {
	total := 0
	for _, m := range request.Messages {
		total += len(m.Content) + len(m.ReasoningContent)
		for _, c := range m.ToolCalls {
			total += len(c.Function.Arguments)
		}
	}
	if total <= 256<<10 {
		return
	}
	for i := range request.Messages {
		m := &request.Messages[i]
		if m.Role != "tool" || len(m.Content) <= 512 {
			continue
		}
		original := len(m.Content)
		m.Content = boundedText(m.Content, 512) + "\n[较早的工具结果因上下文大小限制已缩短，完整内容见本地任务详情（受记录容量限制）。]"
		total -= original - len(m.Content)
		if total <= 256<<10 {
			return
		}
	}
	// Remove complete older assistant/tool turns together so every remaining
	// tool result retains its matching assistant call. Keep original chat context.
	for total > 256<<10 {
		start := -1
		for i, message := range request.Messages {
			if len(message.ToolCalls) > 0 {
				start = i
				break
			}
		}
		if start < 0 {
			break
		}
		end := start + 1
		for end < len(request.Messages) && request.Messages[end].Role == "tool" {
			end++
		}
		if end >= len(request.Messages)-1 {
			break
		}
		for _, message := range request.Messages[start:end] {
			total -= len(message.Content) + len(message.ReasoningContent)
			for _, call := range message.ToolCalls {
				total -= len(call.Function.Arguments)
			}
		}
		request.Messages = slices.Delete(request.Messages, start, end)
	}
}

func boundedText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && text[limit]&0xc0 == 0x80 {
		limit--
	}
	return text[:limit] + "\n[内容已截断]"
}

func listDefinitions(tools []availableTool) []toolDefinition {
	result := make([]toolDefinition, 0, len(tools))
	for _, t := range tools {
		result = append(result, t.definition)
	}
	return result
}

func traceJSON(value any) string { data, _ := json.MarshalIndent(value, "", "  "); return string(data) }

func cloneTaskDetail(detail *domain.AITaskDetail) *domain.AITaskDetail {
	if detail == nil {
		return nil
	}
	clone := *detail
	clone.Events = slices.Clone(detail.Events)
	return &clone
}

func (s *Service) addTraceSecrets(j *job, values ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, value := range values {
		if value != "" && !slices.Contains(j.traceSecrets, value) {
			j.traceSecrets = append(j.traceSecrets, value)
		}
	}
}

func (s *Service) trace(j *job, event domain.AITaskEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	appendTaskEvent(&j.detail, event, j.traceSecrets)
	if event.Kind == "model_response" || event.Kind == "tool_result" || event.Kind == "task" {
		if err := saveTaskDetail(s.dir, j.detail); err != nil {
			j.detail.Problem = "保存任务详情失败，当前内容仅在本次运行中可用"
		}
	}
	if s.state.TaskDetail != nil && s.state.TaskDetail.TaskID == j.id {
		s.state.TaskDetail = cloneTaskDetail(&j.detail)
	}
	s.signalLocked()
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
