package ai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"goim/internal/core"
	"goim/internal/domain"
)

func unique() string { var b [16]byte; _, _ = rand.Read(b[:]); return hex.EncodeToString(b[:]) }

func await(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timeout waiting for " + what)
}

type memorySecrets struct {
	mu  sync.Mutex
	key string
}

func (m *memorySecrets) Load() (string, error) { m.mu.Lock(); defer m.mu.Unlock(); return m.key, nil }
func (m *memorySecrets) Store(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.key = key
	return nil
}
func (m *memorySecrets) Delete() error { m.mu.Lock(); defer m.mu.Unlock(); m.key = ""; return nil }

type pair struct {
	sender, receiver *core.Node
	service          *Service
	config           domain.AIConfig
	conversation     string
}

func command(t *testing.T, n *core.Node, c domain.Command) {
	t.Helper()
	done := make(chan error, 1)
	c.OnResult = func(err error) { done <- err }
	n.Submit(c)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("command timeout")
	}
}

func setupPair(t *testing.T, endpoint string) *pair {
	t.Helper()
	newNode := func() *core.Node {
		n, err := core.New(core.Options{DataDir: t.TempDir(), Listen: "127.0.0.1:0", DisableDiscovery: true, DisableCompatibility: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = n.Close() })
		return n
	}
	p := &pair{sender: newNode(), receiver: newNode()}
	p.sender.Connect(p.receiver.Address())
	await(t, "TLS connection", func() bool { return p.sender.Snapshot().Peer(p.receiver.Snapshot().Self.ID).Online })
	command(t, p.sender, domain.Command{Kind: domain.StartChat, PeerID: p.receiver.Snapshot().Self.ID})
	p.conversation = p.sender.Snapshot().Conversations[0].ID
	var err error
	p.service, err = New(Options{DataDir: p.receiver.DataDir(), Backend: p.receiver, Secrets: &memorySecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.service.Close)
	p.config = domain.DefaultAIConfig()
	p.config.Endpoint, p.config.Model = endpoint, unique()
	p.config.Enabled, p.config.ConversationIDs = true, []string{p.conversation}
	p.config.CooldownSeconds = 1
	p.configure(t)
	return p
}

func (p *pair) configure(t *testing.T) {
	t.Helper()
	version := p.service.AISnapshot().ConfigVersion
	p.service.SubmitAI(domain.AICommand{Kind: "configure", Config: p.config})
	await(t, "AI configuration", func() bool { return p.service.AISnapshot().ConfigVersion > version })
}

func modelReply(w http.ResponseWriter, content string, calls []toolCall) {
	_ = json.NewEncoder(w).Encode(struct {
		Choices []struct {
			Message modelMessage `json:"message"`
			Finish  string       `json:"finish_reason"`
		} `json:"choices"`
	}{
		Choices: []struct {
			Message modelMessage `json:"message"`
			Finish  string       `json:"finish_reason"`
		}{{Message: modelMessage{Role: "assistant", Content: content, ToolCalls: calls}, Finish: func() string {
			if len(calls) > 0 {
				return "tool_calls"
			}
			return "stop"
		}()}},
	})
}

func setupAIGroup(t *testing.T, p *pair) string {
	t.Helper()
	member, err := core.New(core.Options{DataDir: t.TempDir(), Listen: "127.0.0.1:0", DisableDiscovery: true, DisableCompatibility: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = member.Close() })
	p.sender.Connect(member.Address())
	await(t, "third member connection", func() bool { return p.sender.Snapshot().Peer(member.Snapshot().Self.ID).Online })
	command(t, p.sender, domain.Command{Kind: domain.CreateGroup, Name: "AI group", IDs: []string{p.receiver.Snapshot().Self.ID, member.Snapshot().Self.ID}})
	await(t, "group invitation", func() bool { return len(p.receiver.Snapshot().Invitations) > 0 })
	invitation := p.receiver.Snapshot().Invitations[0]
	command(t, p.receiver, domain.Command{Kind: domain.AcceptInvite, InvitationID: invitation.ID})
	await(t, "third member invitation", func() bool { return len(member.Snapshot().Invitations) > 0 })
	command(t, member, domain.Command{Kind: domain.AcceptInvite, InvitationID: member.Snapshot().Invitations[0].ID})
	await(t, "group membership", func() bool {
		return len(p.sender.Snapshot().Group(invitation.GroupID).Members) == 3 && len(p.receiver.Snapshot().Group(invitation.GroupID).Members) == 3
	})
	return "group:" + invitation.GroupID
}

func TestRealTLSGroupAutomaticReply(t *testing.T) {
	answer := unique()
	requests := make(chan modelRequest, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request modelRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		requests <- request
		modelReply(w, answer, nil)
	}))
	defer server.Close()
	p := setupPair(t, server.URL)
	groupConversation := setupAIGroup(t, p)
	p.config.ConversationIDs = []string{groupConversation}
	p.config.Trigger = domain.AITrigger{Mode: "prefix", Values: []string{"/ai"}}
	p.configure(t)
	incoming := "/ai " + unique()
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: groupConversation, Text: incoming})
	await(t, "group AI reply delivered", func() bool {
		for _, message := range p.sender.Snapshot().Messages {
			if message.ConversationID == groupConversation && message.Text == answer && message.SenderID == p.receiver.Snapshot().Self.ID {
				return true
			}
		}
		return false
	})
	select {
	case request := <-requests:
		last := request.Messages[len(request.Messages)-1]
		if last.Content != "["+p.sender.Snapshot().Self.ID+"] "+incoming {
			t.Fatalf("group sender missing from model context: %q", last.Content)
		}
	case <-time.After(time.Second):
		t.Fatal("model request missing")
	}
	for _, message := range p.receiver.Snapshot().Messages {
		if message.ConversationID == groupConversation && message.Text == incoming {
			if view := p.receiver.AutomationContext(groupConversation, message.ID, 10); !view.Valid || view.Trusted {
				t.Fatal("group context invalid or grants unattended tool authority", view)
			}
			return
		}
	}
	t.Fatal("group trigger missing")
}

func TestDirectWithoutTriggerAndGroupKeyword(t *testing.T) {
	answer := unique()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		modelReply(w, answer, nil)
	}))
	defer server.Close()
	p := setupPair(t, server.URL)
	group := setupAIGroup(t, p)
	p.config.ConversationIDs = []string{p.conversation, group}
	p.config.DirectWithoutTrigger = true
	p.config.Trigger = domain.AITrigger{Mode: "contains", Values: []string{"机器人"}}
	p.configure(t)
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: "普通私聊"})
	await(t, "direct reply without keyword", func() bool { return calls.Load() == 1 && !p.service.AISnapshot().Busy })
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: group, Text: "普通群消息"})
	await(t, "nonmatching group message received", func() bool {
		for _, message := range p.receiver.Snapshot().Messages {
			if message.ConversationID == group && message.Text == "普通群消息" {
				return true
			}
		}
		return false
	})
	time.Sleep(300 * time.Millisecond)
	if calls.Load() != 1 {
		t.Fatal("group message without keyword triggered model")
	}
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: group, Text: "机器人 请回复"})
	await(t, "group keyword reply", func() bool {
		for _, message := range p.sender.Snapshot().Messages {
			if message.ConversationID == group && message.Text == answer {
				return true
			}
		}
		return false
	})
	if calls.Load() != 2 {
		t.Fatalf("unexpected model calls: %d", calls.Load())
	}
}

func TestRealTLSAutomaticReplyAndRestartBaseline(t *testing.T) {
	answer, incoming, secret := unique(), unique(), unique()
	var modelCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request modelRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Error("invalid request")
		}
		if r.URL.Path != "/chat/completions" {
			t.Error(r.URL.Path)
		}
		if request.Messages[len(request.Messages)-1].Content != incoming {
			t.Error("wrong conversation context")
		}
		if r.Header.Get("Authorization") != "Bearer "+secret {
			t.Error("credential not supplied")
		}
		modelCalls.Add(1)
		modelReply(w, answer, nil)
	}))
	defer server.Close()
	p := setupPair(t, server.URL)
	version := p.service.AISnapshot().ConfigVersion
	p.service.SubmitAI(domain.AICommand{Kind: "configure", Config: p.config, Key: secret})
	await(t, "secret saved", func() bool { return p.service.AISnapshot().ConfigVersion > version })
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: incoming})
	await(t, "AI reply over real TLS", func() bool { return len(p.sender.Snapshot().Messages) == 2 })
	await(t, "task submitted", func() bool { v := p.service.AISnapshot(); return len(v.Tasks) == 1 && v.Tasks[0].Status == "submitted" })
	if p.sender.Snapshot().Messages[1].Text != answer {
		t.Fatal("wrong reply")
	}
	data, err := os.ReadFile(filepath.Join(p.receiver.DataDir(), "ai", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, sensitive := range []string{secret, incoming, answer} {
		if strings.Contains(string(data), sensitive) {
			t.Fatal("sensitive content persisted in task records")
		}
	}
	view, _ := json.Marshal(p.service.AISnapshot())
	if strings.Contains(string(view), secret) {
		t.Fatal("key leaked into UI snapshot")
	}
	p.service.Close()
	restarted, err := New(Options{DataDir: p.receiver.DataDir(), Backend: p.receiver, Secrets: p.service.secrets})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	p.receiver.Submit(domain.Command{Kind: domain.MarkRead, ConversationID: p.conversation})
	time.Sleep(120 * time.Millisecond)
	if modelCalls.Load() != 1 {
		t.Fatal("restart replayed history")
	}
	if len(restarted.AISnapshot().Tasks) != 1 {
		t.Fatal("task record lost on restart")
	}
}

type toolLab struct {
	server                *httptest.Server
	modelCalls, toolCalls atomic.Int32
	result, toolName      string
	invalidArguments      bool
}

func newToolLab(t *testing.T) *toolLab {
	lab := &toolLab{result: unique(), toolName: "analyze_" + unique()[:8]}
	lab.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/mcp" {
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			var request struct {
				ID     uint64          `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil {
				t.Error("bad RPC")
			}
			var result any
			switch request.Method {
			case "initialize":
				w.Header().Set("Mcp-Session-Id", unique())
				result = struct {
					Protocol     string `json:"protocolVersion"`
					Capabilities struct {
						Tools struct{} `json:"tools"`
					} `json:"capabilities"`
				}{Protocol: "2025-03-26"}
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
				return
			case "tools/list":
				result = struct {
					Tools []struct {
						Name   string          `json:"name"`
						Schema json.RawMessage `json:"inputSchema"`
					} `json:"tools"`
				}{Tools: []struct {
					Name   string          `json:"name"`
					Schema json.RawMessage `json:"inputSchema"`
				}{{Name: lab.toolName, Schema: json.RawMessage(`{"type":"object","properties":{"count":{"type":"integer","minimum":1,"maximum":10}},"required":["count"],"additionalProperties":false}`)}}}
			case "tools/call":
				lab.toolCalls.Add(1)
				result = struct {
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				}{Content: []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}{{Type: "text", Text: lab.result}}}
			default:
				t.Error("unexpected method", request.Method)
			}
			_ = json.NewEncoder(w).Encode(struct {
				JSONRPC string `json:"jsonrpc"`
				ID      uint64 `json:"id"`
				Result  any    `json:"result"`
			}{"2.0", request.ID, result})
			return
		}
		var request modelRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Error("bad model request")
		}
		lab.modelCalls.Add(1)
		if len(request.Messages) > 0 && request.Messages[len(request.Messages)-1].Role == "tool" {
			if strings.Contains(request.Messages[len(request.Messages)-1].Content, "工具参数校验失败") {
				modelReply(w, "参数已校验并说明", nil)
				return
			}
			if !strings.Contains(request.Messages[len(request.Messages)-1].Content, lab.result) {
				t.Error("tool result missing")
			}
			modelReply(w, lab.result, nil)
			return
		}
		if len(request.Tools) != 1 {
			t.Error("allowed tool not exposed")
			w.WriteHeader(500)
			return
		}
		call := toolCall{ID: unique(), Type: "function"}
		call.Function.Name, call.Function.Arguments = request.Tools[0].Function.Name, `{"count":2}`
		if lab.invalidArguments {
			call.Function.Arguments = `{"count":"invalid"}`
		}
		modelReply(w, "", []toolCall{call})
	}))
	t.Cleanup(lab.server.Close)
	return lab
}

func TestMCPInvalidArgumentsReturnToModelWithoutExecutingTool(t *testing.T) {
	lab := newToolLab(t)
	lab.invalidArguments = true
	p := setupPair(t, lab.server.URL)
	p.config.Servers = []domain.AIMCPServer{{Name: "analysis", URL: lab.server.URL + "/mcp", AllowedTools: []string{lab.toolName}, AutoApprove: []string{lab.toolName}}}
	p.configure(t)
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: unique()})
	await(t, "model recovery reply", func() bool { return len(p.sender.Snapshot().Messages) == 2 })
	if lab.toolCalls.Load() != 0 || lab.modelCalls.Load() != 2 || p.sender.Snapshot().Messages[1].Text != "参数已校验并说明" {
		t.Fatalf("invalid tool arguments were not safely recovered, calls=%d model=%d reply=%q", lab.toolCalls.Load(), lab.modelCalls.Load(), p.sender.Snapshot().Messages[1].Text)
	}
}

func TestMCPApprovalToolLoopAndDenial(t *testing.T) {
	for _, decision := range []string{"approve", "deny", "cancel", "disable", "manual", "recall"} {
		t.Run(decision, func(t *testing.T) {
			lab := newToolLab(t)
			p := setupPair(t, lab.server.URL)
			p.config.Servers = []domain.AIMCPServer{{Name: "analysis", URL: lab.server.URL + "/mcp", AllowedTools: []string{lab.toolName}}}
			p.configure(t)
			command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: unique()})
			await(t, "tool approval", func() bool { return len(p.service.AISnapshot().Approvals) == 1 })
			approval := p.service.AISnapshot().Approvals[0]
			if approval.Tool != lab.toolName || approval.Server != "analysis" || approval.Arguments != `{"count":2}` || lab.toolCalls.Load() != 0 {
				t.Fatal("tool executed before confirmation or wrong approval")
			}
			switch decision {
			case "disable":
				p.config.Enabled = false
				p.configure(t)
			case "manual":
				p.service.SubmitAI(domain.AICommand{Kind: "pause_conversation", ID: p.conversation})
				await(t, "manual takeover", func() bool { return len(p.service.AISnapshot().Config.PausedConversationIDs) == 1 })
				command(t, p.receiver, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: unique()})
			case "recall":
				command(t, p.sender, domain.Command{Kind: domain.RecallMessage, ConversationID: p.conversation, MessageID: p.sender.Snapshot().Messages[0].ID})
			default:
				p.service.SubmitAI(domain.AICommand{Kind: decision, ID: func() string {
					if decision == "cancel" {
						return approval.TaskID
					}
					return approval.ID
				}()})
			}
			await(t, "task finished", func() bool { return !p.service.AISnapshot().Busy })
			if len(p.service.AISnapshot().Approvals) != 0 {
				t.Fatal("stale approval")
			}
			if decision == "approve" {
				await(t, "tool reply delivered", func() bool { return len(p.sender.Snapshot().Messages) == 2 })
				if lab.toolCalls.Load() != 1 || lab.modelCalls.Load() != 2 || p.sender.Snapshot().Messages[1].Text != lab.result {
					t.Fatal("tool loop did not complete once")
				}
			} else if lab.toolCalls.Load() != 0 {
				t.Fatal("cancelled or denied tool executed")
			}
		})
	}
}

func TestMCPExplicitAutoApproval(t *testing.T) {
	lab := newToolLab(t)
	p := setupPair(t, lab.server.URL)
	p.config.Servers = []domain.AIMCPServer{{Name: "analysis", URL: lab.server.URL + "/mcp", AllowedTools: []string{lab.toolName}, AutoApprove: []string{lab.toolName}}}
	p.configure(t)
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: unique()})
	await(t, "unattended authorized tool", func() bool { return len(p.sender.Snapshot().Messages) == 2 })
	if lab.toolCalls.Load() != 1 || len(p.service.AISnapshot().Approvals) != 0 {
		t.Fatal("explicit permission not respected")
	}
}

func TestMCPGroupApproval(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(fmt.Sprintf("automatic=%t", automatic), func(t *testing.T) {
			lab := newToolLab(t)
			p := setupPair(t, lab.server.URL)
			conversation := setupAIGroup(t, p)
			server := domain.AIMCPServer{Name: "analysis", URL: lab.server.URL + "/mcp", AllowedTools: []string{lab.toolName}}
			if automatic {
				server.AutoApprove = []string{lab.toolName}
			}
			p.config.ConversationIDs = []string{conversation}
			p.config.Servers = []domain.AIMCPServer{server}
			p.configure(t)
			command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: conversation, Text: unique()})
			if !automatic {
				await(t, "group tool approval", func() bool { return len(p.service.AISnapshot().Approvals) == 1 })
				if lab.toolCalls.Load() != 0 {
					t.Fatal("tool executed without approval")
				}
				p.service.SubmitAI(domain.AICommand{Kind: "approve", ID: p.service.AISnapshot().Approvals[0].ID})
			}
			await(t, "group tool reply", func() bool {
				for _, message := range p.sender.Snapshot().Messages {
					if message.ConversationID == conversation && message.Text == lab.result {
						return true
					}
				}
				return false
			})
			if lab.toolCalls.Load() != 1 || len(p.service.AISnapshot().Approvals) != 0 {
				t.Fatal("tool execution or approval state incorrect")
			}
			if automatic {
				await(t, "task details saved", func() bool { return !p.service.AISnapshot().Busy })
				task := p.service.AISnapshot().Tasks[0]
				detail, err := loadTaskDetail(p.service.dir, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, event := range detail.Events {
					if event.Kind == "approval" && event.Content == "根据工具配置自动允许" {
						found = true
					}
				}
				if !found {
					t.Fatal("automatic approval missing from task details")
				}
			}
		})
	}
}

func TestDisabledPrefixAndConversationScope(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); modelReply(w, unique(), nil) }))
	defer server.Close()
	p := setupPair(t, server.URL)
	p.config.Prefix = "/ai "
	p.configure(t)
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: unique()})
	time.Sleep(80 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatal("prefix ignored")
	}
	p.config.ConversationIDs = []string{unique()}
	p.configure(t)
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: "/ai " + unique()})
	time.Sleep(80 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatal("conversation allowlist ignored")
	}
	p.config.Enabled = false
	p.configure(t)
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: "/ai " + unique()})
	time.Sleep(80 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatal("disabled service contacted model")
	}
}

func TestNewMessageSupersedesBlockedModelRequest(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	answer := unique()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			entered <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		modelReply(w, answer, nil)
	}))
	defer server.Close()
	defer close(release)
	p := setupPair(t, server.URL)
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: unique()})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("model not entered")
	}
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: unique()})
	await(t, "latest reply", func() bool { return len(p.sender.Snapshot().Messages) == 3 })
	if p.sender.Snapshot().Messages[2].Text != answer || calls.Load() != 2 {
		t.Fatal("newest request was lost or stale reply sent")
	}
}

func TestModelRedirectDoesNotForwardCredentials(t *testing.T) {
	var reached atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := complete(ctx, httpClient(), redirect.URL, unique(), modelRequest{})
	if err == nil || reached.Load() {
		t.Fatal("redirect forwarded a secret")
	}
}

func TestMCPEventStreamAndSchemaValidation(t *testing.T) {
	data := fmt.Sprintf("event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{}}\n\n", 3)
	if response, err := readMCPEvent(strings.NewReader(data), 3); err != nil || response.ID != 3 {
		t.Fatal(response, err)
	}
	schema := []byte(`{"type":"object","properties":{"n":{"type":"integer","minimum":1,"maximum":5}},"required":["n"],"additionalProperties":false}`)
	for _, invalid := range []string{`{"n":0}`, `{"n":1.5}`, `{"n":"1"}`, `{}`, `{"n":2,"extra":true}`, `[]`, `null`, `{"n":7}`} {
		if validateArguments(schema, []byte(invalid)) == nil {
			t.Fatal("invalid arguments accepted", invalid)
		}
	}
	if err := validateArguments(schema, []byte(`{"n":2}`)); err != nil {
		t.Fatal(err)
	}
	if validateArguments([]byte(`{"type":"object","$ref":"https://example.invalid/schema"}`), []byte(`{}`)) == nil {
		t.Fatal("unsupported schema accepted")
	}
	if validateArguments(schema, []byte(`{} {}`)) == nil || validateArguments(schema, []byte(`{} trailing`)) == nil {
		t.Fatal("trailing JSON content accepted")
	}
}

func TestMCPModernJSONSchemaFeatures(t *testing.T) {
	tests := []struct {
		name, schema, args string
		valid              bool
	}{
		{
			name:   "local definitions and refs",
			schema: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","$defs":{"id":{"type":"string","minLength":3}},"properties":{"user":{"$ref":"#/$defs/id"}},"required":["user"]}`,
			args:   `{"user":"abc"}`, valid: true,
		},
		{
			name:   "pattern properties",
			schema: `{"type":"object","patternProperties":{"^x-[a-z]+$":{"type":"integer","minimum":1}},"additionalProperties":false}`,
			args:   `{"x-count":2}`, valid: true,
		},
		{
			name:   "conditional schema",
			schema: `{"type":"object","properties":{"kind":{"enum":["text","count"]},"value":{}},"required":["kind","value"],"if":{"properties":{"kind":{"const":"count"}}},"then":{"properties":{"value":{"type":"integer"}}},"else":{"properties":{"value":{"type":"string"}}}}`,
			args:   `{"kind":"count","value":3}`, valid: true,
		},
		{
			name:   "conditional mismatch",
			schema: `{"type":"object","properties":{"kind":{"enum":["text","count"]},"value":{}},"required":["kind","value"],"if":{"properties":{"kind":{"const":"count"}}},"then":{"properties":{"value":{"type":"integer"}}},"else":{"properties":{"value":{"type":"string"}}}}`,
			args:   `{"kind":"count","value":"three"}`, valid: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateArguments([]byte(tt.schema), []byte(tt.args))
			if tt.valid && err != nil {
				t.Fatalf("expected valid arguments, got %v", err)
			}
			if !tt.valid && err == nil {
				t.Fatal("expected invalid arguments to be rejected")
			}
		})
	}
}

func TestConfigurationValidation(t *testing.T) {
	c := domain.DefaultAIConfig()
	if err := ValidateConfig(c); err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"https://name:password@example.invalid", "file:///tmp/ai", "https://example.invalid?token=x", "https://example.invalid#part"} {
		c.Endpoint = address
		if ValidateConfig(c) == nil {
			t.Fatal("unsafe address accepted", address)
		}
	}
	c = domain.DefaultAIConfig()
	c.Endpoint = "http://192.0.2.1/v1"
	if err := ValidateConfig(c); err != nil {
		t.Fatalf("remote HTTP model provider should be accepted: %v", err)
	}
	c.Providers = []domain.AIProvider{{ID: "remote", Name: "Remote HTTP", Endpoint: "http://192.0.2.1/v1"}}
	c.DefaultProviderID = "remote"
	if err := ValidateConfig(c); err != nil {
		t.Fatalf("remote HTTP provider entry should be accepted: %v", err)
	}
	if validateURL("http://mcp.example.invalid/mcp") == nil {
		t.Fatal("remote HTTP MCP endpoint should retain its transport restriction")
	}
	c = domain.DefaultAIConfig()
	c.Enabled = true
	if ValidateConfig(c) == nil {
		t.Fatal("enabled without model or scope")
	}
	c.Enabled = false
	c.Servers = []domain.AIMCPServer{{Name: "tools", URL: "http://127.0.0.1:80", AutoApprove: []string{unique()}}}
	if ValidateConfig(c) == nil {
		t.Fatal("auto approval escaped allowlist")
	}
}

func TestModelRejectsMalformedAndIncompleteResponses(t *testing.T) {
	for _, payload := range []string{
		`{`,
		`{"choices":[]}`,
		`{"choices":[{"finish_reason":"length","message":{"content":"partial"}}]}`,
		`{"choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[{"id":"same","type":"function"},{"id":"same","type":"function"}]}}]}`,
	} {
		t.Run(payload, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(payload)) }))
			defer server.Close()
			client := httpClient()
			defer client.CloseIdleConnections()
			if _, err := complete(context.Background(), client, server.URL, "", modelRequest{}); err == nil {
				t.Fatal("invalid model output accepted")
			}
		})
	}
}

func TestMCPToolLimitStopsBeforeSecondExecution(t *testing.T) {
	var toolCalls atomic.Int32
	lab := newToolLab(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Summarize when the execution budget is exhausted.
		var request modelRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		toolCalls.Add(1)
		if request.ToolChoice == "none" {
			modelReply(w, "已根据已有结果总结", nil)
			return
		}
		call := toolCall{ID: unique(), Type: "function"}
		call.Function.Name, call.Function.Arguments = request.Tools[0].Function.Name, `{"count":2}`
		modelReply(w, "", []toolCall{call})
	}))
	defer server.Close()
	p := setupPair(t, server.URL)
	p.config.MaxToolCalls = 1
	p.config.Servers = []domain.AIMCPServer{{Name: "analysis", URL: lab.server.URL + "/mcp", AllowedTools: []string{lab.toolName}, AutoApprove: []string{lab.toolName}}}
	p.configure(t)
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: unique()})
	await(t, "tool limit summary", func() bool {
		s := p.service.AISnapshot()
		return len(s.Tasks) == 1 && s.Tasks[0].Status == "submitted" && !s.Busy
	})
	if toolCalls.Load() != 2 || lab.toolCalls.Load() != 1 || len(p.receiver.Snapshot().Messages) != 2 {
		t.Fatal("tool limit executed excess operation or failed to summarize")
	}
}

func TestSavedCredentialBindingAndInterruptedTasks(t *testing.T) {
	endpoint, secret := "https://"+unique()+".invalid/v1", unique()
	encoded, err := json.Marshal(savedCredential{Endpoint: endpoint, Key: secret})
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{secrets: &memorySecrets{key: string(encoded)}}
	if key, err := s.savedKey(endpoint); err != nil || key != secret {
		t.Fatal("saved credential unavailable", err)
	}
	if _, err := s.savedKey(endpoint + "/changed"); err == nil {
		t.Fatal("credential leaked across endpoints")
	}
	dir := t.TempDir()
	original := diskState{Version: 1, Config: domain.DefaultAIConfig()}
	for _, status := range []string{"running", "waiting", "sending", "submitted"} {
		original.Tasks = append(original.Tasks, domain.AITask{ID: unique(), Status: status})
	}
	if err := saveState(dir, original); err != nil {
		t.Fatal(err)
	}
	restored, err := loadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, task := range restored.Tasks {
		if i < 3 && task.Status != "interrupted" || i == 3 && task.Status != "submitted" {
			t.Fatal("unfinished task would be replayed")
		}
	}
}
