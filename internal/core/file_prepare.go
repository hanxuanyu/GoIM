package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"goim/internal/domain"
)

const defaultAsyncFileHashThreshold int64 = 2 << 20

func (n *Node) asyncHashThreshold() int64 {
	if n.asyncFileHashThreshold > 0 {
		return n.asyncFileHashThreshold
	}
	return defaultAsyncFileHashThreshold
}

func fileHashWithProgress(ctx context.Context, path string, onProgress func(done int64, speed float64)) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 256<<10)
	var done int64
	start := time.Now()
	last := start
	for {
		if err := ctx.Err(); err != nil {
			return "", done, err
		}
		nr, err := f.Read(buf)
		if nr > 0 {
			_, _ = h.Write(buf[:nr])
			done += int64(nr)
			if onProgress != nil && time.Since(last) >= 200*time.Millisecond {
				elapsed := time.Since(start).Seconds()
				speed := 0.0
				if elapsed > 0 {
					speed = float64(done) / elapsed
				}
				onProgress(done, speed)
				last = time.Now()
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", done, err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), done, nil
}

func appendPreparingTransfer(s *domain.State, peer, convID string, f domain.File) string {
	tid := newID()
	t := domain.Transfer{
		ID:             tid,
		FileID:         f.ID,
		ConversationID: convID,
		PeerID:         peer,
		Direction:      "send",
		Status:         "preparing",
		Name:           f.Name,
		Size:           f.Size,
		Path:           f.SourcePath,
		UpdatedAt:      f.CreatedAt,
	}
	p := s.Peer(peer)
	if p.Transport == legacyIPMSG {
		t.LegacyTransport = legacyIPMSG
	} else if p.Transport == domain.TransportNeiwangtong {
		t.LegacyTransport = domain.TransportNeiwangtong
	}
	s.Transfers = append(s.Transfers, t)
	return tid
}

func refreshPreparingMessageStatus(s *domain.State, convID, fileID string) {
	mi := messageIndex(s, convID, fileID)
	if mi < 0 || s.Messages[mi].Recalled || s.Messages[mi].Deleted {
		return
	}
	if s.Messages[mi].Status != "pending" && s.Messages[mi].Status != "failed" {
		return
	}
	hasPreparing, hasActiveOrSent, hasFailed := false, false, false
	for _, t := range s.Transfers {
		if t.FileID != fileID || t.ConversationID != convID || t.Direction != "send" {
			continue
		}
		switch t.Status {
		case "preparing":
			hasPreparing = true
		case "failed":
			hasFailed = true
		case "cancelled":
		default:
			hasActiveOrSent = true
		}
	}
	switch {
	case hasPreparing:
		s.Messages[mi].Status = "pending"
	case hasActiveOrSent:
		s.Messages[mi].Status = "sent"
	case hasFailed:
		s.Messages[mi].Status = "failed"
	default:
		s.Messages[mi].Status = "sent"
	}
}

func (n *Node) sendPreparedFile(convID string, f domain.File, target string, draft chatDraftStep) error {
	var denied error
	var transferIDs []string
	err := n.durable(func(p *persisted) []pending {
		s := &p.State
		f.SenderID = s.Self.ID
		c := s.Conversation(convID)
		if n.automationOwnsLocked(convID) {
			denied = errors.New("AI 托管中，请先恢复手动回复")
			return nil
		}
		if denied = draft.check(s, c); denied != nil {
			return nil
		}
		var targets []string
		targets, denied = attachmentRecipients(*s, c, target)
		if denied != nil {
			return nil
		}
		if denied = p.neiwangtongAttachmentSizeError(c, f.Size); denied != nil {
			return nil
		}
		nativeGroup := p.NativeGroups[c.GroupID].WireID != ""
		for _, id := range targets {
			transport := s.Peer(id).Transport
			if c.Kind == "group" && (transport == legacyIPMSG || transport == transportNWT && !nativeGroup) {
				denied = errors.New("内网通兼容联系人仅支持单聊发送")
				return nil
			}
			if transport == legacyIPMSG {
				f.InlineImage = false
			}
		}
		s.Files = append(s.Files, f)
		kind := "file"
		if f.InlineImage {
			kind = "image"
		}
		p.MessageTargets[f.ID] = targets
		s.Messages = append(s.Messages, domain.Message{
			ID:             f.ID,
			ConversationID: convID,
			SenderID:       s.Self.ID,
			Kind:           kind,
			FileID:         f.ID,
			Text:           f.Name,
			CreatedAt:      f.CreatedAt,
			Status:         "pending",
		})
		if i := convIndex(s, convID); i >= 0 {
			s.Conversations[i].Hidden = false
			s.Conversations[i].Preview = attachmentPreview(f)
			s.Conversations[i].UpdatedAt = f.CreatedAt
		}
		draft.advance(s, convID)
		transferIDs = make([]string, 0, len(targets))
		for _, id := range targets {
			transferIDs = append(transferIDs, appendPreparingTransfer(s, id, convID, f))
		}
		return nil
	})
	if err != nil || denied != nil {
		return errors.Join(err, denied)
	}
	n.startPrepareSendFile(f.ID, convID, f.SourcePath, f.Size, transferIDs)
	return nil
}

func (n *Node) startPrepareSendFile(fileID, convID, path string, expectedSize int64, transferIDs []string) {
	if len(transferIDs) == 0 {
		return
	}
	prepCtx, prepCancel := context.WithCancel(n.ctx)
	n.mu.Lock()
	if n.closing {
		n.mu.Unlock()
		prepCancel()
		return
	}
	activeIDs := make([]string, 0, len(transferIDs))
	for _, tid := range transferIDs {
		if i := transferIndex(&n.data.State, tid); i >= 0 {
			t := n.data.State.Transfers[i]
			if t.Status == "preparing" && !t.Revoked {
				activeIDs = append(activeIDs, tid)
			}
		}
	}
	if len(activeIDs) == 0 {
		n.mu.Unlock()
		prepCancel()
		return
	}
	n.prepareSeq++
	token := n.prepareSeq
	if n.prepareTokens == nil {
		n.prepareTokens = make(map[string]uint64)
	}
	var remaining atomic.Int32
	remaining.Store(int32(len(activeIDs)))
	for _, tid := range activeIDs {
		var once sync.Once
		n.prepareTokens[tid] = token
		n.transfers[tid] = func() {
			once.Do(func() {
				if remaining.Add(-1) == 0 {
					prepCancel()
				}
			})
		}
	}
	hashFn := n.prepareHashFile
	n.mu.Unlock()

	var cleanOnce sync.Once
	cleanup := func() {
		cleanOnce.Do(func() {
			prepCancel()
			n.mu.Lock()
			for _, tid := range activeIDs {
				if n.prepareTokens[tid] == token {
					delete(n.prepareTokens, tid)
					delete(n.transfers, tid)
				}
			}
			n.mu.Unlock()
			n.kickCompatibility()
		})
	}
	if !n.async(func() {
		defer cleanup()
		n.runPrepareSendFile(prepCtx, cleanup, fileID, convID, path, expectedSize, activeIDs, hashFn)
	}) {
		cleanup()
	}
}

func (n *Node) runPrepareSendFile(
	ctx context.Context,
	release func(),
	fileID, convID, path string,
	expectedSize int64,
	transferIDs []string,
	hashFn func(ctx context.Context, path string, onProgress func(done int64, speed float64)) (string, int64, error),
) {
	if hashFn == nil {
		hashFn = fileHashWithProgress
	}
	beforeInfo, beforeErr := os.Stat(path)
	hash, readSize, err := hashFn(ctx, path, func(done int64, speed float64) {
		n.setPrepareProgress(transferIDs, done, speed)
	})
	if err == nil && readSize != expectedSize {
		err = errors.New("源文件已变化，请重新发送")
	}
	sourceModTime := int64(0)
	if err == nil && beforeErr == nil {
		if afterInfo, afterErr := os.Stat(path); afterErr == nil && afterInfo.Mode().IsRegular() &&
			afterInfo.Size() == expectedSize && afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
			sourceModTime = afterInfo.ModTime().UnixNano()
		}
	}
	// Release n.transfers entries before publishing file_offer so an immediate
	// peer file_request can acquire transferContext without colliding.
	release()
	if err != nil {
		if errors.Is(err, context.Canceled) {
			n.mu.Lock()
			closing := n.closing
			n.mu.Unlock()
			if closing {
				return
			}
			_ = n.durable(func(p *persisted) []pending {
				for _, tid := range transferIDs {
					if i := transferIndex(&p.State, tid); i >= 0 && p.State.Transfers[i].Status == "preparing" {
						updateTransferProgress(&p.State.Transfers[i], "cancelled", 0, 0, "")
					}
				}
				refreshPreparingMessageStatus(&p.State, convID, fileID)
				return nil
			})
			return
		}
		n.failPrepareSendFile(fileID, convID, transferIDs, err.Error())
		return
	}
	n.finishPrepareSendFile(fileID, convID, transferIDs, hash, sourceModTime)
}

func (n *Node) setPrepareProgress(transferIDs []string, done int64, speed float64) {
	n.mu.Lock()
	if n.closing {
		n.mu.Unlock()
		return
	}
	changed := false
	now := time.Now()
	for _, tid := range transferIDs {
		if i := transferIndex(&n.data.State, tid); i >= 0 {
			t := &n.data.State.Transfers[i]
			if t.Status != "preparing" || t.Revoked {
				continue
			}
			clamped := min(max(done, 0), t.Size)
			if t.Done != clamped || t.Speed != speed {
				t.Done, t.Speed, t.UpdatedAt = clamped, speed, now
				changed = true
			}
		}
	}
	if changed {
		n.data.State.Revision++
	}
	n.mu.Unlock()
	if changed {
		n.signal()
	}
}

func (n *Node) finishPrepareSendFile(fileID, convID string, transferIDs []string, hash string, sourceModTime int64) {
	_ = n.durable(func(p *persisted) []pending {
		s := &p.State
		fi := fileIndex(s, fileID)
		if fi < 0 || p.MessageRecalls[messageRecallKey(s.Self.ID, convID, fileID)] {
			return nil
		}
		candidate := s.Files[fi]
		candidate.Hash = hash
		if !validFile(candidate) {
			for _, tid := range transferIDs {
				if ti := transferIndex(s, tid); ti >= 0 && s.Transfers[ti].Status == "preparing" {
					updateTransferProgress(&s.Transfers[ti], "failed", 0, 0, "文件名不适合跨平台传输")
				}
			}
			refreshPreparingMessageStatus(s, convID, fileID)
			return nil
		}
		s.Files[fi].Hash = hash
		s.Files[fi].SourceModTime = sourceModTime
		var out []pending
		for _, tid := range transferIDs {
			ti := transferIndex(s, tid)
			if ti < 0 {
				continue
			}
			t := &s.Transfers[ti]
			if t.Status != "preparing" || t.Revoked {
				continue
			}
			if !conversationAllows(s, t.ConversationID, t.PeerID) {
				updateTransferProgress(t, "failed", 0, 0, "群文件权限已失效")
				continue
			}
			t.Done, t.Speed = 0, 0
			out = append(out, appendFileOffer(s, t.PeerID, t.ConversationID, s.Files[fi], tid, false))
		}
		refreshPreparingMessageStatus(s, convID, fileID)
		return out
	})
}

func (n *Node) failPrepareSendFile(fileID, convID string, transferIDs []string, problem string) {
	_ = n.durable(func(p *persisted) []pending {
		s := &p.State
		failed := false
		for _, tid := range transferIDs {
			if ti := transferIndex(s, tid); ti >= 0 && s.Transfers[ti].Status == "preparing" {
				updateTransferProgress(&s.Transfers[ti], "failed", 0, 0, problem)
				failed = true
			}
		}
		refreshPreparingMessageStatus(s, convID, fileID)
		if failed && problem != "" {
			s.Error = problem
		}
		return nil
	})
}

func (n *Node) retryPrepareSendFile(previous domain.Transfer) error {
	s := n.snapshot(false)
	f := s.File(previous.FileID)
	if f.ID == "" || f.SourcePath == "" {
		return errors.New("源文件不可用")
	}
	info, err := os.Stat(f.SourcePath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("源文件不可用")
	}
	if !validFileName(f.Name) || info.Size() < 0 {
		return errors.New("文件名不适合跨平台传输")
	}
	var denied error
	needPrepare := false
	err = n.durable(func(p *persisted) []pending {
		st := &p.State
		ti := transferIndex(st, previous.ID)
		if ti < 0 {
			denied = errors.New("找不到原文件任务")
			return nil
		}
		t := &st.Transfers[ti]
		if t.Direction != "send" || t.PeerID != previous.PeerID || t.FileID != previous.FileID || t.FromShare {
			denied = errors.New("无效的重新发送请求")
			return nil
		}
		if p.fileMessageRecalled(*t) {
			denied = errors.New("文件消息已撤回")
			return nil
		}
		if !conversationAllows(st, t.ConversationID, t.PeerID) {
			denied = errors.New("群文件权限已失效")
			return nil
		}
		if t.Status != "failed" && t.Status != "cancelled" {
			return nil
		}
		fi := fileIndex(st, t.FileID)
		if fi < 0 || st.Files[fi].SourcePath == "" {
			denied = errors.New("源文件不可用")
			return nil
		}
		if st.Files[fi].Hash != "" {
			offer := appendFileOffer(st, t.PeerID, t.ConversationID, st.Files[fi], "", false)
			refreshPreparingMessageStatus(st, t.ConversationID, t.FileID)
			return []pending{offer}
		}
		if denied = p.neiwangtongAttachmentSizeError(st.Conversation(t.ConversationID), info.Size()); denied != nil {
			return nil
		}
		st.Files[fi].Size = info.Size()
		t.Size = info.Size()
		t.Revoked = false
		updateTransferProgress(t, "preparing", 0, 0, "")
		refreshPreparingMessageStatus(st, t.ConversationID, t.FileID)
		needPrepare = true
		return nil
	})
	if err != nil || denied != nil {
		return errors.Join(err, denied)
	}
	if needPrepare {
		n.startPrepareSendFile(f.ID, previous.ConversationID, f.SourcePath, info.Size(), []string{previous.ID})
	}
	return nil
}
