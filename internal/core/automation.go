package core

import (
	"errors"
	"slices"
	"strings"

	"goim/internal/domain"
)

var _ domain.AutomationBackend = (*Node)(nil)

func (n *Node) SubscribeAutomation() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	n.automationMu.Lock()
	if n.automationSubscribers == nil {
		n.automationSubscribers = make(map[chan struct{}]struct{})
	}
	n.automationSubscribers[ch] = struct{}{}
	n.automationMu.Unlock()
	return ch, func() {
		n.automationMu.Lock()
		delete(n.automationSubscribers, ch)
		n.automationMu.Unlock()
	}
}

func (n *Node) signalAutomation() {
	n.automationMu.Lock()
	defer n.automationMu.Unlock()
	for ch := range n.automationSubscribers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func automaticIDs(p *persisted) map[string]bool {
	ids := make(map[string]bool, len(p.AutomationReplies))
	for _, id := range p.AutomationReplies {
		ids[id] = true
	}
	return ids
}

func automationMessage(m domain.Message, ids map[string]bool) domain.AutomationMessage {
	text := ""
	if m.Kind == "text" && !m.Deleted && !m.Recalled {
		text = m.Text
	}
	return domain.AutomationMessage{ID: m.ID, ConversationID: m.ConversationID, SenderID: m.SenderID,
		Kind: m.Kind, Text: text, Deleted: m.Deleted, Recalled: m.Recalled, Automated: ids[m.ID]}
}

// Negative cursors establish a baseline without replaying history. Notifications
// may coalesce, so callers drain batches until More is false.
func (n *Node) ReadAutomation(after int) domain.AutomationBatch {
	n.mu.Lock()
	defer n.mu.Unlock()
	s := &n.data.State
	// Stable local sequence numbers survive conversation deletion and restart.
	if after < 0 || after > n.data.AutomationNext {
		after = n.data.AutomationNext
	}
	b := domain.AutomationBatch{SelfID: s.Self.ID, Cursor: after,
		Locked: s.Locked, ResetPending: n.dataResetPending}
	ids := automaticIDs(&n.data)
	for _, m := range s.Messages {
		sequence := n.data.AutomationSequences[m.ID]
		if sequence <= after {
			continue
		}
		if len(b.Messages) == 256 {
			b.More = true
			break
		}
		b.Messages = append(b.Messages, automationMessage(m, ids))
		b.Cursor = sequence
	}
	if !b.More {
		b.Cursor = n.data.AutomationNext
	}
	return b
}

func (n *Node) AutomationContext(conversationID, triggerID string, limit int) domain.AutomationContext {
	n.mu.Lock()
	defer n.mu.Unlock()
	v := automationContext(&n.data, conversationID, triggerID, limit)
	v.ResetPending = n.dataResetPending
	return v
}

func automationContext(p *persisted, conversationID, triggerID string, limit int) domain.AutomationContext {
	s := &p.State
	c := s.Conversation(conversationID)
	peer := s.Peer(c.PeerID)
	v := domain.AutomationContext{SelfID: s.Self.ID, ConversationID: c.ID, Title: c.Title,
		Kind: c.Kind, PeerID: c.PeerID, Locked: s.Locked, Trusted: peer.Transport == domain.TransportGoIM}
	if c.ID == "" || c.Hidden {
		return v
	}
	switch c.Kind {
	case "direct":
		if peer.ID == "" || peer.ContactDeleted || p.ContactVisibility[peer.ID] == contactDeleted || s.DirectReadOnlyReason(peer) != "" {
			return v
		}
	case "group":
		group := s.Group(c.GroupID)
		if group.ID == "" || group.Left || group.Dissolved || !slices.Contains(group.Members, s.Self.ID) || len(group.Members) < 2 {
			return v
		}
		v.Trusted = false
	default:
		return v
	}
	ids := automaticIDs(p)
	trigger := -1
	for i := len(s.Messages) - 1; i >= 0; i-- {
		m := s.Messages[i]
		if m.ConversationID != c.ID {
			continue
		}
		if m.ID == triggerID {
			if m.SenderID == s.Self.ID || m.Kind != "text" || m.Deleted || m.Recalled || strings.TrimSpace(m.Text) == "" {
				return v
			}
			trigger = i
			break
		}
		// A newer incoming message supersedes the task. A human outgoing
		// message takes over the conversation, including file messages.
		if !m.Deleted && !m.Recalled && m.Kind != "system" && !ids[m.ID] {
			return v
		}
	}
	if trigger < 0 {
		return v
	}
	v.Valid = true
	for i := trigger; i >= 0 && len(v.Messages) < max(1, min(limit, 40)); i-- {
		m := s.Messages[i]
		if m.ConversationID == c.ID && m.Kind == "text" && !m.Deleted && !m.Recalled {
			v.Messages = append(v.Messages, automationMessage(m, ids))
		}
	}
	slices.Reverse(v.Messages)
	return v
}

func (n *Node) sendAutomaticReply(c domain.Command) error {
	r := c.AutomaticReply
	if r == nil || r.RequestID == "" || len(r.RequestID) > 200 || r.TriggerID == "" || strings.TrimSpace(r.Text) == "" {
		return errors.New("无效的自动回复请求")
	}
	return n.commitText(r.ConversationID, r.Text, nil, r)
}

// Called only under the state lock or during startup before workers start.
func indexAutomationMessages(p *persisted) {
	if p.AutomationSequences == nil {
		p.AutomationSequences = make(map[string]int)
	}
	for _, m := range p.State.Messages {
		if p.AutomationSequences[m.ID] == 0 {
			p.AutomationNext++
			p.AutomationSequences[m.ID] = p.AutomationNext
		}
	}
}

func (n *Node) SetAutomationPolicy(policy domain.AutomationPolicy) error {
	matcher, err := domain.CompileAutomationPolicy(policy)
	if err != nil {
		return err
	}
	n.mu.Lock()
	n.automationPolicy = matcher
	n.mu.Unlock()
	return nil
}

func (n *Node) automationOwnsLocked(id string) bool {
	c := n.data.State.Conversation(id)
	if c.ID == "" || c.Hidden || (c.Kind != "direct" && c.Kind != "group") {
		return false
	}
	return n.automationPolicy.Matches(c.ID, c.PeerID, c.Title)
}
