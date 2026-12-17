package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"goim/internal/domain"
)

type providerMemorySecrets struct {
	memorySecrets
	muProviders sync.Mutex
	providers   map[string]string
}

func (s *providerMemorySecrets) LoadProvider(id string) (string, error) {
	s.muProviders.Lock()
	defer s.muProviders.Unlock()
	return s.providers[id], nil
}
func (s *providerMemorySecrets) StoreProvider(id, key string) error {
	s.muProviders.Lock()
	defer s.muProviders.Unlock()
	if s.providers == nil {
		s.providers = make(map[string]string)
	}
	s.providers[id] = key
	return nil
}
func (s *providerMemorySecrets) DeleteProvider(id string) error {
	s.muProviders.Lock()
	defer s.muProviders.Unlock()
	delete(s.providers, id)
	return nil
}

func TestProviderCredentialsStayIndependentAndDefaultRoutesRequests(t *testing.T) {
	keyA, keyB := unique(), unique()
	var callsA, callsB atomic.Int32
	create := func(key string, calls *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+key {
				t.Error("wrong provider credential")
			}
			if r.URL.Path == "/models" {
				_, _ = w.Write([]byte(`{"data":[{"id":"z"},{"id":"a"},{"id":"z"}]}`))
				return
			}
			calls.Add(1)
			modelReply(w, unique(), nil)
		}))
	}
	a, b := create(keyA, &callsA), create(keyB, &callsB)
	defer a.Close()
	defer b.Close()
	p := setupPair(t, a.URL)
	p.service.Close()
	replacement, err := New(Options{DataDir: p.receiver.DataDir(), Backend: p.receiver, Secrets: &providerMemorySecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	p.service = replacement
	t.Cleanup(replacement.Close)
	cfg := p.config
	cfg.Providers = []domain.AIProvider{{ID: "first", Name: "First", Endpoint: a.URL, Model: unique()}, {ID: "second", Name: "Second", Endpoint: b.URL, Model: unique()}}
	cfg.DefaultProviderID = "first"
	save := func(cfg domain.AIConfig, id, key string) {
		version := p.service.AISnapshot().ConfigVersion
		p.service.SubmitAI(domain.AICommand{Kind: "configure", Config: cfg, ProviderID: id, Key: key})
		await(t, "provider save", func() bool { return p.service.AISnapshot().ConfigVersion > version })
	}
	save(cfg, "first", keyA)
	save(cfg, "second", keyB)
	if len(p.service.AISnapshot().ProviderKeys) != 2 {
		await(t, "credential flags", func() bool { return len(p.service.AISnapshot().ProviderKeys) == 2 })
	}
	p.service.SubmitAI(domain.AICommand{Kind: "list_models", ID: "model-list", Provider: cfg.Providers[1]})
	await(t, "provider models", func() bool { s := p.service.AISnapshot(); return len(s.Discoveries) > 0 && !s.Discoveries[0].Busy })
	models := p.service.AISnapshot().Discoveries[0].Models
	if len(models) != 2 || models[0] != "a" {
		t.Fatal("models not sorted/deduplicated", models)
	}
	cfg.DefaultProviderID = "second"
	save(cfg, "", "")
	command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: unique()})
	await(t, "second provider reply", func() bool { return len(p.sender.Snapshot().Messages) == 2 })
	if callsA.Load() != 0 || callsB.Load() != 1 {
		t.Fatal("default routing ignored")
	}
	data, err := os.ReadFile(filepath.Join(p.receiver.DataDir(), "ai", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), keyA) || strings.Contains(string(data), keyB) {
		t.Fatal("provider keys written to disk")
	}
	snapshot, _ := json.Marshal(p.service.AISnapshot())
	if strings.Contains(string(snapshot), keyA) || strings.Contains(string(snapshot), keyB) {
		t.Fatal("keys exposed in snapshot")
	}
	cfg.Providers = cfg.Providers[1:]
	save(cfg, "", "")
	if key, err := p.service.providerKey("first", a.URL); err != nil || key != "" {
		t.Fatal("removed provider retained secret")
	}

}

func TestModelReasoningAndTokenCompatibility(t *testing.T) {
	reasoning, signature := unique(), unique()
	var wire modelRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "tool_calls", "message": map[string]any{"role": "assistant", "reasoning_content": reasoning, "tool_calls": []any{map[string]any{"id": unique(), "type": "function", "extra_content": map[string]string{"signature": signature}, "function": map[string]string{"name": "tool", "arguments": "{}"}}}}}}})
	}))
	defer server.Close()
	client := httpClient()
	defer client.CloseIdleConnections()
	message, err := complete(context.Background(), client, server.URL, "", modelRequest{Model: "gpt-5-mini", MaxTokens: 512})
	if err != nil {
		t.Fatal(err)
	}
	if wire.MaxCompletionTokens != 512 || wire.MaxTokens != 0 || message.ReasoningContent != reasoning || !strings.Contains(string(message.ToolCalls[0].ExtraContent), signature) {
		t.Fatal("reasoning or provider state lost")
	}
	data, _ := json.Marshal(modelRequest{Messages: []modelMessage{message}})
	if !strings.Contains(string(data), reasoning) || !strings.Contains(string(data), signature) {
		t.Fatal("tool continuation lost provider state")
	}
}

func TestAIConfigurationMigratesSingleProviderAndKeepsSecretsOutOfState(t *testing.T) {
	dir := t.TempDir()
	cfg := domain.DefaultAIConfig()
	cfg.Endpoint = "https://" + unique() + ".invalid/v1"
	cfg.Model = unique()
	if err := saveState(dir, diskState{Version: 1, Config: cfg}); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Config.Providers) != 1 || loaded.Config.DefaultProviderID != "legacy" || loaded.Config.EffectiveModel().Model != cfg.Model {
		t.Fatal("migration failed")
	}
}

func TestModelListRejectsRedirectsAndMalformedData(t *testing.T) {
	var reached atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	client := httpClient()
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := listModels(ctx, client, domain.AIProvider{Endpoint: server.URL}, unique()); err == nil || reached.Load() {
		t.Fatal("model list forwarded credentials")
	}
}

func TestAIDiscoveryFailuresFinishAndRemainBounded(t *testing.T) {
	p := setupPair(t, "http://127.0.0.1:1")
	for i := 0; i < 12; i++ {
		id := unique()
		p.service.SubmitAI(domain.AICommand{Kind: "list_models", ID: id, Provider: domain.AIProvider{ID: "custom", Endpoint: "invalid"}})
		await(t, "discovery rejection", func() bool {
			for _, d := range p.service.AISnapshot().Discoveries {
				if d.ID == id {
					return !d.Busy && d.Problem != "" && d.SourceID == "custom"
				}
			}
			return false
		})
	}
	if len(p.service.AISnapshot().Discoveries) > 8 {
		t.Fatal("unbounded discovery results")
	}
	p.service.SubmitAI(domain.AICommand{Kind: "discover_tools", ID: "invalid-mcp", Server: domain.AIMCPServer{Name: "invalid name"}})
	await(t, "MCP rejection", func() bool {
		for _, d := range p.service.AISnapshot().Discoveries {
			if d.ID == "invalid-mcp" {
				return !d.Busy && d.Problem != ""
			}
		}
		return false
	})
}

func TestAIContactScopeTriggersAndManualTakeover(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		modelReply(w, unique(), nil)
	}))
	defer server.Close()
	p := setupPair(t, server.URL)
	p.config.ConversationIDs = nil
	p.config.PeerIDs = []string{p.sender.Snapshot().Self.ID}
	p.config.ScopeMode = "both"
	p.config.TitlePattern = ".+"
	p.config.Trigger = domain.AITrigger{Mode: "regex", Values: []string{"^help\\b"}}
	p.configure(t)
	send := func(text string) {
		command(t, p.sender, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: text})
	}
	send("unmatched " + unique())
	send("HELP " + unique())
	await(t, "filtered reply", func() bool { return len(p.sender.Snapshot().Messages) == 3 })
	if calls.Load() != 1 {
		t.Fatal("trigger filtering failed")
	}
	p.service.SubmitAI(domain.AICommand{Kind: "pause_conversation", ID: p.conversation})
	await(t, "manual takeover", func() bool { return len(p.service.AISnapshot().Config.PausedConversationIDs) == 1 })
	command(t, p.receiver, domain.Command{Kind: domain.SendText, ConversationID: p.conversation, Text: unique()})
	send("help " + unique())
	await(t, "paused incoming", func() bool { return len(p.receiver.Snapshot().Messages) == 5 })
	time.Sleep(80 * time.Millisecond)
	if calls.Load() != 1 {
		t.Fatal("paused chat called model")
	}
	p.service.SubmitAI(domain.AICommand{Kind: "resume_conversation", ID: p.conversation})
	await(t, "AI resumed", func() bool { return len(p.service.AISnapshot().Config.PausedConversationIDs) == 0 })
	send("help " + unique())
	await(t, "resumed reply", func() bool { return len(p.sender.Snapshot().Messages) == 7 })
	if calls.Load() != 2 {
		t.Fatal("resume replayed messages")
	}
}

func (s *providerMemorySecrets) LoadMCP(id string) (string, error) {
	return s.LoadProvider("mcp/" + id)
}
func (s *providerMemorySecrets) StoreMCP(id, value string) error {
	return s.StoreProvider("mcp/"+id, value)
}
func (s *providerMemorySecrets) DeleteMCP(id string) error { return s.DeleteProvider("mcp/" + id) }
