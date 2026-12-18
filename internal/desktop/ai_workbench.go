package desktop

import (
	"fmt"
	"slices"

	"github.com/vivaui/viva/gfx"
	"github.com/vivaui/viva/ui"

	"goim/internal/domain"
	"goim/internal/i18n"
)

const sectionAI = "ai"

var aiWorkspaceTabs = []string{"overview", "approvals", "tasks", "tools"}

func aiWorkspaceLabel(tab string) string {
	switch tab {
	case "approvals":
		return i18n.T("待确认操作")
	case "tasks":
		return i18n.T("任务记录")
	case "tools":
		return i18n.T("可用工具")
	default:
		return i18n.T("托管概览")
	}
}

var aiNavIcon = gfx.Icon{ViewBox: 24, Stroke: 2, Cap: gfx.CapRound, Join: gfx.JoinRound, Commands: []gfx.PathCommand{
	gfx.MoveTo(9, 3), gfx.LineTo(15, 3), gfx.LineTo(15, 6), gfx.MoveTo(6, 6), gfx.LineTo(18, 6), gfx.CubicTo(19.1, 6, 20, 6.9, 20, 8), gfx.LineTo(20, 19), gfx.CubicTo(20, 20.1, 19.1, 21, 18, 21), gfx.LineTo(6, 21), gfx.CubicTo(4.9, 21, 4, 20.1, 4, 19), gfx.LineTo(4, 8), gfx.CubicTo(4, 6.9, 4.9, 6, 6, 6), gfx.ClosePath(), gfx.MoveTo(8, 11), gfx.LineTo(8, 13), gfx.MoveTo(16, 11), gfx.LineTo(16, 13), gfx.MoveTo(9, 17), gfx.LineTo(15, 17), gfx.MoveTo(1, 11), gfx.LineTo(1, 16), gfx.MoveTo(23, 11), gfx.LineTo(23, 16),
}}

func (p *Panels) drawAIWorkspace(theme ui.Theme, state domain.State) {
	a := &p.ai
	ui.Row().Fill().Children(func() {
		ui.Column().Width(240).FillHeight().Pad(20).Gap(12).Background(theme.Muted).Children(func() {
			ui.Row().Items(ui.Center).Gap(10).PadY(12).Children(func() {
				ui.Icon(aiNavIcon).Size(24, 24)
				ui.Text(i18n.T("AI 助手")).FontSize(textSize(20)).Weight(gfx.WeightSemibold)
			})
			ui.Paragraph(i18n.T("集中查看托管状态、工具确认和任务执行。"), 3).Muted()
			for _, tab := range aiWorkspaceTabs {
				ui.Part(tab)
				label := aiWorkspaceLabel(tab)
				button := namedButton(p.aiID("work-"+tab), label).FillWidth().Height(42)
				if a.workTab != tab {
					button.Ghost()
				}
				if button.Clicked() {
					a.workTab = tab
				}
			}
			ui.Spacer()
			if namedButton(p.aiID("open-settings"), i18n.T("AI 设置")).Outline().FillWidth().Clicked() && a.openSettings != nil {
				ui.After(a.openSettings)
			}
		})
		ui.Divider().FillHeight()
		ui.Column().Grow(1).FillHeight().Pad(28).Gap(14).Children(func() {
			ui.Text(aiWorkspaceLabel(a.workTab)).FontSize(textSize(22)).Weight(gfx.WeightSemibold)
			if a.service == nil {
				ui.Paragraph(i18n.T("此运行方式未加载 AI 服务，普通聊天仍然可用。"), 3).Muted()
				return
			}
			p.drawAIFeedback(theme)
			ui.Scroll().FillWidth().Grow(1).Scrollbars().Children(func() {
				ui.Column().FillWidth().Gap(16).PadSides(0, 8, 18, 0).Children(func() {
					switch a.workTab {
					case "approvals":
						p.drawAIApprovals(theme, state)
					case "tasks":
						p.drawAITasks(theme, state)
					case "tools":
						p.drawAIToolOverview(theme)
					default:
						p.drawAIOverview(theme, state)
					}
				})
			})
		})
	})
	p.drawAIDialogs(theme, state)
}

func (p *Panels) drawAIOverview(theme ui.Theme, state domain.State) {
	a := &p.ai
	ui.Column().FillWidth().Pad(20).Gap(12).Radius(radiusCard).Border(1, theme.Border).Children(func() {
		title := i18n.T("自动回复已关闭")
		if a.state.Config.Enabled {
			title = i18n.T("AI 托管已开启")
		}
		ui.Text(title).Weight(gfx.WeightSemibold).FontSize(textSize(18))
		effective := a.state.Config.EffectiveModel()
		if effective.Model != "" {
			ui.Text(effective.Model).Muted()
		}
		ui.Paragraph(i18n.T("托管中的会话会停用手动输入，可在聊天窗口随时恢复手动回复。"), 3).Muted()
		ui.Row().Gap(10).Children(func() {
			if namedButton(p.aiID("disable-all"), i18n.T("关闭全部 AI 托管")).Outline().Disabled(!a.state.Config.Enabled).Clicked() {
				a.service.SubmitAI(domain.AICommand{Kind: "disable"})
			}
			if namedButton(p.aiID("stop"), i18n.T("停止任务")).Outline().Clicked() {
				a.service.SubmitAI(domain.AICommand{Kind: "cancel"})
			}
		})
	})
	ui.Row().FillWidth().Gap(12).Children(func() {
		p.aiSummaryCard(i18n.T("托管会话"), len(a.managed))
		p.aiSummaryCard(i18n.T("待确认操作"), len(a.approvals))
		p.aiSummaryCard(i18n.T("任务记录"), len(a.state.Tasks))
	})
	panelSection(i18n.T("会话管理"), i18n.T("手动接管只暂停当前会话，恢复托管后仅处理新消息。"), func() {
		count := 0
		for _, c := range state.Conversations {
			if !a.managed[c.ID] && !slices.Contains(a.state.Config.PausedConversationIDs, c.ID) {
				continue
			}
			count++
			c := c
			ui.Key(c.ID)
			ui.Row().FillWidth().PadY(10).Items(ui.Center).Gap(12).Children(func() {
				ui.Text(c.Title).Grow(1).Ellipsis()
				label, kind := i18n.T("恢复手动回复"), "pause_conversation"
				if !a.managed[c.ID] {
					label, kind = i18n.T("恢复 AI 托管"), "resume_conversation"
				}
				if ui.Button(label).Small().Outline().Clicked() {
					a.service.SubmitAI(domain.AICommand{Kind: kind, ID: c.ID})
				}
			})
		}
		if count == 0 {
			ui.Paragraph(i18n.T("尚无托管会话。请先在 AI 设置中配置模型和监听范围。"), 3).Muted()
		}
	})
}
func (p *Panels) aiSummaryCard(label string, count int) {
	ui.Column().Grow(1).Basis(0).Pad(16).Gap(6).Radius(radiusCard).Border(1, ui.PageTheme().Border).Children(func() {
		ui.Text(fmt.Sprint(count)).FontSize(textSize(26)).Weight(gfx.WeightSemibold)
		ui.Text(label).Muted()
	})
}
func (p *Panels) drawAIApprovals(theme ui.Theme, state domain.State) {
	a := &p.ai
	if len(a.approvals) == 0 {
		ui.Paragraph(i18n.T("暂无待确认操作"), 3).Muted()
		return
	}
	ui.Paragraph(i18n.T("核对会话、服务、工具和完整参数后再允许。消息和工具描述可能包含误导内容。"), 4).Muted()
	for i := range a.approvals {
		v := &a.approvals[i]
		approval := v.approval
		ui.Key(approval.ID)
		ui.Column().FillWidth().Pad(18).Gap(12).Radius(radiusCard).Border(1, theme.Border).Children(func() {
			ui.Text(state.Conversation(approval.ConversationID).Title).Weight(gfx.WeightSemibold)
			ui.Text(approval.Server + " / " + approval.Tool).Muted()
			ui.TextArea(&v.arguments, i18n.T("工具参数"), "").ReadOnly(true).FillWidth().Height(180)
			ui.Row().Gap(10).Children(func() {
				ui.Part("allow")
				if ui.Button(i18n.T("允许本次操作")).Clicked() {
					a.service.SubmitAI(domain.AICommand{Kind: "approve", ID: approval.ID})
				}
				ui.Part("deny")
				if ui.Button(i18n.T("拒绝本次操作")).Outline().Clicked() {
					a.service.SubmitAI(domain.AICommand{Kind: "deny", ID: approval.ID})
				}
			})
		})
	}
}
func (p *Panels) drawAITasks(theme ui.Theme, state domain.State) {
	a := &p.ai
	ui.Row().FillWidth().Items(ui.Center).Gap(12).Children(func() {
		ui.Paragraph(i18n.T("详情会在本地保存聊天与工具内容。清除记录会一并删除。失败的工具操作不会自动重试。"), 3).Muted().Grow(1)
		if namedButton(p.aiID("clear-records"), i18n.T("清除任务记录")).Small().Outline().Disabled(a.state.Busy).Clicked() {
			a.service.SubmitAI(domain.AICommand{Kind: "clear_records"})
		}
	})
	if len(a.taskLines) == 0 {
		ui.Text(i18n.T("暂无任务记录")).Muted()
	}
	for i, line := range a.taskLines {
		task := a.state.Tasks[len(a.state.Tasks)-1-i]
		ui.Key(task.ID)
		ui.Column().FillWidth().Pad(16).Gap(8).Radius(radiusCard).Border(1, theme.Border).Children(func() {
			ui.Paragraph(line, 3)
			if namedButton(p.aiID("task-details-"+task.ID), i18n.T("执行详情")).Small().Outline().Clicked() {
				ui.After(func() {
					a.closeModal()
					a.modal = "task-detail"
					a.detailID = task.ID
					a.detailSelected = 0
					a.service.SubmitAI(domain.AICommand{Kind: "task_detail", ID: task.ID})
				})
			}
			if task.Status == "running" || task.Status == "waiting" || task.Status == "sending" {
				if ui.Button(i18n.T("取消任务")).Small().Outline().Clicked() {
					a.service.SubmitAI(domain.AICommand{Kind: "cancel", ID: task.ID})
				}
			}
		})
	}
}
func (p *Panels) drawAIToolOverview(theme ui.Theme) {
	a := &p.ai
	ui.Paragraph(i18n.T("这里显示已保存的工具授权。添加服务和修改权限请前往 AI 设置。"), 3).Muted()
	if len(a.state.Config.Servers) == 0 {
		ui.Text(i18n.T("尚未连接工具服务")).Muted()
	}
	for _, server := range a.state.Config.Servers {
		ui.Key(server.Name)
		ui.Column().FillWidth().Pad(18).Gap(10).Radius(radiusCard).Border(1, theme.Border).Children(func() {
			ui.Text(server.Name).Weight(gfx.WeightSemibold)
			if server.Disabled {
				ui.Text(i18n.T("已停用")).Muted()
			}
			for _, tool := range server.AllowedTools {
				mode := i18n.T("逐次确认")
				if slices.Contains(server.AutoApprove, tool) {
					mode = i18n.T("自动执行")
				}
				ui.Row().FillWidth().Gap(12).Children(func() { ui.Text(tool).Grow(1).Ellipsis(); ui.Text(mode).Muted() })
			}
		})
	}
}

func (u *UI) drawAIManagedComposer(conversation domain.Conversation) {
	a := &u.panels.ai
	ui.Column().Fill().MinHeight(chatReadOnlyMinHeight).Pad(16).Gap(10).Justify(ui.Center).Children(func() {
		ui.Row().FillWidth().Items(ui.Center).Gap(12).Children(func() {
			ui.Icon(aiNavIcon).Size(22, 22).Color(u.theme.Primary)
			ui.Column().Grow(1).Gap(3).Children(func() {
				ui.Text(i18n.T("AI 托管中")).Weight(gfx.WeightSemibold)
				ui.Paragraph(i18n.T("手动输入已停用，原有草稿已保留。恢复手动会取消本会话的 AI 任务。"), 2).Muted()
			})
			if namedButton(u.tree.ID(u.ids.chat, "ai-takeover"), i18n.T("恢复手动回复")).Outline().Clicked() {
				a.service.SubmitAI(domain.AICommand{Kind: "pause_conversation", ID: conversation.ID})
			}
		})
		ui.TextArea(&u.chatEditorField, i18n.T("消息输入框"), i18n.T("AI 托管中")).Disabled(true).ReadOnly(true).FillWidth().MinHeight(64).Height(64)
	})
}
