package desktop

import (
	"errors"
	"github.com/vivaui/viva/gfx"
	"path/filepath"
	"strings"
	"time"

	"github.com/vivaui/viva/app"
	"github.com/vivaui/viva/components"
	"github.com/vivaui/viva/ui"

	"goim/internal/domain"
	"goim/internal/i18n"
)

func (u *UI) messageContextPointer(c *gfx.Canvas, id gfx.ID, m domain.Message) {
	if id.IsZero() || m.ID == "" || m.Kind == "system" {
		return
	}
	if event, ok := c.PointerOn(id); ok && event.Kind == gfx.PointerDown && event.Button == gfx.PointerButtonSecondary {
		u.openShellMenu(shellMenuMessage, m.ID, event.X, event.Y)
		u.shellMenu.messageText = id == u.messageTextIDs[m.ID]
		c.Consume()
		c.RequestFrame()
	}
}

func (u *UI) drawRecalledMessage(c domain.Conversation, m domain.Message) {
	id := u.messageIDs[m.ID]
	label := i18n.T("你撤回了一条消息")
	if m.SenderID != u.state.Self.ID {
		label = u.messageSenderName(c, m) + i18n.T(" 撤回了一条消息")
	}
	ui.Row().FillWidth().Justify(ui.Center).Children(func() {
		ui.Row().PadSides(6, 10, 6, 10).Radius(radiusControl).Background(u.palette.mutedAvatar).
			HitWith(id, label, gfx.HitOptions{Role: gfx.RoleGroup, SkipFocus: true}).Children(func() {
			ui.Text(label).FontSize(textSize(11)).Muted()
		})
	})
	u.messageContextPointer(ui.Canvas(), id, m)
}

func (u *UI) drawMessageContextMenu(c *gfx.Canvas, viewport ui.Rect) {
	var m domain.Message
	for _, candidate := range u.messages {
		if candidate.ID == u.shellMenu.target {
			m = candidate
			break
		}
	}
	if m.ID == "" || m.ConversationID != u.selected || u.isPanelSection() {
		u.closeShellMenu()
		return
	}
	conv := u.state.Conversation(m.ConversationID)
	peer := u.state.Peer(conv.PeerID)
	canRecall := !m.Recalled && m.SenderID == u.state.Self.ID && u.canRecallMessage(conv, peer, m)
	f := u.state.File(m.FileID)
	isAttachment := !m.Recalled && (m.Kind == "file" || m.Kind == "image")
	copyFile := isAttachment && !u.shellMenu.messageText
	copyText := m.Text
	if u.shellMenu.messageText && u.textSelection.id == u.messageTextIDs[m.ID] {
		if selection := u.textSelection.selected(); selection != "" {
			copyText = selection
		}
	}
	path := u.fileLocalPath[f.ID]
	available := path != "" && u.fileAvailable[f.ID]
	var offer domain.Transfer
	if isAttachment && !available {
		for _, t := range u.transfersFor[f.ID] {
			if (t.Direction == "receive" && t.Status == "offered" && !t.Revoked) || t.CanRelocateFailedReceive() {
				offer = t
				break
			}
		}
	}
	rows := 1 // Delete is also available for a recall placeholder.
	if !m.Recalled {
		rows++
	}
	var link string
	if !m.Recalled {
		link = u.shellMenu.link
	}
	if link != "" {
		rows++
	}
	if isAttachment {
		rows++
	}
	if canRecall {
		rows++
	}
	menu := u.beginShellMenu(c, viewport, rows, 0)
	if !m.Recalled {
		menu.AddItem(components.ContextMenuItem{ID: u.ids.messageMenuCopy, Label: i18n.T("复制"), Icon: Copy,
			Disabled: copyFile && !available || !copyFile && copyText == ""})
	}
	if link != "" {
		menu.AddItem(components.ContextMenuItem{ID: u.ids.messageMenuCopyLink, Label: i18n.T("复制链接"), Icon: Link})
	}
	if isAttachment {
		menu.AddItem(components.ContextMenuItem{ID: u.ids.messageMenuSave, Label: i18n.T("另存为…"), Icon: Download, Disabled: !available && offer.ID == ""})
	}
	if canRecall {
		menu.AddItem(components.ContextMenuItem{ID: u.ids.messageMenuRecall, Label: i18n.T("撤回"), Icon: RotateCcw})
	}
	menu.AddItem(components.ContextMenuItem{ID: u.ids.messageMenuDelete, Label: i18n.T("删除"), Icon: Trash2, Variant: components.ContextMenuItemDestructive})
	menu.End()
	switch {
	case c.Clicked(u.ids.messageMenuCopy):
		u.closeShellMenu()
		var err error
		if copyFile && available {
			err = app.SetClipboardFiles([]string{path})
		} else if !copyFile && !m.Recalled {
			err = app.SetClipboardText(copyText)
		}
		if err != nil {
			u.submit(domain.Command{Kind: domain.ReportError, Text: i18n.T("复制失败：") + err.Error()})
		}
	case c.Clicked(u.ids.messageMenuCopyLink):
		u.closeShellMenu()
		if err := app.SetClipboardText(link); err != nil {
			u.submit(domain.Command{Kind: domain.ReportError, Text: i18n.T("复制失败：") + err.Error()})
		}
	case c.Clicked(u.ids.messageMenuSave):
		u.closeShellMenu()
		if available {
			u.saveMessageAttachment(c, f, path)
		} else if offer.ID != "" {
			u.chooseTransferDestination(c, offer)
		}
	case c.Clicked(u.ids.messageMenuRecall):
		u.closeShellMenu()
		if canRecall {
			u.submit(domain.Command{Kind: domain.RecallMessage, ConversationID: m.ConversationID, MessageID: m.ID})
		}
	case c.Clicked(u.ids.messageMenuDelete):
		u.closeShellMenu()
		u.confirm = confirmation{open: true, title: i18n.T("删除这条消息？"), body: i18n.T("只会从本机的聊天记录删除。"), action: func() {
			u.submit(domain.Command{Kind: domain.DeleteMessage, ConversationID: m.ConversationID, MessageID: m.ID})
		}}
	case c.Clicked(u.ids.shellMenuDismiss):
		u.closeShellMenu()
	}
}

func (u *UI) canRecallMessage(conv domain.Conversation, peer domain.Peer, m domain.Message) bool {
	if group := u.state.Group(conv.GroupID); group.Transport == domain.TransportNeiwangtong {
		if group.Left || group.Dissolved || !m.CanRecallNeiwangtongText(time.Now()) {
			return false
		}
		for _, id := range group.Members {
			if id != u.state.Self.ID {
				p := u.state.Peer(id)
				if !p.Online || !p.SupportsNeiwangtongRecall() {
					return false
				}
			}
		}
		return true
	}
	switch peer.Transport {
	case domain.TransportIPMSG:
		return false
	case domain.TransportNeiwangtong:
		return peer.Online && peer.SupportsNeiwangtongRecall() && m.CanRecallNeiwangtongText(time.Now())
	default:
		return true
	}
}

func (u *UI) saveMessageAttachment(canvas *gfx.Canvas, file domain.File, source string) {
	if u.filePickerOpen {
		return
	}
	u.filePickerOpen = true
	canvas.AfterPaint(func() {
		defer func() { u.filePickerOpen = false; canvas.RequestFrame() }()
		name := filepath.Base(file.Name)
		if name == "" || name == "." {
			name = filepath.Base(source)
		}
		path, err := app.SaveFile(app.SaveFileOptions{Title: i18n.T("另存为…"), SuggestedName: name,
			DefaultExtension: strings.TrimPrefix(filepath.Ext(name), ".")})
		if errors.Is(err, app.ErrCanceled) || (err == nil && path == "") {
			return
		}
		if err != nil {
			u.submit(domain.Command{Kind: domain.ReportError, Text: i18n.T("无法保存文件：") + filePickerProblem(err)})
			return
		}
		go func() {
			if err := copyViewerImage(source, path); err != nil {
				u.submit(domain.Command{Kind: domain.ReportError, Text: i18n.T("无法保存文件：") + err.Error()})
			}
		}()
	})
}
