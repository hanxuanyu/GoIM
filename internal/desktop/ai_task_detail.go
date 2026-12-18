package desktop

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/vivaui/viva/ui"

	"goim/internal/i18n"
)

type aiTaskEventView struct{ id, label, content string }

func aiEventLabel(kind string) string {
	switch kind {
	case "task":
		return i18n.T("任务状态")
	case "discovery":
		return i18n.T("工具发现")
	case "model_request":
		return i18n.T("模型请求")
	case "model_response":
		return i18n.T("模型响应")
	case "tool_request":
		return i18n.T("工具请求")
	case "tool_result":
		return i18n.T("工具结果")
	case "approval":
		return i18n.T("操作授权")
	case "limit":
		return i18n.T("达到调用上限")
	case "reply":
		return i18n.T("聊天回复")
	default:
		return kind
	}
}

func (a *aiSettingsPanel) observeTaskDetail() {
	if a.modal != "task-detail" {
		return
	}
	detail := a.state.TaskDetail
	if detail == nil || detail.TaskID != a.detailID {
		return
	}
	unchanged := a.detailRevision == detail.Revision && a.detailSummary != ""
	a.detailRevision = detail.Revision
	a.detailSummary = ""
	for _, task := range a.state.Tasks {
		if task.ID != a.detailID {
			continue
		}
		a.detailSummary = fmt.Sprintf("%s · %s · %s %d · %s %d / %d", aiTaskLabel(task.Status), task.Model, i18n.T("模型请求"), task.ModelCalls, i18n.T("工具执行"), task.ToolCalls, task.MaxToolCalls)
		if !task.StartedAt.IsZero() {
			end := task.FinishedAt
			if end.IsZero() {
				end = task.UpdatedAt
			}
			a.detailSummary += "\n" + task.StartedAt.Local().Format(time.DateTime) + " · " + end.Sub(task.StartedAt).Round(time.Millisecond).String()
		}
		if task.Error != "" {
			a.detailSummary += "\n" + task.Error
		}
		break
	}
	if unchanged {
		return
	}
	a.detailEvents = a.detailEvents[:0]
	for _, event := range detail.Events {
		label := event.At.Local().Format("15:04:05") + " · " + aiEventLabel(event.Kind)

		content := event.Content
		var pretty strings.Builder
		if json.Valid([]byte(content)) {
			var value any
			if json.Unmarshal([]byte(content), &value) == nil {
				data, _ := json.MarshalIndent(value, "", "  ")
				pretty.Write(data)
				content = pretty.String()
			}
		}
		header := fmt.Sprintf("%s\n%s · %s", label, event.Status, event.Role)
		if event.Round > 0 {
			header += fmt.Sprintf(" · %s %d", i18n.T("轮次"), event.Round)
		}
		if event.Server != "" {
			header += "\n" + event.Server + " / " + event.Tool
		}
		if event.CallID != "" {
			header += "\nCall ID  " + event.CallID
		}
		if event.DurationMillis > 0 {
			header += fmt.Sprintf("\n%d ms", event.DurationMillis)
		}
		if event.Truncated {
			header += "\n" + i18n.T("内容超过记录容量，已截断。")
		}
		a.detailEvents = append(a.detailEvents, aiTaskEventView{id: event.ID, label: label, content: header + "\n\n" + content})
	}
	if a.detailSelected >= len(a.detailEvents) {
		a.detailSelected = max(0, len(a.detailEvents)-1)
	}
	a.selectTaskEvent(a.detailSelected)
}

func (a *aiSettingsPanel) selectTaskEvent(index int) {
	a.detailSelected = index
	if index >= 0 && index < len(a.detailEvents) && a.detailBody.Text() != a.detailEvents[index].content {
		a.detailBody.SetText(a.detailEvents[index].content)
	}
}

func (p *Panels) drawAITaskDetailDialog(theme ui.Theme) {
	a := &p.ai
	dialog := p.aiDialog("任务执行详情", "按顺序查看模型交互、工具参数、执行结果与错误。内容保存在本地。", "detail-close")
	close := false
	dialog.Body(func() {
		ui.Column().FillWidth().Gap(10).Children(func() {
			if a.detailSummary != "" {
				ui.Paragraph(a.detailSummary, 4).FontSize(textSize(12)).Muted()
			}
			detail := a.state.TaskDetail
			if detail == nil || detail.TaskID != a.detailID {
				ui.Text(i18n.T("正在加载执行详情…")).Muted()
				return
			}
			if detail.Problem != "" {
				ui.Paragraph(detail.Problem, 3).Color(theme.Danger)
			}
			if detail.Truncated {
				ui.Paragraph(i18n.T("内容超过记录容量，已截断。"), 2).Color(theme.Danger)
			}
			if len(a.detailEvents) == 0 {
				ui.Paragraph(i18n.T("暂无执行详情，旧版本任务仅保留状态记录。"), 3).Muted()
				return
			}
			height := max(float32(180), p.aiDialogBodyHeight()-140)
			ui.Row().FillWidth().Height(height).Gap(12).Children(func() {
				ui.Scroll().Width(225).FillHeight().Scrollbars().Children(func() {
					ui.Column().FillWidth().Gap(6).Children(func() {
						for index, event := range a.detailEvents {
							ui.Key(event.id)
							button := namedButton(p.aiID("detail-event-"+event.id), event.label).FillWidth().Height(42)
							if index != a.detailSelected {
								button.Ghost()
							}
							if button.Clicked() {
								selected := index
								ui.After(func() { a.selectTaskEvent(selected) })
							}
						}
					})
				})
				ui.Divider().FillHeight()
				ui.TextArea(&a.detailBody, i18n.T("交互内容"), "", ui.WithID(p.aiID("detail-content"))).ReadOnly(true).Grow(1).FillHeight()
			})
		})
	})
	dialog.Footer(func() { close = dialogActionButton(p.aiID("detail-close"), i18n.T("关闭详情")).Clicked() })
	if close || dialog.Dismissed() {
		a.closeModal()
	}
}
