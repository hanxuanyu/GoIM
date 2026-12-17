package desktop

import (
	"context"
	"errors"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vivaui/viva/app"
	"github.com/vivaui/viva/components"
	"github.com/vivaui/viva/gfx"

	"goim/internal/buildinfo"
	"goim/internal/domain"
	"goim/internal/i18n"
	"goim/internal/selfupdate"
)

type desktopRuntime struct {
	messageSound            *ringtoneSession
	geometry                windowLayoutStore
	ui                      *UI
	backend                 domain.Backend
	application             *app.Application
	post                    func(func())
	window                  *app.Window
	mainCanvas              gfx.Canvas
	aiConfigVersion         uint64
	conversationWindows     map[string]*detachedConversationWindow
	printWindows            map[string]*printWindowEntry
	historyWindows          map[string]*historyWindowEntry
	historyPending          string
	tray                    *app.StatusItem
	seen                    map[string]bool
	heardTransfers          map[string]bool
	badge                   int
	trayRevision            uint64
	trayPrivate             bool
	traySummary             string
	trayHover               bool
	trayPanelHover          bool
	trayPanel               *unreadTrayPanel
	trayReminderPaused      bool
	trayLanguage            string
	global                  string
	globalRejected          string
	stopGlobal              func()
	screenshotGlobal        string
	screenshotRejected      string
	stopScreenshot          func()
	notificationError       atomic.Bool
	notifyQueue             chan queuedNotification
	notifyFn                func(app.Notification) error
	autostartSetSW          func(enabled, software bool) error
	autostartSyncMu         sync.Mutex
	autostartSynced         bool
	autostartSyncedSW       bool
	autostartSyncRunning    bool
	autostartSyncInFlightSW bool
	autostartSyncPending    bool
	autostartSyncWantSW     bool
	trayNormal              app.StatusIcon
	trayFlash               app.StatusIcon
	flashTimer              *time.Timer
	flashDue                time.Time
	flashUntil              time.Time
	flashOn                 bool
	mainWindowHandle        uintptr
	taskbarFlashing         bool
	flashTaskbarHook        func(target string, window windowGeometry, title string)
	stopTaskbarFlashHook    func(target string, window windowGeometry, title string)
	screenshotRunning       atomic.Bool
	screenshotContext       context.Context
	captureCancel           context.CancelFunc
	captureDismissed        bool
	screenshotConcealed     bool
	viewerWindow            *app.Window
	viewerWake              app.Invalidator
	viewerPending           bool
	viewerSavePath          string
	viewerSaving            bool
	windowRevision          uint64
	detachedRevision        uint64
	voiceWindow             *app.Window
	voiceView               *UI
	voiceDismissedID        string
	voicePopupFailed        string
	systemInvitation        *systemCallInvitation

	remoteDesktopView        *remoteDesktopView
	remoteDesktopDismissedID string
	remoteDesktopNotifiedID  string
	lastNudgeSeq             uint64
	nudgeCancel              context.CancelFunc
	nudgeStepInterval        time.Duration
	nudgeActive              bool
	nudgeTarget              nudgeWindowTarget
	nudgeBaseX               int
	nudgeBaseY               int
	nudgeGeneration          uint64
	nudgeMu                  sync.Mutex
}

type queuedNotification struct {
	note        app.Notification
	reportError bool
}

func softwareRenderingEnvActive() bool {
	return os.Getenv("VIVA_SOFTWARE_RENDERING") == "1"
}

func autostartArgs(disableHardwareAcceleration, softwareEnv bool) []string {
	if disableHardwareAcceleration || softwareEnv {
		return []string{"--software-rendering"}
	}
	return nil
}

type detachedConversationWindow struct {
	id              string
	ui              *UI
	window          *app.Window
	restoreOnUnlock bool
	windowHandle    uintptr
	taskbarFlashing bool
}

// Run owns the native window and optional tray. The same lifecycle is exercised
// by the vivahead runner without opening a real window or using the OS tray.
func Run(backend domain.Backend, restartArguments []string, reopen <-chan struct{}, assistants ...domain.AIService) error {
	defer registerEmojiFallback()()
	shell := newUIShell(backend, false)
	defer shell.Close()
	if len(assistants) > 0 {
		shell.attachAI(assistants[0])
	}
	screenshotContext, stopCaptures := context.WithCancel(context.Background())
	defer stopCaptures()
	icon, statusIcon := windowIcon(), trayIcon()
	r := &desktopRuntime{
		ui: shell, backend: backend, seen: make(map[string]bool), heardTransfers: make(map[string]bool), badge: -1,
		trayNormal: statusIcon, trayFlash: attentionIcon(statusIcon),
		conversationWindows: make(map[string]*detachedConversationWindow),
		printWindows:        make(map[string]*printWindowEntry),
		screenshotContext:   screenshotContext,
		lastNudgeSeq:        shell.state.NudgeEvent.Sequence,
		notifyFn:            app.SendNotification,
	}
	if !headlessApplication() {
		r.notifyQueue = make(chan queuedNotification, 16)
		go r.runNotificationWorker(shell.done)
	}
	r.autostartSetSW = func(enabled, software bool) error {
		return app.SetAutostart(app.Autostart{
			ID: selfupdate.AppID, Name: "GoIM",
			Args: autostartArgs(software, false),
		}, enabled)
	}
	shell.panels.setAutostartProvider(
		func() (bool, error) { return app.AutostartEnabled(selfupdate.AppID) },
		func(enabled bool) error {
			disableHW := backend.Snapshot().Settings.DisableHardwareAcceleration
			return r.autostartSetSW(enabled, disableHW || softwareRenderingEnvActive())
		},
	)
	shell.panels.loadAutostart()
	if dataDir, ok := backend.(interface{ DataDir() string }); ok {
		r.geometry = loadWindowGeometry(dataDir.DataDir())
		shell.panels.diagnosticDataDir = dataDir.DataDir
	}
	updateKey := buildinfo.UpdatePublicKey
	if len(assistants) > 0 {
		updateKey = ""
	} // AI builds must not install the standard distribution.
	shell.updater = newUpdateController(
		buildinfo.Current().Version,
		updateKey,
		!shell.state.Settings.DisableAutoUpdateCheck,
		shell.invalidator.Invalidate,
	)
	if len(assistants) > 0 {
		shell.updater.view.problem = "AI 开发版使用独立更新渠道，当前不安装普通版更新"
	}
	shell.screenshotActive = r.screenshotRunning.Load
	shell.restartArguments = restartArguments
	defer shell.updater.stop()
	for _, t := range shell.state.Transfers {
		if t.Direction == "receive" && (t.Status == "offered" || t.Status == "completed") {
			r.heardTransfers[t.ID] = true
		}
	}
	for _, m := range shell.state.Messages {
		r.seen[m.ID] = true
	}
	defer func() {
		if r.flashTimer != nil {
			r.flashTimer.Stop()
		}
		if r.stopGlobal != nil {
			r.stopGlobal()
		}
		if r.stopScreenshot != nil {
			r.stopScreenshot()
		}
		if r.tray != nil {
			r.tray.Remove()
		}
	}()
	app.SetFaultHandler(func(fault app.Fault) {
		log.Printf("viva fault in %s: %s\n%s", fault.Where, fault.Message, string(fault.Stack))
	})
	defer app.SetFaultHandler(nil)
	return app.RunApplication(func(application *app.Application) error {
		r.application = application
		r.post = func(fn func()) { application.Delivery().Post(fn) }
		if headlessApplication() {
			// Viva's headless host executes Application.Delivery synchronously.
			// Its driver serializes window Delivery with simulated inputs.
			r.post = func(fn func()) { shell.postUI(fn) }
		}
		shell.openDragPreview = func(config app.DragPreviewConfig) (conversationDragPreview, error) {
			return application.OpenDragPreview(config)
		}
		supported := app.SetInterfaceFontFamily(strings.TrimSpace(shell.state.Settings.InterfaceFont))
		shell.panels.settingsExtra.interfaceFont.supportKnown = true
		shell.panels.settingsExtra.interfaceFont.supported = supported
		shell.requestScreenshot = func(keep bool) { r.launchScreenshot(keep, r.window, shell) }
		shell.wakeViewer = r.viewerWake.Invalidate
		shell.presentViewer = func() {
			r.viewerPending = true
			shell.invalidator.Invalidate()
		}
		shell.presentDetached = r.presentDetachedConversation
		shell.presentHistory = r.requestHistoryWindow
		shell.panels.presentPrint = r.openPrintWindow
		shell.dismissViewer = r.closeViewer
		shell.pinViewer = r.pinViewer
		shell.saveViewer = r.requestSaveViewer
		shell.fullscreenViewer = r.fullscreenViewer
		config := shell.Config()
		config.Icon = icon
		config.Class = "GoIM.Desktop"
		config.OnMinimize = func(minimized bool) { shell.SetWindowVisible(!minimized && (r.window == nil || !r.window.Hidden())) }
		closed := config.OnClosed
		config.OnClosed = func() {
			r.stopWindowShake()
			stopCaptures()
			r.cancelSystemInvitation()
			if r.messageSound != nil {
				r.messageSound.stop()
			}
			if r.voiceWindow != nil {
				r.voiceWindow.Close()
			}
			r.closeViewer()
			r.closeRemoteDesktop()
			r.closeUnreadTrayPanel()
			r.closeDetachedConversations()
			r.closePrintWindows()
			r.closeHistoryWindows()
			if closed != nil {
				closed()
			}
		}
		wake := config.OnWake
		config.OnWake = func() {
			if r.window != nil {
				shell.SetWindowVisible(!r.window.Hidden() && !r.window.Minimized())
			}
			if wake != nil {
				wake()
			}
			if r.trayPanel != nil {
				r.trayPanel.wake.Invalidate()
			}
			if shell.update.quit || shell.state.DataResetPending {
				application.Quit()
				return
			}
			r.observe()
			r.tickAttention(time.Now())
			r.syncViewer()
		}
		config.OnCloseRequest = func(allow func()) {
			if shell.state.Settings.CloseToTray && r.tray != nil {
				if r.screenshotRunning.Load() {
					r.captureDismissed = true
				}
				shell.SetWindowVisible(false)
				r.window.Hide()
				return
			}
			if hasActiveTransfers(shell.state.Transfers) && !shell.state.Locked {
				shell.confirm = confirmation{open: true, title: i18n.T("退出 GoIM？"), body: i18n.T("进行中的文件传输将中断，重新连接后可继续。"), action: application.Quit}
				shell.invalidator.Invalidate()
				return
			}
			allow()
		}
		activated := config.OnActivate
		config.OnActivate = func() {
			r.stopAttention()
			if activated != nil {
				activated()
			}
		}
		window, err := application.OpenWindow(config, &r.mainCanvas)
		if err != nil {
			return err
		}
		r.window = window
		r.captureMainWindowHandle()
		shell.attachNativeWindow(window)
		shell.refreshSystemUnlockMethod()
		shell.panels.refreshSystemUnlock = shell.refreshSystemUnlockMethod
		show := func() {
			r.stopAttention()
			window.Show()
			shell.SetWindowVisible(true)
		}
		shell.unlockForVoice = show
		application.OnReopen(show)
		// Background work can finish between constructing the UI and binding its
		// invalidator to a native window. Wake once after binding to collect it.
		shell.invalidator.Invalidate()
		trayConfig := app.StatusItemConfig{Tooltip: i18n.T("GoIM · 局域网即时通讯"), Icon: statusIcon, OnClick: func(click app.StatusClick) {
			if click.Button == gfx.PointerButtonPrimary && r.openUnreadTrayFromClick(click) {
				return
			}
			show()
		}, Menu: func() []app.MenuItem {
			items := append(r.voiceTrayItems(), r.remoteDesktopTrayItems()...)
			items = append(items, r.unreadTrayItems()...)
			return append(items, app.MenuItem{Title: i18n.T("打开 GoIM"), OnSelect: show}, app.MenuItem{Separator: true}, app.MenuItem{Title: i18n.T("退出 GoIM"), OnSelect: func() {
				if hasActiveTransfers(shell.state.Transfers) && !shell.state.Locked {
					show()
					shell.confirm = confirmation{open: true, title: i18n.T("退出 GoIM？"), body: i18n.T("进行中的文件传输将中断，重新连接后可继续。"), action: application.Quit}
					shell.invalidator.Invalidate()
				} else {
					application.Quit()
				}
			}})
		}}
		tray, err := application.AddStatusItem(trayConfig)
		if err == nil {
			r.tray = tray
		} else if shell.state.Settings.CloseToTray {
			backend.Submit(domain.Command{Kind: domain.ReportError, Text: i18n.T("系统托盘暂不可用，关闭主窗口将退出应用：") + err.Error()})
		}
		r.observe()
		if reopen != nil {
			go watchReopenRequests(reopen, shell.done, r.post, show)
		}
		var updateQueued atomic.Bool
		go shell.watchUpdatesWith(func() {
			if updateQueued.Swap(true) {
				return
			}
			r.post(func() {
				updateQueued.Store(false)
				select {
				case <-shell.done:
					return
				default:
				}
				shell.refresh()
				shell.voiceAudio.sync(shell.state.VoiceCall, shell.state.Settings)
				r.observe()
				r.tickAttention(time.Now())
				shell.invalidator.Invalidate()
			})
		})
		return nil
	})
}

func (r *desktopRuntime) observe() {
	if r.window == nil {
		return
	}
	s := r.ui.state
	locked := r.ui.lockVisible()
	if locked && r.captureCancel != nil {
		r.captureCancel()
	}
	if r.historyPending != "" {
		id := r.historyPending
		r.historyPending = ""
		r.openHistoryWindow(id)
	}
	for _, entry := range r.historyWindows {
		entry.conceal(locked)
	}
	if locked && r.ui.conversationDrag.preview != nil {
		r.ui.conversationDrag.preview.Close()
		r.ui.conversationDrag = conversationDragState{}
	}
	for _, detached := range r.conversationWindows {
		detached.conceal(locked)
	}
	if !s.Settings.PrintSharingEnabled && len(r.printWindows) > 0 {
		r.closePrintWindows()
	}
	for _, printWindow := range r.printWindows {
		printWindow.conceal(locked)
	}
	if s.Revision != r.windowRevision || r.aiConfigVersion != r.ui.panels.ai.state.ConfigVersion {
		r.aiConfigVersion = r.ui.panels.ai.state.ConfigVersion
		r.windowRevision = s.Revision
		for _, entry := range r.historyWindows {
			entry.view.wake.Invalidate()
		}
		for _, detached := range r.conversationWindows {
			detached.ui.invalidator.Invalidate()
		}
		for _, printWindow := range r.printWindows {
			printWindow.view.wake.Invalidate()
		}
	}
	r.applyGlobal(s)
	r.syncAutostartMode(s.Settings)
	r.syncVoiceWindow(s, locked)
	r.syncRemoteDesktop(s, locked)
	r.handleNudgeEvent(s, locked)
	attention := false
	var attentionConversations map[string]bool
	unread := 0
	for _, c := range s.Conversations {
		unread += c.Unread
	}
	if unread == 0 {
		r.stopAttention()
	}
	if s.Settings.DisableTaskbarFlash {
		r.stopTaskbarFlash()
	}
	if unread != r.badge {
		r.badge = unread
		text := ""
		if unread > 0 {
			text = strconv.Itoa(unread)
		}
		r.application.SetDockBadge(text)
	}
	mainForeground := r.ui.foreground(r.window)
	for _, m := range s.Messages {
		if r.seen[m.ID] {
			continue
		}
		r.seen[m.ID] = true
		if m.SenderID == s.Self.ID || m.Kind == "system" {
			continue
		}
		conv := s.Conversation(m.ConversationID)
		if conv.Muted || conv.Hidden {
			continue
		}
		if !s.Locked && !r.window.Hidden() && !r.window.Minimized() && mainForeground &&
			r.ui.section == sectionMessages && r.ui.selected == m.ConversationID && !r.ui.modalOpen() {
			continue
		}
		if detached := r.conversationWindows[m.ConversationID]; detached != nil &&
			detached.ui.foreground(detached.window) &&
			!detached.window.Hidden() && !detached.window.Minimized() {
			continue
		}
		attention = true
		if attentionConversations == nil {
			attentionConversations = make(map[string]bool)
		}
		attentionConversations[m.ConversationID] = true
		name := s.Peer(m.SenderID).Name
		if m.Nickname != "" {
			name = m.Nickname
		}
		body := m.Text
		if m.Kind == "file" {
			body = i18n.T("[文件] ") + body
		}
		if m.Kind == "print" {
			body = i18n.T("[打印] ") + body
		}
		if m.Kind == "image" {
			body = i18n.T("[图片]")
		}
		if len([]rune(body)) > 100 {
			body = string([]rune(body)[:100]) + "…"
		}
		if conv.Kind == "group" {
			name = conv.Title + " · " + name
		}
		if s.Locked || s.Settings.HideNotificationText {
			name, body = "GoIM", i18n.T("收到一条新消息")
		}
		if s.Settings.DesktopNotifications {
			r.sendNotification(app.Notification{Title: name, Body: body}, true)
		}
	}
	resumeReminder := attention && unread > 0 && r.trayReminderPaused
	if resumeReminder {
		r.trayReminderPaused = false
	}
	r.syncUnreadTray(unread, resumeReminder)
	transferAttention := false
	var done, total int64
	for _, t := range s.Transfers {
		if r.transferNeedsChime(&s, t) {
			transferAttention = true
		}
		if t.Status == "preparing" || t.Status == "transferring" || t.Status == "verifying" {
			done += t.Done
			total += t.Size
		}
	}
	if total > 0 {
		r.application.SetProgress(float32(done) / float32(total))
	} else {
		r.application.SetProgress(-1)
	}
	if (attention || transferAttention) && s.Settings.Sound && !s.VoiceCall.Live() {
		r.playMessageChime(s.Settings)
	}
	if attention && unread > 0 {
		r.startAttention(time.Now())
	}
	if !s.Settings.DisableTaskbarFlash && ((attention && unread > 0) || transferAttention) {
		if !r.window.Hidden() && (!mainForeground || r.window.Minimized()) {
			r.flashMainTaskbar()
		}
		for convID := range attentionConversations {
			if detached := r.conversationWindows[convID]; detached != nil &&
				!detached.window.Hidden() &&
				(!detached.ui.foreground(detached.window) || detached.window.Minimized()) {
				r.flashDetachedTaskbar(detached)
			}
		}
	}
}

func parseGlobal(keys string) (app.GlobalShortcut, error) {
	var s app.GlobalShortcut
	parts := strings.Split(keys, "+")
	for _, part := range parts {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "ctrl", "control":
			s.Modifiers |= gfx.ModifierControl
		case "alt", "option":
			s.Modifiers |= gfx.ModifierAlt
		case "shift":
			s.Modifiers |= gfx.ModifierShift
		case "cmd", "command", "meta", "win", "super":
			s.Modifiers |= gfx.ModifierMeta
		default:
			if s.Key != "" {
				return s, errors.New(i18n.T("无效的快捷键组合"))
			}
			s.Key = strings.TrimSpace(part)
		}
	}
	return s, nil
}
func (r *desktopRuntime) applyGlobal(s domain.State) {
	desired := ""
	screenshot := ""
	for _, key := range s.Settings.Shortcuts {
		switch key.Action {
		case "显示或隐藏窗口":
			desired = key.Keys
		case domain.ShortcutScreenshot:
			screenshot = key.Keys
		}
	}
	r.applyGlobalShortcut("显示或隐藏窗口", desired, &r.global, &r.globalRejected, &r.stopGlobal, func() {
		r.postOnUI(func() {
			if r.window == nil {
				return
			}
			if r.window.Hidden() || r.window.Minimized() {
				r.stopAttention()
				r.window.Show()
				r.ui.SetWindowVisible(true)
			} else {
				if r.screenshotRunning.Load() {
					r.captureDismissed = true
				}
				r.window.Hide()
				r.ui.SetWindowVisible(false)
			}
		})
	})
	r.applyGlobalShortcut(domain.ShortcutScreenshot, screenshot,
		&r.screenshotGlobal, &r.screenshotRejected, &r.stopScreenshot, func() {
			r.postOnUI(func() {
				if r.window == nil {
					return
				}
				r.launchScreenshot(r.backend.Snapshot().Settings.KeepWindowOnScreenshot, r.window, nil)
			})
		})
}

func (r *desktopRuntime) postOnUI(fn func()) {
	if fn == nil {
		return
	}
	run := func() {
		if r.ui != nil && r.ui.done != nil {
			select {
			case <-r.ui.done:
				return
			default:
			}
		}
		fn()
	}
	if r.post != nil {
		r.post(run)
		return
	}
	run()
}

func (r *desktopRuntime) sendNotification(note app.Notification, reportError bool) {
	item := queuedNotification{note: note, reportError: reportError}
	if r.notifyQueue != nil {
		select {
		case r.notifyQueue <- item:
		default:
		}
		return
	}
	r.deliverNotification(item)
}

func (r *desktopRuntime) runNotificationWorker(done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case item := <-r.notifyQueue:
			r.deliverNotification(item)
		}
	}
}

func (r *desktopRuntime) deliverNotification(item queuedNotification) {
	send := r.notifyFn
	if send == nil {
		send = app.SendNotification
	}
	if err := send(item.note); err != nil && item.reportError && !r.notificationError.Swap(true) {
		if r.backend != nil {
			r.backend.Submit(domain.Command{Kind: domain.ReportError, Text: i18n.T("系统通知暂不可用：") + err.Error()})
		}
	}
}

// syncAutostartMode keeps the OS autostart entry aligned with the current
// software-rendering preference. Writes are serialized on a single worker so
// rapid toggles coalesce to the latest desired value and never overwrite newer
// state with stale results.
func (r *desktopRuntime) syncAutostartMode(settings domain.Settings) {
	if headlessApplication() || r.autostartSetSW == nil || r.ui == nil {
		return
	}
	a := &r.ui.panels.settingsExtra.autostart
	if !a.known || !a.available || !a.on || a.pending {
		return
	}
	wantSW := settings.DisableHardwareAcceleration || softwareRenderingEnvActive()
	set := r.autostartSetSW
	r.autostartSyncMu.Lock()
	// First check on startup: if software rendering is off, treat the existing
	// autostart entry as already aligned without rewriting it unnecessarily.
	if !r.autostartSynced && !r.autostartSyncRunning && !wantSW {
		r.autostartSynced = true
		r.autostartSyncedSW = false
		r.autostartSyncMu.Unlock()
		return
	}
	if r.autostartSynced && !r.autostartSyncRunning && r.autostartSyncedSW == wantSW {
		r.autostartSyncMu.Unlock()
		return
	}
	if r.autostartSyncRunning {
		if r.autostartSyncInFlightSW == wantSW && !r.autostartSyncPending {
			r.autostartSyncMu.Unlock()
			return
		}
		if r.autostartSyncInFlightSW == wantSW {
			r.autostartSyncPending = false
		} else {
			r.autostartSyncPending = true
			r.autostartSyncWantSW = wantSW
		}
		r.autostartSyncMu.Unlock()
		return
	}
	r.autostartSyncRunning = true
	r.autostartSyncInFlightSW = wantSW
	r.autostartSyncPending = false
	r.autostartSyncWantSW = wantSW
	r.autostartSyncMu.Unlock()

	go func(target bool) {
		for {
			err := set(true, target)
			r.autostartSyncMu.Lock()
			if err == nil {
				r.autostartSynced = true
				r.autostartSyncedSW = target
			}
			if !r.autostartSyncPending {
				r.autostartSyncRunning = false
				r.autostartSyncMu.Unlock()
				return
			}
			target = r.autostartSyncWantSW
			r.autostartSyncInFlightSW = target
			r.autostartSyncPending = false
			r.autostartSyncMu.Unlock()
		}
	}(wantSW)
}

func (r *desktopRuntime) applyGlobalShortcut(action, desired string, current, rejected *string,
	stopCurrent *func(), callback func()) {
	if strings.EqualFold(desired, *current) {
		*rejected = ""
		return
	}
	if desired != "" && strings.EqualFold(desired, *rejected) {
		return
	}
	if desired == "" {
		*rejected = ""
		if *stopCurrent != nil {
			(*stopCurrent)()
			*stopCurrent = nil
		}
		*current = ""
		return
	}
	shortcut, err := parseGlobal(desired)
	var stop func()
	if err == nil {
		stop, err = app.RegisterGlobalShortcut(shortcut, callback)
	}
	if err != nil {
		*rejected = desired
		detail := i18n.T(action) + " · " + desired
		if *current != "" {
			detail += " · " + i18n.T("原快捷键仍可用")
		}
		r.ui.showToast(i18n.T("无法注册全局快捷键"), detail, components.ToastWarning)
		return
	}
	if *stopCurrent != nil {
		(*stopCurrent)()
	}
	*stopCurrent = stop
	*current = desired
	*rejected = ""
}

func watchReopenRequests(reopen <-chan struct{}, done <-chan struct{}, post func(func()), show func()) {
	var queued atomic.Bool
	for {
		select {
		case <-done:
			return
		case _, ok := <-reopen:
			if !ok {
				return
			}
			if !queued.Swap(true) {
				post(func() {
					queued.Store(false)
					select {
					case <-done:
					default:
						show()
					}
				})
			}
		}
	}
}
