package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"goim/internal/domain"
	ipmsgproto "goim/internal/ipmsg"
)

func (n *Node) sendLegacyDirectory(conversationID, path, target string, draft chatDraftStep) error {
	snap, err := ipmsgproto.InspectDirectory(path)
	if err != nil {
		return err
	}
	if !validFileName(snap.Name) {
		return errors.New("文件夹名称不适合跨平台传输")
	}
	now := time.Now()
	f := domain.File{
		ID: newID(), Name: snap.Name, Size: snap.Size, Hash: snap.Stamp,
		Folder: true, SourcePath: snap.Path, ConversationID: conversationID, CreatedAt: now,
	}
	var denied error
	err = n.durable(func(p *persisted) []pending {
		if n.automationOwnsLocked(conversationID) {
			denied = errors.New("AI 托管中，请先恢复手动回复")
			return nil
		}
		s := &p.State
		c := s.Conversation(conversationID)
		if denied = draft.check(s, c); denied != nil {
			return nil
		}
		if c.Kind != "direct" || s.Peer(c.PeerID).Transport != legacyIPMSG {
			denied = errors.New("当前会话不支持飞鸽／飞秋文件夹直传")
			return nil
		}
		targets, err := attachmentRecipients(*s, c, target)
		if err != nil {
			denied = err
			return nil
		}
		f.SenderID = s.Self.ID
		s.Files = append(s.Files, f)
		addMessageState(s, domain.Message{
			ID: f.ID, FileID: f.ID, Kind: "file", Text: attachmentPreview(f),
			ConversationID: conversationID, SenderID: f.SenderID, CreatedAt: now, Status: "sent",
		})
		draft.advance(s, conversationID)
		p.MessageTargets[f.ID] = targets
		var offers []pending
		for _, peer := range targets {
			offers = append(offers, appendFileOffer(s, peer, conversationID, f, "", false))
		}
		return offers
	})
	return errors.Join(err, denied)
}

func verifiedLegacyDirOffer(ctx context.Context, t domain.Transfer, f domain.File) (ipmsgproto.FileOffer, error) {
	if err := ctx.Err(); err != nil {
		return ipmsgproto.FileOffer{}, err
	}
	number, id, err := legacyOfferIDs(t)
	if err != nil {
		return ipmsgproto.FileOffer{}, err
	}
	snap, err := ipmsgproto.InspectDirectory(f.SourcePath)
	if err != nil || snap.Stamp != f.Hash || snap.Size != f.Size || snap.Name != f.Name {
		return ipmsgproto.FileOffer{}, errLegacySourceChanged
	}
	info, err := os.Stat(f.SourcePath)
	if err != nil || !info.IsDir() {
		return ipmsgproto.FileOffer{}, errLegacySourceChanged
	}
	return ipmsgproto.FileOffer{
		Packet: number, ID: id, TransferID: t.ID,
		Name: f.Name, Path: f.SourcePath, Size: f.Size, Source: info, Digest: f.Hash,
	}, nil
}

func (n *Node) sendLegacyDirOffer(service *ipmsgproto.Service, wire string, t domain.Transfer, f domain.File) error {
	offer, err := verifiedLegacyDirOffer(n.ctx, t, f)
	if err != nil {
		return err
	}
	return service.SendDirOffer(n.ctx, wire, offer, "")
}

func (n *Node) sendLegacyInlineImage(service *ipmsgproto.Service, wire string, t domain.Transfer, f domain.File) error {
	number, _, err := legacyOfferIDs(t)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(f.SourcePath)
	if err != nil {
		return errLegacySourceChanged
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != f.Hash {
		return errLegacySourceChanged
	}
	if err := service.SendInlineImage(n.ctx, wire, number, "", data); err != nil {
		return err
	}
	n.setTransfer(t.ID, "completed", f.Size, 0, "")
	return nil
}

func (n *Node) downloadLegacyDirectory(ctx context.Context, service *ipmsgproto.Service, wireID string,
	transfer domain.Transfer, file domain.File, packet uint64, remoteFile uint32, destination string) error {
	s := n.snapshot(false)
	if destination == "" {
		destination = transfer.Path
	}
	if destination == "" {
		path, err := receiveDestination(s.Settings.DownloadDir, file.Name, s.Settings.DuplicatePolicy)
		if err != nil {
			return err
		}
		destination = path
	}
	destination, err := filepath.Abs(destination)
	if err != nil {
		return err
	}
	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, directoryStagePrefix+transfer.ID+"-")
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(stage)
		}
	}()
	if err := n.durable(func(p *persisted) []pending {
		if i := transferIndex(&p.State, transfer.ID); i >= 0 && ctx.Err() == nil && canPublishReceive(p, p.State.Transfers[i]) {
			p.rememberReceiveScratch(transfer.ID, receiveScratch{Stage: stage, Destination: destination, Directory: true})
		}
		return nil
	}); err != nil {
		return err
	}
	if err := n.beginReceive(ctx, transfer.ID, destination, 0); err != nil {
		return err
	}
	started := time.Now()
	gotBytes, _, err := service.DownloadDirectory(ctx, wireID, packet, remoteFile, stage, func(done int64) {
		speed := float64(done) / max(time.Since(started).Seconds(), 0.001)
		n.setTransfer(transfer.ID, "transferring", done, speed, "")
	})
	if err != nil {
		return err
	}
	n.setTransfer(transfer.ID, "verifying", gotBytes, 0, "")
	digest, totalSize, err := receiveDirectoryDigest(ctx, stage)
	if err != nil {
		return err
	}
	keep = true
	return n.publishReceive(ctx, transfer.ID, receivePublication{
		Stage: stage, Destination: destination, Digest: digest, Size: totalSize, Directory: true,
	})
}

func (n *Node) receiveLegacyInlineImage(img ipmsgproto.InlineImage) {
	trace := strings.TrimSpace(os.Getenv("GOIM_IPMSG_TRACE")) == "1"
	if len(img.Data) == 0 || len(img.Data) > maxInlineImageBytes || imageSuffix(img.MIME) == "" {
		if trace {
			log.Printf("ipmsg: receiveLegacyInlineImage dropped size/mime len=%d mime=%q", len(img.Data), img.MIME)
		}
		return
	}
	if detected := inspectInlineImage(bytes.NewReader(img.Data)); detected == "" || detected != img.MIME {
		if trace {
			log.Printf("ipmsg: receiveLegacyInlineImage dropped inspect detected=%q want=%q", detected, img.MIME)
		}
		return
	}
	sum := sha256.Sum256(img.Data)
	digest := hex.EncodeToString(sum[:])
	fileID := legacyStableID("feiq-image", img.PeerID, img.ImageID, digest)
	suffix := imageSuffix(img.MIME)
	dest := filepath.Join(n.dir, "chat-images", fileID+suffix)
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return
	}
	var created bool
	if _, statErr := os.Stat(dest); errors.Is(statErr, os.ErrNotExist) {
		if err := os.WriteFile(dest, img.Data, 0600); err != nil {
			return
		}
		created = true
	}
	now := time.Now()
	stored := false
	_ = n.durableFromReader(func(p *persisted) []pending {
		s := &p.State
		peer := n.compatibilitySenderLocked(legacyIPMSG, img.PeerID)
		if peer.ID == "" {
			return nil
		}
		if fileIndex(s, fileID) >= 0 {
			return nil
		}
		var convID string
		if img.QunID != "" {
			convID = ensureFeiQGroupLocked(s, img.QunID, peer.ID)
		} else {
			convID = ensureDirect(s, peer)
		}
		name := "feiq-" + img.ImageID + suffix
		file := domain.File{
			ID: fileID, Name: name, Size: int64(len(img.Data)), Hash: digest,
			MIME: img.MIME, InlineImage: true, SenderID: peer.ID,
			ConversationID: convID, CreatedAt: now,
		}
		s.Files = append(s.Files, file)
		s.Transfers = append(s.Transfers, domain.Transfer{
			ID: fileID, FileID: fileID, ConversationID: convID,
			PeerID: peer.ID, Direction: "receive", Status: "completed",
			Name: name, Size: file.Size, Done: file.Size, Path: dest,
			UpdatedAt: now, LegacyTransport: legacyIPMSG, RemotePeerID: img.PeerID,
			RemoteImageMD5: img.ImageID,
		})
		addMessageState(s, domain.Message{
			ID: fileID, ConversationID: convID, SenderID: peer.ID,
			Kind: "image", FileID: fileID, Text: attachmentPreview(file),
			CreatedAt: now, Status: "delivered",
		})
		stored = true
		return nil
	})
	if created && !stored {
		_ = os.Remove(dest)
	}
}

func (n *Node) receiveLegacyFileReleased(wireID string, packet uint64) {
	packetHex := fmt.Sprintf("%x", packet)
	_ = n.durableFromReader(func(p *persisted) []pending {
		s := &p.State
		for i := range s.Transfers {
			t := &s.Transfers[i]
			if t.LegacyTransport != legacyIPMSG || t.Direction != "send" || t.RemotePacket != packetHex {
				continue
			}
			if t.RemotePeerID != wireID && wireCompatibilityID(p, t.PeerID, legacyIPMSG) != wireID {
				continue
			}
			if terminalTransfer(t.Status) {
				continue
			}
			t.Status, t.Error, t.Speed, t.Revoked = "rejected", "对方拒收了文件", 0, true
			t.UpdatedAt = time.Now()
			for key, out := range p.Outbox {
				if out.Envelope.Type == "file_offer" && out.Envelope.TransferID == t.ID {
					delete(p.Outbox, key)
				}
			}
		}
		return nil
	})
}

func ensureFeiQGroupLocked(s *domain.State, qunID, senderID string) string {
	groupID := "feiq-" + strings.ToLower(strings.TrimSpace(qunID))
	convID := "group:" + groupID
	now := time.Now()
	gi := groupIndex(s, groupID)
	if gi < 0 {
		members := []string{s.Self.ID}
		if senderID != "" && senderID != s.Self.ID {
			members = append(members, senderID)
		}
		s.Groups = append(s.Groups, domain.Group{
			ID:        groupID,
			Name:      "飞秋群 " + strings.ToUpper(qunID),
			OwnerID:   senderID,
			Members:   members,
			Transport: legacyIPMSG,
		})
	} else if senderID != "" && !contains(s.Groups[gi].Members, senderID) {
		s.Groups[gi].Members = append(s.Groups[gi].Members, senderID)
	}
	if ci := convIndex(s, convID); ci < 0 {
		s.Conversations = append(s.Conversations, domain.Conversation{
			ID:        convID,
			Title:     "飞秋群 " + strings.ToUpper(qunID),
			Kind:      "group",
			GroupID:   groupID,
			UpdatedAt: now,
		})
	} else {
		s.Conversations[ci].Hidden = false
	}
	return convID
}

func (n *Node) receiveLegacyQunMessage(msg ipmsgproto.QunMessage) {
	if msg.QunID == "" || msg.Text == "" || len(msg.Text) > 256<<10 || !utf8.ValidString(msg.Text) {
		return
	}
	now := time.Now()
	_ = n.durableFromReader(func(p *persisted) []pending {
		s := &p.State
		peer := n.compatibilitySenderLocked(legacyIPMSG, msg.SenderPeerID)
		if peer.ID == "" {
			return nil
		}
		convID := ensureFeiQGroupLocked(s, msg.QunID, peer.ID)
		messageID := legacyStableID("feiq-qun", msg.QunID, msg.SenderPeerID, fmt.Sprint(msg.Packet), msg.Text)
		if messageIndex(s, convID, messageID) >= 0 {
			return nil
		}
		addMessageState(s, domain.Message{
			ID: messageID, ConversationID: convID, SenderID: peer.ID,
			Kind: "text", Text: msg.Text, CreatedAt: now, Status: "delivered",
			Nickname: msg.SenderName,
		})
		return nil
	})
}
