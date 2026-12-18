package desktop

import (
	"strings"
	"testing"
)

func TestEmojiOnlyMessages(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"🥳", true},
		{" 😂😂😂 \n", true},
		{"❤️🌹", true},
		{"✨", true},
		{"👍🏽", true},
		{"👨‍👩‍👧", true},
		{"🇨🇳", true},
		{"1️⃣", true},
		{strings.Repeat("😀", jumboEmojiLimit), true},
		{strings.Repeat("😀", jumboEmojiLimit+1), false},
		{"好的👍", false},
		{"👍 ok", false},
		{"❤", false},
		{"★★★", false},
		{"1", false},
		{"   ", false},
		{"", false},
	} {
		if got := emojiOnly(tc.text); got != tc.want {
			t.Errorf("emojiOnly(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

// A message sent from the emoji picker is shown at about the picker's size; one
// with text keeps the text size.
func TestEmojiOnlyMessageIsShownLarger(t *testing.T) {
	state := shellTestState(t)
	state.Messages[0].Text = "🥳🌹"
	state.Messages[1].Text = "收到🥳"
	h := newShellTestHarness(t, state)
	size := func(messageID string) float32 {
		t.Helper()
		hit, ok := h.findHit(h.ui.messageTextIDs[messageID])
		if !ok {
			t.Fatalf("%s has no paragraph", messageID)
		}
		for _, label := range h.snapshot().Texts {
			if pointInside(label.Bounds.X+1, label.Bounds.Y+1, hit.Bounds) {
				return label.Style.Size
			}
		}
		t.Fatalf("%s painted no text", messageID)
		return 0
	}
	jumbo, text := size("message-1"), size("message-2")
	if jumbo < 2*text || text < 13 || text > 15 {
		t.Fatalf("emoji-only text size %v, mixed text size %v", jumbo, text)
	}
}

func BenchmarkEmojiMessagePaint(b *testing.B) {
	benchmarkMessagePaint(b, 0, "🥳🌹", "收到🥳")
}
