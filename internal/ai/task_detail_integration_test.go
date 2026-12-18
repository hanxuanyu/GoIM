package ai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"goim/internal/domain"
)

func TestToolBudgetLongChainsAndFinalization(t *testing.T) {
	for _, tc := range []struct {
		name          string
		budget, batch int
		behavior      string
	}{{"above-eight", 10, 1, "summary"}, {"partial-batch", 2, 3, "summary"}, {"ignored-choice", 1, 1, "ignore"}, {"summary-error", 1, 1, "error"}} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newToolLab(t)
			var requests atomic.Int32
			name := ""
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req modelRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				requests.Add(1)
				if len(req.Tools) > 0 {
					name = req.Tools[0].Function.Name
				}
				if req.ToolChoice == "none" {
					if tc.behavior == "error" {
						w.WriteHeader(503)
						return
					}
					if tc.behavior == "summary" {
						modelReply(w, "已完成可执行步骤，以下任务尚需继续。", nil)
						return
					}
				}
				calls := make([]toolCall, tc.batch)
				for i := range calls {
					calls[i] = toolCall{ID: unique(), Type: "function"}
					calls[i].Function.Name, calls[i].Function.Arguments = name, `{"count":2}`
				}
				modelReply(w, "", calls)
			}))
			defer server.Close()
			p := setupPair(t, server.URL)
			p.config.MaxToolCalls = tc.budget
			p.config.Servers = []domain.AIMCPServer{{Name: "analysis", URL: lab.server.URL + "/mcp", AllowedTools: []string{lab.toolName}, AutoApprove: []string{lab.toolName}}}
			p.configure(t)
			command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: unique()})
			await(t, "budget final reply", func() bool {
				s := p.service.AISnapshot()
				return len(s.Tasks) == 1 && s.Tasks[0].Status == "submitted" && !s.Busy
			})
			if lab.toolCalls.Load() != int32(tc.budget) || len(p.receiver.Snapshot().Messages) != 2 {
				t.Fatalf("wrong execution count %d or missing reply", lab.toolCalls.Load())
			}
			if tc.behavior != "summary" && !strings.Contains(p.receiver.Snapshot().Messages[1].Text, "任务可能尚未全部完成") {
				t.Fatal("fallback did not explain partial completion")
			}
		})
	}
}

func TestTaskDetailSelectionPersistenceAndClearing(t *testing.T) {
	incoming, secret := unique(), unique()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { modelReply(w, "result "+secret, nil) }))
	defer server.Close()
	p := setupPair(t, server.URL)
	version := p.service.AISnapshot().ConfigVersion
	p.service.SubmitAI(domain.AICommand{Kind: "configure", Config: p.config, Key: secret})
	await(t, "key saved", func() bool { return p.service.AISnapshot().ConfigVersion > version })
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: incoming})
	await(t, "finished", func() bool { s := p.service.AISnapshot(); return len(s.Tasks) == 1 && !s.Busy })
	task := p.service.AISnapshot().Tasks[0]
	if task.ModelCalls != 1 || task.StartedAt.IsZero() || task.FinishedAt.IsZero() {
		t.Fatal("missing summary metadata")
	}
	if p.service.AISnapshot().TaskDetail != nil {
		t.Fatal("detail eagerly exposed")
	}
	p.service.SubmitAI(domain.AICommand{Kind: "task_detail", ID: task.ID})
	await(t, "detail loaded", func() bool { return p.service.AISnapshot().TaskDetail != nil })
	detail := p.service.AISnapshot().TaskDetail
	data, _ := json.Marshal(detail)
	if strings.Contains(string(data), secret) || !strings.Contains(string(data), incoming) || len(detail.Events) < 4 {
		t.Fatal("trace missing or key leaked")
	}
	detail.Events[0].Content = "mutated"
	if p.service.AISnapshot().TaskDetail.Events[0].Content == "mutated" {
		t.Fatal("snapshot aliases state")
	}
	disk, err := loadTaskDetail(p.service.dir, task.ID)
	if err != nil || len(disk.Events) == 0 {
		t.Fatal("trace persistence failed", err)
	}
	p.service.SubmitAI(domain.AICommand{Kind: "close_task_detail"})
	await(t, "detail closed", func() bool { return p.service.AISnapshot().TaskDetail == nil })
	p.service.SubmitAI(domain.AICommand{Kind: "clear_records"})
	await(t, "records cleared", func() bool { return len(p.service.AISnapshot().Tasks) == 0 })
	if _, err := loadTaskDetail(p.service.dir, task.ID); !os.IsNotExist(err) {
		t.Fatal("trace not cleared", err)
	}
}

func TestExtendedTaskLimitValidation(t *testing.T) {
	cfg := domain.DefaultAIConfig()
	cfg.MaxToolCalls, cfg.TimeoutSeconds = domain.AIMaxToolCalls, domain.AIMaxTimeoutSeconds
	if err := ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.MaxToolCalls++
	if ValidateConfig(cfg) == nil {
		t.Fatal("unbounded calls allowed")
	}
	cfg.MaxToolCalls = 0
	cfg.TimeoutSeconds++
	if ValidateConfig(cfg) == nil {
		t.Fatal("unbounded timeout allowed")
	}
}

func TestZeroToolBudgetNeverConnectsMCP(t *testing.T) {
	var mcpCalls atomic.Int32
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { mcpCalls.Add(1); w.WriteHeader(500) }))
	defer mcp.Close()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request modelRequest
		_ = json.NewDecoder(r.Body).Decode(&request)
		if len(request.Tools) != 0 {
			t.Error("tools exposed with zero budget")
		}
		modelReply(w, "text only", nil)
	}))
	defer model.Close()
	p := setupPair(t, model.URL)
	p.config.MaxToolCalls = 0
	p.config.Servers = []domain.AIMCPServer{{Name: "unreachable", URL: mcp.URL, AllowedTools: []string{"query"}}}
	p.configure(t)
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: unique()})
	await(t, "text-only reply", func() bool { s := p.service.AISnapshot(); return len(s.Tasks) == 1 && s.Tasks[0].Status == "submitted" })
	if mcpCalls.Load() != 0 {
		t.Fatal("zero budget connected MCP")
	}
}

func TestCompactModelContextKeepsToolPairs(t *testing.T) {
	request := modelRequest{Messages: []modelMessage{{Role: "system", Content: "system"}, {Role: "user", Content: "question"}}}
	for i := range 20 {
		call := toolCall{ID: fmt.Sprint(i), Type: "function"}
		call.Function.Arguments = strings.Repeat("x", 16000)
		request.Messages = append(request.Messages, modelMessage{Role: "assistant", ToolCalls: []toolCall{call}, ReasoningContent: strings.Repeat("r", 20000)}, modelMessage{Role: "tool", ToolCallID: call.ID, Content: strings.Repeat("data", 8000)})
	}
	request.Messages = append(request.Messages, modelMessage{Role: "system", Content: "summarize"})
	compactModelContext(&request)
	total := 0
	for i, message := range request.Messages {
		total += len(message.Content) + len(message.ReasoningContent)
		for _, call := range message.ToolCalls {
			total += len(call.Function.Arguments)
		}
		if message.Role == "tool" && (i == 0 || len(request.Messages[i-1].ToolCalls) != 1 || request.Messages[i-1].ToolCalls[0].ID != message.ToolCallID) {
			t.Fatal("orphaned tool result")
		}
	}
	if total > 256<<10 || request.Messages[1].Content != "question" {
		t.Fatal("context not compacted safely", total)
	}
}
