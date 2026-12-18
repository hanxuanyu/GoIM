package desktop

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vivaui/viva/app"
	"github.com/vivaui/viva/gfx"
	vivaheadless "github.com/vivaui/viva/headless"
	"github.com/vivaui/viva/ui"

	"goim/internal/domain"
	"goim/internal/i18n"
)

type aiPanelBackend struct {
	state    domain.AIState
	commands []domain.AICommand
	updates  chan struct{}
}

func (a *aiPanelBackend) AISnapshot() domain.AIState  { return a.state }
func (a *aiPanelBackend) AIUpdates() <-chan struct{}  { return a.updates }
func (a *aiPanelBackend) SubmitAI(c domain.AICommand) { a.commands = append(a.commands, c) }

func shellQAClickTab(t *testing.T, session *vivaheadless.Session, label string) {
	t.Helper()
	for _, hit := range session.Snapshot().Hits {
		if hit.Role == gfx.RoleTab && hit.Label == label {
			if err := session.Click(hit.Bounds.X+hit.Bounds.Width/2, hit.Bounds.Y+hit.Bounds.Height/2); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("tab %q is not available", label)
}

func TestAISettingsSaveSecretAndPreserveDraftAcrossStatusUpdates(t *testing.T) {
	h := panelTestNewHarnessBounds(t, panelModuleSettings, panelTestDefaultState(t), ui.Rect{Width: 1440, Height: 1500})
	service := &aiPanelBackend{state: domain.AIState{Config: domain.DefaultAIConfig(), ConfigVersion: 1}}
	h.panels.ai.service = service
	h.panels.OnWake(h.state)
	h.click(h.panels.ids.settingsCategories.At(int(panelSettingsAI)))
	h.click(h.panels.aiID("add-provider"))
	for _, field := range []struct{ name, text string }{{"model", t.Name()}, {"key", fmt.Sprint(time.Now().UnixNano())}} {
		h.typeInto(h.panels.aiID(field.name), field.text)
	}
	if hit, ok := h.findHit(h.panels.aiID("key")); !ok || !hit.Secure {
		t.Fatal("API key is visible")
	}
	service.state.Notice = t.Name()
	h.panels.OnWake(h.state)
	if h.panels.ai.model.Text() != t.Name() {
		t.Fatal("status update discarded unsaved model")
	}
	h.click(h.panels.aiID("save-provider"))
	if len(service.commands) != 1 || service.commands[0].Kind != "configure" || len(service.commands[0].Config.Providers) != 1 || service.commands[0].Config.Providers[0].Model != t.Name() || service.commands[0].Key == "" {
		t.Fatal("AI configuration not submitted")
	}
	if h.panels.ai.key.Text() != "" {
		t.Fatal("key editor retained secret after save")
	}
	if len(h.commands) != 0 {
		t.Fatal("AI settings leaked into core command queue")
	}
	h.panels.ai.key.SetText(t.Name())
	h.click(h.panels.ids.settingsCategories.At(int(panelSettingsGeneral)))
	if h.panels.ai.key.Text() != "" {
		t.Fatal("key editor retained secret after leaving AI")
	}
}

func TestAISettingsHeadlessLayoutAndApprovals(t *testing.T) {
	for _, language := range []string{i18n.Chinese, i18n.English} {
		for _, theme := range []string{"light", "dark"} {
			for _, width := range []int{1040, 1440} {
				t.Run(fmt.Sprintf("%s-%s-%d", language, theme, width), func(t *testing.T) {
					state := shellTestState(t)
					state.Settings.Theme, state.Settings.Language = theme, language
					shell, session := openShellQA(t, state, width, 960)
					service := &aiPanelBackend{updates: make(chan struct{}, 1), state: domain.AIState{Config: domain.DefaultAIConfig(), ConfigVersion: 1}}
					cfg := &service.state.Config
					cfg.Providers = []domain.AIProvider{{ID: "primary", Kind: "deepseek", Name: "DeepSeek", Endpoint: "http://192.0.2.10/v1", Model: "deepseek-chat"}, {ID: "secondary", Kind: "openai", Name: "OpenAI", Endpoint: "https://api.openai.com/v1", Model: "gpt-5-mini"}}
					cfg.DefaultProviderID = "primary"
					cfg.Enabled = true
					cfg.PeerIDs = []string{state.Conversations[1].PeerID}
					cfg.Servers = []domain.AIMCPServer{{Name: "analysis", URL: "https://tools.example.com/mcp", AllowedTools: []string{"analyze"}}}
					cfg.Trigger = domain.AITrigger{Mode: "contains", Values: []string{"help", "分析"}}
					service.state.Tasks = []domain.AITask{{ID: "task", ConversationID: state.Conversations[1].ID, Status: "waiting", UpdatedAt: time.Now()}}
					service.state.Approvals = []domain.AIApproval{{ID: "approval", TaskID: "task", ConversationID: state.Conversations[1].ID, Server: "analysis", Tool: "analyze", Arguments: `{"query":"pending analysis"}`}}
					shell.attachAI(service)
					shot := func(stage string) {
						if dir := os.Getenv("GOIM_AI_SHOTS"); dir != "" {
							if err := os.MkdirAll(dir, 0700); err != nil {
								t.Fatal(err)
							}
							if err := session.Screenshot(filepath.Join(dir, fmt.Sprintf("%s-%s-%s-%d.png", stage, language, theme, width))); err != nil {
								t.Fatal(err)
							}
						}
					}
					shellQAClick(t, session, shell.ids.navSettings)
					shellQAClick(t, session, shell.panels.ids.settingsCategories.At(int(panelSettingsAI)))
					if err := session.Expect("text", i18n.T("模型提供商")); err != nil {
						t.Fatal(err)
					}
					if err := session.Expect("layout", "clean"); err != nil {
						t.Fatal(err)
					}
					if err := session.Expect("named"); err != nil {
						t.Fatal(err)
					}
					if dir := os.Getenv("GOIM_AI_SHOTS"); dir != "" {
						if err := os.MkdirAll(dir, 0700); err != nil {
							t.Fatal(err)
						}
						if err := session.Screenshot(filepath.Join(dir, fmt.Sprintf("ai-%s-%s-%d.png", language, theme, width))); err != nil {
							t.Fatal(err)
						}
					}
					for _, tab := range aiSettingsTabs {
						shellQAClickTab(t, session, aiTabLabel(tab))
						if err := session.Expect("layout", "clean"); err != nil {
							t.Fatal(tab, err)
						}
						if err := session.Expect("named"); err != nil {
							t.Fatal(tab, err)
						}
					}
					shellQAClickTab(t, session, aiTabLabel("providers"))
					shellQAClick(t, session, shell.panels.aiID("provider-primary"))
					a := &shell.panels.ai
					a.discoveryID = "models"
					provider := service.state.Config.Providers[0]
					service.state.Discoveries = []domain.AIDiscovery{{ID: "models", SourceID: provider.ID, Endpoint: provider.Endpoint, Models: []string{"deepseek-chat", "deepseek-reasoner"}}}
					shell.invalidator.Invalidate()
					if err := session.Driver().Pump(); err != nil {
						t.Fatal(err)
					}
					if err := session.Expect("text", i18n.T("配置模型提供商")); err != nil {
						t.Fatal("provider modal was not shown", err)
					}
					shot("provider")
					if err := session.Expect("text", "deepseek-reasoner"); err != nil {
						t.Fatal(err)
					}
					if err := session.Expect("text", i18n.T("HTTP 会明文传输 API Key 与消息内容。仅在可信网络使用。")); err != nil {
						t.Fatal("remote HTTP warning was not shown", err)
					}
					shot("provider")
					if err := session.Expect("layout", "clean"); err != nil {
						t.Fatal("provider dialog", err)
					}
					if err := session.Expect("named"); err != nil {
						t.Fatal(err)
					}
					shellQAClick(t, session, shell.panels.aiID("cancel"))
					shellQAClickTab(t, session, aiTabLabel("reply"))
					shellQAClick(t, session, shell.panels.aiID("choose-contacts"))
					if err := session.Expect("layout", "clean"); err != nil {
						t.Fatal("contacts dialog", err)
					}
					shellQAClick(t, session, shell.panels.aiID("cancel"))
					shellQAClickTab(t, session, aiTabLabel("mcp"))
					shellQAClick(t, session, shell.panels.aiID("server-analysis"))
					a.discoveryID = "tools"
					service.state.Discoveries = []domain.AIDiscovery{{ID: "tools", SourceID: "analysis", Endpoint: "https://tools.example.com/mcp", Tools: []domain.AIMCPTool{{Name: "analyze", Description: "Analyze the selected report."}, {Name: "query", Description: "Query available records."}}}}
					shell.invalidator.Invalidate()
					if err := session.Driver().Pump(); err != nil {
						t.Fatal(err)
					}
					if err := session.Expect("text", i18n.T("配置 MCP 服务")); err != nil {
						t.Fatal("MCP modal was not shown", err)
					}
					shot("mcp")
					if err := session.Expect("text", "query"); err != nil {
						t.Fatal(err)
					}
					shot("mcp")
					if err := session.Expect("layout", "clean"); err != nil {
						t.Fatal("MCP dialog", err)
					}
					shellQAClick(t, session, shell.panels.aiID("cancel"))
					shellQAClick(t, session, shell.ids.navAI)
					for _, tab := range aiWorkspaceTabs {
						shellQAClick(t, session, shell.panels.aiID("work-"+tab))
						shot("work-" + tab)
						if err := session.Expect("layout", "clean"); err != nil {
							t.Fatal("workbench", tab, err)
						}
					}
					shell.section = sectionMessages
					shell.selectConversation(state.Conversations[1].ID)
					shell.invalidator.Invalidate()
					if err := session.Driver().Pump(); err != nil {
						t.Fatal(err)
					}
					shot("managed-chat")
					if err := session.Expect("text", i18n.T("AI 托管中")); err != nil {
						t.Fatal("managed chat", err)
					}
					if err := session.Expect("layout", "clean"); err != nil {
						t.Fatal(err)
					}
				})
			}
		}
	}
	i18n.SetLanguage(i18n.Chinese)
}

func TestAIApprovalDisplaysCompleteReadOnlyArguments(t *testing.T) {
	state := panelTestDefaultState(t)
	state.Conversations = []domain.Conversation{{ID: t.Name(), Title: t.Name(), Kind: "direct", PeerID: t.Name()}}
	h := panelTestNewHarnessBounds(t, sectionAI, state, ui.Rect{Width: 1440, Height: 1200})
	service := &aiPanelBackend{state: domain.AIState{Config: domain.DefaultAIConfig(), ConfigVersion: 1,
		Approvals: []domain.AIApproval{{ID: t.Name(), TaskID: t.Name(), ConversationID: t.Name(), Server: "analysis", Tool: "query", Arguments: `{"query":"` + strings.Repeat(t.Name(), 20) + `"}`}}}}
	h.panels.ai.service = service
	h.panels.OnWake(h.state)
	h.panels.ai.workTab = "approvals"
	h.wake.Invalidate()
	if err := h.driver.Pump(); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, hit := range h.driver.Snapshot().Hits {
		if hit.Role == gfx.RoleTextField && hit.Label == "工具参数" {
			found = true
			if !hit.ReadOnly || !hit.Multiline {
				t.Fatal("approval arguments not read-only multiline")
			}
		}
	}
	if !found {
		t.Fatal("tool arguments missing")
	}
	h.clickLabelRole("允许本次操作", gfx.RoleButton)
	if len(service.commands) != 1 || service.commands[0].Kind != "approve" || service.commands[0].ID != t.Name() {
		t.Fatal("wrong approval")
	}
	state.Locked = true
	h.panels.OnWake(state)
	if len(h.panels.ai.approvals) != 0 {
		t.Fatal("approval arguments retained while locked")
	}
}

func BenchmarkAISettingsPaint(b *testing.B) {
	state := domain.State{Settings: domain.DefaultSettings(b.TempDir())}
	shell := New(newShellTestBackend(state))
	defer shell.Close()
	shell.section = sectionSettings
	shell.panels.settingsTab = panelSettingsAI
	shell.panels.ai.service = &aiPanelBackend{state: domain.AIState{Config: domain.DefaultAIConfig(), ConfigVersion: 1}}
	shell.panels.ai.observe(state)
	driver, err := app.NewDriver(shell.Config(), nil)
	if err != nil {
		b.Fatal(err)
	}
	defer driver.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		shell.invalidator.Invalidate()
		if err := driver.Pump(); err != nil {
			b.Fatal(err)
		}
	}
}

func TestAIProviderModelDiscoveryAndDefaultSelection(t *testing.T) {
	state := panelTestDefaultState(t)
	cfg := domain.DefaultAIConfig()
	cfg.Providers = []domain.AIProvider{{ID: "first", Kind: "deepseek", Name: "DeepSeek", Endpoint: "https://api.deepseek.com/v1", Model: t.Name()}, {ID: "second", Kind: "custom", Name: t.Name(), Endpoint: "https://example.invalid/v1", Model: t.Name()}}
	cfg.DefaultProviderID = "first"
	h := panelTestNewHarnessBounds(t, panelModuleSettings, state, ui.Rect{Width: 1440, Height: 1200})
	service := &aiPanelBackend{state: domain.AIState{Config: cfg, ConfigVersion: 1}}
	h.panels.ai.service = service
	h.panels.OnWake(state)
	h.click(h.panels.ids.settingsCategories.At(int(panelSettingsAI)))
	h.clickLabelRole("设为默认", gfx.RoleButton)
	if len(service.commands) != 1 || service.commands[0].Config.DefaultProviderID != "second" {
		t.Fatal("default provider not selected")
	}
	h.click(h.panels.aiID("provider-first"))
	h.click(h.panels.aiID("fetch-models"))
	c := service.commands[len(service.commands)-1]
	if c.Kind != "list_models" || c.Provider.ID != "first" {
		t.Fatal("wrong discovery target")
	}
	service.state.Discoveries = []domain.AIDiscovery{{ID: c.ID, Kind: c.Kind, Endpoint: c.Provider.Endpoint, Models: []string{t.Name()}}}
	h.panels.OnWake(state)
	if len(h.panels.ai.filteredModels) != 1 || h.panels.ai.filteredModels[0] != t.Name() {
		t.Fatal("model list did not appear without searching")
	}
	h.wake.Invalidate()
	if err := h.driver.Pump(); err != nil {
		t.Fatal(err)
	}
	h.clickLabelRole(t.Name(), gfx.RoleButton)
	if h.panels.ai.model.Text() != t.Name() {
		t.Fatal("model selection not applied")
	}
	h.click(h.panels.aiID("cancel"))
	if len(service.commands) != 2 {
		t.Fatal("cancel saved edits")
	}
}

func TestAIContactPickerAndVisualMCPPermissions(t *testing.T) {
	state := panelTestDefaultState(t)
	state.Peers = []domain.Peer{{ID: "contact", Name: t.Name()}}
	state.Groups = append(state.Groups, domain.Group{ID: "test-group", Name: "AI 群聊", Members: []string{state.Self.ID, "contact"}})
	state.Conversations = append(state.Conversations, domain.Conversation{ID: "group:test-group", Kind: "group", GroupID: "test-group", Title: "AI 群聊"})
	h := panelTestNewHarnessBounds(t, panelModuleSettings, state, ui.Rect{Width: 1440, Height: 1200})
	config := domain.DefaultAIConfig()
	config.Trigger = domain.AITrigger{Mode: "contains", Values: []string{"机器人"}}
	service := &aiPanelBackend{state: domain.AIState{Config: config, ConfigVersion: 1}}
	h.panels.ai.service = service
	h.panels.OnWake(state)
	h.click(h.panels.ids.settingsCategories.At(int(panelSettingsAI)))
	h.clickLabelRole(aiTabLabel("reply"), gfx.RoleTab)
	h.click(h.panels.aiID("choose-contacts"))
	h.clickLabelRole(t.Name(), gfx.RoleCheckbox)
	h.clickLabelRole("AI 群聊 （群聊）", gfx.RoleCheckbox)
	h.click(h.panels.aiID("confirm-contacts"))
	h.click(h.panels.aiID("direct-without-trigger"))
	h.click(h.panels.aiID("save-reply"))
	if len(service.commands) != 1 || len(service.commands[0].Config.PeerIDs) != 1 || service.commands[0].Config.PeerIDs[0] != "contact" {
		t.Fatal("contact without conversation not included")
	}
	if !slices.Contains(service.commands[0].Config.ConversationIDs, "group:test-group") {
		t.Fatal("selected group not included")
	}
	if !service.commands[0].Config.DirectWithoutTrigger {
		t.Fatal("direct chat trigger override not saved")
	}
	h.clickLabelRole(aiTabLabel("mcp"), gfx.RoleTab)
	h.click(h.panels.aiID("add-server"))
	h.typeInto(h.panels.aiID("server-name"), "analysis")
	h.typeInto(h.panels.aiID("server-url"), "http://127.0.0.1:8000/mcp")
	h.click(h.panels.aiID("discover-tools"))
	c := service.commands[len(service.commands)-1]
	if c.Kind != "discover_tools" || len(c.Server.AllowedTools) != 0 {
		t.Fatal("discovery grants tool authority")
	}
	service.state.Discoveries = []domain.AIDiscovery{{ID: c.ID, Kind: c.Kind, SourceID: c.Server.Name, Endpoint: c.Server.URL, Tools: []domain.AIMCPTool{{Name: t.Name(), Description: t.Name()}}}}
	h.panels.OnWake(state)
	h.wake.Invalidate()
	if err := h.driver.Pump(); err != nil {
		t.Fatal(err)
	}
	h.clickLabelRole(t.Name(), gfx.RoleCheckbox)
	h.clickLabelRole("自动执行", gfx.RoleCheckbox)
	h.click(h.panels.aiID("save-server"))
	result := service.commands[len(service.commands)-1].Config.Servers
	if len(result) != 1 || len(result[0].AllowedTools) != 1 || len(result[0].AutoApprove) != 1 {
		t.Fatal("tool permissions not saved")
	}
}

func TestAIManagedChatDisablesManualInputAndAllowsTakeover(t *testing.T) {
	state := shellTestState(t)
	c := state.Conversations[1]
	h := newShellTestHarness(t, state)
	cfg := domain.DefaultAIConfig()
	cfg.Enabled = true
	cfg.ConversationIDs = []string{c.ID}
	service := &aiPanelBackend{state: domain.AIState{Config: cfg, ConfigVersion: 1}}
	h.ui.panels.ai.service = service
	h.ui.panels.ai.observe(state)
	h.ui.section = sectionMessages
	h.ui.selectConversation(c.ID)
	h.ui.invalidator.Invalidate()
	if err := h.driver.Pump(); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, hit := range h.driver.Snapshot().Hits {
		if hit.Label == i18n.T("消息输入框") {
			found = true
			if !hit.Disabled || !hit.ReadOnly {
				t.Fatal("managed editor remains writable")
			}
			if hit.Bounds.Height < 60 {
				t.Fatalf("managed input area is clipped: height %v", hit.Bounds.Height)
			}
		}
	}
	if !found || h.ui.chatReadOnlyReason(c) == "" {
		t.Fatal("managed composer missing")
	}
	before := len(h.backend.commandLog())
	h.ui.sendChatText()
	if len(h.backend.commandLog()) != before {
		t.Fatal("managed text sent")
	}
	h.clickID(h.ui.tree.ID(h.ui.ids.chat, "ai-takeover"))
	if len(service.commands) != 1 || service.commands[0].Kind != "pause_conversation" {
		t.Fatal("manual takeover unavailable")
	}
	service.state.Config.PausedConversationIDs = []string{c.ID}
	service.state.ConfigVersion++
	h.ui.panels.ai.observe(state)
	h.ui.invalidator.Invalidate()
	if err := h.driver.Pump(); err != nil {
		t.Fatal(err)
	}
	if h.ui.chatReadOnlyReason(c) != "" {
		t.Fatal("manual input not restored")
	}
}
