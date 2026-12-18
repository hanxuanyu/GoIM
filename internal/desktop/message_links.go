package desktop

import (
	"net/url"
	"strings"

	"github.com/vivaui/viva/gfx"
	"github.com/vivaui/viva/ui"

	"goim/internal/domain"
	"goim/internal/i18n"
)

// messageLink is a web address in a message: its bytes in the text and the
// URL it opens.
type messageLink struct {
	start, end int
	target     string
}

// messageLinkSet is what was found in one message's text. A message without
// links keeps an empty set, so an unchanged message is not searched again.
type messageLinkSet struct {
	text      string
	messageID string
	menu      bool
	scope     gfx.Scope
	links     []messageLink
	pass      uint64
}

// messageLinks holds the links of the listed messages, keyed by the identity
// of each message's paragraph. They are found when the messages change, so a
// paint only places them.
type messageLinks struct {
	byText map[gfx.ID]*messageLinkSet
	pass   uint64
	spans  []gfx.TextSpan
}

// refreshMessageLinks finds the links of the messages rebuildSelection has
// just listed. A message whose text is unchanged keeps what was found.
func (u *UI) refreshMessageLinks() {
	l := &u.messageLinks
	l.pass++
	for _, m := range u.messages {
		if m.Text == "" || m.Recalled {
			continue
		}
		id := u.messageTextIDs[m.ID]
		if set := l.byText[id]; set != nil && set.text == m.Text {
			set.pass = l.pass
			continue
		}
		set := &messageLinkSet{text: m.Text, messageID: m.ID, menu: m.ID != "" && m.Kind != "system", pass: l.pass}
		if set.links = findMessageLinks(nil, m.Text); len(set.links) != 0 {
			set.scope = u.tree.Sub(u.ids.chat, u.tree.Name("message-links:"+m.ID))
		}
		if l.byText == nil {
			l.byText = make(map[gfx.ID]*messageLinkSet)
		}
		l.byText[id] = set
	}
	for id, set := range l.byText {
		if set.pass != l.pass {
			delete(l.byText, id)
		}
	}
}

// findMessageLinks appends the web addresses in text to dst: http and https
// links, and hosts written with a leading www., which open over http. A link
// ends at whitespace, at a character a URL cannot hold unescaped, or at the
// first non-ASCII character, so Chinese text written straight after an
// address is not part of it. Punctuation that ends a sentence and unmatched
// closing brackets are left out, as in GitHub's autolinks. Each run of URL
// characters is searched once, whether or not it held a link, so a long
// message that only resembles links costs one pass.
func findMessageLinks(dst []messageLink, text string) []messageLink {
	for i := 0; i < len(text); i++ {
		prefix := linkPrefixAt(text, i)
		if prefix == 0 {
			continue
		}
		run := i + prefix
		for run < len(text) && linkByte(text[run]) {
			run++
		}
		end := trimLinkEnd(text, i+prefix, run)
		if target, ok := linkTarget(text[i:end], prefix); ok {
			dst = append(dst, messageLink{start: i, end: end, target: target})
		}
		i = run - 1
	}
	return dst
}

// linkPrefixAt returns the length of the scheme or www. that starts a link at
// text[i], or 0. A link does not start inside a word, and a www. host does
// not start inside another host, path or address.
func linkPrefixAt(text string, i int) int {
	var before byte
	if i > 0 {
		before = text[i-1]
	}
	if lower := before | 0x20; 'a' <= lower && lower <= 'z' || '0' <= before && before <= '9' {
		return 0
	}
	rest := text[i:]
	switch {
	case hasPrefixFoldASCII(rest, "https://"):
		return len("https://")
	case hasPrefixFoldASCII(rest, "http://"):
		return len("http://")
	case hasPrefixFoldASCII(rest, "www.") && strings.IndexByte(".-_@/:", before) < 0:
		return len("www.")
	}
	return 0
}

// hasPrefixFoldASCII reports whether s starts with the lower-case ASCII
// prefix, ignoring the case of ASCII letters.
func hasPrefixFoldASCII(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := range len(prefix) {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

func linkByte(c byte) bool {
	return c > ' ' && c < 0x7f && c != '<' && c != '>' && c != '"' && c != '`'
}

// trimLinkEnd drops trailing punctuation from text[body:end], and a closing
// bracket that has no opening one inside the link.
func trimLinkEnd(text string, body, end int) int {
	link := text[body:end]
	parens := strings.Count(link, ")") - strings.Count(link, "(")
	squares := strings.Count(link, "]") - strings.Count(link, "[")
	for end > body {
		switch c := text[end-1]; {
		case strings.IndexByte("?!.,:;*_~'", c) >= 0:
		case c == ')' && parens > 0:
			parens--
		case c == ']' && squares > 0:
			squares--
		default:
			return end
		}
		end--
	}
	return end
}

// linkTarget returns the URL a found link opens, and false for one that names
// no host. The scheme is lower-cased because openers on Linux look its
// handler up as written. Only the host is checked: a browser takes a path or
// query that is not escaped, such as "100%", which url.Parse rejects.
func linkTarget(link string, prefix int) (string, bool) {
	if len(link) == prefix {
		return "", false
	}
	www := prefix == len("www.")
	target, host := link, link[prefix:]
	if www {
		target, host = "http://"+link, link
	} else if scheme := strings.ToLower(link[:prefix]); scheme != link[:prefix] {
		target = scheme + link[prefix:]
	}
	if end := strings.IndexAny(host, "/?#"); end >= 0 {
		host = host[:end]
	}
	parsed, err := url.Parse("http://" + host)
	if err != nil || parsed.Hostname() == "" || www && strings.Count(parsed.Hostname(), ".") < 2 {
		return "", false
	}
	return target, true
}

// messageLines walks the lines a message paragraph has just painted, pairing
// each line's label with the bytes of the message it shows.
type messageLines struct {
	text   string
	lines  []string
	labels []gfx.Text
	index  int
	// start and end are the current line's bytes in text. marks is the length
	// of the directional marks the text engine put before the line in its
	// label.
	start, end, marks int
}

func paintedMessageLines(d *ui.DrawContext) (messageLines, bool) {
	n := d.Node
	if n.LineCount == 0 || n.LineH <= 0 {
		return messageLines{}, false
	}
	lines := d.Frame.Lines[n.LineFirst : n.LineFirst+n.LineCount]
	// The paragraph has just painted these labels. Their bounds and strings
	// include alignment and any directional marks inserted by the text engine.
	labels := d.Canvas.Texts()
	if len(labels) < len(lines) {
		return messageLines{}, false
	}
	return messageLines{text: n.Text, lines: lines, labels: labels[len(labels)-len(lines):], index: -1}, true
}

// next moves to the following line. It reports false after the last line, or
// for a label that does not hold its line.
func (l *messageLines) next() bool {
	if l.index+1 >= len(l.lines) {
		return false
	}
	l.index++
	offset := l.end
	if l.index != 0 {
		offset = messageLineStart(l.text, offset)
	}
	line := l.lines[l.index]
	visible := line
	if !strings.HasPrefix(l.text[offset:], line) {
		visible = strings.TrimSuffix(line, "…")
	}
	l.start, l.end = offset, min(offset+len(visible), len(l.text))
	l.marks = len(l.labels[l.index].Value) - len(line)
	return l.marks >= 0
}

func (l *messageLines) label() *gfx.Text { return &l.labels[l.index] }

func (u *UI) paintMessageText(d *ui.DrawContext) {
	u.paintMessageLinks(d)
	u.paintMessageSelection(d)
}

// paintMessageLinks underlines the links in a message paragraph. The part of
// a link on each line is a control of its own over the paragraph: a click
// opens the link in the default browser and a right click opens the message
// menu with Copy link.
func (u *UI) paintMessageLinks(d *ui.DrawContext) {
	if len(u.messageLinks.byText) == 0 {
		return
	}
	n, c := d.Node, d.Canvas
	set := u.messageLinks.byText[n.ID]
	if set == nil || len(set.links) == 0 || set.text != n.Text {
		return
	}
	lines, ok := paintedMessageLines(d)
	if !ok {
		return
	}
	ink := d.Fade(u.palette.selectedText)
	options := gfx.HitOptions{Role: gfx.RoleLink, Cursor: gfx.PointerCursorHand, SkipFocus: true, Hint: i18n.T("在浏览器中打开")}
	first, part := 0, 0
	for lines.next() {
		label := lines.label()
		for first < len(set.links) && set.links[first].end <= lines.start {
			first++
		}
		for k := first; k < len(set.links) && set.links[k].start < lines.end; k++ {
			link := &set.links[k]
			start, stop := max(link.start, lines.start), min(link.end, lines.end)
			if start >= stop {
				continue
			}
			u.messageLinks.spans = c.TextSelectionStyle(u.messageLinks.spans[:0], label.Value, label.Style,
				start-lines.start+lines.marks, stop-lines.start+lines.marks)
			for _, span := range u.messageLinks.spans {
				bounds := gfx.Rect{X: label.Bounds.X + span.X, Y: label.Bounds.Y, Width: span.Width, Height: label.Bounds.Height}
				c.Fill(gfx.Rect{X: bounds.X, Y: bounds.Y + bounds.Height/2 + label.Style.Size*0.6, Width: bounds.Width, Height: 1}, ink)
				id := set.scope.At(part)
				part++
				c.HitWithOptions(id, bounds, n.Text[link.start:link.end], options)
				u.messageLinkInput(c, id, n.ID, set, link)
			}
		}
	}
}

// messageLinkInput handles a click on a link and a right click for its menu.
// The later presses of a double or triple click do not open the link again.
// A right click keeps a text selection the link is part of, as one on the
// paragraph does, so Copy still copies the selection.
func (u *UI) messageLinkInput(c *gfx.Canvas, id, paragraph gfx.ID, set *messageLinkSet, link *messageLink) {
	if c.Clicked(id) {
		if info, _ := c.ClickInfo(); info.Clicks <= 1 {
			u.openMessageLink(c, link.target)
		}
		return
	}
	if !set.menu {
		return
	}
	if event, ok := c.PointerOn(id); ok && event.Kind == gfx.PointerDown && event.Button == gfx.PointerButtonSecondary {
		if s := &u.textSelection; s.id == paragraph {
			a, b := s.rangeState.Anchor.Offset, s.rangeState.Focus.Offset
			if link.end <= min(a, b) || link.start >= max(a, b) {
				s.rangeState.Clear()
			}
		}
		u.openShellMenu(shellMenuMessage, set.messageID, event.X, event.Y)
		u.shellMenu.messageText = true
		u.shellMenu.link = link.target
		c.Consume()
		c.RequestFrame()
	}
}

// keepsSelectionForLink reports whether a press is a right click on a link of
// the message whose text is selected, which decides itself whether the
// selection stays.
func (u *UI) keepsSelectionForLink(event gfx.PointerEvent) bool {
	if event.Button != gfx.PointerButtonSecondary || u.textSelection.id.IsZero() {
		return false
	}
	set := u.messageLinks.byText[u.textSelection.id]
	return set != nil && !set.scope.IsZero() && event.Target.Scope() == set.scope
}

// openMessageLink opens target in the default browser. A failure is reported
// through the backend, which takes a report from any goroutine and shows it in a
// detached window too.
func (u *UI) openMessageLink(c *gfx.Canvas, target string) {
	openLink(c, target, anyGoroutine, func(err error) {
		u.submit(domain.Command{Kind: domain.ReportError, Text: i18n.T("无法打开链接：") + err.Error()})
	})
}
