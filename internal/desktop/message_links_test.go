package desktop

import (
	"strings"
	"testing"
	"time"

	"github.com/vivaui/viva/app"
	"github.com/vivaui/viva/gfx"

	"goim/internal/domain"
)

func TestFindMessageLinks(t *testing.T) {
	type found struct{ text, target string }
	for _, tc := range []struct {
		text string
		want []found
	}{
		{"看这个https://example.com/a?b=1，好的", []found{{"https://example.com/a?b=1", "https://example.com/a?b=1"}}},
		{"地址:http://192.168.1.10:8080/share/。", []found{{"http://192.168.1.10:8080/share/", "http://192.168.1.10:8080/share/"}}},
		{"内网 http://wiki/page.", []found{{"http://wiki/page", "http://wiki/page"}}},
		{"进度 https://example.com/done?pct=100%&x={id}", []found{{"https://example.com/done?pct=100%&x={id}", "https://example.com/done?pct=100%&x={id}"}}},
		{"http://[::1]:8080/ok http://user@host.example/p", []found{
			{"http://[::1]:8080/ok", "http://[::1]:8080/ok"}, {"http://user@host.example/p", "http://user@host.example/p"}}},
		{"(see https://en.wikipedia.org/wiki/Go_(programming_language))", []found{
			{"https://en.wikipedia.org/wiki/Go_(programming_language)", "https://en.wikipedia.org/wiki/Go_(programming_language)"}}},
		{"[https://example.com/x]", []found{{"https://example.com/x", "https://example.com/x"}}},
		{"<https://example.com/q> \"https://example.com/r\" 'https://example.com/s'", []found{
			{"https://example.com/q", "https://example.com/q"}, {"https://example.com/r", "https://example.com/r"},
			{"https://example.com/s", "https://example.com/s"}}},
		{"two: https://a.example/1,2, HTTPS://B.example/2!", []found{
			{"https://a.example/1,2", "https://a.example/1,2"}, {"HTTPS://B.example/2", "https://B.example/2"}}},
		{"www.example.com/path. WWW.Example.org", []found{
			{"www.example.com/path", "http://www.example.com/path"}, {"WWW.Example.org", "http://WWW.Example.org"}}},
		{"https://example.com/a\r\nhttps://example.com/b", []found{
			{"https://example.com/a", "https://example.com/a"}, {"https://example.com/b", "https://example.com/b"}}},
		{"https://zh.wikipedia.org/wiki/中文", []found{{"https://zh.wikipedia.org/wiki/", "https://zh.wikipedia.org/wiki/"}}},
		{"bare http:// and https:/// and http://:80 and http://[::1", nil},
		{"http:///x https://example.com/after", []found{{"https://example.com/after", "https://example.com/after"}}},
		{strings.Repeat("http:///", 1<<15), nil},
		{"ftp://example.com mailto:a@example.com file:///etc/passwd javascript:alert(1)", nil},
		{"xhttps://example.com 1http://example.com", nil},
		{"foo.www.example.com user@www.example.com www.localhost www.", nil},
	} {
		var got []found
		for _, link := range findMessageLinks(nil, tc.text) {
			got = append(got, found{tc.text[link.start:link.end], link.target})
		}
		if len(got) != len(tc.want) {
			t.Errorf("%q: found %q, want %q", tc.text, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%q: found %q, want %q", tc.text, got, tc.want)
				break
			}
		}
	}
}

func newMessageLinkHarness(t *testing.T, state domain.State, window string) *shellTestHarness {
	t.Helper()
	if window == "main" {
		return newShellTestHarness(t, state)
	}
	backend := newShellTestBackend(state)
	u := newDetachedConversationView(backend, "conv-group")
	t.Cleanup(u.Close)
	d, err := app.NewDriver(u.DetachedConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return &shellTestHarness{t: t, ui: u, backend: backend, driver: d}
}

func (harness *shellTestHarness) messageLinkHits(messageID string) []gfx.Hit {
	harness.t.Helper()
	set := harness.ui.messageLinks.byText[harness.ui.messageTextIDs[messageID]]
	if set == nil || set.scope.IsZero() {
		return nil
	}
	var hits []gfx.Hit
	for _, hit := range harness.snapshot().Hits {
		if hit.ID.Scope() == set.scope {
			hits = append(hits, hit)
		}
	}
	return hits
}

func (harness *shellTestHarness) openedLink() string {
	harness.t.Helper()
	linkOpens.Wait()
	opened, _ := harness.driver.LastOpenedURL()
	return opened
}

func TestMessageLinkOpensInDefaultBrowser(t *testing.T) {
	for _, mode := range []struct {
		name       string
		background bool
	}{{"ui-thread", false}, {"background", true}} {
		for _, window := range []string{"main", "detached"} {
			t.Run(window+"/"+mode.name, func(t *testing.T) {
				setOpenLinksInBackground(t, mode.background)
				const link = "https://example.com/a?b=1"
				state := shellTestState(t)
				state.Messages[0].Text = "看这个" + link + "，好的"
				h := newMessageLinkHarness(t, state, window)
				hits := h.messageLinkHits("message-1")
				if len(hits) != 1 {
					t.Fatalf("link hits = %+v", hits)
				}
				hit := hits[0]
				if hit.Role != gfx.RoleLink || hit.Label != link || hit.Cursor != gfx.PointerCursorHand || hit.Hint != "在浏览器中打开" {
					t.Fatalf("link hit = %+v", hit)
				}
				paragraph, ok := h.findHit(h.ui.messageTextIDs["message-1"])
				if !ok || hit.Bounds.X <= paragraph.Bounds.X || hit.Bounds.X+hit.Bounds.Width >= paragraph.Bounds.X+paragraph.Bounds.Width {
					t.Fatalf("link %+v does not sit inside the paragraph %+v", hit.Bounds, paragraph.Bounds)
				}
				y := hit.Bounds.Y + hit.Bounds.Height/2
				if id, ok := h.driver.HitTest(hit.Bounds.X+hit.Bounds.Width/2, y); !ok || id != hit.ID {
					t.Fatalf("front-most target over the link = %v, want %v", id, hit.ID)
				}
				if err := h.driver.Click(paragraph.Bounds.X+2, y); err != nil {
					t.Fatal(err)
				}
				if opened := h.openedLink(); opened != "" {
					t.Fatalf("a click on plain text opened %q", opened)
				}
				h.clickHit(hit)
				if opened := h.openedLink(); opened != link {
					t.Fatalf("opened %q, want %q", opened, link)
				}
				if h.ui.textSelection.id == h.ui.messageTextIDs["message-1"] && !h.ui.textSelection.rangeState.Empty() {
					t.Fatal("a click on a link started a text selection")
				}
			})
		}
	}
}

func TestWrappedMessageLinksOpenFromEveryLine(t *testing.T) {
	setOpenLinksInBackground(t, true)
	first := "https://example.com/first/" + strings.Repeat("abcdefghij", 24)
	second := "www.example.org/second/" + strings.Repeat("klmnopqrst", 24)
	state := shellTestState(t)
	state.Messages[0].Text = first + " 和 " + second
	h := newShellTestHarness(t, state)
	parts := map[string][]gfx.Hit{}
	for _, hit := range h.messageLinkHits("message-1") {
		parts[hit.Label] = append(parts[hit.Label], hit)
	}
	if len(parts[first]) < 2 || len(parts[second]) < 2 || len(parts) != 2 {
		t.Fatalf("link parts: first %d, second %d, labels %d", len(parts[first]), len(parts[second]), len(parts))
	}
	for i := range max(len(parts[first]), len(parts[second])) {
		for _, link := range []struct{ label, target string }{{first, first}, {second, "http://" + second}} {
			hits := parts[link.label]
			h.clickHit(hits[min(i, len(hits)-1)])
			if opened := h.openedLink(); opened != link.target {
				t.Fatalf("line %d of %q opened %q", i, link.label, opened)
			}
		}
	}
}

func TestMessageLinkDoubleClickOpensOnce(t *testing.T) {
	var opened []string
	replaceExternalURL(t, func(target string) error { opened = append(opened, target); return nil })
	setOpenLinksInBackground(t, false)
	state := shellTestState(t)
	state.Messages[0].Text = "https://example.com/once"
	h := newShellTestHarness(t, state)
	hits := h.messageLinkHits("message-1")
	if len(hits) != 1 {
		t.Fatalf("link hits = %+v", hits)
	}
	if err := h.driver.ClickCount(hits[0].Bounds.X+hits[0].Bounds.Width/2, hits[0].Bounds.Y+hits[0].Bounds.Height/2, 3); err != nil {
		t.Fatal(err)
	}
	if len(opened) != 1 || opened[0] != "https://example.com/once" {
		t.Fatalf("a triple click opened %q", opened)
	}
}

// On Linux the opener can wait until the browser it started exits. The window
// keeps handling input meanwhile.
func TestMessageLinkOpenDoesNotBlockWindow(t *testing.T) {
	release, started := make(chan struct{}), make(chan string, 1)
	replaceExternalURL(t, func(target string) error { started <- target; <-release; return nil })
	setOpenLinksInBackground(t, true)
	state := shellTestState(t)
	state.Messages[0].Text = "https://example.com/slow"
	h := newShellTestHarness(t, state)
	t.Cleanup(func() { close(release) })
	hits := h.messageLinkHits("message-1")
	if len(hits) != 1 {
		t.Fatalf("link hits = %+v", hits)
	}
	h.clickHit(hits[0])
	select {
	case target := <-started:
		if target != "https://example.com/slow" {
			t.Fatalf("opened %q", target)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the link was not opened")
	}
	h.rightClickID(hits[0].ID)
	if !h.ui.shellMenu.open {
		t.Fatal("the window stopped handling input while the browser was opening")
	}
}

func TestMessageLinkContextMenuCopiesLinkOrMessage(t *testing.T) {
	const link = "https://example.com/report"
	text := "日报：" + link + " 请查收"
	state := shellTestState(t)
	state.Messages[0].Text = text
	h := newShellTestHarness(t, state)
	hits := h.messageLinkHits("message-1")
	if len(hits) != 1 {
		t.Fatalf("link hits = %+v", hits)
	}
	h.rightClickID(hits[0].ID)
	if !h.ui.shellMenu.open || h.ui.shellMenu.kind != shellMenuMessage || h.ui.shellMenu.link != link {
		t.Fatalf("menu = %+v", h.ui.shellMenu)
	}
	if _, opened := h.driver.LastOpenedURL(); opened {
		t.Fatal("a right click opened the link")
	}
	h.clickID(h.ui.ids.messageMenuCopyLink)
	if got := h.driver.Clipboard(); got != link {
		t.Fatalf("Copy link copied %q", got)
	}
	h.rightClickID(hits[0].ID)
	h.clickID(h.ui.ids.messageMenuCopy)
	if got := h.driver.Clipboard(); got != text {
		t.Fatalf("Copy copied %q", got)
	}
	paragraph, _ := h.findHit(h.ui.messageTextIDs["message-1"])
	h.rightClick(paragraph.Bounds.X+2, hits[0].Bounds.Y+hits[0].Bounds.Height/2)
	if !h.ui.shellMenu.open || h.ui.shellMenu.link != "" || h.hasHit(h.ui.ids.messageMenuCopyLink) {
		t.Fatalf("plain text menu = %+v", h.ui.shellMenu)
	}
}

func TestMessageLinkContextMenuKeepsSelection(t *testing.T) {
	const link = "https://example.com/selected"
	text := "开始 " + link + " 结束"
	state := shellTestState(t)
	state.Messages[0].Text = text
	h := newShellTestHarness(t, state)
	hits := h.messageLinkHits("message-1")
	if len(hits) != 1 {
		t.Fatalf("link hits = %+v", hits)
	}
	paragraph, _ := h.findHit(h.ui.messageTextIDs["message-1"])
	hit := hits[0]
	y := hit.Bounds.Y + hit.Bounds.Height/2
	selectTo := func(x float32) {
		t.Helper()
		h.closeMenu()
		if err := h.driver.Press(paragraph.Bounds.X+0.1, y, gfx.PointerButtonPrimary); err != nil {
			t.Fatal(err)
		}
		if err := h.driver.Move(x, y); err != nil {
			t.Fatal(err)
		}
		if err := h.driver.Release(x, y, gfx.PointerButtonPrimary); err != nil {
			t.Fatal(err)
		}
	}
	selectTo(hit.Bounds.X + hit.Bounds.Width/2)
	selected := h.ui.textSelection.selected()
	if !strings.HasPrefix(selected, "开始 https://") || len(selected) >= len("开始 "+link) {
		t.Fatalf("selected %q", selected)
	}
	h.rightClickID(hit.ID)
	if h.ui.shellMenu.link != link || h.ui.textSelection.selected() != selected {
		t.Fatalf("menu %+v lost the selection %q", h.ui.shellMenu, h.ui.textSelection.selected())
	}
	h.clickID(h.ui.ids.messageMenuCopy)
	if got := h.driver.Clipboard(); got != selected {
		t.Fatalf("Copy copied %q, want the selection %q", got, selected)
	}
	selectTo(hit.Bounds.X - 1)
	if selected := h.ui.textSelection.selected(); selected == "" || strings.Contains(selected, "https") {
		t.Fatalf("selected %q", selected)
	}
	h.rightClickID(hit.ID)
	if h.ui.textSelection.selected() != "" {
		t.Fatalf("a right click on a link outside the selection kept %q", h.ui.textSelection.selected())
	}
	h.clickID(h.ui.ids.messageMenuCopy)
	if got := h.driver.Clipboard(); got != text {
		t.Fatalf("Copy copied %q, want the message", got)
	}
}

func (harness *shellTestHarness) closeMenu() {
	harness.t.Helper()
	if harness.ui.shellMenu.open {
		harness.clickID(harness.ui.ids.shellMenuDismiss)
	}
}

func TestMessageSelectionRunsAcrossLink(t *testing.T) {
	const link = "https://example.com/selected"
	text := "开始 " + link + " 结束"
	state := shellTestState(t)
	state.Messages[0].Text = text
	h := newShellTestHarness(t, state)
	hits := h.messageLinkHits("message-1")
	if len(hits) != 1 {
		t.Fatalf("link hits = %+v", hits)
	}
	paragraph, _ := h.findHit(h.ui.messageTextIDs["message-1"])
	y := hits[0].Bounds.Y + hits[0].Bounds.Height/2
	if err := h.driver.Press(paragraph.Bounds.X+0.1, y, gfx.PointerButtonPrimary); err != nil {
		t.Fatal(err)
	}
	if err := h.driver.Move(hits[0].Bounds.X+hits[0].Bounds.Width/2, y); err != nil {
		t.Fatal(err)
	}
	end := paragraph.Bounds.X + paragraph.Bounds.Width - 0.1
	if err := h.driver.Move(end, y); err != nil {
		t.Fatal(err)
	}
	if err := h.driver.Release(end, y, gfx.PointerButtonPrimary); err != nil {
		t.Fatal(err)
	}
	if got := h.ui.textSelection.selected(); got != text {
		t.Fatalf("selected %q, want %q", got, text)
	}
	if opened := h.openedLink(); opened != "" {
		t.Fatalf("a drag across the link opened %q", opened)
	}
}

func TestMessageLinksFollowMessageChanges(t *testing.T) {
	state := shellTestState(t)
	state.Messages[0].Text = "https://example.com/old"
	h := newShellTestHarness(t, state)
	if hits := h.messageLinkHits("message-1"); len(hits) != 1 || hits[0].Label != "https://example.com/old" {
		t.Fatalf("link hits = %+v", hits)
	}
	if hits := h.messageLinkHits("message-2"); len(hits) != 0 {
		t.Fatalf("a message without links has link hits %+v", hits)
	}
	state.Revision++
	state.Messages[0].Recalled = true
	h.publish(state)
	h.settle()
	if _, kept := h.ui.messageLinks.byText[h.ui.messageTextIDs["message-1"]]; kept {
		t.Fatal("a recalled message kept its links")
	}
	for _, hit := range h.snapshot().Hits {
		if hit.Role == gfx.RoleLink && hit.Label == "https://example.com/old" {
			t.Fatalf("recalled link still has a hit: %+v", hit)
		}
	}
}

func TestMessageLinkOpenFailureIsReported(t *testing.T) {
	setOpenLinksInBackground(t, true)
	h := newShellTestHarness(t, shellTestState(t))
	h.ui.openMessageLink(nil, "ftp://example.com/")
	linkOpens.Wait()
	command := h.lastCommand()
	if command.Kind != domain.ReportError || !strings.HasPrefix(command.Text, "无法打开链接：") {
		t.Fatalf("reported %+v", command)
	}
}

// BenchmarkMessageLinkPaint paints an open conversation whose messages hold a
// link each, one of them wrapped over several lines, and the same messages
// without the scheme, which are not links.
func BenchmarkMessageLinkPaint(b *testing.B) {
	long := "example.com/" + strings.Repeat("path-segment/", 16) + "end"
	for _, tc := range []struct {
		name, scheme string
		links        int
	}{{"links", "https://", 3}, {"plain", "", 0}} {
		b.Run(tc.name, func(b *testing.B) {
			benchmarkMessagePaint(b, tc.links, "看这个"+tc.scheme+"example.com/a?b=1，好的", "长链接 "+tc.scheme+long)
		})
	}
}

func benchmarkMessagePaint(b *testing.B, wantLinks int, first, second string) {
	now := time.Now()
	settings := domain.DefaultSettings(b.TempDir())
	settings.LastSection = "messages"
	state := domain.State{
		Self: domain.Peer{ID: "self", Name: "我", Online: true},
		Peers: []domain.Peer{
			{ID: "peer-a", Name: "Alice", Online: true},
			{ID: "peer-b", Name: "Bob", Online: true},
		},
		Conversations: []domain.Conversation{
			{ID: "conv-a", Kind: "direct", PeerID: "peer-a", Title: "Alice", UpdatedAt: now, Preview: "hello"},
		},
		Messages: []domain.Message{
			{ID: "message-a", ConversationID: "conv-a", SenderID: "peer-a", Kind: "text", Text: first, CreatedAt: now, Status: "delivered"},
			{ID: "message-b", ConversationID: "conv-a", SenderID: "self", Kind: "text", Text: second, CreatedAt: now.Add(time.Second), Status: "sent"},
		},
		Settings: settings,
		Revision: 1,
	}
	shell := New(newShellTestBackend(state))
	config := chatSurfaceConfig(shell)
	config.Width, config.Height = 1440, 960
	driver, err := app.NewDriver(config, nil)
	if err != nil {
		shell.Close()
		b.Fatal(err)
	}
	defer driver.Close()
	defer shell.Close()
	shell.invalidator.Invalidate()
	if err := driver.Pump(); err != nil {
		b.Fatal(err)
	}
	links := 0
	for _, hit := range driver.Snapshot().Hits {
		if hit.Role == gfx.RoleLink {
			links++
		}
	}
	if links < wantLinks || wantLinks == 0 && links != 0 {
		b.Fatalf("painted %d link parts, want at least %d", links, wantLinks)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		shell.invalidator.Invalidate()
		if err := driver.Pump(); err != nil {
			b.Fatal(err)
		}
	}
}
