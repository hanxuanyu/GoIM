package core

import (
	"context"
	"fmt"
	"testing"
	"time"

	"goim/internal/domain"
)

func automaticFixture(t *testing.T) (*Node, *Node, string, string) {
	t.Helper()
	a, b := testNode(t, t.Name()), testNode(t, t.Name())
	connectNodes(t, a, b)
	conv := direct(t, a, b)
	if err := a.sendText(conv, fmt.Sprint(time.Now().UnixNano())); err != nil {
		t.Fatal(err)
	}
	eventually(t, "incoming automation trigger", func() bool { return len(b.ReadAutomation(0).Messages) == 1 })
	return a, b, conv, b.ReadAutomation(0).Messages[0].ID
}

func TestAutomationSubscribersAndTextProjection(t *testing.T) {
	a, b, conv, trigger := automaticFixture(t)
	first, stopFirst := b.SubscribeAutomation()
	defer stopFirst()
	second, stopSecond := b.SubscribeAutomation()
	defer stopSecond()
	for len(b.updates) > 0 {
		<-b.updates
	}
	if err := a.sendText(conv, fmt.Sprint(time.Now().UnixNano())); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []<-chan struct{}{first, second, b.Updates()} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("subscriber lost notification")
		}
	}
	eventually(t, "second incoming automation message", func() bool {
		return len(b.ReadAutomation(0).Messages) == 2
	})
	batch := b.ReadAutomation(0)
	if len(batch.Messages) != 2 || batch.Cursor != 2 || batch.More {
		t.Fatalf("batch = %+v", batch)
	}
	if baseline := b.ReadAutomation(-1); len(baseline.Messages) != 0 || baseline.Cursor != 2 {
		t.Fatal(baseline)
	}
	if b.AutomationContext(conv, trigger, 10).Valid {
		t.Fatal("older trigger survived a newer request")
	}
	view := b.AutomationContext(conv, batch.Messages[1].ID, 10)
	if !view.Valid || !view.Trusted || len(view.Messages) != 2 {
		t.Fatalf("view = %+v", view)
	}
	batch.Messages[1].Text = t.Name()
	if b.ReadAutomation(1).Messages[0].Text == t.Name() {
		t.Fatal("projection aliases stored state")
	}
	stopFirst()
	b.signal()
	select {
	case <-second:
	case <-time.After(time.Second):
		t.Fatal("unsubscribe affected another reader")
	}
}

func TestGroupAutomationOwnershipAndMembership(t *testing.T) {
	a, b, c := testNode(t, "group sender"), testNode(t, "group assistant"), testNode(t, "group member")
	groupID := createTestGroup(t, a, b, c)
	conversation := "group:" + groupID
	if err := b.SetAutomationPolicy(domain.AutomationPolicy{Enabled: true, ConversationIDs: []string{conversation}}); err != nil {
		t.Fatal(err)
	}
	if err := a.sendText(conversation, "group question"); err != nil {
		t.Fatal(err)
	}
	var trigger string
	eventually(t, "group trigger", func() bool {
		for _, message := range b.ReadAutomation(0).Messages {
			if message.ConversationID == conversation && message.Text == "group question" {
				trigger = message.ID
				return true
			}
		}
		return false
	})
	view := b.AutomationContext(conversation, trigger, 10)
	if !view.Valid || view.Kind != "group" || view.Trusted {
		t.Fatalf("group context = %+v", view)
	}
	if err := b.execute(domain.Command{Kind: domain.SendText, ConversationID: conversation, Text: "manual"}); err == nil {
		t.Fatal("managed group accepted manual send")
	}
	if err := b.change(func(state *domain.State) {
		for i := range state.Groups {
			if state.Groups[i].ID == groupID {
				state.Groups[i].Left = true
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if b.AutomationContext(conversation, trigger, 10).Valid {
		t.Fatal("left group remains eligible")
	}
	if err := b.execute(domain.Command{Kind: domain.SendAutomaticReply, AutomaticReply: &domain.AutomaticReply{RequestID: t.Name(), ConversationID: conversation, TriggerID: trigger, Text: "reply"}}); err == nil {
		t.Fatal("reply accepted after leaving group")
	}
}

func TestAutomaticReplyPreservesDraftAndDeduplicatesAcrossRestart(t *testing.T) {
	a, b, conv, trigger := automaticFixture(t)
	draft := fmt.Sprint(time.Now().UnixNano())
	if err := b.change(func(s *domain.State) { i := convIndex(s, conv); s.Conversations[i].Draft = draft }); err != nil {
		t.Fatal(err)
	}
	unread := b.Snapshot().Conversation(conv).Unread
	request := &domain.AutomaticReply{RequestID: t.Name(), TriggerID: trigger, ConversationID: conv, Text: fmt.Sprint(time.Now().UnixNano())}
	command := domain.Command{Kind: domain.SendAutomaticReply, AutomaticReply: request}
	if err := b.execute(command); err != nil {
		t.Fatal(err)
	}
	if err := b.execute(command); err != nil {
		t.Fatal(err)
	}
	eventually(t, "automatic reply delivered over TLS", func() bool { return len(a.Snapshot().Messages) == 2 })
	state := b.Snapshot()
	if len(state.Messages) != 2 || state.Conversation(conv).Draft != draft || state.Conversation(conv).Unread != unread {
		t.Fatal("automatic reply changed draft, read state or duplicated")
	}
	if !b.ReadAutomation(1).Messages[0].Automated {
		t.Fatal("local provenance missing")
	}
	dir := b.dir
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := testNodeAt(t, t.Name(), dir)
	if err := reopened.execute(command); err != nil {
		t.Fatal(err)
	}
	if len(reopened.Snapshot().Messages) != 2 || !reopened.ReadAutomation(1).Messages[0].Automated {
		t.Fatal("deduplication or provenance lost on restart")
	}
}

func TestAutomaticReplyRechecksCancellationRecallLockAndTakeover(t *testing.T) {
	for _, action := range []string{"cancel", "recall", "lock", "manual", "reset", "hidden"} {
		t.Run(action, func(t *testing.T) {
			_, b, conv, trigger := automaticFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := &domain.AutomaticReply{RequestID: t.Name(), TriggerID: trigger, ConversationID: conv, Text: t.Name(), Context: ctx}
			switch action {
			case "cancel":
				cancel()
			case "recall":
				b.change(func(s *domain.State) { s.Messages[0].Recalled = true })
			case "lock":
				b.change(func(s *domain.State) { s.Locked = true })
			case "manual":
				if err := b.sendText(conv, t.Name()); err != nil {
					t.Fatal(err)
				}
			case "reset":
				b.mu.Lock()
				b.dataResetPending = true
				b.mu.Unlock()
			case "hidden":
				b.change(func(s *domain.State) { s.Conversations[convIndex(s, conv)].Hidden = true })
			}
			before := len(b.Snapshot().Messages)
			if err := b.execute(domain.Command{Kind: domain.SendAutomaticReply, AutomaticReply: r, OnResult: func(error) {}}); err == nil {
				t.Fatal("invalid reply accepted")
			}
			if len(b.Snapshot().Messages) != before {
				t.Fatal("rejected reply was saved")
			}
		})
	}
}

func TestAutomationIncrementalBatches(t *testing.T) {
	n := testNode(t, t.Name())
	if err := n.change(func(s *domain.State) {
		for range 600 {
			s.Messages = append(s.Messages, domain.Message{ID: newID(), Kind: "text"})
		}
	}); err != nil {
		t.Fatal(err)
	}
	cursor, count := 0, 0
	for {
		b := n.ReadAutomation(cursor)
		if b.Cursor <= cursor || len(b.Messages) > 256 {
			t.Fatal("batch did not advance")
		}
		cursor, count = b.Cursor, count+len(b.Messages)
		if !b.More {
			break
		}
	}
	if count != 600 {
		t.Fatal(count)
	}
}

func TestAutomationCursorSurvivesConversationDeletionAndRestart(t *testing.T) {
	n := testNode(t, t.Name())
	deletedConversation, keptConversation := newID(), newID()
	if err := n.change(func(s *domain.State) {
		s.Conversations = append(s.Conversations, domain.Conversation{ID: deletedConversation}, domain.Conversation{ID: keptConversation})
		for range 5 {
			s.Messages = append(s.Messages, domain.Message{ID: newID(), ConversationID: deletedConversation, Kind: "text"})
		}
		s.Messages = append(s.Messages, domain.Message{ID: newID(), ConversationID: keptConversation, Kind: "text"})
	}); err != nil {
		t.Fatal(err)
	}
	cursor := n.ReadAutomation(-1).Cursor
	if err := n.deleteConversation(deletedConversation); err != nil {
		t.Fatal(err)
	}
	latest := newID()
	if err := n.change(func(s *domain.State) {
		s.Messages = append(s.Messages, domain.Message{ID: latest, ConversationID: keptConversation, Kind: "text"})
	}); err != nil {
		t.Fatal(err)
	}
	check := func(n *Node) {
		t.Helper()
		batch := n.ReadAutomation(cursor)
		if len(batch.Messages) != 1 || batch.Messages[0].ID != latest || batch.Cursor != cursor+1 {
			t.Fatalf("cursor skipped new message after deletion: %+v", batch)
		}
	}
	check(n)
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	check(testNodeAt(t, t.Name(), n.dir))
}

func TestAutomationOwnershipRejectsManualSendingUntilReleased(t *testing.T) {
	_, n, conv, _ := automaticFixture(t)
	peer := n.Snapshot().Conversation(conv).PeerID
	if err := n.SetAutomationPolicy(domain.AutomationPolicy{Enabled: true, PeerIDs: []string{peer}}); err != nil {
		t.Fatal(err)
	}
	before := len(n.Snapshot().Messages)
	for _, kind := range []domain.CommandKind{domain.SendText, domain.SendChatDraft, domain.SendFiles} {
		if err := n.execute(domain.Command{Kind: kind, ConversationID: conv, Text: t.Name()}); err == nil {
			t.Fatal("manual command accepted", kind)
		}
	}
	if err := n.sendText(conv, t.Name()); err == nil {
		t.Fatal("transaction bypassed ownership")
	}
	if len(n.Snapshot().Messages) != before {
		t.Fatal("blocked manual message was saved")
	}
	if err := n.SetAutomationPolicy(domain.AutomationPolicy{Enabled: true, PeerIDs: []string{peer}, ExcludedIDs: []string{conv}}); err != nil {
		t.Fatal(err)
	}
	if err := n.execute(domain.Command{Kind: domain.SendText, ConversationID: conv, Text: t.Name()}); err != nil {
		t.Fatal("manual takeover still blocked", err)
	}
}
