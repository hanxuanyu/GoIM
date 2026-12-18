package desktop

import (
	"strings"
	"unicode/utf8"

	"github.com/vivaui/viva/text"
)

// A message of nothing but up to jumboEmojiLimit emoji, as one sent from the emoji
// picker, is shown at about the size the picker shows them, not at the text size.
const (
	jumboEmojiLimit  = 8
	jumboEmojiSize   = 28
	jumboEmojiHeight = 36
)

// emojiOnly reports whether value is up to jumboEmojiLimit emoji with nothing but
// white space around them. It stops at the first cluster that is not an emoji, so
// a message that starts with text costs one look.
func emojiOnly(value string) bool {
	count := 0
	for start := 0; start < len(value); {
		end := text.NextGraphemeBoundary(value, start)
		if end <= start {
			return false
		}
		cluster := value[start:end]
		start = end
		if strings.TrimSpace(cluster) == "" {
			continue
		}
		if count++; count > jumboEmojiLimit || !emojiCluster(cluster) {
			return false
		}
	}
	return count > 0
}

// emojiCluster reports whether a grapheme cluster is drawn as an emoji: a
// pictograph, a flag, a keycap, or a symbol shown as an emoji by default or by
// the variation selector after it.
func emojiCluster(cluster string) bool {
	r, size := utf8.DecodeRuneInString(cluster)
	rest := cluster[size:]
	switch {
	case r >= 0x1F000 && r <= 0x1FAFF:
		return true
	case r == '#' || r == '*' || r >= '0' && r <= '9':
		return strings.Contains(rest, "\u20e3")
	case r >= 0x2000 && r <= 0x2BFF, r == 0xA9, r == 0xAE, r == 0x3030, r == 0x303D, r == 0x3297, r == 0x3299:
		return strings.HasPrefix(rest, "\ufe0f") || emojiPresentation(r)
	}
	return false
}

// emojiPresentation is the Emoji_Presentation set below U+2C00: symbols drawn as
// emoji without a variation selector.
func emojiPresentation(r rune) bool {
	switch {
	case r == 0x231A, r == 0x231B, r >= 0x23E9 && r <= 0x23EC, r == 0x23F0, r == 0x23F3, r == 0x25FD, r == 0x25FE,
		r == 0x2614, r == 0x2615, r >= 0x2648 && r <= 0x2653, r == 0x267F, r == 0x2693, r == 0x26A1, r == 0x26AA, r == 0x26AB,
		r == 0x26BD, r == 0x26BE, r == 0x26C4, r == 0x26C5, r == 0x26CE, r == 0x26D4, r == 0x26EA, r == 0x26F2, r == 0x26F3,
		r == 0x26F5, r == 0x26FA, r == 0x26FD, r == 0x2705, r == 0x270A, r == 0x270B, r == 0x2728, r == 0x274C, r == 0x274E,
		r >= 0x2753 && r <= 0x2755, r == 0x2757, r >= 0x2795 && r <= 0x2797, r == 0x27B0, r == 0x27BF, r == 0x2B1B, r == 0x2B1C,
		r == 0x2B50, r == 0x2B55:
		return true
	}
	return false
}
