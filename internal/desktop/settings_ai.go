package desktop

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/vivaui/viva/components"
	"github.com/vivaui/viva/gfx"
	"github.com/vivaui/viva/ui"

	"goim/internal/domain"
	"goim/internal/i18n"
)

type aiApprovalView struct {
	approval  domain.AIApproval
	arguments ui.Field
}
type aiContactChoice struct {
	id, title string
	selected  bool
	group     bool
}
type aiToolChoice struct {
	name, description string
	allowed, auto     bool
}
type aiHeaderChoice struct {
	id                       string
	name, value, env, prefix ui.Field
	fromEnv                  bool
}
type aiProviderCard struct {
	provider domain.AIProvider
	summary  string
}

type aiSettingsPanel struct {
	announcedApproval                                 string
	service                                           domain.AIService
	scope                                             gfx.Scope
	state                                             domain.AIState
	draft                                             domain.AIConfig
	version                                           uint64
	ready                                             bool
	tab, workTab                                      string
	modal, error                                      string
	pendingSave                                       bool
	saveVersion                                       uint64
	editingID                                         string
	preset                                            string
	name, endpoint, model, key, keyEnv                ui.Field
	clearKey                                          bool
	discoveryID                                       string
	discovery                                         domain.AIDiscovery
	modelQuery                                        ui.Field
	filteredModels                                    []string
	filterKey                                         string
	providers                                         []aiProviderCard
	contactChoices                                    []aiContactChoice
	contactQuery                                      ui.Field
	titlePattern                                      ui.Field
	scopeMode                                         string
	triggerMode                                       string
	triggers                                          ui.Field
	triggerAll, caseSensitive                         bool
	context, timeout, cooldown, output, calls, prompt ui.Field
	serverName, serverURL                             ui.Field
	serverDisabled                                    bool
	headerChoices                                     []aiHeaderChoice
	serverImport                                      bool
	importJSON                                        ui.Field
	showImport                                        bool
	toolChoices                                       []aiToolChoice
	manualTool                                        ui.Field
	approvals                                         []aiApprovalView
	taskLines                                         []string
	detailID                                          string
	detailRevision                                    uint64
	detailEvents                                      []aiTaskEventView
	detailSelected                                    int
	detailBody                                        ui.Field
	detailSummary                                     string
	managed                                           map[string]bool
	openSettings                                      func()
}

func aiNewID(prefix string) string {
	var id [10]byte
	_, _ = rand.Read(id[:])
	return prefix + hex.EncodeToString(id[:])
}

func (u *UI) attachAI(service domain.AIService) {
	u.panels.ai.service = service
	u.panels.ai.openSettings = func() { u.setSection(sectionSettings); u.panels.selectSettingsTab(panelSettingsAI) }
	u.panels.ai.observe(u.state)
	if service == nil {
		return
	}
	go func() {
		for {
			select {
			case _, ok := <-service.AIUpdates():
				if !ok {
					return
				}
				u.invalidator.Invalidate()
			case <-u.done:
				return
			}
		}
	}()
}

func (a *aiSettingsPanel) closeModal() {
	if a.modal == "task-detail" && a.service != nil {
		a.service.SubmitAI(domain.AICommand{Kind: "close_task_detail"})
	}
	a.detailID, a.detailSummary = "", ""
	a.detailEvents = nil
	a.detailBody.SetText("")
	a.detailRevision = 0
	a.state.TaskDetail = nil
	a.modal = ""
	a.key.SetText("")
	for i := range a.headerChoices {
		a.headerChoices[i].value.SetText("")
	}
	a.headerChoices = nil
	a.importJSON.SetText("")
	a.showImport = false
	a.serverImport = false
	a.clearKey = false
	a.error = ""
	a.discoveryID = ""
	a.discovery = domain.AIDiscovery{}
	a.pendingSave = false
}
func (a *aiSettingsPanel) observe(state domain.State) {
	if a.service == nil {
		return
	}
	if state.Locked {
		a.closeModal()
		a.approvals = nil
		clear(a.managed)
		return
	}
	a.state = a.service.AISnapshot()
	a.observeTaskDetail()
	if a.pendingSave && a.state.Problem == "" && a.state.ConfigVersion > a.saveVersion {
		a.closeModal()
	}
	if a.pendingSave && a.state.Problem != "" {
		a.pendingSave = false
	}
	if !a.ready || a.version != a.state.ConfigVersion {
		a.ready = true
		a.version = a.state.ConfigVersion
		a.draft = a.state.Config
		a.draft.Providers = slices.Clone(a.state.Config.Providers)
		a.draft.PeerIDs = slices.Clone(a.state.Config.PeerIDs)
		a.draft.ConversationIDs = slices.Clone(a.state.Config.ConversationIDs)
		a.draft.Servers = slices.Clone(a.state.Config.Servers)
		a.context.SetText(strconv.Itoa(a.draft.ContextMessages))
		a.timeout.SetText(strconv.Itoa(a.draft.TimeoutSeconds))
		a.cooldown.SetText(strconv.Itoa(a.draft.CooldownSeconds))
		a.output.SetText(strconv.Itoa(a.draft.MaxOutputTokens))
		a.calls.SetText(strconv.Itoa(a.draft.MaxToolCalls))
		a.prompt.SetText(a.draft.SystemPrompt)
		a.titlePattern.SetText(a.draft.TitlePattern)
		a.scopeMode = a.draft.ScopeMode
		if a.scopeMode == "" {
			a.scopeMode = "either"
		}
		a.triggerMode = a.draft.Trigger.Mode
		a.triggers.SetText(strings.Join(a.draft.Trigger.Values, "\n"))
		a.triggerAll = a.draft.Trigger.MatchAll
		a.caseSensitive = a.draft.Trigger.CaseSensitive
		if a.triggerMode == "" {
			a.triggerMode = "all"
			if a.draft.Prefix != "" {
				a.triggerMode = "prefix"
				a.triggers.SetText(a.draft.Prefix)
				a.caseSensitive = true
			}
		}
		if a.tab == "" {
			a.tab = "providers"
		}
		if a.workTab == "" {
			a.workTab = "overview"
		}
	}
	a.providers = a.providers[:0]
	for _, p := range a.state.Config.Providers {
		summary := p.Model
		if summary == "" {
			summary = i18n.T("尚未选择模型")
		}
		if slices.Contains(a.state.ProviderKeys, p.ID) {
			summary += " · " + i18n.T("已保存凭据")
		}
		a.providers = append(a.providers, aiProviderCard{provider: p, summary: summary})
	}
	// Preserve argument editor scroll and selection across unrelated notifications.
	previous := a.approvals
	a.approvals = nil
	for _, approval := range a.state.Approvals {
		view := aiApprovalView{approval: approval}
		found := false
		for _, old := range previous {
			if old.approval.ID == approval.ID && old.approval.Arguments == approval.Arguments {
				view = old
				found = true
				break
			}
		}
		if !found {
			view.arguments.SetText(approval.Arguments)
		}
		a.approvals = append(a.approvals, view)
	}
	a.taskLines = a.taskLines[:0]
	for i := len(a.state.Tasks) - 1; i >= 0; i-- {
		task := a.state.Tasks[i]
		title := state.Conversation(task.ConversationID).Title
		if title == "" {
			title = task.ConversationID
		}
		a.taskLines = append(a.taskLines, fmt.Sprintf("%s · %s · %s · %d", task.UpdatedAt.Local().Format("15:04:05"), title, aiTaskLabel(task.Status), task.ToolCalls))
	}
	matcher, _ := domain.CompileAutomationPolicy(a.state.Config.AutomationPolicy())
	if a.managed == nil {
		a.managed = make(map[string]bool)
	}
	clear(a.managed)
	for _, c := range state.Conversations {
		group := state.Group(c.GroupID)
		available := c.Kind == "direct" && state.DirectReadOnlyReason(state.Peer(c.PeerID)) == "" ||
			c.Kind == "group" && group.ID != "" && !group.Left && !group.Dissolved && slices.Contains(group.Members, state.Self.ID) && len(group.Members) > 1
		if available && !c.Hidden && matcher.Matches(c.ID, c.PeerID, c.Title) {
			a.managed[c.ID] = true
		}
	}
	if a.discoveryID != "" {
		for _, d := range a.state.Discoveries {
			if d.ID == a.discoveryID {
				a.discovery = d
				break
			}
		}
		if a.modal == "server" && a.discovery.Endpoint == strings.TrimSpace(a.serverURL.Text()) && a.discovery.SourceID == strings.TrimSpace(a.serverName.Text()) && !a.discovery.Busy && a.discovery.Problem == "" && len(a.discovery.Tools) > 0 {
			for _, tool := range a.discovery.Tools {
				if !slices.ContainsFunc(a.toolChoices, func(c aiToolChoice) bool { return c.name == tool.Name }) {
					a.toolChoices = append(a.toolChoices, aiToolChoice{name: tool.Name, description: tool.Description})
				}
			}
		}
		a.filterModels()
	} else if a.modal == "provider" {
		a.filterModels()
	}
}

func aiTaskLabel(status string) string {
	labels := map[string]string{"running": "处理中", "waiting": "等待工具确认", "sending": "正在提交回复", "submitted": "已提交发送", "cancelled": "已取消", "failed": "失败，外部操作结果可能需核对", "interrupted": "已中断，不自动重试"}
	if label, ok := labels[status]; ok {
		return i18n.T(label)
	}
	return status
}

func (p *Panels) aiID(name string) gfx.ID { return p.tree.ID(p.ai.scope, name) }
func aiTabLabel(tab string) string {
	switch tab {
	case "providers":
		return i18n.T("模型服务")
	case "reply":
		return i18n.T("自动回复")
	case "mcp":
		return "MCP"
	default:
		return i18n.T("高级")
	}
}

var aiSettingsTabs = []string{"providers", "reply", "mcp", "advanced"}

func (p *Panels) drawSettingsAI(theme ui.Theme, state domain.State) {
	a := &p.ai
	if a.service == nil {
		ui.Paragraph(i18n.T("此运行方式未加载 AI 服务，普通聊天仍然可用。"), 3).Muted()
		return
	}
	ui.Tabs(&a.tab, aiSettingsTabs, aiTabLabel).Line().FillWidth().Height(44)
	ui.Column().FillWidth().PadY(14).Gap(12).Children(func() {
		switch a.tab {
		case "providers":
			p.drawAIProviders(theme)
		case "reply":
			p.drawAIReplySettings(theme, state)
		case "mcp":
			p.drawAIMCPSettings(theme)
		case "advanced":
			p.drawAIAdvanced(theme)
		}
		p.drawAIFeedback(theme)
	})
}

func (p *Panels) drawAIFeedback(theme ui.Theme) {
	a := &p.ai
	if a.error != "" {
		ui.Paragraph(a.error, 4).Color(theme.Danger)
	}
	if a.state.Problem != "" {
		ui.Paragraph(a.state.Problem, 4).Color(theme.Danger)
	}
	if a.state.Notice != "" {
		ui.Paragraph(a.state.Notice, 3).Muted()
	}
}

func (p *Panels) drawAIProviders(theme ui.Theme) {
	a := &p.ai
	panelSection(i18n.T("模型提供商"), i18n.T("可以添加多个账号或服务。自动回复使用默认提供商及其选定模型。"), func() {
		if namedButton(p.aiID("add-provider"), i18n.T("添加提供商")).Clicked() {
			ui.After(func() { p.openAIProvider(domain.AIProvider{}) })
		}
		for _, card := range a.providers {
			provider := card.provider
			ui.Key(provider.ID)
			ui.Column().FillWidth().Gap(10).Pad(16).Radius(radiusCard).Border(1, theme.Border).Children(func() {
				ui.Row().FillWidth().Items(ui.Center).Gap(10).Children(func() {
					ui.Text(provider.Name).Weight(gfx.WeightSemibold).Grow(1).Ellipsis()
					if provider.ID == a.state.Config.DefaultProviderID {
						ui.Text(i18n.T("默认")).Muted()
					} else if ui.Button(i18n.T("设为默认")).Small().Outline().Clicked() {
						ui.After(func() {
							cfg := a.state.Config
							cfg.DefaultProviderID = provider.ID
							p.submitAIConfig(cfg, provider.ID, "", false, false)
						})
					}
					if namedButton(p.aiID("provider-"+provider.ID), i18n.T("设置")).Small().Outline().Clicked() {
						ui.After(func() { p.openAIProvider(provider) })
					}
				})
				ui.Text(card.summary).Muted().Ellipsis()
				ui.Text(provider.Endpoint).Muted().FontSize(theme.Metrics.FontSizeS).Ellipsis()
			})
		}
		if len(a.providers) == 0 {
			ui.Column().FillWidth().Pad(24).Gap(8).Radius(radiusCard).Background(theme.Muted).Children(func() {
				ui.Text(i18n.T("连接你的第一个模型服务")).Weight(gfx.WeightSemibold)
				ui.Paragraph(i18n.T("内置 DeepSeek、OpenAI 等预设，也支持本地模型和自定义兼容接口。"), 3).Muted()
			})
		}
	})
}

var aiScopeModes = []string{"contacts", "title", "either", "both"}

func aiScopeLabel(v string) string {
	switch v {
	case "contacts":
		return i18n.T("仅选中联系人或群聊")
	case "title":
		return i18n.T("仅匹配标题正则")
	case "both":
		return i18n.T("选中范围且匹配标题")
	default:
		return i18n.T("选中范围或匹配标题")
	}
}

var aiTriggerModes = []string{"all", "prefix", "contains", "exact", "regex"}

func aiTriggerLabel(v string) string {
	switch v {
	case "prefix":
		return i18n.T("消息前缀")
	case "contains":
		return i18n.T("包含关键词")
	case "exact":
		return i18n.T("完整匹配")
	case "regex":
		return i18n.T("正则表达式")
	default:
		return i18n.T("所有文字消息")
	}
}

func (p *Panels) drawAIReplySettings(theme ui.Theme, state domain.State) {
	a := &p.ai
	panelSection(i18n.T("AI 托管"), i18n.T("托管会话会停用手动输入。聊天窗口可随时恢复手动回复，原有草稿会保留。"), func() {
		p.settingsRow(theme, i18n.T("启用 AI 自动回复"), i18n.T("仅处理保存之后收到的私聊和群聊文字，不回放历史消息。"), func() { ui.Switch(&a.draft.Enabled, "").Hit(p.aiID("enabled"), i18n.T("启用 AI 自动回复")) })
	})
	panelSectionGap()
	panelSection(i18n.T("监听范围"), i18n.T("联系人和群聊白名单与聊天标题正则可以单独使用，也可以组合筛选。"), func() {
		p.settingsRow(theme, i18n.T("联系人和群聊白名单"), fmt.Sprintf(i18n.T("已选择 %d 个联系人或群聊"), len(a.draft.PeerIDs)+len(a.draft.ConversationIDs)), func() {
			if namedButton(p.aiID("choose-contacts"), i18n.T("选择联系人或群聊")).Outline().Clicked() {
				ui.After(func() { p.openAIContacts(state) })
			}
		})
		p.settingsRow(theme, i18n.T("筛选方式"), "", func() { ui.Select(&a.scopeMode, aiScopeModes, aiScopeLabel).Width(240).Label(i18n.T("筛选方式")) })
		p.aiText(theme, "title-pattern", "聊天标题正则", "留空不按标题筛选，示例为 ^客服|咨询$", &a.titlePattern, "")
	})
	panelSectionGap()
	panelSection(i18n.T("消息触发规则"), i18n.T("只在监听范围内匹配消息。可以配置多个词，按任一或全部规则触发。"), func() {
		p.settingsRow(theme, i18n.T("私聊无需触发词"), i18n.T("开启后，符合监听范围的私聊文字均可触发；群聊继续使用下方规则。"), func() {
			ui.Switch(&a.draft.DirectWithoutTrigger, "").Hit(p.aiID("direct-without-trigger"), i18n.T("私聊无需触发词"))
		})
		p.settingsRow(theme, i18n.T("触发方式"), "", func() {
			ui.Select(&a.triggerMode, aiTriggerModes, aiTriggerLabel).Width(240).Label(i18n.T("触发方式"))
		})
		if a.triggerMode != "all" {
			ui.TextArea(&a.triggers, i18n.T("触发词或表达式"), i18n.T("每行一个规则"), ui.WithID(p.aiID("triggers"))).FillWidth().Height(100)
			ui.Row().Gap(16).Children(func() {
				ui.Checkbox(&a.triggerAll, i18n.T("需要匹配全部规则"))
				ui.Checkbox(&a.caseSensitive, i18n.T("区分大小写"))
			})
		}
	})
	if namedButton(p.aiID("save-reply"), i18n.T("保存自动回复设置")).Clicked() {
		ui.After(p.saveAIReply)
	}
}

func (p *Panels) saveAIReply() {
	a := &p.ai
	cfg := a.state.Config
	cfg.Enabled = a.draft.Enabled
	cfg.DirectWithoutTrigger = a.draft.DirectWithoutTrigger
	cfg.PeerIDs = slices.Clone(a.draft.PeerIDs)
	cfg.ConversationIDs = slices.Clone(a.draft.ConversationIDs)
	cfg.TitlePattern = strings.TrimSpace(a.titlePattern.Text())
	cfg.ScopeMode = a.scopeMode
	cfg.Prefix = ""
	cfg.Trigger = domain.AITrigger{Mode: a.triggerMode, MatchAll: a.triggerAll, CaseSensitive: a.caseSensitive}
	if a.triggerMode != "all" {
		for _, v := range strings.Split(a.triggers.Text(), "\n") {
			if v = strings.TrimSpace(v); v != "" {
				cfg.Trigger.Values = append(cfg.Trigger.Values, v)
			}
		}
	}
	if _, err := domain.CompileAutomationPolicy(cfg.AutomationPolicy()); err != nil {
		a.error = err.Error()
		return
	}
	if _, err := domain.CompileAITrigger(cfg.Trigger, ""); err != nil {
		a.error = err.Error()
		return
	}
	if cfg.DirectWithoutTrigger && cfg.Trigger.Mode == "all" {
		a.error = i18n.T("私聊无需触发词时，请为群聊设置触发规则")
		return
	}
	p.submitAIConfig(cfg, "", "", false, false)
}

func (p *Panels) drawAIAdvanced(theme ui.Theme) {
	a := &p.ai
	panelSection(i18n.T("任务与模型限额"), i18n.T("同时最多 2 个任务，每小时最多 30 个。工具执行和等待确认共用任务超时。"), func() {
		p.aiText(theme, "context", "上下文消息数", "1 至 40，仅包含当前会话文字，总计不超过 48 KiB", &a.context, "12")
		p.aiText(theme, "timeout", "任务超时秒数", "5 至 3600，包含等待人工确认的时间", &a.timeout, "90")
		p.aiText(theme, "cooldown", "回复冷却秒数", "1 至 3600，限制同一会话连续触发", &a.cooldown, "5")
		p.aiText(theme, "output", "最大输出 Token", "1 至 8192", &a.output, "1024")
		p.aiText(theme, "calls", "最大工具调用次数", "0 至 256，设为 0 时仅允许文字回复", &a.calls, "32")
	})
	panelSectionGap()
	ui.Text(i18n.T("系统提示词"))
	ui.TextArea(&a.prompt, i18n.T("系统提示词"), "", ui.WithID(p.aiID("prompt"))).FillWidth().Height(140)
	if namedButton(p.aiID("save-advanced"), i18n.T("保存高级设置")).Clicked() {
		ui.After(func() {
			cfg := a.state.Config
			for _, f := range []struct {
				field  *ui.Field
				target *int
			}{{&a.context, &cfg.ContextMessages}, {&a.timeout, &cfg.TimeoutSeconds}, {&a.cooldown, &cfg.CooldownSeconds}, {&a.output, &cfg.MaxOutputTokens}, {&a.calls, &cfg.MaxToolCalls}} {
				value, err := strconv.Atoi(strings.TrimSpace(f.field.Text()))
				if err != nil {
					a.error = i18n.T("限额须为整数")
					return
				}
				*f.target = value
			}
			cfg.SystemPrompt = a.prompt.Text()
			p.submitAIConfig(cfg, "", "", false, false)
		})
	}
}

func (p *Panels) aiText(theme ui.Theme, id, label, description string, field *ui.Field, placeholder string) {
	p.settingsRow(theme, i18n.T(label), i18n.T(description), func() {
		p.settingsControl(300, func() { ui.TextField(field, i18n.T(label), placeholder, ui.WithID(p.aiID(id))).FillWidth() })
	})
}
func (p *Panels) submitAIConfig(cfg domain.AIConfig, provider, key string, clearKey, closeModal bool) {
	a := &p.ai
	a.error = ""
	a.saveVersion = a.state.ConfigVersion
	a.pendingSave = closeModal
	command := domain.AICommand{Kind: "configure", Config: cfg, ProviderID: provider, Key: key, ClearKey: clearKey}
	if a.modal == "server" {
		command.ServerID, command.Server = a.editingID, p.aiServerDraft()
		command.HeaderValues = a.headerValues()
	}
	a.service.SubmitAI(command)
	for i := range a.headerChoices {
		a.headerChoices[i].value.SetText("")
	}
	a.key.SetText("")
}

func (u *UI) presentAIApproval() {
	a := &u.panels.ai
	if u.state.Locked || u.detachedWindow || len(a.state.Approvals) == 0 {
		return
	}
	id := a.state.Approvals[len(a.state.Approvals)-1].ID
	if a.announcedApproval == id {
		return
	}
	a.announcedApproval = id
	u.showToast(i18n.T("待确认的工具操作"), i18n.T("请打开侧边栏 AI 助手核对并允许或拒绝本次操作。"), components.ToastInfo)
}
