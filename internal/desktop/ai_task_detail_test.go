package desktop

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/vivaui/viva/app"
	"goim/internal/domain"
	"goim/internal/i18n"
)

func TestAITaskDetailsHeadless(t *testing.T) {
	for _, language := range []string{i18n.Chinese, i18n.English} {
		for _, theme := range []string{"light", "dark"} {
			for _, width := range []int{1040, 1440} {
				t.Run(fmt.Sprintf("%s-%s-%d", language, theme, width), func(t *testing.T) {
					state := shellTestState(t)
					state.Settings.Language, state.Settings.Theme = language, theme
					shell, session := openShellQA(t, state, width, 960)
					service := &aiPanelBackend{updates: make(chan struct{}, 1), state: domain.AIState{Config: domain.DefaultAIConfig(), ConfigVersion: 1, Tasks: []domain.AITask{{ID: "task", ConversationID: state.Conversations[1].ID, Status: "submitted", Model: "test-model", UpdatedAt: time.Now(), ToolCalls: 12, ModelCalls: 13, MaxToolCalls: 32}}}}
					shell.attachAI(service)
					shell.invalidator.Invalidate()
					if err := session.Driver().Pump(); err != nil {
						t.Fatal(err)
					}
					shellQAClick(t, session, shell.ids.navAI)
					shellQAClick(t, session, shell.panels.aiID("work-tasks"))
					shellQAClick(t, session, shell.panels.aiID("task-details-task"))
					if len(service.commands) == 0 || service.commands[len(service.commands)-1].Kind != "task_detail" {
						t.Fatal("details command missing")
					}
					content := strings.Repeat("tool result long content\n", 1000) + "tail-marker"
					service.state.TaskDetail = &domain.AITaskDetail{TaskID: "task", Revision: 1, Events: []domain.AITaskEvent{{ID: "one", Kind: "model_request", At: time.Now(), Content: `{"messages":[{"role":"user","content":"hello"}]}`}, {ID: "two", Kind: "tool_result", At: time.Now(), Content: content}}}
					shell.invalidator.Invalidate()
					if err := session.Driver().Pump(); err != nil {
						t.Fatal(err)
					}
					for _, check := range [][]string{{"text", i18n.T("任务执行详情")}, {"layout", "clean"}, {"named"}} {
						if err := session.Expect(check...); err != nil {
							t.Fatal(err)
						}
					}
					shellQAClick(t, session, shell.panels.aiID("detail-event-two"))
					if !strings.Contains(shell.panels.ai.detailBody.Text(), "tail-marker") {
						t.Fatal("full event body unavailable")
					}
					readonly := false
					for _, hit := range session.Snapshot().Hits {
						if hit.ID == shell.panels.aiID("detail-content") {
							readonly = hit.ReadOnly
						}
					}
					if !readonly {
						t.Fatal("trace editor writable")
					}
					service.state.TaskDetail.Revision++
					service.state.TaskDetail.Events = append(service.state.TaskDetail.Events, domain.AITaskEvent{ID: "three", Kind: "reply", At: time.Now(), Content: "live update"})
					shell.invalidator.Invalidate()
					if err := session.Driver().Pump(); err != nil {
						t.Fatal(err)
					}
					if len(shell.panels.ai.detailEvents) != 3 || !strings.Contains(shell.panels.ai.detailBody.Text(), "tail-marker") {
						t.Fatal("live detail update lost selection")
					}
					shellQAClick(t, session, shell.panels.aiID("detail-close"))
					if service.commands[len(service.commands)-1].Kind != "close_task_detail" || shell.panels.ai.detailBody.Text() != "" {
						t.Fatal("details not cleared")
					}
				})
			}
		}
	}
}

func TestAITaskDetailsCloseOnLockAndOldRecords(t *testing.T) {
	service := &aiPanelBackend{state: domain.AIState{Config: domain.DefaultAIConfig(), ConfigVersion: 1, TaskDetail: &domain.AITaskDetail{TaskID: "old", Problem: "No trace"}}}
	a := aiSettingsPanel{service: service, modal: "task-detail", detailID: "old"}
	a.observe(domain.State{})
	if len(a.detailEvents) != 0 {
		t.Fatal("old task fabricated events")
	}
	a.detailBody.SetText("private content")
	a.observe(domain.State{Locked: true})
	if a.modal != "" || a.detailBody.Text() != "" || a.state.TaskDetail != nil {
		t.Fatal("locked trace exposed")
	}
}

func BenchmarkAITaskDetailsPaint(b *testing.B) {
	state := domain.State{Settings: domain.DefaultSettings(b.TempDir())}
	shell := New(newShellTestBackend(state))
	defer shell.Close()
	detail := &domain.AITaskDetail{TaskID: "task", Revision: 1}
	for i := range 100 {
		detail.Events = append(detail.Events, domain.AITaskEvent{ID: fmt.Sprint(i), Kind: "tool_result", At: time.Now(), Content: strings.Repeat("tool result data\n", 100)})
	}
	shell.section = sectionAI
	shell.panels.ai.service = &aiPanelBackend{state: domain.AIState{Config: domain.DefaultAIConfig(), ConfigVersion: 1, TaskDetail: detail, Tasks: []domain.AITask{{ID: "task", Status: "submitted"}}}}
	shell.panels.ai.modal, shell.panels.ai.detailID = "task-detail", "task"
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
