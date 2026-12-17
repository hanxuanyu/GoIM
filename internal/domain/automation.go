package domain

import "context"

// AutomationBackend exposes text-only, detached projections. It never exposes
// group keys, credentials, attachment paths or the storage implementation.
type AutomationBackend interface {
	SubscribeAutomation() (<-chan struct{}, func())
	ReadAutomation(after int) AutomationBatch
	AutomationContext(conversationID, triggerID string, limit int) AutomationContext
	Submit(Command)
	SetAutomationPolicy(AutomationPolicy) error
}

type AutomationMessage struct {
	ID, ConversationID, SenderID, Kind, Text string
	Deleted, Recalled, Automated             bool
}

type AutomationBatch struct {
	Cursor               int
	More                 bool
	SelfID               string
	Locked, ResetPending bool
	Messages             []AutomationMessage
}

type AutomationContext struct {
	SelfID, ConversationID, Title, Kind, PeerID string
	Valid, Trusted, Locked, ResetPending        bool
	Messages                                    []AutomationMessage
}

const SendAutomaticReply CommandKind = "send_automatic_reply"

// RequestID is a persistent idempotency key. TriggerID is checked again inside
// the message transaction, including manual takeover and message recall.
type AutomaticReply struct {
	RequestID, TriggerID, ConversationID, Text string
	Context                                    context.Context `json:"-"`
}
