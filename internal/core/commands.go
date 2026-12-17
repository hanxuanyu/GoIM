package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"goim/internal/domain"
)

func (n *Node) execute(c domain.Command) error {
	n.mu.Lock()
	locked := n.data.State.Locked
	managed := n.automationOwnsLocked(c.ConversationID)
	n.mu.Unlock()
	if locked && c.Kind != domain.UnlockApp && c.Kind != domain.UnlockAppSystem && c.Kind != domain.ReportError {
		if c.Kind == domain.SendAutomaticReply || c.Kind == domain.SendChatDraft || c.Kind == domain.SendText && c.OnResult != nil {
			return errors.New("应用已锁定，请解锁后发送消息。")
		}
		return nil
	}
	if managed && (c.Kind == domain.SendText || c.Kind == domain.SendChatDraft || c.Kind == domain.SendFiles) {
		return errors.New("AI 托管中，请先恢复手动回复")
	}
	switch c.Kind {
	case domain.LocalSendConfigure, domain.LocalSendRefresh, domain.LocalSendAddDevice, domain.LocalSendSend, domain.LocalSendAnswer:
		return n.executeLocalSend(c)
	case domain.RefreshContacts:
		n.mu.Lock()
		if !n.contactRefresh.Pending {
			n.contactRefresh.Pending = true
			n.contactRefresh.Sequence++
			select {
			case n.manualDiscovery <- struct{}{}:
			default:
			}
		}
		n.mu.Unlock()
		n.signal()
		return nil
	case domain.Connect:
		return n.connectManual(c)
	case domain.ResetUserData:
		if err := requestDataReset(n.dir); err != nil {
			return err
		}
		n.mu.Lock()
		n.dataResetPending = true
		n.data.State.Revision++
		n.mu.Unlock()
		n.signal()
		return nil
	case domain.SetCompatibility:
		return n.setCompatibility(c.Transport, c.Compatibility)
	case domain.RefreshPeerAvatar:
		return n.refreshNeiwangtongAvatar(c.PeerID)
	case domain.StartChat:
		s := n.snapshot(false)
		if c.ConversationID != "" {
			conversation := s.Conversation(c.ConversationID)
			g := s.Group(conversation.GroupID)
			if conversation.Kind != "group" || g.ID == "" || g.Left || g.Dissolved {
				return errors.New("群聊已不可用")
			}
			return n.change(func(s *domain.State) {
				if i := convIndex(s, c.ConversationID); i >= 0 {
					s.Conversations[i].Hidden = false
				}
			})
		}
		p := s.Peer(c.PeerID)
		if p.ID == s.Self.ID || peerIndex(&s, p.ID) < 0 {
			return errors.New("联系人不存在")
		}
		return n.change(func(s *domain.State) {
			id := ensureDirect(s, p)
			if i := convIndex(s, id); i >= 0 {
				s.Conversations[i].Hidden = false
				s.Conversations[i].Opened = true
			}
		})
	case domain.RecallMessage:
		return n.recallMessage(c.ConversationID, c.MessageID)
	case domain.SendNudge:
		return n.sendNudge(c.ConversationID, c.PeerID)
	case domain.DeleteMessage:
		return n.deleteMessage(c.ConversationID, c.MessageID)
	case domain.RememberEmoji:
		return n.rememberEmoji(c.Text)
	case domain.SendAutomaticReply:
		return n.sendAutomaticReply(c)
	case domain.SendText:
		return n.sendText(c.ConversationID, c.Text)
	case domain.SendChatDraft:
		return n.sendChatDraft(c.ConversationID, c.DraftParts)
	case domain.SendFiles:
		n.async(func() {
			for _, path := range c.Paths {
				if err := n.sendFile(c.ConversationID, path, false, ""); err != nil {
					n.report(err)
				}
			}
		})
	case domain.CreateGroup:
		return n.createGroup(c.Name, c.IDs)
	case domain.InviteMembers:
		return n.inviteMembers(c.GroupID, c.IDs)
	case domain.AcceptInvite:
		return n.answerInvite(c.InvitationID, true)
	case domain.RejectInvite:
		return n.answerInvite(c.InvitationID, false)
	case domain.RenameGroup, domain.SetGroupAvatar, domain.RemoveMember, domain.LeaveGroup, domain.TransferOwner, domain.DissolveGroup, domain.WithdrawInvite:
		return n.manageGroup(c)
	case domain.SetGroupNickname:
		return n.setGroupNickname(c.GroupID, c.Value)
	case domain.AcceptTransfer:
		if strings.HasPrefix(c.TransferID, "ls-") {
			return n.executeLocalSend(c)
		}
		if n.isWebUpload(c.TransferID) {
			return n.approveWebUpload(c.TransferID)
		}
		path := ""
		if len(c.Paths) > 0 {
			path = c.Paths[0]
		}
		n.startReceive(c.TransferID, path)
	case domain.StopFileDownload:
		return n.stopFileDownload(c.FileID)
	case domain.RetryTransfer:
		if strings.HasPrefix(c.TransferID, "ls-") {
			return n.executeLocalSend(c)
		}
		s := n.snapshot(false)
		i := transferIndex(&s, c.TransferID)
		if i < 0 {
			return errors.New("找不到传输任务")
		}
		t := s.Transfers[i]
		if t.WebSender != "" {
			return errors.New("请从网页重新上传")
		}
		if t.PrintJobID != "" {
			return errors.New("打印任务已结束；请从打印共享重新发起")
		}
		return n.retryTransfer(t)
	case domain.RejectTransfer, domain.CancelTransfer:
		if strings.HasPrefix(c.TransferID, "ls-") {
			return n.executeLocalSend(c)
		}
		s := n.snapshot(false)
		if index := printJobForTransferIndex(&s, c.TransferID); index >= 0 {
			job := s.PrintJobs[index]
			if job.PrinterOwnerID == s.Self.ID || s.Peer(job.PrinterOwnerID).PrintCancelSupported {
				return n.cancelPrintJob(job.ID)
			}
			// Older owners only understand cancellation of the file transfer.
			if job.Status != domain.PrintStatusSending {
				return errors.New("对方版本不支持远程取消打印")
			}
		}
		status := "cancelled"
		if c.Kind == domain.RejectTransfer {
			status = "rejected"
		}
		var t domain.Transfer
		err := n.durable(func(p *persisted) []pending {
			i := transferIndex(&p.State, c.TransferID)
			if i < 0 {
				// A sender may have just replaced the visible request with its offer.
				for j, row := range p.State.Transfers {
					if c.TransferID != "" && row.Direction == "receive" && row.FromShare && row.ShareRequestID == c.TransferID {
						i = j
						break
					}
				}
			}
			if i < 0 {
				return nil
			}
			v := &p.State.Transfers[i]
			t = *v
			if v.RedownloadPending {
				v.RedownloadPending = false
				for id, delivery := range p.Outbox {
					if delivery.PeerID == v.PeerID && delivery.Envelope.Type == "file_retry" && delivery.Envelope.TransferID == v.ID {
						delete(p.Outbox, id)
					}
				}
				return nil
			}
			if terminalTransfer(v.Status) || receiveAlreadyPublished(p, v.ID) {
				return nil
			}
			wasPreparing := v.Status == "preparing"
			v.Status = status
			if wasPreparing {
				v.Done = 0
			}
			if v.PrintJobID != "" {
				if j := printJobIndex(&p.State, v.PrintJobID); j >= 0 && !p.State.PrintJobs[j].Terminal() {
					job := &p.State.PrintJobs[j]
					job.Status, job.Error, job.UpdatedAt = domain.PrintStatusFailed, "文件传输已取消，旧版对端无法确认打印结果", time.Now()
				}
			}
			p.queuePartialCleanup(*v)
			v.Speed = 0
			v.UpdatedAt = time.Now()
			if v.Direction == "send" {
				v.Revoked = true
			}
			if stop := n.transfers[v.ID]; stop != nil {
				stop()
			}
			if wasPreparing {
				refreshPreparingMessageStatus(&p.State, v.ConversationID, v.FileID)
				return nil
			}
			if t.ShareRequest {
				for id, d := range p.Outbox {
					if d.PeerID == t.PeerID && d.Envelope.Type == "get_shared" && d.Envelope.TransferID == t.ID {
						delete(p.Outbox, id)
					}
				}
			}
			if t.WebSender != "" || t.ShareProject != "" || t.ShareRequest {
				return nil
			}
			p.TransferTombstones[t.PeerID+":"+t.ID] = status
			for id, d := range p.Outbox {
				if d.PeerID == t.PeerID && (d.Envelope.Type == "file_offer" || d.Envelope.Type == "file_retry") && d.Envelope.TransferID == t.ID {
					delete(p.Outbox, id)
				}
			}
			return []pending{{PeerID: t.PeerID, Envelope: envelope{Type: "file_status", TransferID: t.ID, Status: status}}}
		})
		if err == nil && t.ID == "" {
			return errors.New("找不到传输任务")
		}
		return err
	case domain.SetSetting:
		return n.setting(c)
	case domain.SetProfile:
		return n.updateProfile(c.Name, c.Value, c.AvatarBGRA, c.AvatarSize, c.Signature, c.Presence, c.ProfileDetails, c.RemoveAvatar)
	case domain.SetLockPassword, domain.SetSystemUnlock, domain.LockApp, domain.UnlockApp, domain.UnlockAppSystem:
		err := n.updateLock(c)
		if err == nil && c.Kind == domain.LockApp {
			n.lockLocalSend()
		}
		if c.Request == 0 {
			return err
		}
		result := domain.LockResult{Request: c.Request}
		if err != nil {
			result.Error = err.Error()
		}
		n.mu.Lock()
		n.lockResult = result
		n.mu.Unlock()
		n.signal()
		return nil
	case domain.ReplaceShareSource:
		if len(c.Paths) != 1 || c.Paths[0] == "" {
			return errors.New("请选择文件或文件夹")
		}
		n.async(func() { n.finishShareCommand("共享源已更新", n.replaceShareSource(c.FileID, c.Paths[0])) })
	case domain.SetSharePassword:
		n.finishShareCommand("分享设置已更新", n.updateSharePassword(c.FileID, c.Text))
	case domain.DeleteConversation:
		return n.deleteConversation(c.ConversationID)
	case domain.SetContactGroup, domain.CreateContactGroup, domain.RenameContactGroup, domain.DeleteContactGroup:
		return n.updateContactGroups(c)
	case domain.SetContactRemark:
		return n.setContactRemark(c.PeerID, c.Name)
	case domain.SetContactHidden, domain.DeleteContact:
		return n.setContactVisibility(c)
	case domain.TogglePin, domain.ToggleMute, domain.MarkRead, domain.SaveDraft:
		err := n.change(func(s *domain.State) {
			if i := convIndex(s, c.ConversationID); i >= 0 {
				v := &s.Conversations[i]
				switch c.Kind {
				case domain.TogglePin:
					v.Pinned = !v.Pinned
				case domain.ToggleMute:
					v.Muted = !v.Muted
				case domain.MarkRead:
					v.Unread = 0
				case domain.SaveDraft:
					v.Draft = c.Text
					v.DraftParts = append([]domain.ChatDraftPart(nil), c.DraftParts...)
				}
			}
		})
		if err == nil && c.Kind == domain.MarkRead {
			n.flushNativeReadReceipts(c.ConversationID)
		}
		return err
	case domain.ShareFiles:
		n.async(func() {
			var first error
			created := 0
			for _, path := range c.Paths {
				if err := n.shareFile(path, c.Text); err != nil {
					if first == nil {
						first = err
					}
				} else {
					created++
				}
			}
			if created > 0 {
				n.broadcastCatalog()
			}
			if first != nil {
				title := "分享失败"
				if created > 0 {
					title = "部分文件未能分享"
				}
				n.emitShareFeedback(title, first.Error(), true)
			} else if created > 0 {
				n.emitShareFeedback("分享已创建", "", false)
			}
		})
	case domain.SetWebUploadApproval:
		return n.setWebApproval(c.Bool)
	case domain.SetDeviceShare:
		title := "设备主页已关闭"
		if c.Bool {
			title = "设备主页已启用"
		}
		n.finishShareCommand(title, n.setDeviceShare(c.Bool))
	case domain.RemoveShare:
		removed := false
		if err := n.durable(func(p *persisted) []pending {
			s := &p.State
			if i := fileIndex(s, c.FileID); i < 0 || !s.Files[i].Shared || s.Files[i].SenderID != s.Self.ID {
				return nil
			} else {
				s.Files[i].Shared = false
				removed = true
			}
			delete(p.BrowserShares, c.FileID)
			return n.revokeShareGrants(p, c.FileID, "分享已撤回")
		}); err != nil {
			n.finishShareCommand("", err)
			return nil
		}
		if removed {
			n.deleteShareIndex(c.FileID)
			n.emitShareFeedback("已取消分享", "", false)
		}
		n.broadcastCatalog()
	case domain.RefreshShares:
		n.scheduleShareCheck()
		s := n.snapshot(false)
		for _, p := range s.Peers {
			if p.Online {
				_ = n.send(p.ID, envelope{Type: "catalog_request"})
			}
		}
	case domain.RefreshPrinters:
		s := n.snapshot(false)
		if !s.Settings.PrintSharingEnabled {
			return nil
		}
		n.refreshPrinters()
		for _, p := range s.Peers {
			if p.Online && p.PrintSupported {
				_ = n.send(p.ID, envelope{Type: "catalog_request"})
			}
		}
	case domain.SharePrinter:
		return n.sharePrinter(c)
	case domain.UnsharePrinter:
		return n.unsharePrinter(c)
	case domain.AuthenticatePrinter:
		n.authenticatePrinter(c)
	case domain.SetPrinterPinned:
		return n.setPrinterPinned(c)
	case domain.CancelPrintJob:
		return n.cancelPrintJob(c.PrintJobID)
	case domain.PrintFile:
		return n.printFile(c)
	case domain.GetShared:
		if len(c.ShareDownloads) > 0 {
			return n.queueShareDownloads(c.ShareDownloads)
		}
		s := n.snapshot(false)
		f := s.File(c.FileID)
		if f.ID == "" || !f.Shared {
			n.finishShareCommand("", errors.New("分享已失效"))
			return nil
		}
		if f.SenderID == s.Self.ID {
			n.finishShareCommand("", errors.New("这是你自己的文件"))
			return nil
		}
		n.reliable(f.SenderID, envelope{Type: "get_shared", File: domain.File{ID: f.ID}})
		n.emitShareFeedback("已请求获取文件", f.Name, false)
	case domain.ClearError:
		n.change(func(s *domain.State) { s.Error = ""; s.Notice = "" })
	case domain.ReportError:
		n.change(func(s *domain.State) { s.Error = c.Text })
	case domain.StartVoiceCall:
		return n.startVoiceCall(c.PeerID)
	case domain.StartVideoCall:
		return n.startVideoCall(c.PeerID)
	case domain.StartRemoteDesktop:
		return n.startRemoteDesktop(c.PeerID)
	case domain.RequestRemoteAssistance:
		return n.requestRemoteAssistance(c.PeerID)
	case domain.AcceptRemoteDesktop:
		return n.acceptRemoteDesktop(c.RemoteDesktopID, c.AllowRemoteControl, c.ShareRemoteAudio)
	case domain.RejectRemoteDesktop:
		return n.stopRemoteDesktop(c.RemoteDesktopID, "declined")
	case domain.EndRemoteDesktop:
		return n.stopRemoteDesktop(c.RemoteDesktopID, "ended")
	case domain.AcceptVoiceCall:
		return n.acceptVoiceCall(c.CallID)
	case domain.RejectVoiceCall:
		return n.rejectVoiceCall(c.CallID)
	case domain.EndVoiceCall:
		return n.endVoiceCall(c.CallID)
	case domain.SetVoiceMuted:
		return n.setVoiceMuted(c.CallID, c.Bool)
	case domain.SetVoiceSpeakerMuted:
		return n.setVoiceSpeakerMuted(c.CallID, c.Bool)
	case domain.SetVideoCameraOff:
		return n.setVideoCameraOff(c.CallID, c.Bool)
	case domain.SetCallCamera:
		return n.setCallCamera(c.CallID, c.Text)
	case domain.SetCallMicrophone, domain.SetCallSpeaker, domain.SetCallMicrophoneVolume, domain.SetCallSpeakerVolume:
		return n.setCallAudio(c)
	default:
		return fmt.Errorf("未知操作 %s", c.Kind)
	}
	return nil
}

func (n *Node) updateContactGroups(c domain.Command) error {
	name, old := strings.TrimSpace(c.Name), strings.TrimSpace(c.Text)
	if c.Kind == domain.DeleteContactGroup {
		old = name
		name = ""
	}
	if name == "未分组" && c.Kind == domain.SetContactGroup {
		name = ""
	}
	if utf8.RuneCountInString(name) > 30 || name == "未分组" || strings.ContainsAny(name, "\r\n\x00") ||
		name == "" && (c.Kind == domain.CreateContactGroup || c.Kind == domain.RenameContactGroup) {
		return errors.New("请输入 1 至 30 个字符的分组名称")
	}
	if (c.Kind == domain.RenameContactGroup || c.Kind == domain.DeleteContactGroup) && (old == "" || old == "未分组") {
		return errors.New("不能更改默认分组")
	}
	var validation error
	err := n.durable(func(data *persisted) []pending {
		s := &data.State
		known := func(group string) bool {
			if contains(s.ContactGroups, group) {
				return true
			}
			for _, p := range s.Peers {
				if p.ContactGroup == group {
					return true
				}
			}
			return false
		}
		if name != "" && !known(name) && len(s.ContactGroups) >= 64 && c.Kind != domain.RenameContactGroup {
			validation = errors.New("联系人分组已达 64 个")
			return nil
		}
		add := func(group string) {
			if group != "" && !contains(s.ContactGroups, group) {
				s.ContactGroups = append(s.ContactGroups, group)
			}
		}
		switch c.Kind {
		case domain.SetContactGroup:
			if i := peerIndex(s, c.PeerID); i >= 0 {
				add(name)
				s.Peers[i].ContactGroup = name
				markManualContactGroup(data, c.PeerID)
			}
		case domain.CreateContactGroup:
			if known(name) {
				validation = errors.New("分组已存在")
				return nil
			}
			add(name)
		case domain.RenameContactGroup, domain.DeleteContactGroup:
			if !known(old) || old == name {
				return nil
			}
			if name != "" && known(name) {
				validation = errors.New("分组已存在")
				return nil
			}
			for i, v := range s.ContactGroups {
				if v == old {
					s.ContactGroups = append(s.ContactGroups[:i], s.ContactGroups[i+1:]...)
					break
				}
			}
			for i := range s.Peers {
				if s.Peers[i].ContactGroup == old {
					s.Peers[i].ContactGroup = name
					markManualContactGroup(data, s.Peers[i].ID)
				}
			}
			add(name)
		}
		s.Error, s.Notice = "", "联系人分组已更新"
		return nil
	})
	if err != nil {
		return err
	}
	return validation
}
func (n *Node) sendText(convID, text string) error {
	return n.sendTextWithDraft(convID, text, nil)
}

func (n *Node) sendTextWithDraft(convID, text string, draft chatDraftStep) error {
	return n.commitText(convID, text, draft, nil)
}

func (n *Node) commitText(convID, text string, draft chatDraftStep, automatic *domain.AutomaticReply) error {
	text = strings.TrimSpace(text)
	if text == "" && draft == nil {
		return nil
	}
	if len(text) > 256<<10 {
		return errors.New("消息过长")
	}
	var denied error
	err := n.durable(func(p *persisted) []pending {
		s := &p.State
		if automatic == nil && n.automationOwnsLocked(convID) {
			denied = errors.New("AI 托管中，请先恢复手动回复")
			return nil
		}
		if automatic != nil {
			if automatic.Context != nil && automatic.Context.Err() != nil {
				denied = automatic.Context.Err()
				return nil
			}
			if p.AutomationReplies[automatic.RequestID] != "" {
				return nil
			}
			view := automationContext(p, convID, automatic.TriggerID, 1)
			if !view.Valid || view.Locked || view.ResetPending || n.dataResetPending {
				denied = errors.New("自动回复已取消，会话或消息已变化")
				return nil
			}
		}
		conv := s.Conversation(convID)
		if denied = draft.check(s, conv); denied != nil {
			return nil
		}
		if text == "" {
			draft.advance(s, convID)
			return nil
		}
		targets, err := recipients(*s, conv)
		if err != nil {
			denied = err
			return nil
		}
		if conv.Kind == "group" {
			native := p.NativeGroups[conv.GroupID].WireID != ""
			feiqGroup := s.Group(conv.GroupID).Transport == legacyIPMSG && strings.HasPrefix(conv.GroupID, "feiq-")
			for _, id := range targets {
				transport := s.Peer(id).Transport
				if (transport == legacyIPMSG && !feiqGroup) || (transport == transportNWT && !native) {
					denied = errors.New("此群无法通过对端的兼容协议发送消息")
					return nil
				}
			}
		}
		m := domain.Message{ID: newID(), ConversationID: convID, SenderID: s.Self.ID, Kind: "text", Text: text, CreatedAt: time.Now(), Status: "pending"}
		for _, v := range s.GroupNicknames {
			if v.GroupID == conv.GroupID && v.PeerID == s.Self.ID {
				m.Nickname = v.Name
			}
		}
		savedDraft := s.Conversations[convIndex(s, convID)].Draft
		addMessageState(s, m)
		if automatic != nil {
			s.Conversations[convIndex(s, convID)].Draft = savedDraft
			if p.AutomationReplies == nil {
				p.AutomationReplies = make(map[string]string)
			}
			p.AutomationReplies[automatic.RequestID] = m.ID
		}
		draft.advance(s, convID)
		p.MessageTargets[m.ID] = targets
		var deliveries []pending
		for _, id := range targets {
			peer := p.State.Peer(id)
			queued := conv.Kind == "direct" && peer.Transport == transportNWT && !peer.Online
			deliveries = append(deliveries, pending{PeerID: id, QueuedOffline: queued, Envelope: envelope{Type: "message", Message: m}})
		}
		return deliveries
	})
	return errors.Join(err, denied)
}
func recipients(s domain.State, c domain.Conversation) ([]string, error) {
	if c.ID == "" {
		return nil, errors.New("请选择会话")
	}
	if c.Kind == "group" {
		g := s.Group(c.GroupID)
		if g.Dissolved || g.Left || !contains(g.Members, s.Self.ID) {
			return nil, errors.New("你已不在此群聊中")
		}
		peers := without(g.Members, s.Self.ID)
		if len(peers) == 0 {
			return nil, errors.New("等待成员确认邀请后再发送消息或文件")
		}
		return peers, nil
	}
	if reason := s.DirectReadOnlyReason(s.Peer(c.PeerID)); reason != "" {
		return nil, errors.New(reason)
	}
	return []string{c.PeerID}, nil
}

func attachmentRecipients(s domain.State, c domain.Conversation, target string) ([]string, error) {
	peers, err := recipients(s, c)
	if err != nil || target == "" {
		return peers, err
	}
	if !contains(peers, target) {
		return nil, errors.New("该联系人不在此会话中")
	}
	return []string{target}, nil
}
func (n *Node) setting(c domain.Command) error {
	s := n.snapshot(false)
	settings := s.Settings
	switch c.Setting {
	case "background":
		path, err := n.importBackground(c.Value)
		if err != nil {
			return err
		}
		settings.Background = path
	case "background_transparency":
		percent, err := strconv.Atoi(c.Value)
		if err != nil || percent < 0 || percent > 100 {
			return errors.New("背景透明度须在 0 到 100 之间")
		}
		settings.BackgroundTransparency = percent
	case "lock_on_startup":
		if c.Bool && !settings.HasLockPassword {
			return errors.New("请先设置锁定密码")
		}
		settings.LockOnStartup = c.Bool
	case "hide_notification_text":
		settings.HideNotificationText = c.Bool
	case "hide_offline_contacts":
		settings.HideOfflineContacts = c.Bool
	case "auto_department_group":
		settings.DisableAutoDepartmentGroup = !c.Bool
	case "disable_auto_discovery":
		settings.DisableAutoDiscovery = c.Bool
	case "dns_discovery":
		cfg, err := c.DNSDiscovery.Normalized()
		if err != nil {
			return err
		}
		settings.DNSDiscovery = cfg
	case "auto_receive_videos":
		settings.ManualVideoReceive = !c.Bool
	case "allow_file_redownload":
		settings.DisableFileRedownload = !c.Bool
	case "share_download_stats":
		settings.ShareDownloadStats = c.Bool
	case "print_sharing_enabled":
		settings.PrintSharingEnabled = c.Bool
	case "auto_accept_images":
		settings.AutoAcceptImages = c.Bool
	case "disable_auto_update_check":
		settings.DisableAutoUpdateCheck = c.Bool
	case "language":
		if c.Value != "zh-CN" && c.Value != "en" {
			return errors.New("仅支持简体中文和英语")
		}
		settings.Language = c.Value
	case "color_scheme":
		if !domain.ValidColorScheme(c.Value) {
			return errors.New("无效的主题配色")
		}
		settings.ColorScheme = c.Value
	case "theme":
		if c.Value != "light" && c.Value != "dark" {
			return errors.New("仅支持明亮和暗黑主题")
		}
		settings.Theme = c.Value
	case "last_section":
		switch c.Value {
		case "messages", "contacts", "transfers", "shares", "print", "localsend", "settings":
			settings.LastSection = c.Value
		default:
			return errors.New("无效的启动页面")
		}
	case "interface_font":
		family := strings.TrimSpace(c.Value)
		if len(family) > 96 || strings.IndexFunc(family, func(r rune) bool {
			return r < 0x20 || r == 0x7f
		}) >= 0 {
			return errors.New("无效的界面字体")
		}
		settings.InterfaceFont = family
	case "interface_font_size":
		size, err := strconv.Atoi(strings.TrimSpace(c.Value))
		if err != nil || size < domain.InterfaceFontSizeMinimum || size > domain.InterfaceFontSizeMaximum {
			return fmt.Errorf("界面字号须在 %d 到 %d 之间", domain.InterfaceFontSizeMinimum, domain.InterfaceFontSizeMaximum)
		}
		settings.InterfaceFontSize = size
	case "desktop_notifications":
		settings.DesktopNotifications = c.Bool
	case "sound":
		settings.Sound = c.Bool
	case "disable_taskbar_flash":
		settings.DisableTaskbarFlash = c.Bool
	case "voice_microphone", "voice_speaker":
		value := strings.TrimSpace(c.Value)
		if len(value) > 512 || strings.IndexFunc(value, func(r rune) bool {
			return r < 0x20 || r == 0x7f
		}) >= 0 {
			return errors.New("无效的音频设备")
		}
		if c.Setting == "voice_microphone" {
			settings.VoiceMicrophone = value
		} else {
			settings.VoiceSpeaker = value
		}
	case "voice_microphone_volume", "voice_speaker_volume":
		volume, err := strconv.Atoi(strings.TrimSpace(c.Value))
		if err != nil || volume < 0 || volume > domain.VoiceVolumeMaximum {
			return errors.New("语音音量须在 0 到 100 之间")
		}
		settings.EnsureVoiceDefaults()
		if c.Setting == "voice_microphone_volume" {
			settings.VoiceMicrophoneVolume = volume
		} else {
			settings.VoiceSpeakerVolume = volume
		}
	case "voice_echo_cancellation":
		settings.DisableVoiceEchoCancellation = !c.Bool
	case "voice_noise_suppression":
		settings.DisableVoiceNoiseSuppression = !c.Bool
	case "auto_accept":
		settings.AutoAccept = c.Bool
	case "show_title_github":
		settings.HideTitleGitHub = !c.Bool
	case "close_to_tray":
		settings.CloseToTray = c.Bool
	case "hardware_acceleration":
		settings.DisableHardwareAcceleration = !c.Bool
	case "keep_window_on_screenshot":
		settings.KeepWindowOnScreenshot = c.Bool
	case "download_dir", "localsend_download_dir":
		if c.Value == "" {
			return errors.New("请选择保存目录")
		}
		if err := os.MkdirAll(c.Value, 0700); err != nil {
			return err
		}
		f, err := os.CreateTemp(c.Value, ".goim-write-check-*")
		if err != nil {
			return errors.New("此目录不可写: " + err.Error())
		}
		path := f.Name()
		f.Close()
		_ = os.Remove(path)
		if c.Setting == "localsend_download_dir" {
			settings.LocalSendDownloadDir = c.Value
		} else {
			settings.DownloadDir = c.Value
		}
	case "duplicate_policy":
		if c.Value != "rename" && c.Value != "ask" {
			return errors.New("无效的同名文件策略")
		}
		settings.DuplicatePolicy = c.Value
	case "send_key":
		if c.Value != "Enter" && c.Value != "Ctrl+Enter" {
			return errors.New("无效的发送快捷键")
		}
		settings.SendKey = c.Value
	case "network":
		if c.Value != "auto" && c.Value != "" {
			if _, err := net.InterfaceByName(c.Value); err != nil {
				return errors.New("网络接口不存在")
			}
		}
		settings.PendingNetwork = ""
		for _, t := range s.Transfers {
			if t.Status == "preparing" || t.Status == "transferring" || t.Status == "verifying" {
				settings.PendingNetwork = c.Value
				break
			}
		}
		if settings.PendingNetwork == "" {
			settings.Network = c.Value
		}
	case "shortcuts":
		var keys []domain.Shortcut
		if err := json.Unmarshal([]byte(c.Value), &keys); err != nil {
			return err
		}
		seen := make(map[string]bool)
		for _, key := range keys {
			v := strings.ToLower(strings.TrimSpace(key.Keys))
			if v != "" {
				id := key.Scope + ":" + v
				if seen[id] {
					return errors.New("快捷键冲突，请选择其他组合")
				}
				seen[id] = true
			}
		}
		settings.Shortcuts = keys
	case "reset_shortcuts":
		settings.Shortcuts = domain.DefaultSettings(settings.DownloadDir).Shortcuts
		settings.SendKey = "Enter"
	default:
		return errors.New("未知设置项")
	}
	if err := n.durable(func(data *persisted) []pending {
		s := &data.State
		// A deferred compatibility rebind can commit while this command
		// imports an asset or validates another setting.
		settings.IPMSG = s.Settings.IPMSG
		settings.Neiwangtong = s.Settings.Neiwangtong
		settings.CompatibilityConfigured = s.Settings.CompatibilityConfigured
		settings.CompatibilityDefaultsVersion = s.Settings.CompatibilityDefaultsVersion
		s.Settings = settings
		if c.Setting == "auto_department_group" {
			reconcileAutoDepartmentGroups(data)
		}
		if c.Setting == "theme" || c.Setting == "color_scheme" || c.Setting == "last_section" {
			s.Notice = ""
		} else {
			s.Notice = "已保存"
		}
		s.Error = ""
		return nil
	}); err != nil {
		return err
	}
	if c.Setting == "dns_discovery" && settings.DNSDiscovery != s.Settings.DNSDiscovery ||
		settings.DNSDiscovery.Server != "" && (c.Setting == "disable_auto_discovery" || c.Setting == "network") {
		select {
		case n.discoveryWake <- struct{}{}:
		default:
		}
	}
	if c.Setting == "print_sharing_enabled" && settings.PrintSharingEnabled != s.Settings.PrintSharingEnabled {
		if !settings.PrintSharingEnabled {
			n.stopActiveOwnedPrintJobs()
		}
		n.broadcastPrinterCatalog()
		if settings.PrintSharingEnabled {
			for _, p := range n.snapshot(false).Peers {
				if p.Online && p.PrintSupported {
					_ = n.send(p.ID, envelope{Type: "catalog_request"})
				}
			}
		}
	}
	if c.Setting == "disable_auto_discovery" {
		n.mu.Lock()
		legacy := n.legacy
		native := n.neiwangtong
		n.mu.Unlock()
		if legacy != nil {
			legacy.SetBroadcastEnabled(n.discovery && !settings.DisableAutoDiscovery)
		}
		if native != nil {
			native.SetBroadcastEnabled(n.discovery && !settings.DisableAutoDiscovery)
		}
	}
	return nil
}
func (n *Node) broadcastProfile() {
	s := n.snapshot(false)
	e := n.profileEnvelope()
	for _, p := range s.Peers {
		if p.Online && p.Transport == domain.TransportGoIM {
			n.reliable(p.ID, e)
		}
	}
}
