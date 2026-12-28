package tui

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
	"github.com/unreallabsai/unreal-agent/internal/usertext"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	ledgerusage "github.com/unreallabsai/unreal-agent/harness/usage"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

type Client interface {
	Reader
	Open(context.Context, host.Mode, session.ID) (host.View, error)
	Submit(context.Context, session.ID, string, inbox.Input) (host.Receipt, error)
}
type permissionWatchResult struct {
	generation   string
	connection   permission.ControlConnection
	snapshot     *permission.ModeSnapshot
	disconnected bool
	unsupported  bool
}

type Config struct {
	CardReader           viewer.OperationReader
	PurposeSettings      PurposeSettingsFunc
	Connections          ConnectionStore
	Login                func(context.Context, string) error
	OnLogin              func(string)
	WatchPermissions     func(context.Context, string) (permission.ControlConnection, error)
	Client               Client
	ID                   session.ID
	Keys                 <-chan Key
	Output               io.Writer
	Size                 func() (int, int)
	Resize               <-chan os.Signal
	Theme                *Theme
	Viewer               func(time.Time) viewer.PanelSnapshot
	ViewerMemorySnapshot func() viewer.MemorySnapshot
	// An optional concurrent diagnostic; nil unregisters on detach.
	RegisterMemorySnapshot func(func() MemorySnapshot)
	ViewChanged            func(ViewMode) // frontend read-only observation scope
	// SaveView persists an explicit /view selection. Fallbacks on resize
	// and the observer's return to Chat on exit never trigger it.
	SaveView func(context.Context, string) error
	// InitialView is the first view; empty means Split, which narrow
	// terminals show as Chat until they reach 120 columns.
	InitialView         ViewMode
	Updates             <-chan struct{}
	Command             func(context.Context, string) (string, bool)
	ModelCatalog        func(context.Context) (modelcatalog.Catalog, error)
	RefreshModelCatalog func(context.Context) (modelcatalog.Catalog, error)
	// ModelVersions shows (value "") or sets (value "latest"/"all") the
	// model-versions.json switch behind /model versions.
	ModelVersions       func(context.Context, string) (value, path, problem string, err error)
	SelectModel         func(context.Context, string, uint64, sessionstore.RuntimeSelection) error
	ProviderCatalogs    func(context.Context) ([]modelcatalog.Provider, error)
	ProviderCatalog     func(context.Context, string, bool) (modelcatalog.Catalog, error)
	RuntimeCapabilities func(context.Context) (map[string]modelcatalog.Capabilities, error)
	ExportAnalysis      func(context.Context, analysis.Report, string) (string, error)
	AnalysisRead        func(context.Context, time.Time, []viewer.Row, viewer.AnalysisView) (analysis.TreeData, error)
	AnalysisExportRead  func(context.Context, time.Time, []viewer.Row) (analysis.TreeData, error)
	AnalysisUsage       func(context.Context, time.Duration, viewer.AnalysisView) (subagent.UsageReport, error)
	Spend               func(context.Context) ([]ledgerusage.Spend, error)
	// Empty uses the standard private state export directory. No subprocess
	// backend is used for public conversation exports.
	ExportDirectory string
	// OpenCodeGoKeyCommand is the shell command /login shows for saving the
	// OpenCode Go key; empty shows only the guidance.
	OpenCodeGoKeyCommand string
	// DisplayFile is display.json, holding short model display names for the
	// work cards (see display.go). Empty means display names apply only for
	// this run and are not saved.
	DisplayFile string
	// title is shared with Terminal, which restores it when Run could not.
	title    *terminalTitle
	onDetach func()
}
type commandResult struct {
	answerTo             string
	text, kind           string
	errorProvider        string
	permissionSnapshot   *permission.ModeSnapshot
	permissionGeneration string
	err                  error
	retry                *submission
	stopStatus           string
	sheet                *Sheet
	picker               *Picker
	capabilities         map[string]modelcatalog.Capabilities
	transcript           *transcriptPage
	transcriptTop        bool
	olderLoaded          bool
	olderStep            int
	historyEpoch         *uint64
	// The render loop owns the clipboard source on receipt, keeping OSC 52
	// output exclusive with frames and closing discarded sources too.
	clipboard io.ReadCloser
}

func clipboardResult(source io.ReadCloser, runes int, err error) commandResult {
	return commandResult{clipboard: source, text: fmt.Sprintf("クリップボードに %d 文字コピーしました", runes), err: err}
}

func clipboardTextResult(text string, err error) commandResult {
	if err != nil {
		return commandResult{err: err}
	}
	return clipboardResult(io.NopCloser(strings.NewReader(text)), utf8.RuneCountInString(text), nil)
}

func Run(ctx context.Context, c Config) error {
	if c.Client == nil || c.Output == nil || c.Keys == nil {
		return errors.New("tui: client, output and keys required")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if c.ViewChanged != nil {
		defer c.ViewChanged(ViewChat)
	}
	title := c.title
	if title == nil {
		title = &terminalTitle{}
	}
	defer func() { _ = title.restore(c.Output) }()
	m := NewModel(c.ID)
	var memory *memoryState
	if register := c.RegisterMemorySnapshot; register != nil {
		memory = &memoryState{}
		m.memory = memory
		viewMemory := c.ViewerMemorySnapshot
		decoder, _ := c.Client.(interface {
			EnableDecoderMemory()
			DecoderMemorySnapshot() gateway.DecoderMemorySnapshot
		})
		if decoder != nil {
			decoder.EnableDecoderMemory()
		}
		register(func() MemorySnapshot {
			s := memory.snapshot()
			if viewMemory != nil {
				s.Viewer = viewMemory()
				s.LongestLockNS = max(s.LongestLockNS, s.Viewer.LockNS)
			}
			if decoder != nil {
				s.Decoder = decoder.DecoderMemorySnapshot()
				s.LongestLockNS = max(s.LongestLockNS, s.Decoder.LockNS)
			}
			return s
		})
		defer register(nil)
	}
	readEmbeddedAnalysis := func(ctx context.Context, now time.Time, v viewer.PanelSnapshot) (analysis.Report, error) {
		if err := m.EnsureAnalysis(ctx, c.Client); err != nil {
			return analysis.Report{}, err
		}
		return m.Analysis(now, v.Rows, v.SubscriptionUsage), nil
	}
	readAnalysis := func(ctx context.Context, now time.Time, v viewer.PanelSnapshot, view viewer.AnalysisView) (analysis.Report, error) {
		if c.AnalysisRead != nil {
			// Only the picker owns a versioned observation. Independent
			// readers must see new records even at the same clock time.
			view.Snapshot = true
			return m.readAnalysisScreen(ctx, c.AnalysisRead, now, v.Rows, v.SubscriptionUsage, view)
		}
		// Embedded readers without the Host extension only project the root.
		r, err := readEmbeddedAnalysis(ctx, now, v)
		screen := (analysis.TreeData{Report: r}).Screen(view).Report
		screen.SubscriptionUsage = r.SubscriptionUsage
		return screen, err
	}
	var current Snapshot
	snapshot := func() Snapshot {
		if current.Version != m.Version() {
			current = m.Snapshot()
		}
		return current
	}
	// Only an explicit detach from a live session should claim that work
	// continues. EOF, a stopped session and Host retirement are different.
	detach := func() {
		if c.onDetach != nil {
			if s := snapshot(); s.Connected && s.Running {
				c.onDetach()
			}
		}
	}

	if c.RuntimeCapabilities != nil {
		if health, err := c.RuntimeCapabilities(ctx); err == nil {
			m.setCapabilities(health)
		}
	}
	initialSync := make(chan struct{})
	var initialSyncOnce sync.Once
	changes := make(chan struct{}, 1)
	watchDone := make(chan struct{})
	notify := func() {
		m.mu.Lock()
		ready := m.state.Connected && !m.historyMore
		m.mu.Unlock()
		if ready {
			initialSyncOnce.Do(func() { close(initialSync) })
		}
		select {
		case changes <- struct{}{}:
		default:
		}
	}
	go func() { defer close(watchDone); _ = Watch(ctx, c.Client, m, notify) }()
	defer func() { cancel(); <-watchDone }()
	var editor Editor
	defer editor.Clear()
	desktop := connectDesktopFromEnv()
	defer desktop.close()
	var transfers <-chan desktopMessage
	var disconnected <-chan struct{}
	var attachments draftFiles
	if desktop != nil {
		transfers, disconnected = desktop.events, desktop.done
	}
	display := loadDisplay(c.DisplayFile)
	u := UIState{cache: &bodyCache{measureMemory: memory != nil}, View: ViewSplit, displayNames: display.config.ModelNames, displayRouteMarks: display.config.RouteMarks, splitConfig: display.config}
	if c.InitialView != "" {
		u.View = c.InitialView
	}
	chosenView := u.View
	var viewChanges, viewFailures chan ViewMode
	if c.SaveView != nil {
		viewChanges, viewFailures = make(chan ViewMode, 1), make(chan ViewMode, 1)
		saved := make(chan struct{})
		go func() {
			defer close(saved)
			saveViewChoices(ctx, c.SaveView, viewChanges, viewFailures)
		}()
		defer func() { close(viewChanges); <-saved }()
	}
	files := newFileCompletion(ctx)
	defer files.close(&u)
	if c.Theme != nil {
		u.Theme = *c.Theme
	}
	// A paired desktop can open links even when SSH drops WT_SESSION.
	desktopLinks := desktopConnected() && !u.Theme.Plain
	if desktopLinks {
		u.Theme.Hyperlinks = true
	}
	var retry *submission
	// Transfer ownership of any clipboard file only when the loop accepts it.
	results := make(chan commandResult)
	var cancelJob context.CancelFunc
	canceledWaiting := false
	start := func(outbox string, fn func(context.Context) commandResult) {
		u.Busy = true
		u.Outbox = outbox
		u.Notification = Notification{}
		canceledWaiting = false
		jobCtx, stop := context.WithCancel(ctx)
		cancelJob = stop
		go func() {
			defer stop()
			r := fn(jobCtx)
			select {
			case results <- r:
			case <-ctx.Done():
				if r.clipboard != nil {
					_ = r.clipboard.Close()
				}
			}
		}()
	}
	startHistory := func(outbox string, load func(context.Context, uint64) commandResult) {
		epoch := m.HistoryEpoch()
		start(outbox, func(ctx context.Context) commandResult {
			r := load(ctx, epoch)
			r.historyEpoch = &epoch
			return r
		})
	}
	var previousWidth int
	var frame Frame
	returnToLatest := func() {
		var visibleFrom sessionstore.Sequence
		if u.Transcript == nil {
			visibleFrom = u.cache.latestVisibleSequence(frame.ConversationHeight)
		}
		if u.HistoryLoading && cancelJob != nil {
			cancelJob()
		}
		m.ReturnToLatest(visibleFrom)
		u.cache.releaseConversation()
		u.Scroll, u.Transcript, u.HistoryTop, u.HistoryLoading = 0, nil, false, false
		previousWidth = -1
	}
	send := func(batch submission) {
		returnToLatest()
		retry = nil
		input := batch.inputs[batch.next]
		text := "停止の依頼"
		if input.Kind == inbox.InputExternal {
			_ = json.Unmarshal(input.Payload, &text)
		}
		start("送信中  "+text, func(ctx context.Context) commandResult {
			result := batch.submit(ctx, c.Client, c.ID)
			result.answerTo = input.AnswerTo
			return result
		})
	}
	notice := func(text, kind string) {
		u.Notification = Notification{Text: SafeText(text), Kind: kind}
		if before, after, ok := strings.Cut(text, "。/child-retry"); ok {
			u.Notification.Text = SafeText(before)
			u.Notification.Hint = "/child-retry" + SafeText(after)
		}
		if kind == "" {
			u.Notification.Until = time.Now().Add(8 * time.Second)
		}
	}
	exportAnalysis := func(format string) {
		p := u.analysis
		if c.ExportAnalysis == nil {
			p.problem = "Analysis export unavailable"
			return
		}
		now := time.Now()
		scope := p.bundle.selected
		if format == "Bundle" {
			if !scope.End.IsZero() {
				now = scope.End
			} else if scope.Kind != "all" && !p.bundle.at.IsZero() {
				now = p.bundle.at
			}
		}
		v := viewer.PanelSnapshot{Rows: slices.Clone(u.Viewer.Rows), SubscriptionUsage: u.Viewer.SubscriptionUsage.Clone()}
		var readReport func(context.Context) (analysis.Report, error)
		if c.AnalysisExportRead != nil {
			live := m.freezeAnalysisLive()
			readReport = func(ctx context.Context) (analysis.Report, error) {
				return live.readExport(ctx, c.AnalysisExportRead, now, v.Rows, v.SubscriptionUsage)
			}
		} else {
			// Embedded readers get their full root report only on export too.
			readReport = func(ctx context.Context) (analysis.Report, error) { return readEmbeddedAnalysis(ctx, now, v) }
		}
		p.cancel()
		u.analysis = nil
		start("分析データを書き出し中", func(ctx context.Context) commandResult {
			report, err := readReport(ctx)
			if err != nil {
				return commandResult{err: err}
			}
			report.BundleScope = scope
			path, err := c.ExportAnalysis(ctx, report, format)
			return commandResult{text: "分析データを書き出しました　" + path, err: err}
		})
	}
	stopSession := func(modes ...inbox.ControlMode) {
		inputs := make([]inbox.Input, len(modes))
		for i, mode := range modes {
			payload, _ := json.Marshal(inbox.ControlMessage{Mode: mode, Reason: "terminal user requested stop"})
			inputs[i] = inbox.Input{ID: inbox.ID(uuid.New().String()), Kind: inbox.InputControl, Payload: payload}
		}
		send(submission{generation: snapshot().Generation, inputs: inputs})
	}
	var renderer Renderer
	var purpose *purposeEditor
	purposeUpdates := make(chan purposeUpdate)
	var displayUI *displayDialog
	displayUpdates := make(chan displayUpdate)
	var loginUpdates <-chan catalogReply
	var login *loginFlow
	var focusProvider string
	var connectionSaved bool
	defer func() {
		if login != nil {
			login.reset()
		}
	}()
	openLogin := func(action string) {
		login = newLogin(c.Connections)
		login.back = u.Picker
		if action != "" {
			login.choose(action)
		}
		u.Picker, u.Sheet = login.picker, nil
	}
	var complete completion
	complete.reset()
	clock := time.NewTimer(time.Hour)
	defer clock.Stop()
	var tick, sizePoll <-chan time.Time
	if c.Size != nil && c.Resize == nil {
		// Embedded callers with only a size callback can still report resizes.
		poll := time.NewTicker(120 * time.Millisecond)
		defer poll.Stop()
		sizePoll = poll.C
	}
	dirty := true
	viewerDirty := true
	viewerSecond := int64(0)
	analysisUpdates := make(chan analysisUpdate, 1)
	var spendUpdates <-chan spendUpdate
	var stopSpend context.CancelFunc
	defer func() {
		if stopSpend != nil {
			stopSpend()
		}
	}()
	width, height := 80, 24
	previousHeight, previousRows := 0, 0
	previousConversationHeight := 0
	previousStreaming := false
	var previousDraft draftScrollID
	previousView := ViewChat
	var revealWork sessionstore.Sequence
	// queued is a key the loop handles before reading the next real one: a
	// command picker's choice is typed into the editor and submitted.
	queued := make(chan Key, 1)
	var permissionConnection permission.ControlConnection
	var permissionUnsupported bool
	// A prompt that disappeared must not donate an in-flight Enter to
	// another operation. The header still lists pending requests.
	var permissionReviewNeeded bool
	var reviews reviewState
	var cardDetails cardReader
	defer cardDetails.close(&u)
	defer reviews.clear()
	refreshPermissions := func(s Snapshot) bool {
		next := refreshPermissionPicker(u.Picker, s)
		if next == u.Picker {
			return false
		}
		if next == nil {
			reviews.lostFocus = true
			permissionReviewNeeded = true
		}
		u.Picker = next
		return true
	}
	var permissionGeneration string
	var selectionGeneration, observedRunning string
	var selectionRevision uint64
	var cancelPermission context.CancelFunc
	permissionEvents := make(chan permissionWatchResult, 2)
	defer func() {
		if cancelPermission != nil {
			cancelPermission()
		}
		if permissionConnection.Cancel != nil {
			permissionConnection.Cancel()
		}
	}()
	for {
		if c.Size != nil {
			w, h := c.Size()
			if w != width || h != height {
				width, height = w, h
				dirty = true
			}
		}
		if dirty {
			u.Now = time.Now()
			// Reading the charge ledger is useful only while /usage is open.
			// A fresh channel keeps a late reply from a previous panel out.
			if c.Spend != nil && u.usageOpen() {
				if stopSpend == nil {
					u.spendStatus = spendLoading
					spendUpdates, stopSpend = startSpendWatch(ctx, c.Spend)
				}
			} else if stopSpend != nil {
				stopSpend()
				stopSpend, spendUpdates, u.Spend = nil, nil, nil
				u.spendStatus, u.spendUpdatedAt = spendReady, time.Time{}
			}
			if !u.Notification.Until.IsZero() && !u.Now.Before(u.Notification.Until) {
				u.Notification = Notification{}
			}
			u.Input = editor.Text()
			u.Cursor = editor.cursor
			u.Selected = editor.Selected
			u.Pasted = editor.Pasted
			if u.Picker != nil && u.Picker.Kind == "view" {
				p := u.Picker
				if (len(p.Views) == 3) != (width >= 120) {
					selected := p.Views[p.Selection]
					u.Picker = viewPicker(selected, width)
				}
			}
			if c.Viewer != nil && (viewerDirty || viewerSecond != u.Now.Unix()) {
				before := u.Viewer
				u.Viewer = c.Viewer(u.Now)
				if complete.refreshChild(snapshot(), &u, before) {
					notice("選択していた子が一覧から消えました。選び直してください。", "warning")
				}
				viewerDirty, viewerSecond = false, u.Now.Unix()
				u.Parent = nil
				for i := range u.Viewer.Rows {
					if u.Viewer.Rows[i].ID == c.ID {
						u.Parent = &u.Viewer.Rows[i]
						break
					}
				}
			}
			s := snapshot()
			if s.Connected && s.Generation != "" {
				if s.Running {
					observedRunning = s.Generation
				} else if observedRunning == s.Generation {
					observedRunning = ""
					if s.Failure == "" && u.Notification.Kind != "error" {
						notice("この会話を停止しました。", "")
					}
				}
			}
			if s.Connected && s.Selection != nil && !u.Busy {
				if s.Generation == selectionGeneration && s.Selection.Revision > selectionRevision {
					notice("モデルを切り替えました  "+selectionLabel(*s.Selection, u.Theme), "")
				}
				selectionGeneration, selectionRevision = s.Generation, s.Selection.Revision
			}
			if u.analysis != nil {
				u.analysis.request(readAnalysis, c.AnalysisUsage, s, u.Viewer, u.Theme, u.Now, makeLayout(width, height).width, analysisUpdates)
			}
			if cancelPermission != nil && (permissionGeneration != s.Generation || !s.Running || s.Permissions.Stopped) {
				cancelPermission()
				cancelPermission = nil
				permissionConnection = permission.ControlConnection{}
				permissionUnsupported = false
				if u.Picker != nil && u.Picker.Kind == "permission-unsupported" {
					u.Picker = nil
				}
				permissionGeneration = ""
			}
			if c.WatchPermissions != nil && s.Connected && s.Running && !s.Permissions.Stopped && s.Generation != "" && cancelPermission == nil {
				permissionGeneration = s.Generation
				watchCtx, stop := context.WithCancel(ctx)
				cancelPermission = stop
				go watchPermissions(watchCtx, s.Generation, c.WatchPermissions, permissionEvents)
			}
			refreshPermissions(s)
			// A draft (even a space or just an attachment) owns the input. New
			// requests can update the header without capturing the next keystroke.
			idle := u.cardUI.selected == "" && u.analysis == nil && u.Picker == nil && u.Sheet == nil && displayUI == nil && login == nil && purpose == nil && !u.Busy && editor.Text() == "" && u.attachments == "" && len(queued) == 0 && u.Scroll == 0 && u.Transcript == nil
			reviews.sync(s, &u, idle && u.Picker == nil && !permissionReviewNeeded)
			if permissionUnsupported && u.Picker != nil && u.Picker.permissionSelection != nil {
				// The menu can already be open when the Host replies.
				// Don't reopen an unsupported prompt on every Escape.
				u.Picker = &Picker{Kind: "permission-unsupported", Title: "権限", Hint: "この Host は複数端末での権限操作に対応していません。Host を更新してください"}
			}
			files.sync(s, &u, &editor)
			showChat := u.analysis == nil && !u.usageOpen()
			streaming := draftPhase(s.Progress) && !s.Progress.Done
			// Ctrl+O changes rows above and below the viewport. Anchor the
			// entry being read instead of treating the extra rows as appends.
			detailsChanged := u.cache.conversation.workChanged(u)
			var anchor scrollAnchor
			if showChat && !u.HistoryTop && previousWidth > 0 && (previousWidth != width || detailsChanged) && previousView != ViewOrchestration &&
				(u.Scroll > 0 || u.Transcript != nil && u.Transcript.Last < s.After) {
				anchor = topScrollAnchor(&u.cache.conversation, u.Scroll, previousConversationHeight, detailsChanged)
				if anchor.id.ordinal == -1 && previousDraft != scrollDraft(s) {
					anchor = scrollAnchor{}
				}
			}
			frame = RenderFrame(s, u, width, height)
			if anchor.height != 0 && frame.View != ViewOrchestration && frame.ConversationHeight > 0 {
				if scroll, ok := anchor.position(&u.cache.conversation, frame, previousWidth != width); ok && scroll != u.Scroll {
					u.Scroll = scroll
					frame = RenderFrame(s, u, width, height)
				}
			}
			if revealWork != 0 {
				if scroll := u.revealedScroll(frame, revealWork); scroll != u.Scroll {
					u.Scroll = scroll
					frame = RenderFrame(s, u, width, height)
				}
				revealWork = 0
			}
			if showChat && u.HistoryTop && frame.View != ViewOrchestration {
				u.Scroll = frame.ScrollMax
				frame = RenderFrame(s, u, width, height)
			}
			if c.ViewChanged != nil && frame.View != previousView {
				c.ViewChanged(frame.View)
			}
			if u.View != chosenView {
				chosenView = u.View
				if viewChanges != nil {
					// The UI is the sole producer. Coalesce unsent choices.
					select {
					case <-viewChanges:
					default:
					}
					viewChanges <- chosenView
				}
			}
			if u.Picker != nil {
				u.Picker.Offset = frame.PickerOffset
			}
			if u.Sheet != nil {
				u.Sheet.Offset = frame.SheetOffset
			}
			if showChat && !u.HistoryTop && frame.View != ViewOrchestration && previousView == frame.View && !detailsChanged && u.Scroll > 0 && previousWidth == width && previousHeight == height && (previousRows != frame.ConversationRows || previousStreaming != streaming) {
				// Preserve the first visible canonical row when incoming data or
				// the streaming pulse changes the available transcript height.
				u.Scroll = max(0, u.Scroll+frame.ConversationRows-previousRows-frame.ConversationHeight+previousConversationHeight)
				frame = RenderFrame(s, u, width, height)
			}
			if showChat && frame.View != ViewOrchestration {
				u.Scroll = min(u.Scroll, frame.ScrollMax)
			}
			if showChat && frame.View != ViewChat {
				u.OrchestrationScroll = frame.OrchestrationOffset
				u.cardUI.anchor = frame.first
			}
			if u.cardUI.selected != "" && frame.overlay.w == 0 {
				cardDetails.close(&u)
				reviews.lostFocus = true
			}
			u.MenuOffset = frame.MenuOffset
			if u.analysis != nil {
				if frame.SheetHeight > 0 {
					u.analysis.offset = frame.SheetOffset
				}
				if u.analysis.picker != nil {
					u.analysis.picker.Offset = frame.PickerOffset
				}
				previousWidth = -1
			} else if u.usageOpen() {
				previousWidth = -1
			} else {
				previousWidth, previousHeight, previousRows = width, height, frame.ConversationRows
				previousConversationHeight, previousStreaming = frame.ConversationHeight, streaming
				previousDraft = scrollDraft(s)
			}
			previousView = frame.View
			output := renderer.Draw(frame)
			if memory != nil {
				memory.measureRender(u, frame, &renderer)
			}
			if output != "" {
				if _, err := io.WriteString(c.Output, output); err != nil {
					return err
				}
			}
			if err := title.update(c.Output, s, u); err != nil {
				return err
			}
			if deadline := nextRender(s, u, frame.View); deadline.IsZero() {
				clock.Stop()
				tick = nil
			} else {
				clock.Reset(time.Until(deadline))
				tick = clock.C
			}
			dirty = false
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick:
			dirty = true
		case task := <-cardDetails.result:
			cardDetails.result = nil
			u.cardUI.request = task
			u.cardUI.detailOffset = 0
			dirty = true
		case msg := <-transfers:
			switch msg.Type {
			case "saved":
				notice("保存を開始しました", "")
			case "transfer-error":
				attachments.receive(msg)
				notice("ファイル転送に失敗しました。下書きは残っています。", "warning")
			default:
				attachments.receive(msg)
			}
			u.attachments = attachments.summary()
			dirty = true
		case <-disconnected:
			transfers, disconnected = nil, nil
			if len(attachments.pending) > 0 {
				attachments.pending = nil
				attachments.failed = true
				u.attachments = attachments.summary()
				notice("転送が中断されました。下書きは残っています。", "warning")
				dirty = true
			}
		case <-sizePoll:
		case _, ok := <-c.Resize:
			if !ok {
				c.Resize = nil
			}
		case <-changes:
			dirty = true
		case result := <-permissionEvents:
			if result.generation != permissionGeneration || result.generation != snapshot().Generation {
				if result.connection.Cancel != nil {
					result.connection.Cancel()
				}
				continue
			}
			permissionUnsupported = result.unsupported
			if result.disconnected {
				permissionConnection = permission.ControlConnection{}
				dirty = true
				continue
			}
			if result.snapshot != nil {
				m.setPermissions(result.generation, *result.snapshot)
			} else {
				permissionConnection = result.connection
				m.setPermissions(result.generation, result.connection.Initial)
			}
			dirty = true
		case failed := <-viewFailures:
			if failed == chosenView {
				notice("表示を切り替えましたが、次回の表示設定を保存できませんでした。", "warning")
				dirty = true
			}
		case result := <-files.events:
			// Revalidate scope/cursor before accepting asynchronous candidates.
			files.sync(snapshot(), &u, &editor)
			files.apply(result)
			dirty = true
		case _, ok := <-c.Updates:
			viewerDirty = true
			if !ok {
				c.Updates = nil
			}
			dirty = true
		case spend := <-spendUpdates:
			u.spendStatus = spend.status
			if spend.status == spendReady {
				u.Spend, u.spendUpdatedAt = spend.rows, spend.at
			}
			dirty = true
		case update := <-displayUpdates:
			if displayUI != nil && update.owner == displayUI {
				displayUI.accept(update)
				dirty = true
			}
		case reply := <-loginUpdates:
			loginUpdates = nil
			if login != nil {
				login.acceptCatalog(reply)
				u.Picker = login.picker
				dirty = true
			}
		case update := <-purposeUpdates:
			if purpose != nil && update.owner == purpose {
				purpose.accept(update)
				dirty = true
			}
		case result := <-analysisUpdates:
			if u.analysis == result.screen {
				u.analysis.accept(result, time.Now(), makeLayout(width, height).width)
				dirty = true
			}
		case result := <-results:
			if result.answerTo != "" && result.err == nil {
				if d := reviews.drafts[result.answerTo]; d != nil {
					d.sent = true
					d.input.Clear()
				}
			}
			u.HistoryLoading = false
			u.Busy = false
			if result.capabilities != nil {
				m.setCapabilities(result.capabilities)
			}
			u.Outbox = ""
			cancelJob = nil
			if result.historyEpoch != nil && *result.historyEpoch != m.HistoryEpoch() {
				dirty = true
				continue
			}
			if result.permissionGeneration != "" && result.permissionGeneration != snapshot().Generation {
				dirty = true
				continue
			}
			if result.permissionSnapshot != nil && result.err == nil {
				m.setPermissions(result.permissionGeneration, *result.permissionSnapshot)
			}
			if result.retry != nil {
				retry = result.retry
			}
			if canceledWaiting {
				if result.clipboard != nil {
					_ = result.clipboard.Close()
				}
			} else {
				if result.err != nil {
					if result.clipboard != nil {
						_ = result.clipboard.Close()
					}
					m.diagnostic(result.err)
					provider := ""
					if selected := snapshot().Selection; selected != nil {
						provider = selected.Provider
					}
					if result.errorProvider != "" {
						provider = result.errorProvider
					}
					text := usertext.Failure("", result.err.Error(), provider)
					var control *gateway.Error
					if result.permissionGeneration != "" && errors.As(result.err, &control) && control.Code == "stale_permission_control" {
						permissionReviewNeeded = true
						u.Notification = Notification{}
						dirty = true
						continue
					}
					var exportErr *ExportError
					if errors.As(result.err, &exportErr) {
						text = "export failed: " + exportErr.Error()
					}
					if result.stopStatus != "" {
						text = result.stopStatus
					}
					notice(text, "error")
					if result.retry != nil {
						if result.stopStatus == "" {
							u.Notification.Text = "受付を確認できません。"
						}
						u.Notification.Hint = "/retry で再送できます。"
					}
				} else if result.olderLoaded {
					u.Scroll += result.olderStep
					u.HistoryTop = result.transcriptTop
					if u.HistoryTop {
						u.Scroll = RenderFrame(snapshot(), u, width, height).ScrollMax
					}
					previousWidth = -1
					u.Notification = Notification{}
				} else if result.transcript != nil {
					u.Transcript = result.transcript
					if len(result.transcript.Entries) == 0 && !result.transcript.Newer {
						u.Transcript = nil
					}
					u.Scroll = 0
					u.HistoryTop = result.transcriptTop && u.Transcript != nil
					if result.transcriptTop && u.Transcript != nil {
						u.Scroll = RenderFrame(snapshot(), u, width, height).ScrollMax
					}
					previousWidth = -1
					u.Notification = Notification{}
				} else if result.picker != nil {
					u.Picker = result.picker
					u.Sheet = nil
					u.Notification = Notification{}
				} else if result.sheet != nil {
					u.Sheet = result.sheet
					u.Notification = Notification{}
				} else if result.clipboard != nil {
					err := writeClipboardFrom(c.Output, result.clipboard)
					_ = result.clipboard.Close()
					if err != nil {
						return err
					}
					notice(result.text, result.kind)
				} else if result.text != "" {
					notice(result.text, result.kind)
				} else {
					u.Notification = Notification{}
				}
			}
			dirty = true
		case key, ok := <-nextKeys(queued, c.Keys):
			if !ok {
				return nil
			}
			if key.Name == "detach" {
				detach()
				return nil
			}
			if u.usageOpen() {
				u.usageKey(key, frame)
				dirty = true
				continue
			}
			if !reviews.open() && !reviews.lostFocus && cardDetails.key(ctx, c, &u, frame, key) {
				dirty = true
				continue
			}
			if reviews.lostFocus || reviews.open() || (key.Name == "review" || key.Name == "workclick") && u.analysis == nil && purpose == nil && login == nil && displayUI == nil {
				shown := snapshot()
				if handled, answer := reviews.key(shown, &u, frame, key); handled {
					dirty = true
					if answer != nil {
						send(submission{generation: shown.Generation, inputs: []inbox.Input{*answer}, legacyReply: !shown.QuestionsSupported})
					}
					continue
				}
			}
			if key.Name == "workclick" {
				if desktopLinks {
					if url := u.linkClick(frame, key); url != "" {
						if !requestDesktopURL(url) {
							notice("リンクを開けませんでした", "warning")
							dirty = true
						}
						continue
					}
				}
				if id := u.workClick(frame, key); id != 0 && u.toggleWork(id) {
					revealWork, dirty = id, true
				}
				continue
			}
			dirty = true
			if displayUI != nil {
				if displayUI.key(key, frame.Width, frame.View == ViewSplit, height) {
					displayUI.cancel()
					displayUI = nil
					u.Picker = nil
				}
				u.displayNames = display.config.ModelNames
				u.displayRouteMarks = display.config.RouteMarks
				if u.splitConfig.HideWorkHistory != display.config.HideWorkHistory {
					u.ToolDetails = false
				}
				u.splitConfig = display.config
				continue
			}
			if purpose != nil {
				if purpose.key(key, height) {
					purpose.cancel()
					u.Picker = purpose.returnPicker(c, snapshot())
					purpose = nil
				}
				continue
			}
			if login != nil {
				action, e := login.key(ctx, key, c.Connections)
				if action == "delete" {
					e = login.removeConnection(ctx, c, snapshot(), &u, &display)
					if e == nil {
						focusProvider = ""
					}
					action = ""
				}
				if action == "fetch" {
					loginUpdates = login.fetch(ctx, c.Connections)
					action = ""
				} else if login.models.cancel == nil {
					loginUpdates = nil
				}
				if action == "added" {
					if login.back != nil && login.back.Kind == "model" {
						updateRegistered(login.back, login.profile)
					}
					action = ""
				}
				u.Picker = login.picker
				if e != nil {
					u.Picker.Hint = SafeText(e.Error())
					continue
				}
				if action == "" {
					continue
				}
				back := login.back
				if action == "saved" && login.profile != nil {
					if sel, err := login.profile.Selection(); err == nil {
						focusProvider = sel.Provider
					}
				}
				login.reset()
				login, u.Picker = nil, nil
				if action == "cancel" {
					u.Picker = back
					continue
				}
				if action != "saved" {
					if c.Login == nil {
						notice("この端末からはログインできません", "warning")
						continue
					}
					e = c.Login(ctx, action)
					renderer = Renderer{}
					previousWidth = -1
					if e != nil {
						notice(e.Error(), "warning")
						continue
					}
					if c.OnLogin != nil {
						c.OnLogin(action)
					}
				}
				if c.Connections == nil && m.Snapshot().Selection == nil {
					notice("ログイン処理が完了しました。", "")
					continue
				}
				connectionSaved = action == "saved"
				editor.replace("/model refresh")
				queued <- Key{Name: "enter"}
				continue
			}
			if p := u.analysis; p != nil {
				format, close := p.key(key, frame)
				switch {
				case close:
					p.cancel()
					u.analysis = nil
				case format != "":
					exportAnalysis(format)
				}
				continue
			}
			s := snapshot()
			u.Input, u.Pasted = editor.Text(), editor.Pasted
			files.sync(s, &u, &editor)
			wheel := key.Name == "wheelup" || key.Name == "wheeldown"
			if wheel {
				// Wheel reports never interact with approval/model/file pickers,
				// private inputs or the composer. Only the hovered history pane
				// scrolls; synthetic keyboard-only tests may omit coordinates.
				if key.Paste || u.Picker != nil || u.Sheet != nil {
					continue
				}
				if key.MouseY != 0 {
					if frame.overSplitWork(key.MouseX, key.MouseY) || frame.View == ViewOrchestration && key.MouseY > frame.OrchestrationY && key.MouseY <= frame.OrchestrationY+frame.OrchestrationHeight {
						delta := 3
						if key.Name == "wheelup" {
							delta = -delta
						}
						u.OrchestrationScroll = min(frame.OrchestrationMax, max(0, u.OrchestrationScroll+delta))
						continue
					}
					if !frame.overHistory(key.MouseX, key.MouseY) {
						continue
					}
				}
				if key.Name == "wheelup" {
					key.Name = "pageup"
				} else {
					key.Name = "pagedown"
				}
			}
			// Selection belongs to the composer, including when slash completion is open.
			if (u.Picker == nil || u.Picker.Kind == "file") && u.Sheet == nil && !key.Paste {
				if key.Name == "selectall" || key.Name == "escape" && editor.Selected {
					if u.Picker != nil && u.Picker.Kind == "file" {
						files.dismissed, files.hasDismissed = files.mention, true
						files.close(&u)
					}
					editor.Apply(key)
					complete.resetMenu(&u)
					continue
				}
				if editor.Selected {
					switch key.Name {
					case "up", "down":
						editor.Apply(key)
						continue
					case "pageup", "pagedown", "historyhome", "historyend":
						editor.Selected = false
					}
				}
			}
			if key.Name == "escape" && !key.Paste && u.Picker == nil && u.Sheet == nil && !editor.Pasted && len(menuOptions(s, u)) > 0 {
				editor.Clear()
				complete.resetMenu(&u)
				continue
			}
			if files.key(key, &u, &editor, width, height) {
				continue
			}
			if !key.Paste && u.Sheet != nil {
				if key.Name == "escape" || key.Name == "enter" {
					u.Sheet = nil
					continue
				}
				if key.Name == "pageup" || key.Name == "pagedown" {
					delta := max(1, frame.SheetHeight)
					if key.Name == "pageup" {
						delta = -delta
					}
					u.Sheet.Offset = max(0, u.Sheet.Offset+delta)
					continue
				}
			}
			if !key.Paste && u.Picker != nil && !u.Busy {
				p := u.Picker
				if p.Kind == "model" && p.localModels &&
					(strings.EqualFold(key.Text, "r") || key.Name == "enter" && p.Selection >= len(p.Catalog.Models)) {
					dlg, err := catalogFor(c.Connections, p)
					if err != nil {
						p.Hint = SafeText(err.Error())
						continue
					}
					login = dlg
					loginUpdates = login.fetch(ctx, c.Connections)
					u.Picker = login.picker
					continue
				}
				move := func(delta int) {
					if p.CopyOlder && delta > 0 && p.Selection+delta >= len(p.Options)-1 {
						// Rendering updates Offset on the event loop. Detach the
						// picker value before the background loader copies it.
						picker := *p
						start("以前の発言を読み込み中", func(ctx context.Context) commandResult {
							older, err := loadOlderPublicPicker(ctx, c.Client, c.ID, &picker, delta)
							return commandResult{picker: older, err: err}
						})
					} else {
						p.move(delta)
					}
				}
				if p.Kind == "copy" && strings.EqualFold(key.Text, "l") {
					u.Picker = nil
					start("最新の応答をコピー中", func(ctx context.Context) commandResult {
						return clipboardTextResult(LastResponseText(ctx, c.Client, c.ID, p.CopyThrough))
					})
					continue
				}
				if p.Kind == "copy" && (key.Text == " " || key.Name == "space") {
					p.toggleCopy()
					continue
				}
				switch key.Name {
				case "escape":
					reviews.rememberPermission(p)
					if p.back != nil || p.Kind == "fast" {
						u.Picker = p.back
					} else if p.Kind == "effort" {
						var current *sessionstore.RuntimeSelection
						if s.Selection != nil && s.Selection.Provider == p.Provider {
							current = s.Selection
						}
						u.Picker = modelPicker(p.Catalog, current, p.ToolBridge)
						u.Picker.Revision = p.Revision
						u.Picker.Provider = p.Provider
						u.Picker.Providers = p.Providers
						u.Picker.Hint = p.Hint
					} else if p.Kind == "model" && len(p.Providers) > 1 {
						u.Picker = providerPicker(p.Providers, s.Selection)
						u.Picker.Revision = p.Revision
					} else {
						u.Picker = nil
					}
					continue
				case "up", "down", "tab":
					delta := 1
					if key.Name == "up" {
						delta = -1
					}
					move(delta)
					continue
				case "pageup", "pagedown":
					delta := max(1, height/3-2)
					if key.Name == "pageup" {
						delta = -delta
					}
					move(delta)
					continue
				case "enter":
					if len(p.Options) == 0 {
						continue
					}
					if p.Kind == "work-history" {
						id := p.workRows[p.Selection]
						u.Picker = nil
						if u.toggleWork(id) {
							revealWork = id
						} else {
							notice("作業履歴を開き直してください", "warning")
						}
						continue
					}
					commit := func(m modelcatalog.Model, effort llm.ReasoningEffort, fast bool) {
						if c.SelectModel == nil || s.Selection == nil {
							notice("この会話ではモデルを切り替えられません。", "warning")
							return
						}
						selected := sessionstore.RuntimeSelection{Version: 1, RequestID: uuid.New().String(), Provider: p.Provider, Model: m.ID, Name: m.Name, Effort: effort, ContextWindow: m.ContextWindow, Fast: fast}
						generation, revision := s.Generation, p.Revision
						u.Picker = nil
						start("モデルの選択を送信中", func(ctx context.Context) commandResult {
							return commandResult{err: c.SelectModel(ctx, generation, revision, selected)}
						})
					}
					if p.Kind == "copy" {
						u.Picker = nil
						start("選んだ発言をコピー中", func(ctx context.Context) commandResult {
							if p.copyAll() {
								return clipboardResult(prepareConversationCopy(ctx, c.Client, c.ID, p.CopyThrough, true))
							}
							return clipboardTextResult(CopyMessagesText(ctx, c.Client, c.ID, p.copySelection()))
						})
						continue
					}
					if p.permissionSelection != nil {
						// The host snapshot may have advanced between drawing and Enter.
						if refreshPermissions(s) {
							continue
						}
						if p.Kind == "permissions" && p.Selection < len(permissionModes) && permissionModes[p.Selection] == s.Permissions.Mode {
							u.Picker = nil
							continue
						}
						if permissionGeneration != s.Generation || permissionConnection.Request == nil {
							notice("権限の管理に接続できません。しばらくしてから再度お試しください", "warning")
							continue
						}
					}
					if p.Kind == "permissions" && p.Selection < len(permissionModes) {
						mode := permissionModes[p.Selection]
						request := permissionConnection.Request
						u.Picker = nil
						start("権限を変更中", func(ctx context.Context) commandResult {
							out, err := request(ctx, permission.ControlRequest{Action: "set_mode", Expected: p.permissionSelection.Revision, Mode: mode})
							return commandResult{permissionGeneration: s.Generation, text: "権限を変更しました: " + mode.Label(), err: err, permissionSnapshot: &out.Snapshot}
						})
						continue
					}
					if p.permissionSelection != nil {
						if p.Kind == "permissions" {
							if op, ok := p.permissionSelection.operationAt(p.Selection); ok {
								u.Picker = reviews.approval(s, op)
								continue
							}
						}
						request := permissionConnection.Request
						action := permissionControlAction(p)
						status := "操作を拒否しました。"
						switch action.Action {
						case "remember":
							status = "この会話と配下で、今後も同じ操作を許可します。"
						case "forget":
							status = "この会話と配下の「今後も許可」を解除しました。"
						case "decide":
							if action.Allow {
								status = "今回だけ許可しました。"
							}
						default:
							continue
						}
						u.Picker = nil
						start("権限の操作を送信中", func(ctx context.Context) commandResult {
							out, err := request(ctx, action)
							return commandResult{permissionGeneration: s.Generation, text: status, err: err, permissionSnapshot: &out.Snapshot}
						})
						continue
					}
					if p.Kind == "session-action" {
						u.Picker = nil
						if p.Selection != 0 {
							continue
						}
						if p.Commands[0] == "/detach" {
							detach()
							return nil
						}
						start("会話を再開中", func(ctx context.Context) commandResult {
							_, err := c.Client.Open(ctx, host.Resume, c.ID)
							var reply *gateway.Error
							if errors.As(err, &reply) && reply.Code == "writer_owned" {
								return commandResult{text: "この会話は使用中のため、再開できませんでした。", kind: "warning"}
							}
							return commandResult{text: "会話を再開しました。", err: err}
						})
						continue
					}
					if p.Kind == "command" {
						chosen := p.Commands[p.Selection]
						u.Picker = nil
						editor.replace(chosen)
						queued <- Key{Name: "enter"}
						continue
					}
					if p.Kind == "view" {
						chosen := p.Views[p.Selection]
						if chosen == ViewSplit && width < 120 {
							notice("Split requires 120 columns", "warning")
							continue
						}
						u.View, u.Picker = chosen, nil
						previousWidth = -1
						continue
					}
					if p.Kind == "provider" {
						if p.Selection >= len(p.Providers) {
							if p.Selection == p.versionIndex && c.ModelVersions != nil {
								start("表示する世代を確認中", func(ctx context.Context) commandResult {
									value, _, _, err := c.ModelVersions(ctx, "")
									if err != nil {
										return commandResult{err: err}
									}
									q := commandPicker("表示するモデルの世代", []string{"最新版のみ", "すべての世代"}, []string{"/model versions latest", "/model versions all"})
									q.back = p
									if value == "all" {
										q.Selection = 1
									}
									q.applied = q.Selection + 1
									return commandResult{picker: q}
								})
							} else {
								u.Picker = nil
								editor.replace("/model refresh")
								queued <- Key{Name: "enter"}
							}
							continue
						}
						b := p.Providers[p.Selection]
						if (b.ID == purposeMenuID || b.ID == purposeApplyID) && c.PurposeSettings != nil {
							purpose = newPurposeEditor(ctx, c, p, s, purposeUpdates)
							if b.ID == purposeApplyID {
								purpose.quick = true
								purpose.load()
								purpose.redraw()
							}
							u.Picker = purpose.picker
							continue
						}
						if c.Connections != nil && (b.ID == addCompatible || b.ID == configureGo) {
							openLogin(b.ID)
							continue
						}
						current := s.Selection
						start(b.Name+" のモデル一覧を取得中…", func(ctx context.Context) commandResult {
							catalog := b.Catalog
							if c.ProviderCatalog != nil {
								var e error
								catalog, e = c.ProviderCatalog(ctx, b.ID, b.Availability != "available")
								if e != nil {
									return commandResult{err: e, errorProvider: b.ID}
								}
							}
							var selected *sessionstore.RuntimeSelection
							if current != nil && current.Provider == b.ID {
								selected = current
							}
							next := modelPicker(catalog, selected, b.Tools)
							next.Provider = b.ID
							next.capability(modelcatalog.Capabilities{Tools: b.Tools, ToolBridge: b.ToolBridge})
							next.Providers = p.Providers
							next.Revision = p.Revision

							next.back = p
							next.withModelActions(c.Connections)
							result := commandResult{picker: next}
							if c.RuntimeCapabilities != nil {
								result.capabilities, _ = c.RuntimeCapabilities(ctx)
							}
							return result
						})
						continue
					}
					chooseFast := func(m modelcatalog.Model, effort llm.ReasoningEffort) {
						if m.AllowsFast(p.Provider) {
							u.Picker = p.fast(m, effort, s.Selection)
						} else {
							commit(m, effort, false)
						}
					}
					if p.Kind == "model" {
						if chosen := p.Catalog.Models[p.Selection]; chosen.EffortUnknown || chosen.SupportsEffort != nil && !*chosen.SupportsEffort {
							// The catalog names no Unreal effort: the request
							// carries no reasoning effort, so no effort step.
							chooseFast(chosen, "")
							continue
						}
						u.Picker = p.effort(s.Selection)
						if p.back != nil {
							u.Picker.back = p
						}
						continue
					}
					if p.Kind == "response-export" {
						choice := p.Responses[p.Selection]
						u.Picker = nil
						start("応答を書き出し中", func(ctx context.Context) commandResult {
							path, err := ExportResponse(ctx, c.Client, c.ID, choice, c.ExportDirectory)
							return commandResult{text: "書き出しました　" + path, err: err}
						})
						continue
					}
					if p.Kind == "effort" {
						chooseFast(p.Model, p.selectedEffort())
						continue
					}
					if p.Kind == "fast" {
						commit(p.Model, p.Effort, p.Selection == 1)
						continue
					}
				}
			}
			if key.Name == "cancel" {
				if u.Busy {
					if cancelJob != nil {
						cancelJob()
					}
					canceledWaiting = true
					u.Outbox = ""
					notice("待機を中止しました。依頼は受付済みの可能性があります。", "warning")
					continue
				}
				editor.Clear()
				complete.resetMenu(&u)
				u.Sheet = nil
				u.Picker = nil
				stopSession(inbox.StopHard)
				continue
			}
			// A file completion edits the composer. Other pickers and sheets
			// own their input, even while waiting for a new page.
			if u.Sheet != nil || u.Picker != nil && u.Picker.Kind != "file" {
				continue
			}
			if key.Name == "workpicker" && !key.Paste && !u.Busy {
				if p := u.workPicker(frame); p != nil {
					u.Picker = p
				} else if u.splitConfig.HideWorkHistory {
					notice("/display でチャットの作業履歴を表示できます", "")
				} else if u.ToolDetails {
					notice("Ctrl+O で作業をまとめて表示できます", "")
				} else {
					notice("画面内に開閉できる作業履歴がありません", "")
				}
				continue
			}
			// Ctrl+O switches the conversation's tool calls between grouped
			// chips and one line per call.
			if key.Name == "tooldetails" {
				u.ToolDetails = !u.ToolDetails
				continue
			}
			// Home/End retain composer semantics while editing. Ctrl+Home/End
			// always navigate history, and plain Home/End do so on empty input.
			if !key.Paste && (key.Name == "historyhome" || key.Name == "home" && editor.Text() == "") {
				if u.View.effective(width) == ViewOrchestration {
					u.OrchestrationScroll = 0
					continue
				}
				u.HistoryTop = true
				if s.LazyHistory && s.OlderDropped && !u.Busy {
					u.HistoryLoading = true
					startHistory("古い履歴を読み込み中", func(ctx context.Context, epoch uint64) commandResult {
						for {
							if err := m.loadOlder(ctx, c.Client.(BackwardReader), epoch); err != nil {
								return commandResult{err: err}
							}
							m.mu.Lock()
							older := m.state.OlderDropped
							m.mu.Unlock()
							if !older {
								break
							}
							if err := ctx.Err(); err != nil {
								return commandResult{err: err}
							}
						}
						return commandResult{olderLoaded: true, transcriptTop: true}
					})
				} else if s.OlderDropped && !u.Busy {
					startHistory("会話の先頭を読み込み中", func(ctx context.Context, _ uint64) commandResult {
						page, err := loadTranscriptPage(ctx, c.Client, c.ID, 0, s.After, false)
						return commandResult{transcript: page, transcriptTop: true, err: err}
					})
				} else {
					u.Scroll = frame.ScrollMax
				}
				continue
			}
			if !key.Paste && (key.Name == "historyend" || key.Name == "end" && editor.Text() == "") {
				if u.View.effective(width) == ViewOrchestration {
					u.OrchestrationScroll = frame.OrchestrationMax
					continue
				}
				returnToLatest()
				continue
			}
			// Some terminals synthesize arrows for a wheel in an alternate screen.
			// Empty-composer arrows scroll a line; command completion keeps its keys.
			lineScroll := !key.Paste && editor.Text() == "" && (key.Name == "up" || key.Name == "down")
			if lineScroll {
				if key.Name == "up" {
					key.Name = "pageup"
				} else {
					key.Name = "pagedown"
				}
			}
			scrollStep := max(1, frame.ConversationHeight)
			if wheel {
				scrollStep = 3
			} else if lineScroll {
				scrollStep = 1
			}
			if key.Name == "pageup" {
				u.HistoryTop = false
				if u.View.effective(width) == ViewOrchestration {
					step := max(1, frame.pageRows)
					if wheel || lineScroll {
						step = scrollStep
					}
					u.OrchestrationScroll = max(0, u.OrchestrationScroll-step)
					continue
				}
				step := scrollStep
				older, boundary := s.OlderDropped, sessionstore.Sequence(0)
				if len(s.Entries) > 0 {
					boundary = s.Entries[0].Sequence
				}
				if u.Transcript != nil {
					older, boundary = u.Transcript.Older, u.Transcript.First
				}
				if u.Transcript == nil && s.LazyHistory && u.Scroll+step >= frame.ScrollMax && older && !u.Busy {
					u.Scroll = min(frame.ScrollMax, u.Scroll+step)
					u.HistoryLoading = true
					startHistory("古い履歴を読み込み中", func(ctx context.Context, epoch uint64) commandResult {
						err := m.loadOlder(ctx, c.Client.(BackwardReader), epoch)
						return commandResult{olderLoaded: true, olderStep: step, err: err}
					})
				} else if u.Scroll >= frame.ScrollMax && older && boundary > 1 && !u.Busy {
					startHistory("以前の会話を読み込み中", func(ctx context.Context, _ uint64) commandResult {
						page, err := loadTranscriptPage(ctx, c.Client, c.ID, boundary, s.After, true)
						return commandResult{transcript: page, err: err}
					})
				} else {
					u.Scroll = min(frame.ScrollMax, u.Scroll+step)
				}
				continue
			}
			if key.Name == "pagedown" {
				u.HistoryTop = false
				if u.View.effective(width) == ViewOrchestration {
					step := max(1, frame.pageRows)
					if wheel || lineScroll {
						step = scrollStep
					}
					u.OrchestrationScroll = min(frame.OrchestrationMax, u.OrchestrationScroll+step)
					continue
				}
				if u.Scroll == 0 && u.Transcript != nil && u.Transcript.Last < s.After && !u.Busy {
					boundary := u.Transcript.Last
					startHistory("続きの会話を読み込み中", func(ctx context.Context, _ uint64) commandResult {
						page, err := loadTranscriptPage(ctx, c.Client, c.ID, boundary, s.After, false)
						return commandResult{transcript: page, transcriptTop: true, err: err}
					})
				} else {
					wasScrolled := u.Scroll > 0
					u.Scroll = max(0, u.Scroll-scrollStep)
					if u.Scroll == 0 && (u.Transcript == nil && wasScrolled || u.Transcript != nil && u.Transcript.Last >= s.After) {
						returnToLatest()
					}
				}
				continue
			}
			if key.Name == "up" || key.Name == "down" {
				if !key.Paste {
					delta := 1
					if key.Name == "up" {
						delta = -1
					}
					complete.move(&editor, s, &u, delta)
				}
				continue
			}
			if key.Name == "tab" {
				complete.apply(&editor, s, &u)
				continue
			}
			if key.Name == "backspace" && !key.Paste && editor.Text() == "" && attachments.removeLast() {
				u.attachments = attachments.summary()
				continue
			}
			if key.Paste && desktop == nil {
				// Files dragged onto the terminal arrive as Windows paths; the
				// sandbox has them in its drop directory once they were sent.
				var missing []string
				key.Text, missing = mapDroppedPaths(key.Text, DropDirectory())
				if len(missing) > 0 {
					notice("転送を確認できません。ファイルを端末にドロップするか、Windows 側の転送コマンドで送ってください。 "+strings.Join(missing, "、"), "warning")
				}
			}
			if key.Name != "enter" {
				before, pasted := editor.Text(), editor.Pasted
				editor.Apply(key)
				if editor.Text() != before || editor.Pasted != pasted {
					complete.resetMenu(&u)
				}
				continue
			}
			if editor.continuesLine() {
				editor.Apply(Key{Name: "backspace"})
				editor.Apply(Key{Text: "\n"})
				continue
			}
			if u.Busy {
				notice("処理結果を待っています。", "warning")
				continue
			}
			u.Notification = Notification{}
			if u.MenuSelection < 0 {
				notice("子を選び直してください。", "warning")
				continue
			}
			if candidate, ok := selectedCommand(s, u); ok {
				if candidate.Args == requiredArguments {
					editor.replace(commandPrefix(candidate))
					complete.resetMenu(&u)
					continue
				}
				editor.replace(candidate.Name)
			}
			complete.resetMenu(&u)
			line := editor.Expanded()
			_, isCommand := submittedCommand(line)
			if !isCommand {
				if len(attachments.pending) > 0 {
					notice("添付ファイルを転送中です。完了後に送信してください。", "")
					continue
				}
				if attachments.failed {
					attachments.failed = false
					notice("転送できなかったファイルがあります。再度ドロップするか、Enterで残りを送信します。", "warning")
					continue
				}
				line = attachments.submit(line)
				u.attachments = ""
			}
			editor.Clear()
			if strings.TrimSpace(line) == "" {
				continue
			}
			// A new submission with an empty queue is a fresh interaction.
			// Do not suppress unrelated prompts for the rest of the session.
			if len(s.Permissions.Pending) == 0 {
				permissionReviewNeeded = false
			}
			command, registered := submittedCommand(line)
			if !registered {
				payload, _ := json.Marshal(line)
				send(submission{generation: s.Generation, inputs: []inbox.Input{{ID: inbox.ID(uuid.New().String()), Kind: inbox.InputExternal, Payload: payload}}})
				continue
			}
			line = command
			parts := strings.Fields(line)
			if len(parts) >= 2 && parts[0] == "/model" && parts[1] == "versions" {
				want := ""
				if len(parts) == 3 {
					want = parts[2]
				}
				if len(parts) > 3 || want != "" && want != "latest" && want != "all" {
					notice("usage: /model versions [latest | all]", "warning")
					continue
				}
				start("モデルの世代を確認中", func(ctx context.Context) commandResult {
					if c.ModelVersions == nil {
						return commandResult{text: "model versions unavailable in this host", kind: "warning"}
					}
					value, path, problem, err := c.ModelVersions(ctx, want)
					if err != nil {
						return commandResult{text: err.Error(), kind: "error"}
					}
					text := "model versions: " + value
					if path != "" {
						text += " (" + path + ")"
					}
					if problem != "" {
						text += "\nmodel-versions.json が読めません（latest として扱います）: " + problem
					}
					return commandResult{text: text}
				})
				continue
			}
			switch parts[0] {
			case "/permissions":
				if len(parts) != 1 {
					notice("usage: /permissions (choose and confirm interactively)", "warning")
					continue
				}
				permissionReviewNeeded = false
				u.Picker, u.Sheet = permissionPicker(s), nil
			case "/view":
				if len(parts) == 1 {
					u.Picker, u.Sheet = viewPicker(u.View, width), nil
					continue
				}
				if len(parts) != 2 || parts[1] != string(ViewChat) && parts[1] != string(ViewOrchestration) && parts[1] != string(ViewSplit) {
					notice("usage: /view [chat | orchestration | split]", "warning")
					continue
				}
				chosen := ViewMode(parts[1])
				if chosen == ViewSplit && width < 120 {
					notice("Split requires 120 columns; use /view chat or /view orchestration", "warning")
					continue
				}
				u.View, u.Sheet, u.Picker = chosen, nil, nil
				previousWidth = -1
			case "/display":
				if c.DisplayFile != "" {
					display = loadDisplay(c.DisplayFile)
					u.displayNames = display.config.ModelNames
					u.displayRouteMarks = display.config.RouteMarks
					u.splitConfig = display.config
				}
				if len(parts) == 1 {
					displayUI = newDisplayDialog(ctx, c, &display, snapshot(), displayUpdates)
					u.Picker, u.Sheet = displayUI.picker, nil
					continue
				}
				if parts[1] == "width" || parts[1] == "chat" || parts[1] == "gap" || parts[1] == "work" {
					kind := parts[1]
					if kind == "width" {
						kind = "work"
					}
					lo, hi := splitPartRange(kind)
					usage := fmt.Sprintf("usage: /display %s N|+|-|%s", parts[1], map[string]string{"chat": "auto|default", "gap": "auto", "work": "auto|default"}[kind])
					if len(parts) != 3 {
						notice(usage, "warning")
						continue
					}
					fits := func() bool {
						_, _, _, fb := resolveSplitWidths(frame.Width, display.config)
						return !fb
					}
					apply := func(changed string, err error) {
						u.splitConfig = display.config
						if err != nil {
							notice(err.Error(), "warning")
							return
						}
						if !fits() {
							notice(changed+": この画面の幅では入らないので既定の幅で表示します", "warning")
						} else {
							notice(changed, "")
						}
						previousWidth = -1
					}
					switch parts[2] {
					case "auto":
						changed, err := display.setSplitAuto(c.DisplayFile, kind, frame.Width, frame.View == ViewSplit)
						apply(changed, err)
					case "default":
						if kind == "gap" {
							notice(usage, "warning")
							continue
						}
						changed, err := display.setSplitDefault(c.DisplayFile, kind)
						apply(changed, err)
					case "+", "-":
						if frame.View != ViewSplit {
							notice(kind+" can only be adjusted in Split view", "warning")
							continue
						}
						actualChat, actualGap, actualWork, _ := resolveSplitWidths(frame.Width, display.config)
						actual := map[string]int{"chat": actualChat, "gap": actualGap, "work": actualWork}[kind]
						target := actual + 4
						if parts[2] == "-" {
							target = actual - 4
						}
						if parts[2] == "+" && target > hi {
							notice(fmt.Sprintf("cannot widen %s further (maximum %d)", kind, hi), "warning")
							continue
						}
						if target < lo {
							target = lo
						}
						if target > hi {
							target = hi
						}
						if target == actual {
							if parts[2] == "-" {
								notice(fmt.Sprintf("cannot narrow %s further", kind), "warning")
							} else {
								notice(fmt.Sprintf("cannot widen %s further on this screen", kind), "warning")
							}
							continue
						}
						changed, err := display.setSplitColumns(c.DisplayFile, kind, target)
						apply(changed, err)
					default:
						n, err := strconv.Atoi(parts[2])
						if err != nil || n < lo || n > hi {
							notice(fmt.Sprintf("display %s must be an integer from %d to %d", kind, lo, hi), "warning")
							continue
						}
						changed, err := display.setSplitColumns(c.DisplayFile, kind, n)
						apply(changed, err)
					}
					continue
				}
				if parts[1] == "route" {
					if len(parts) < 3 || len(parts) > 4 {
						notice("usage: /display route PROVIDER [MARK]", "warning")
						continue
					}
					mark := ""
					if len(parts) == 4 {
						mark = parts[3]
						if msg := displayRouteErr(mark); msg != "" {
							notice(msg, "warning")
							continue
						}
					}
					changed, err := display.setRouteMark(c.DisplayFile, parts[2], mark)
					u.displayNames = display.config.ModelNames
					u.displayRouteMarks = display.config.RouteMarks
					u.splitConfig = display.config
					if err != nil {
						notice(err.Error(), "warning")
						continue
					}
					notice(changed, "")
					previousWidth = -1
					continue
				}
				if parts[1] != "name" || len(parts) < 3 || len(parts) > 4 {
					notice("usage: /display name MODEL [NAME]", "warning")
					continue
				}
				name := ""
				if len(parts) == 4 {
					name = parts[3]
					if msg := displayNameErr(name); msg != "" {
						notice(msg, "warning")
						continue
					}
				}
				changed, err := display.setModelName(c.DisplayFile, parts[2], name)
				u.displayNames = display.config.ModelNames
				u.displayRouteMarks = display.config.RouteMarks
				u.splitConfig = display.config
				if err != nil {
					notice(err.Error(), "warning")
					continue
				}
				notice(changed, "")
				previousWidth = -1
			case "/export":
				if len(parts) > 2 || len(parts) == 2 && parts[1] != "last" && parts[1] != "all" && parts[1] != "pick" {
					notice("usage: /export [last | all | pick]", "warning")
					continue
				}
				if len(parts) == 1 {
					u.Picker, u.Sheet = exportMenu(), nil
					continue
				}
				through := s.After
				if parts[1] == "pick" {
					start("応答を読み込み中", func(ctx context.Context) commandResult {
						through, err := exportBoundary(ctx, c.Client, c.ID, through)
						if err != nil {
							return commandResult{err: err}
						}
						picker, err := loadExportPicker(ctx, c.Client, c.ID, through)
						return commandResult{picker: picker, err: err}
					})
					continue
				}
				all := parts[1] == "all"
				start("会話を書き出し中", func(ctx context.Context) commandResult {
					through, err := exportBoundary(ctx, c.Client, c.ID, through)
					if err != nil {
						return commandResult{err: err}
					}
					var path string
					if all {
						path, err = ExportConversation(ctx, c.Client, c.ID, through, c.ExportDirectory)
					} else {
						path, err = ExportLastResponse(ctx, c.Client, c.ID, through, c.ExportDirectory)
					}
					return commandResult{text: "書き出しました　" + path, err: err}
				})
			case "/copy":
				if len(parts) > 2 || len(parts) == 2 && parts[1] != "last" && parts[1] != "all" {
					notice("usage: /copy [all | last]", "warning")
					continue
				}
				if len(parts) == 1 {
					u.Sheet = nil
					through := s.After
					start("発言を読み込み中", func(ctx context.Context) commandResult {
						through, err := exportBoundary(ctx, c.Client, c.ID, through)
						if err != nil {
							return commandResult{err: err}
						}
						picker, err := loadCopyPicker(ctx, c.Client, c.ID, through)
						return commandResult{picker: picker, err: err}
					})
					continue
				}
				last := len(parts) == 2 && parts[1] == "last"
				through := s.After
				start("発言をコピー中", func(ctx context.Context) commandResult {
					through, err := exportBoundary(ctx, c.Client, c.ID, through)
					if err != nil {
						return commandResult{err: err}
					}
					if last {
						return clipboardTextResult(LastResponseText(ctx, c.Client, c.ID, through))
					}
					return clipboardResult(prepareConversationCopy(ctx, c.Client, c.ID, through, true))
				})
			case "/usage":
				u.Sheet = &Sheet{usage: true}
			case "/help":
				u.Sheet = helpSheet(u.Theme, height < 20)
			case "/model":
				if len(parts) > 2 || len(parts) == 2 && parts[1] != "refresh" {
					notice("usage: /model [refresh]", "warning")
					continue
				}
				current := s.Selection
				refresh := len(parts) == 2
				fetch := c.ModelCatalog
				if refresh && c.RefreshModelCatalog != nil {
					fetch = c.RefreshModelCatalog
				}
				focusID, saved := focusProvider, connectionSaved
				focusProvider, connectionSaved = "", false
				start("モデル一覧を取得中…", func(ctx context.Context) commandResult {
					selectionSnapshot := s
					if current == nil {
						// A startup command can precede the first subscription.
						// Wait for its canonical namespace rather than inventing one.
						select {
						case <-initialSync:
						case <-ctx.Done():
							return commandResult{err: ctx.Err()}
						}
						selectionSnapshot = m.Snapshot()
						current = selectionSnapshot.Selection
					}
					loadCatalog := func() modelcatalog.Catalog {
						catalog := modelcatalog.Catalog{Problem: "catalog unavailable"}
						if fetch != nil {
							var err error
							catalog, err = fetch(ctx)
							if err != nil {
								m.diagnostic(err)
								catalog = modelcatalog.Catalog{Problem: "catalog unavailable"}
							}
						}
						if !catalog.Available && catalog.ProblemCode != "" {
							m.diagnostic(errors.New("catalog_unavailable: " + catalog.ProblemCode))
						}
						return catalog
					}
					// Explicit refresh performs rediscovery before listing providers.
					// Otherwise only a direct model picker needs the active catalog.
					var catalog modelcatalog.Catalog
					if refresh {
						catalog = loadCatalog()
					}
					var providers []modelcatalog.Provider
					if c.ProviderCatalogs != nil {
						var err error
						providers, err = c.ProviderCatalogs(ctx)
						if err != nil {
							return commandResult{err: err}
						}
						if c.Connections != nil {
							providers = connectionChoices(providers)
						}
						if c.PurposeSettings != nil {
							providers = purposeMenu(ctx, c, selectionSnapshot, providers)
						}
					}
					var p *Picker
					if c.ProviderCatalogs != nil && (c.PurposeSettings != nil || len(providers) > 1 || current != nil && buildfeatures.Disabled(current.Provider)) {
						p = providerPicker(providers, current)
					} else {
						if !refresh {
							catalog = loadCatalog()
						}
						if len(providers) == 1 {
							p = modelPicker(catalog, current, providers[0].Tools)
							p.capability(modelcatalog.Capabilities{Tools: providers[0].Tools, ToolBridge: providers[0].ToolBridge})
						} else {
							p = modelPicker(catalog, current, m.toolBridgeEnabled())
						}
					}
					if p.Kind == "provider" {
						p.withProviderActions(c)
						if focusID != "" {
							for i, v := range p.Providers {
								if v.ID == focusID {
									p.Selection = i
									break
								}
							}
						}
					}
					if saved && p.Hint == "" {
						p.Hint = "接続設定を保存しました。"
					}
					if selectionSnapshot.PendingSelection != nil {
						p.Revision = selectionSnapshot.PendingSelection.Revision
					}
					result := commandResult{picker: p}
					if c.RuntimeCapabilities != nil {
						result.capabilities, _ = c.RuntimeCapabilities(ctx)
					}
					return result
				})
			case "/analyze":
				u.analysis = openAnalysis(ctx)
			case "/resume", "/detach":
				if len(parts) != 1 {
					notice("usage: "+parts[0], "warning")
					continue
				}
				u.Picker = sessionActionPicker(parts[0], c.ID)
			case "/retry":
				switch {
				case len(parts) != 1:
					notice("usage: /retry", "warning")
				case retry == nil:
					notice("再送待ちの依頼はありません。", "")
				case retry.generation != s.Generation:
					notice("会話が再起動したため再送していません。履歴を確認してください。", "warning")
				case retry.legacyReply && reviews.drafts[retry.inputs[retry.next].AnswerTo] == nil:
					notice("回答済みのため再送していません。履歴を確認してください。", "warning")
				default:
					send(*retry)
				}
			case "/stop":
				if len(parts) == 1 {
					p := stopPicker(s, u)
					u.Picker, u.Sheet = p, nil
					continue
				}
				modes := map[string][]inbox.ControlMode{"sub": {inbox.CancelChildren}, "main": {inbox.InterruptAgent}, "main+sub": {inbox.InterruptAgent, inbox.CancelChildren}, "session": {inbox.StopHard}, "now": {inbox.StopHard}, "idle": {inbox.StopWhenIdle}}
				chosen := modes[parts[len(parts)-1]]
				if len(parts) != 2 || chosen == nil {
					notice("usage: /stop [sub | main | main+sub | session | now | idle]", "warning")
					continue
				}
				stopSession(chosen...)
			case "/login":
				if len(parts) == 2 && parts[1] == "manual" {
					if c.Connections == nil {
						notice("この端末では接続先を管理できません。", "warning")
						continue
					}
					login = manualLogin(c.Connections)
					u.Picker, u.Sheet = login.picker, nil
					continue
				}
				manualHelp := len(parts) == 2 && parts[1] == "help"
				if !manualHelp && (c.Login != nil || c.Connections != nil) {
					openLogin("")
					continue
				}
				u.Sheet = &Sheet{Title: "ログイン", Lines: []string{
					"Codex: Bash で codex login を実行してください。",
					"Claude: 別の Bash で claude を起動し、その中で /login を実行してください。",
					"ログイン後は /model refresh、または /model で接続先を選んでください。",
				}}
				if !manualHelp {
					continue
				}
				u.Sheet.Lines = append(u.Sheet.Lines, "", "OpenCode Go: OpenCode の管理画面で Go の API キーをコピーし、別の Bash で次を実行してください。キーは画面に出ません。")
				if !buildfeatures.OpenCodeGoEnabled {
					u.Sheet.Lines = append(u.Sheet.Lines[:3], buildfeatures.OpenCodeGoDisabledMessage)
					continue
				}
				if c.OpenCodeGoKeyCommand != "" {
					u.Sheet.Lines = append(u.Sheet.Lines, "  "+c.OpenCodeGoKeyCommand)
				}
				u.Sheet.Lines = append(u.Sheet.Lines,
					"保存後に /model refresh を実行すると、/model で選べます。",
					"pbpaste がない環境（Linux など）の手順は docs/opencode-go.md にあります。",
					"OpenCode 側で Extra Usage をオフにしてください。オンのままだと、上限を超えた分が従量課金になります。",
				)

			default:
				if c.Command == nil {
					notice("unknown command "+parts[0]+"; type / or /help", "warning")
					continue
				}
				start("処理結果を待っています。", func(ctx context.Context) commandResult {
					text, ok := c.Command(ctx, line)
					kind := ""
					if !ok {
						text = "unknown command " + parts[0] + "; type / or /help"
						kind = "warning"
					} else if strings.HasPrefix(text, "子を起動できません。") || strings.HasPrefix(text, "子への依頼") || strings.Contains(text, "request failed:") {
						kind = "error"
					} else if strings.HasPrefix(text, "usage:") || strings.HasPrefix(text, "unknown") || strings.HasPrefix(text, "invalid") {
						kind = "warning"
					}
					return commandResult{text: text, kind: kind}
				})
			}
		}
	}
}

// nextKeys is where the next key comes from: a queued key before real input.
func nextKeys(queued chan Key, keys <-chan Key) <-chan Key {
	if len(queued) > 0 {
		return queued
	}
	return keys
}
