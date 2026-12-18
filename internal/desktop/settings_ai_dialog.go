package desktop

import (
	"fmt"
	"slices"
	"strings"

	"github.com/vivaui/viva/gfx"
	"github.com/vivaui/viva/ui"

	"goim/internal/domain"
	"goim/internal/i18n"
)

var aiProviderPresets = domain.AIProviderPresets()

func (p *Panels) openAIProvider(provider domain.AIProvider) {
	a := &p.ai
	a.closeModal()
	a.modal = "provider"
	a.editingID = provider.ID
	a.preset = provider.Kind
	if a.preset == "" {
		a.preset = "deepseek"
	}
	if provider.ID == "" {
		provider.ID = aiNewID("provider-")
		for _, preset := range aiProviderPresets {
			if preset.ID == a.preset {
				provider.Kind, provider.Name, provider.Endpoint = preset.ID, preset.Name, preset.Endpoint
				break
			}
		}
	}
	a.editingID = provider.ID
	a.name.SetText(provider.Name)
	a.endpoint.SetText(provider.Endpoint)
	a.model.SetText(provider.Model)
	a.keyEnv.SetText(provider.KeyEnv)
	a.key = ui.Field{Secure: true}
	a.filterKey = ""
	a.filteredModels = nil
	a.modelQuery.SetText("")
}
func (p *Panels) aiProviderDraft() domain.AIProvider {
	a := &p.ai
	return domain.AIProvider{ID: a.editingID, Kind: a.preset, Name: strings.TrimSpace(a.name.Text()), Endpoint: strings.TrimRight(strings.TrimSpace(a.endpoint.Text()), "/"), Model: strings.TrimSpace(a.model.Text()), KeyEnv: strings.TrimSpace(a.keyEnv.Text())}
}
func (p *Panels) saveAIProvider() {
	a := &p.ai
	provider := p.aiProviderDraft()
	if provider.Name == "" || provider.Endpoint == "" {
		a.error = i18n.T("请填写名称和服务地址")
		return
	}
	cfg := a.state.Config
	cfg.Providers = slices.Clone(cfg.Providers)
	index := slices.IndexFunc(cfg.Providers, func(p domain.AIProvider) bool { return p.ID == provider.ID })
	if index < 0 {
		cfg.Providers = append(cfg.Providers, provider)
	} else {
		cfg.Providers[index] = provider
	}
	if cfg.DefaultProviderID == "" {
		cfg.DefaultProviderID = provider.ID
	}
	p.submitAIConfig(cfg, provider.ID, a.key.Text(), a.clearKey, true)
}
func (a *aiSettingsPanel) filterModels() {
	key := fmt.Sprintf("%s/%t/%d/%s", a.discovery.ID, a.discovery.Busy, len(a.discovery.Models), a.modelQuery.Text())
	if a.filterKey == key {
		return
	}
	a.filterKey = key
	a.filteredModels = a.filteredModels[:0]
	query := strings.ToLower(strings.TrimSpace(a.modelQuery.Text()))
	for _, model := range a.discovery.Models {
		if strings.Contains(strings.ToLower(model), query) {
			a.filteredModels = append(a.filteredModels, model)
		}
	}
}

func (p *Panels) aiDialog(title, description, focus string) ui.Box {
	return p.dialog(ui.DialogSpec{Title: i18n.T(title), Description: i18n.T(description), Width: 650, Scope: p.aiID("dialog"), DismissID: p.aiID("dismiss"), CloseID: p.aiID("close"), InitialFocusID: p.aiID(focus)})
}
func (p *Panels) aiDialogField(name, label string, field *ui.Field, placeholder string) {
	ui.Column().FillWidth().Gap(5).Children(func() {
		ui.Text(i18n.T(label)).Muted().FontSize(textSize(12))
		ui.TextField(field, i18n.T(label), placeholder, ui.WithID(p.aiID(name))).FillWidth()
	})
}
func (p *Panels) aiDialogError(theme ui.Theme) {
	a := &p.ai
	if a.error != "" {
		ui.Paragraph(a.error, 4).Color(theme.Danger)
	}
	if a.state.Problem != "" {
		ui.Paragraph(a.state.Problem, 4).Color(theme.Danger)
	}
}
func (p *Panels) drawAIDialogs(theme ui.Theme, state domain.State) {
	switch p.ai.modal {
	case "task-detail":
		p.drawAITaskDetailDialog(theme)
	case "provider":
		p.drawAIProviderDialog(theme)
	case "contacts":
		p.drawAIContactDialog(theme, state)
	case "server":
		if p.ai.serverImport {
			p.drawAIMCPImportDialog(theme)
		} else {
			p.drawAIServerDialog(theme)
		}
	case "delete-provider", "delete-server":
		p.drawAIDeleteDialog(theme)
	}
}
func (p *Panels) drawAIProviderDialog(theme ui.Theme) {
	a := &p.ai
	dialog := p.aiDialog("配置模型提供商", "凭据按提供商分别保存。可获取模型列表，也可手动输入模型标识。", "provider-name")
	var cancel, save, remove bool
	dialog.Body(func() {
		ui.Scroll().FillWidth().MaxHeight(p.aiDialogBodyHeight()).Scrollbars().Children(func() {
			ui.Column().FillWidth().Gap(12).Children(func() {
				preset := domain.AIProviderPreset{}
				presets := aiProviderPresets
				for _, v := range presets {
					if v.ID == a.preset {
						preset = v
					}
				}
				ui.Part("provider-preset")
				if ui.Select(&preset, presets, func(p domain.AIProviderPreset) string { return i18n.T(p.Name) }).FillWidth().Label(i18n.T("厂商预设")).Changed() {
					selected := preset
					ui.After(func() {
						a.preset = selected.ID
						a.name.SetText(i18n.T(selected.Name))
						a.endpoint.SetText(selected.Endpoint)
						a.model.SetText("")
						a.key.SetText("")
						a.discoveryID = ""
						a.discovery = domain.AIDiscovery{}
						a.filteredModels = nil
					})
				}
				p.aiDialogField("provider-name", "显示名称", &a.name, "")
				p.aiDialogField("endpoint", "模型服务地址", &a.endpoint, "https://api.example.com/v1")
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(a.endpoint.Text())), "http://") {
					ui.Paragraph(i18n.T("HTTP 会明文传输 API Key 与消息内容。仅在可信网络使用。"), 2).Color(theme.Danger)
				}
				p.aiDialogField("key", "模型 API Key", &a.key, i18n.T("留空保留已保存的凭据"))
				p.aiDialogField("key-env", "凭据环境变量", &a.keyEnv, "OPENAI_API_KEY")
				ui.Checkbox(&a.clearKey, i18n.T("清除凭据"))
				ui.Row().FillWidth().Gap(10).Items(ui.End).Children(func() {
					ui.Column().Grow(1).Basis(0).Children(func() { p.aiDialogField("model", "模型名称", &a.model, i18n.T("选择或手动填写模型")) })
					if namedButton(p.aiID("fetch-models"), i18n.T("获取模型列表")).Outline().Disabled(a.discovery.Busy).Clicked() {
						ui.After(func() {
							a.discoveryID = aiNewID("models-")
							a.discovery = domain.AIDiscovery{ID: a.discoveryID, Busy: true}
							a.service.SubmitAI(domain.AICommand{Kind: "list_models", ID: a.discoveryID, Provider: p.aiProviderDraft(), Key: a.key.Text(), ClearKey: a.clearKey})
						})
					}
				})
				if a.discovery.Busy {
					ui.Text(i18n.T("正在获取模型列表…")).Muted()
				}
				if a.discovery.Problem != "" {
					ui.Paragraph(a.discovery.Problem, 3).Color(theme.Danger)
				}
				if len(a.discovery.Models) > 0 && a.discovery.Endpoint == strings.TrimRight(strings.TrimSpace(a.endpoint.Text()), "/") {
					if ui.TextField(&a.modelQuery, i18n.T("筛选模型"), i18n.T("搜索模型"), ui.WithID(p.aiID("model-search"))).FillWidth().Changed() {
						ui.After(a.filterModels)
					}
					ui.Scroll().FillWidth().Height(130).Scrollbars().Children(func() {
						ui.Column().FillWidth().Gap(2).Children(func() {
							for _, model := range a.filteredModels {
								ui.Key(model)
								if ui.Button(model).Ghost().FillWidth().Clicked() {
									selected := model
									ui.After(func() { a.model.SetText(selected) })
								}
							}
						})
					})
				}
				if slices.ContainsFunc(a.state.Config.Providers, func(v domain.AIProvider) bool { return v.ID == a.editingID }) {
					if namedButton(p.aiID("test-provider"), i18n.T("测试已保存模型")).Small().Outline().Disabled(a.state.Busy).Clicked() {
						a.service.SubmitAI(domain.AICommand{Kind: "test", ProviderID: a.editingID})
					}
				}
				p.aiDialogError(theme)
			})
		})
	})
	dialog.Footer(func() {
		exists := slices.ContainsFunc(a.state.Config.Providers, func(v domain.AIProvider) bool { return v.ID == a.editingID })
		if exists {
			remove = namedButton(p.aiID("delete-provider"), i18n.T("删除提供商")).Outline().Disabled(a.pendingSave).Clicked()
		}
		cancel = dialogActionButton(p.aiID("cancel"), i18n.T("取消")).Outline().Clicked()
		save = dialogActionButton(p.aiID("save-provider"), i18n.T("保存提供商")).Disabled(a.pendingSave).Clicked()
	})
	if cancel || dialog.Dismissed() {
		a.closeModal()
	} else if remove {
		a.key.SetText("")
		a.modal = "delete-provider"
	} else if save {
		ui.After(p.saveAIProvider)
	}
}

func (p *Panels) openAIContacts(state domain.State) {
	a := &p.ai
	a.closeModal()
	a.modal = "contacts"
	a.contactQuery.SetText("")
	a.contactChoices = nil
	for _, peer := range state.Peers {
		if peer.ID == state.Self.ID || peer.ContactDeleted || peer.ContactHidden || state.DirectReadOnlyReason(peer) != "" {
			continue
		}
		selected := slices.Contains(a.draft.PeerIDs, peer.ID)
		for _, c := range state.Conversations {
			if c.PeerID == peer.ID && slices.Contains(a.draft.ConversationIDs, c.ID) {
				selected = true
				break
			}
		}
		title := peer.DisplayName()
		if title == "" {
			title = peer.ID
		}
		a.contactChoices = append(a.contactChoices, aiContactChoice{id: peer.ID, title: title, selected: selected})
	}
	for _, c := range state.Conversations {
		group := state.Group(c.GroupID)
		if c.Kind != "group" || c.Hidden || group.ID == "" || group.Left || group.Dissolved || !slices.Contains(group.Members, state.Self.ID) || len(group.Members) < 2 {
			continue
		}
		a.contactChoices = append(a.contactChoices, aiContactChoice{id: c.ID, title: c.Title, group: true, selected: slices.Contains(a.draft.ConversationIDs, c.ID)})
	}
	slices.SortFunc(a.contactChoices, func(l, r aiContactChoice) int { return strings.Compare(l.title, r.title) })
}
func (p *Panels) drawAIContactDialog(theme ui.Theme, state domain.State) {
	a := &p.ai
	dialog := p.aiDialog("选择自动回复联系人或群聊", "包含尚未建立会话的联系人和可发送的群聊。确认后还需要保存自动回复设置。", "contact-search")
	var cancel, save bool
	dialog.Body(func() {
		ui.Column().FillWidth().Gap(12).Children(func() {
			ui.TextField(&a.contactQuery, i18n.T("搜索联系人或群聊"), i18n.T("按名称搜索"), ui.WithID(p.aiID("contact-search"))).FillWidth()
			ui.Scroll().FillWidth().Height(290).Scrollbars().Children(func() {
				ui.Column().FillWidth().Gap(4).Children(func() {
					visible := 0
					for i := range a.contactChoices {
						v := &a.contactChoices[i]
						if !strings.Contains(strings.ToLower(v.title), strings.ToLower(a.contactQuery.Text())) {
							continue
						}
						visible++
						ui.Key(v.id)
						label := v.title
						if v.group {
							label += " " + i18n.T("（群聊）")
						}
						ui.Row().FillWidth().PadY(6).Children(func() { ui.Checkbox(&v.selected, label) })
					}
					if visible == 0 {
						ui.Text(i18n.T("没有匹配的联系人或群聊")).Muted()
					}
				})
			})
			count := 0
			for _, v := range a.contactChoices {
				if v.selected {
					count++
				}
			}
			ui.Text(fmt.Sprintf(i18n.T("已选择 %d 个联系人或群聊"), count)).Muted()
		})
	})
	dialog.Footer(func() {
		cancel = dialogActionButton(p.aiID("cancel"), i18n.T("取消")).Outline().Clicked()
		save = dialogActionButton(p.aiID("confirm-contacts"), i18n.T("确认选择")).Clicked()
	})
	if cancel || dialog.Dismissed() {
		a.closeModal()
	} else if save {
		for _, v := range a.contactChoices {
			if v.group {
				a.draft.ConversationIDs = slices.DeleteFunc(a.draft.ConversationIDs, func(id string) bool { return id == v.id })
			} else {
				a.draft.PeerIDs = slices.DeleteFunc(a.draft.PeerIDs, func(id string) bool { return id == v.id })
				for _, c := range state.Conversations {
					if c.PeerID == v.id {
						a.draft.ConversationIDs = slices.DeleteFunc(a.draft.ConversationIDs, func(id string) bool { return id == c.ID })
					}
				}
			}
		}
		for _, v := range a.contactChoices {
			if v.selected {
				if v.group {
					a.draft.ConversationIDs = append(a.draft.ConversationIDs, v.id)
				} else {
					a.draft.PeerIDs = append(a.draft.PeerIDs, v.id)
				}
			}
		}
		a.closeModal()
	}
}

func (p *Panels) drawAIMCPSettings(theme ui.Theme) {
	a := &p.ai
	panelSection(i18n.T("MCP 服务"), i18n.T("连接工具服务后，逐项选择可用工具。自动执行需要单独授权。"), func() {
		if namedButton(p.aiID("add-server"), i18n.T("添加 MCP 服务")).Clicked() {
			ui.After(func() { p.openAIServer(domain.AIMCPServer{}) })
		}
		if namedButton(p.aiID("import-server"), i18n.T("粘贴通用配置")).Outline().Clicked() {
			ui.After(func() {
				p.openAIServer(domain.AIMCPServer{})
				a.serverImport = true
				a.importJSON = ui.Field{Secure: true}
			})
		}
		for _, server := range a.state.Config.Servers {
			server := server
			ui.Key(server.Name)
			ui.Column().FillWidth().Pad(16).Gap(10).Radius(radiusCard).Border(1, theme.Border).Children(func() {
				ui.Row().FillWidth().Items(ui.Center).Gap(10).Children(func() {
					ui.Text(server.Name).Weight(gfx.WeightSemibold).Grow(1).Ellipsis()
					enabled := !server.Disabled
					if ui.Switch(&enabled, "").Label(i18n.T("启用 MCP 服务") + " " + server.Name).Changed() {
						ui.After(func() {
							cfg := a.state.Config
							cfg.Servers = slices.Clone(cfg.Servers)
							for i := range cfg.Servers {
								if cfg.Servers[i].Name == server.Name {
									cfg.Servers[i].Disabled = !enabled
								}
							}
							p.submitAIConfig(cfg, "", "", false, false)
						})
					}
					if namedButton(p.aiID("server-"+server.Name), i18n.T("设置")).Small().Outline().Clicked() {
						ui.After(func() { p.openAIServer(server) })
					}
				})
				ui.Text(server.URL).Muted().Ellipsis()
				ui.Text(fmt.Sprintf(i18n.T("已授权 %d 个工具，自动执行 %d 个"), len(server.AllowedTools), len(server.AutoApprove))).Muted()
			})
		}
		if len(a.state.Config.Servers) == 0 {
			ui.Paragraph(i18n.T("尚未连接工具服务。添加 Streamable HTTP 地址后，可获取工具目录并配置权限。"), 4).Muted()
		}
	})
}
func (p *Panels) openAIServer(server domain.AIMCPServer) {
	a := &p.ai
	a.closeModal()
	a.modal = "server"
	a.editingID = server.Name
	a.serverName.SetText(server.Name)
	a.serverURL.SetText(server.URL)
	a.headerChoices = nil
	for _, header := range server.Headers {
		a.addHeaderChoice(header)
	}
	if server.TokenEnv != "" && !slices.ContainsFunc(server.Headers, func(h domain.AIMCPHeader) bool { return strings.EqualFold(h.Name, "Authorization") }) {
		a.addHeaderChoice(domain.AIMCPHeader{Name: "Authorization", ValueEnv: server.TokenEnv, Prefix: "Bearer "})
	}
	a.serverDisabled = server.Disabled
	a.toolChoices = nil
	a.manualTool.SetText("")
	for _, name := range server.AllowedTools {
		a.toolChoices = append(a.toolChoices, aiToolChoice{name: name, allowed: true, auto: slices.Contains(server.AutoApprove, name)})
	}
}
func (p *Panels) aiServerDraft() domain.AIMCPServer {
	a := &p.ai
	server := domain.AIMCPServer{Name: strings.TrimSpace(a.serverName.Text()), URL: strings.TrimSpace(a.serverURL.Text()), Disabled: a.serverDisabled}
	for _, header := range a.headerChoices {
		h := domain.AIMCPHeader{Name: strings.TrimSpace(header.name.Text()), Prefix: header.prefix.Text()}
		if header.fromEnv {
			h.ValueEnv = strings.TrimSpace(header.env.Text())
		}
		server.Headers = append(server.Headers, h)
	}
	for _, tool := range a.toolChoices {
		if tool.allowed {
			server.AllowedTools = append(server.AllowedTools, tool.name)
			if tool.auto {
				server.AutoApprove = append(server.AutoApprove, tool.name)
			}
		}
	}
	return server
}
func (p *Panels) saveAIServer() {
	a := &p.ai
	cfg := a.state.Config
	cfg.Servers = slices.Clone(cfg.Servers)
	server := p.aiServerDraft()
	index := slices.IndexFunc(cfg.Servers, func(v domain.AIMCPServer) bool { return v.Name == a.editingID })
	if index < 0 {
		cfg.Servers = append(cfg.Servers, server)
	} else {
		cfg.Servers[index] = server
	}
	p.submitAIConfig(cfg, "", "", false, true)
}
func (p *Panels) drawAIServerDialog(theme ui.Theme) {
	a := &p.ai
	dialog := p.aiDialog("配置 MCP 服务", "Streamable HTTP 传输。获取目录只查询工具定义，不执行工具。", "server-name")
	var cancel, save, remove bool
	dialog.Body(func() {
		ui.Scroll().FillWidth().MaxHeight(p.aiDialogBodyHeight()).Scrollbars().Children(func() {
			ui.Column().FillWidth().Gap(12).Children(func() {
				p.aiDialogField("server-name", "服务名称", &a.serverName, "analysis")
				ui.Text(i18n.T("服务地址")).Muted().FontSize(textSize(12))
				if ui.TextField(&a.serverURL, i18n.T("服务地址"), "http://127.0.0.1:8000/mcp", ui.WithID(p.aiID("server-url"))).FillWidth().Changed() {
					ui.After(func() {
						a.toolChoices = nil
						a.discoveryID = ""
						a.discovery = domain.AIDiscovery{}
						for i := range a.headerChoices {
							a.headerChoices[i].value.SetText("")
						}
					})
				}
				p.drawAIHTTPHeaders(theme)
				if namedButton(p.aiID("discover-tools"), i18n.T("连接并获取工具")).Outline().Disabled(a.discovery.Busy).Clicked() {
					ui.After(func() {
						a.discoveryID = aiNewID("tools-")
						a.discovery = domain.AIDiscovery{ID: a.discoveryID, Busy: true}
						a.service.SubmitAI(domain.AICommand{Kind: "discover_tools", ID: a.discoveryID, Server: p.aiServerDraft(), ServerID: a.editingID, HeaderValues: a.headerValues()})
					})
				}
				if a.discovery.Busy {
					ui.Text(i18n.T("正在读取工具目录…")).Muted()
				}
				if a.discovery.Problem != "" {
					ui.Paragraph(a.discovery.Problem, 3).Color(theme.Danger)
				}
				ui.Text(i18n.T("工具权限")).Weight(gfx.WeightSemibold)
				ui.Paragraph(i18n.T("勾选允许使用的工具。默认每次确认，自动执行可能修改外部数据，请谨慎授权。"), 3).Muted()
				if len(a.toolChoices) > 0 {
					ui.Scroll().FillWidth().Height(175).Scrollbars().Children(func() {
						ui.Column().FillWidth().Gap(8).Children(func() {
							for i := range a.toolChoices {
								tool := &a.toolChoices[i]
								ui.Key(tool.name)
								ui.Column().FillWidth().Gap(4).Children(func() {
									ui.Row().FillWidth().Gap(12).Items(ui.Center).Children(func() {
										ui.Checkbox(&tool.allowed, tool.name).Grow(1).Basis(0)
										ui.Checkbox(&tool.auto, i18n.T("自动执行")).Disabled(!tool.allowed)
									})
									if tool.description != "" {
										ui.Paragraph(tool.description, 2).Muted().FontSize(theme.Metrics.FontSizeS)
									}
								})
							}
						})
					})
				}
				ui.Row().FillWidth().Gap(10).Children(func() {
					ui.TextField(&a.manualTool, i18n.T("手动工具名称"), i18n.T("也可手动添加工具名称"), ui.WithID(p.aiID("manual-tool"))).Grow(1)
					if namedButton(p.aiID("add-tool"), i18n.T("添加工具")).Outline().Clicked() {
						ui.After(func() {
							name := strings.TrimSpace(a.manualTool.Text())
							if name != "" && !slices.ContainsFunc(a.toolChoices, func(v aiToolChoice) bool { return v.name == name }) {
								a.toolChoices = append(a.toolChoices, aiToolChoice{name: name})
							}
							a.manualTool.SetText("")
						})
					}
				})
				p.aiDialogError(theme)
			})
		})
	})
	dialog.Footer(func() {
		if a.editingID != "" {
			remove = namedButton(p.aiID("delete-server"), i18n.T("删除服务")).Outline().Disabled(a.pendingSave).Clicked()
		}
		cancel = dialogActionButton(p.aiID("cancel"), i18n.T("取消")).Outline().Clicked()
		save = dialogActionButton(p.aiID("save-server"), i18n.T("保存服务")).Disabled(a.pendingSave).Clicked()
	})
	if cancel || dialog.Dismissed() {
		a.closeModal()
	} else if remove {
		a.modal = "delete-server"
	} else if save {
		ui.After(p.saveAIServer)
	}
}
func (p *Panels) drawAIDeleteDialog(theme ui.Theme) {
	a := &p.ai
	dialog := p.aiDialog("确认删除", "删除配置会取消当前 AI 任务。有其他提供商时，删除默认项会自动切换默认提供商。", "cancel")
	var cancel, remove bool
	dialog.Body(func() {
		ui.Paragraph(i18n.T("此操作会删除对应配置和已保存的提供商凭据。聊天记录保持不变。"), 3)
		p.aiDialogError(theme)
	})
	dialog.Footer(func() {
		cancel = dialogActionButton(p.aiID("cancel"), i18n.T("取消")).Outline().Clicked()
		remove = dialogActionButton(p.aiID("confirm-delete"), i18n.T("确认删除")).Disabled(a.pendingSave).Clicked()
	})
	if cancel || dialog.Dismissed() {
		a.closeModal()
	} else if remove {
		ui.After(func() {
			cfg := a.state.Config
			if a.modal == "delete-provider" {
				cfg.Providers = slices.DeleteFunc(slices.Clone(cfg.Providers), func(v domain.AIProvider) bool { return v.ID == a.editingID })
				if cfg.DefaultProviderID == a.editingID {
					cfg.DefaultProviderID = ""
					if len(cfg.Providers) > 0 {
						cfg.DefaultProviderID = cfg.Providers[0].ID
					} else {
						cfg.Enabled = false
						cfg.Endpoint = domain.DefaultAIConfig().Endpoint
						cfg.Model = ""
						cfg.KeyEnv = ""
					}
				}
			} else {
				cfg.Servers = slices.DeleteFunc(slices.Clone(cfg.Servers), func(v domain.AIMCPServer) bool { return v.Name == a.editingID })
			}
			p.submitAIConfig(cfg, "", "", false, true)
		})
	}
}

func (p *Panels) aiDialogBodyHeight() float32 {
	if p.dialogViewport.Height <= 0 {
		return 800
	}
	return max(260, p.dialogViewport.Height-240)
}
