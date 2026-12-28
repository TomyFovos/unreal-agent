// Package host owns long-lived sessions independently of client connections.
package host

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/coordinator"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/projectinstructions"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent/reporting"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

var (
	ErrConflict        = errors.New("input ID payload conflict")
	ErrStaleGeneration = errors.New("stale session generation")
	ErrStopped         = errors.New("session stopped")
)

type Runtime struct {
	// ReplyPath enables the forked reply path for this Session; it is Host
	// process configuration, never part of the recorded Session identity.
	ReplyPath bool
	// RetainOperation preserves work whose independent executor is still live.
	RetainOperation   func(context.Context, operation.Operation) (bool, error)
	InterruptedInput  func(operation.Operation) (*inbox.Input, error)
	CompletedInput    func(operation.Operation) (*inbox.Input, error)
	BudgetInput       func(context.Context) *inbox.Input
	AfterRestore      func()
	ContextEngine     *contextengine.Engine
	Selection         *sessionstore.RuntimeSelection
	ApplySelection    func(sessionstore.RuntimeSelection) error
	ValidateSelection func(sessionstore.RuntimeSelection) error
	// RewriteSelection (Job 4, DESIGN section 4-b) rewrites a selection whose
	// model is a superseded version to the newest version's selection, using
	// only the catalog the runtime already holds; it never reads a fresh one.
	// ok == false leaves the selection unchanged. Nil disables rewriting.
	RewriteSelection func(sessionstore.RuntimeSelection) (next sessionstore.RuntimeSelection, rewrite *llm.ModelVersionRewrite, ok bool)
	// WarmSelectionCatalog (Job 4, section 4-b) reads the Session route's
	// catalog once in the background when a resumed Session opens with none
	// held yet, so the next boundary turn can rewrite. It must not block
	// session creation. Nil disables warming.
	WarmSelectionCatalog func(ctx context.Context, provider string)
	BeforeGeneration     func(context.Context) error
	Builder              contextbuilder.Builder
	LLM                  llm.Adapter
	Tools                tool.Registry
	Operations           operation.Manager
	// Close must cancel/drain its own handlers; it must not wait for Session.Wait.
	// Normal completion calls it before the session context is canceled.
	Close func() error
}
type Factory func(context.Context, session.ID) (Runtime, error)
type Config struct {
	Directory string
	Build     Factory
	// OnFailure observes the final cause for application-owned diagnostic logging.
	OnFailure func(session.ID, error)
	// OnSubscriptionUsage receives the allowance observations recorded by each
	// newly appended canonical item, so a Host owner can share them across
	// Sessions and folders. Restored history is never published.
	OnSubscriptionUsage func(llm.SubscriptionObservations)
	// PermissionMaximum opts in to ephemeral human-controlled modes. Options.Policy
	// remains the read-only baseline; this reviewed upper bound is never a grant.
	PermissionMaximum *permission.Policy
	ApprovalTimeout   time.Duration
}
type Mode string

const (
	Create         Mode = "create"
	Resume         Mode = "resume"
	CreateOrResume Mode = "open"
)

type Options struct {
	TextOnlyChild bool
	// ChildReportFromReply uses a complete final reply as the report for a
	// tool-capable child after its operations and parent replies have drained.
	ChildReportFromReply bool
	// Policy is an explicit immutable execution capability set. Nil denies all.
	// Its owner closes it after Host execution has stopped.
	Policy *permission.Policy

	Lifecycle string
	ID        session.ID
	Mode      Mode
	// Configuration contains non-secret, resolved runtime identity only.
	Configuration jsontext.Value
	Initial       []inbox.Input
	Heartbeat     time.Duration
	// ReplyPath enables the forked reply path for this Session; false (the
	// default) keeps current behaviour exactly. See Runtime.ReplyPath.
	ReplyPath bool

	// Workspace, when set, is the root whose AGENTS.md a newly created session
	// binds. Resume, restart, and fork replay the persisted snapshot instead.
	Workspace string
	// ProjectInstructions binds this snapshot to a newly created session
	// instead of discovering one. A new child receives its workspace's snapshot
	// discovered at start; resume and restart replay that child's saved snapshot.
	ProjectInstructions *projectinstructions.Snapshot
	// PermissionMode starts a child Session in its parent's mode; empty
	// starts Read Only.
	PermissionMode permission.Mode
}

// creationRecords are bound atomically with a new session's header. Discovery
// failures fail creation; they are never skipped or truncated.
func (o Options) creationRecords() ([]sessionstore.HostRecord, error) {
	var snapshot projectinstructions.Snapshot
	switch {
	case o.ProjectInstructions != nil:
		snapshot = *o.ProjectInstructions
	case o.Workspace != "":
		var err error
		if snapshot, err = projectinstructions.Discover(o.Workspace); err != nil {
			return nil, err
		}
	default:
		return nil, nil
	}
	return []sessionstore.HostRecord{{Version: 1, Kind: sessionstore.HostProjectInstructions, ProjectInstructions: &snapshot}}, nil
}

type Host struct {
	ctx               context.Context
	cancel            context.CancelFunc
	config            Config
	mu                sync.Mutex
	sessions          map[session.ID]*Session
	stopped           map[session.ID]*Session
	observers         map[session.ID]int
	closed            bool
	reconciled        bool
	startedAt         time.Time
	maintenance       *backgroundWork
	viewSubscriptions subscriptionMemory
	sessionMemory     sessionMemory
	childReadMemory   ChildReadCacheMetrics
	analysisMemory    AnalysisMemoryMetrics
}
type Receipt struct {
	ID       inbox.ID
	Sequence sessionstore.Sequence
	Locator  record.Locator `json:",omitzero"`
}
type submission struct {
	input     inbox.Input
	receipt   Receipt
	done      chan struct{}
	err       error
	committed bool
}

// Only an uncommitted submission needs its payload and a waiter. After
// commit the index points to the original canonical input and receipt.
type submissionEntry struct {
	sequence sessionstore.Sequence
	pending  *submission
}

type Event struct {
	Progress   *Progress   `json:",omitzero"`
	ReplyDraft *ReplyDraft `json:",omitzero"`
	Generation string
	Revision   uint64
	Kind       string
	Item       *HistoryItem         `json:",omitzero"`
	Operation  *operation.Operation `json:",omitzero"`
	Records    []record.Reference   `json:",omitzero"`
}
type View struct {
	QuestionsSupported bool             `json:",omitzero"`
	Questions          []Question       `json:",omitzero"`
	HistoryReceipts    []HistoryReceipt `json:",omitzero"`
	HistoryState       *HistoryState    `json:",omitzero"`
	Permissions        permission.ModeSnapshot
	Context            *contextengine.Diagnostics `json:",omitzero"`
	Progress           *Progress                  `json:",omitzero"`
	ReplyDraft         *ReplyDraft                `json:",omitzero"`
	ModelPhase         ModelPhase                 `json:",omitzero"` // scoped child observation
	Session            sessionstore.Snapshot
	Generation         string
	Revision           uint64
	History            HistoryPage
	Operations         []operation.Operation
	Running            bool
	Failure            string `json:",omitzero"`

	// ProjectInstructions identifies the bound snapshot without its content.
	ProjectInstructions *projectinstructions.Metadata `json:",omitzero"`
}
type Subscription struct {
	Initial View
	Events  <-chan Event
	Cancel  func()
}

// ObservationVersion is a lightweight read token for an already observed Host
// Session. It grants no authority and contains no history or Operation data.
type ObservationVersion struct {
	Generation string
	Revision   uint64
}

func (s *Session) ObservationVersion() ObservationVersion {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ObservationVersion{Generation: s.Generation, Revision: s.revision}
}

type Session struct {
	owner                *Host
	permissions          *permission.Controller
	replyPath            bool
	ID                   session.ID
	Generation           string
	StartAfter           sessionstore.Sequence
	ctx                  context.Context
	cancel               context.CancelFunc
	lock                 *os.File
	store                *localfile.Store
	inbox                *inbox.Inbox
	runtime              Runtime
	validateSelection    func(sessionstore.RuntimeSelection) error
	canSelect            bool
	background           *backgroundWork
	lifecycle            string
	finish               *sessionstore.FinishRecord
	rework               uint64
	mu                   sync.Mutex
	snapshot             sessionstore.Snapshot
	items                []sessionstore.Item // circular recent transcript
	lastItem             sessionstore.Sequence
	historyLoaded        bool
	stoppedHistory       *stoppedHistory
	observationCache     observationCache
	turnContinuation     session.TurnID
	firstConfiguration   sessionstore.Sequence
	selectionRequests    map[string]sessionstore.Sequence
	responsePositions    map[session.TurnID]sessionstore.Sequence
	latestOwnedResponse  session.TurnID
	conversation         conversationProjection
	previousRecordTail   previousTail
	stopInputs           map[inbox.ID]inbox.ControlMessage
	childReviews         map[inbox.ID]sessionstore.Sequence
	questions            []Question
	historyState         HistoryState
	historyBackground    []bool
	historyCopy          historyCopyIndex
	historyReceipts      map[string]historyReceiptPosition
	historyWorkBefore    []*HistoryWork
	historyWorkCurrent   *HistoryWork
	historyWorkTurns     map[session.TurnID]bool
	historyWorkReports   map[session.ID]bool
	historyToolScopes    llm.ToolScopes
	operations           map[operation.ID]operation.Operation   // unfinished only
	terminalOperations   map[operation.ID]sessionstore.Sequence // 0: store's latest checkpoint; otherwise a receipt
	remoteOperations     map[operation.ID]struct{}
	childReports         reporting.AnalysisIndex
	childArchive         childArchiveProjection
	parentReply          parentReplyProjection
	archiveWake          chan struct{}
	archivedChildren     map[operation.ID]bool
	operationRevision    uint64
	remoteLog            remoteOperationLog
	descendantUsage      *subscriptionProjection
	descendantChanges    remoteOperationChanges
	descendantEnded      bool
	descendantRevision   uint64
	submissions          map[inbox.ID]submissionEntry
	pendingSubmissions   int
	coordinatorIdle      bool
	subscribers          map[uint64]chan Event
	subscriptionMemory   *subscriptionMemory
	nextSubscriber       uint64
	eventObservers       int
	progress             *Progress
	replyDraft           *ReplyDraft
	usageWait            *Progress
	resumeUsageWait      chan struct{}
	modelProgress        ModelProgress
	modelProgressChanged chan struct{}
	contextReport        *contextengine.Diagnostics
	instructions         *projectinstructions.Metadata
	boundInstructions    *projectinstructions.Snapshot
	progressEpoch        uint64
	responding           int           // model calls in flight
	respondingChanged    chan struct{} // closed when responding changes
	revision             uint64
	done                 chan struct{}
	running              bool
	stoppedSize          int64
	evicted              bool
	stoppedWork          Workload
	err                  error
	selection            *sessionstore.RuntimeSelection
	pendingSelection     *sessionstore.RuntimeSelection
	selectionChanged     chan struct{}
	workspace            string
	memoryOwner          *sessionMemory
	memoryPublished      SessionMemorySnapshot
	memoryStates         int64
	memoryStateBytes     int64
}

func New(ctx context.Context, c Config) (*Host, error) {
	if c.Build == nil {
		return nil, fmt.Errorf("host runtime factory is required")
	}
	store, err := localfile.New(c.Directory)
	if err != nil {
		return nil, err
	}
	if err := store.RecoverArchives(ctx); err != nil {
		return nil, err
	}
	child, cancel := context.WithCancel(ctx)
	return &Host{ctx: child, cancel: cancel, config: c, sessions: map[session.ID]*Session{}, stopped: map[session.ID]*Session{}, observers: map[session.ID]int{}, startedAt: time.Now().UTC(), maintenance: newBackgroundWork(child)}, nil
}
func (h *Host) Open(ctx context.Context, o Options) (result *Session, err error) {
	defer startupPhase(ctx, o.ID, "host.open")()
	if o.ID == "" {
		o.ID = session.ID(uuid.New().String())
	}
	if o.Mode == "" {
		o.Mode = CreateOrResume
	}
	if o.Mode != Create && o.Mode != Resume && o.Mode != CreateOrResume {
		return nil, fmt.Errorf("unsupported open mode")
	}
	if o.Heartbeat < 0 {
		return nil, fmt.Errorf("negative heartbeat")
	}
	if err = context.Cause(ctx); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrStopped
	}
	old := h.attached(o.ID)
	if old != nil {
		select {
		case <-old.done:
		default:
			if o.Mode == Resume && old.requestUsageRetry() {
				return old, nil
			}
			return nil, localfile.ErrWriterOwned
		}
	}
	raw, err := localfile.New(h.config.Directory)
	if err != nil {
		return nil, err
	}
	lock, err := raw.AcquireWriter(o.ID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			lock.Close()
		}
	}()
	openRestoreView := raw.OpenCheckpointedRestoreView
	if o.Lifecycle == "child" {
		openRestoreView = raw.OpenRestoreView
	}
	readDone := startupPhase(ctx, o.ID, "host.read_restore")
	readView, viewErr := openRestoreView(ctx, o.ID)
	readDone()
	closeReadView := func() error {
		if readView == nil {
			return nil
		}
		view := readView
		readView = nil
		return view.Close()
	}
	defer func() {
		if closeErr := closeReadView(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	var restored sessionstore.ResumeState
	if viewErr != nil {
		err = viewErr
	} else {
		restored, err = readView.Resume(ctx, o.ID)
	}
	created := false
	if err == nil && o.Mode == Create {
		return nil, fs.ErrExist
	}
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) || o.Mode == Resume {
			return nil, err
		}
		records, e := o.creationRecords()
		if e != nil {
			return nil, e
		}
		snapshot, e := raw.CreateWithHostRecords(ctx, o.ID, records...)
		if e != nil {
			return nil, e
		}
		restored = sessionstore.ResumeState{Snapshot: snapshot}
		created = true

	}
	if readView == nil {
		readView, err = openRestoreView(ctx, o.ID)
		if err != nil {
			return nil, err
		}
		if readView != nil {
			restored, err = readView.Resume(ctx, o.ID)
			if err != nil {
				return nil, err
			}
		}
	}
	base := permission.WithPolicy(h.ctx, o.Policy)
	var controller *permission.Controller
	if h.config.PermissionMaximum != nil {
		controller = permission.NewController(h.ctx, o.Policy, h.config.PermissionMaximum, h.config.ApprovalTimeout)
		mode := o.PermissionMode
		if mode == "" && o.Lifecycle != "child" {
			// The workspace's last selected mode survives Host restarts,
			// updates and resume (U20); children follow their parent instead.
			mode = h.savedPermissionMode()
			controller.OnModeChange = h.savePermissionMode
		}
		if mode != "" {
			if err = controller.Follow(mode); err != nil {
				controller.Close()
				return nil, err
			}
		}
		base = permission.WithController(permission.WithPolicy(h.ctx, h.config.PermissionMaximum), controller)
	}
	cctx, cancel := context.WithCancel(base)
	if controller != nil {
		stop := cancel
		cancel = func() { stop(); controller.Close() }
	}
	s := &Session{owner: h, ID: o.ID, Generation: uuid.New().String(), ctx: cctx, cancel: cancel, lock: lock, store: raw,
		snapshot: restored.Snapshot, lifecycle: o.Lifecycle,
		subscribers: map[uint64]chan Event{}, subscriptionMemory: &h.viewSubscriptions, done: make(chan struct{}), running: true, archiveWake: make(chan struct{}, 1),
		selectionChanged: make(chan struct{}, 1), resumeUsageWait: make(chan struct{}, 1), workspace: o.Workspace}
	s.permissions = controller
	if controller != nil {
		controller.RecordApproval = s.recordApproval
	}
	defer func() {
		if err != nil {
			s.background.close()
			cancel()
			if s.runtime.Close != nil {
				s.runtime.Close()
			}
			if manager, ok := s.runtime.Operations.(interface{ Done() <-chan struct{} }); ok {
				<-manager.Done()
			}
		}
	}()
	restoreDone := startupPhase(ctx, o.ID, "host.restore_items")
	defer func() {
		if restoreDone != nil {
			restoreDone()
		}
	}()
	items, ops, e := readView.Take(ctx, o.ID)
	if e != nil {
		return nil, e
	}
	s.restoreItems(items)
	if o.Mode == Resume && s.usageWait != nil {
		s.resumeUsageWait <- struct{}{}
	}
	if err = verifyRuntimeSelections(items); err != nil {
		return nil, err
	}
	for _, op := range ops {
		s.setOperation(op)
	}
	items, ops = nil, nil
	restoreDone()
	restoreDone = nil
	if err = closeReadView(); err != nil {
		return nil, err
	}
	raw.AddObserver(func(id session.ID, item sessionstore.Item) {
		if id == s.ID {
			s.rememberItem(item, true)
		}
	})
	// A new session's creation bindings are part of this run's output.
	if !created {
		s.StartAfter = s.lastItem
	}
	if err = s.configure(ctx, o.Configuration); err != nil {
		return nil, err
	}
	seen := make([]inbox.ID, 0, len(s.submissions))
	for id := range s.submissions {
		seen = append(seen, id)
	}
	s.inbox, err = inbox.New(cctx, seen)
	if err != nil {
		return nil, err
	}
	if s.lifecycle == "" {
		s.lifecycle = "interactive"
	}
	cctx = context.WithValue(cctx, sessionContextKey{}, s)
	cctx = context.WithValue(cctx, newSessionKey{}, created)
	s.ctx = cctx
	s.background = newBackgroundWork(cctx)
	s.runtime, err = h.config.Build(cctx, o.ID)
	if err != nil {
		return nil, err
	}
	s.validateSelection, s.canSelect = s.runtime.ValidateSelection, s.runtime.ApplySelection != nil
	if s.runtime.Builder == nil || s.runtime.LLM == nil || s.runtime.Tools == nil || s.runtime.Operations == nil {
		return nil, fmt.Errorf("incomplete session runtime")
	}
	if b, ok := s.runtime.Builder.(interface {
		SetWindowSource(session.ID, func(context.Context) (contextstate.State, sessionstore.Sequence, error))
	}); ok {
		b.SetWindowSource(o.ID, s.windowContextState)
	}
	if recordErr := s.recordActivity(ctx, hostStartRecord(h.startedAt)); recordErr != nil {
		slog.Warn("record Host startup", "error", recordErr)
	}
	if !h.reconciled {
		cleanupDone := startupPhase(ctx, o.ID, "host.reconcile_stopped")
		err = h.reconcileStoppedSessions(ctx, s)
		cleanupDone()
		if err != nil {
			return nil, err
		}
		h.reconciled = true
	}

	if s.selection == nil {
		s.selection = s.runtime.Selection
	}
	if !created && s.runtime.WarmSelectionCatalog != nil && s.selection != nil {
		// Job 4, DESIGN section 4-b: a resumed Session (Host restart,
		// resume, or subagent continue reopening a child) may open with no
		// catalog held for its route yet. Read it once in the background so
		// the next boundary turn can rewrite a superseded selection; never
		// block session opening on it. A freshly created Session (including
		// a new child, whose start already picked the newest version) does
		// not warm. Note: for a brand-new Session whose history held no
		// selection at all, created == false is also taken below, matching
		// the resume path; the warm hook itself decides whether a catalog
		// is already held.
		go s.runtime.WarmSelectionCatalog(cctx, s.selection.Provider)
	}
	if created && s.selection != nil && s.runtime.Selection != nil && s.selection.ContextWindow == 0 && s.runtime.Selection.ContextWindow > 0 && s.runtime.ApplySelection != nil {
		// Catalog metadata is not part of immutable configuration identity. Bind
		// the initial known window through the existing canonical selection and
		// activation records, before any Turn. Resume replays those exact records.
		choice := *s.selection
		choice.ContextWindow = s.runtime.Selection.ContextWindow
		choice.RequestID = "initial-catalog-window"
		if err = s.SelectRuntime(ctx, s.Generation, choice.Revision, choice); err != nil {
			return nil, err
		}
		if _, err = s.beginTurn(ctx, true); err != nil {
			return nil, err
		}
	}
	s.runtime.LLM = s.withProgress(s.runtime.LLM)
	if o.Lifecycle == "" {
		o.Lifecycle = "interactive"
	}
	if builder, ok := s.runtime.Builder.(interface{ SetLifecycle(string) error }); ok {
		if err = builder.SetLifecycle(o.Lifecycle); err != nil {
			return nil, err
		}
	}
	// Register the initial batch without asynchronously forwarding individual
	// messages. Coordinator consumes all of it before its first model decision.
	var initial []inbox.Input
	var requestedRework uint64
	for _, input := range o.Initial {
		pending, fresh, e := s.register(input)
		if e != nil {
			return nil, e
		}
		if fresh {
			initial = append(initial, pending.input)
			if peer, err := input.DecodePeerMessage(); err == nil && o.Lifecycle == "child" && peer.Kind == "message" && peer.Rework > s.rework {
				requestedRework = peer.Rework
			}
		}
	}
	pending := s.pendingStop()
	if requestedRework != 0 {
		// This run belongs to a new instruction, not a stop of the old run.
		if err = s.completeStops(ctx); err != nil {
			return nil, err
		}
		pending = nil
	}
	dependencies := coordinator.Dependencies{SessionID: o.ID, Inbox: s.inbox, Restored: restored,
		AfterRestore: func() {
			s.background.start(s.archiveLoop)
			s.wakeChildArchive()
			if !created && s.runtime.AfterRestore != nil {
				s.runtime.AfterRestore()
			}
		},
		CacheKey:           s.modelCacheKey(),
		RecordActivity:     s.recordActivity,
		ModelWaiting:       s.modelWaiting,
		ModelWaitUpdated:   s.updateModelWait,
		ResumeUsageWait:    s.resumeUsageWait,
		RetryModelFailures: s.lifecycle == "child",
		InterruptedInput:   s.runtime.InterruptedInput,
		RetainOperation:    s.runtime.RetainOperation,
		CompletedInput:     s.runtime.CompletedInput,
		BudgetInput:        s.runtime.BudgetInput,
		ContextBuilt:       s.contextBuilt,
		BeforeTurn:         s.beginTurn,
		RuntimeSelection:   s.RuntimeSelection,
		SelectionChanged:   s.selectionChanged,
		SetIdle:            s.setCoordinatorIdle,
		BeforeGeneration:   s.runtime.BeforeGeneration,
		Sessions:           &serializedStore{s}, ContextBuilder: s.runtime.Builder, LLM: s.runtime.LLM, Tools: s.runtime.Tools,
		Finished: func() bool { f := s.Finish(); return f != nil && f.Rework >= requestedRework }, Operations: s.runtime.Operations, ToolHeartbeatInterval: o.Heartbeat, ReplyPath: o.ReplyPath || s.runtime.ReplyPath, RestoredStop: pending, InitialInputs: initial}
	if s.CanContinuePendingApproval() {
		dependencies.ApprovalGrace = 15 * time.Second
	}
	s.replyPath = o.ReplyPath || s.runtime.ReplyPath
	if o.Lifecycle == "child" && !o.TextOnlyChild {
		dependencies.OnIdle = func(ctx context.Context, turn session.TurnID) error {
			return s.commitUnreportedFinish(ctx, turn, o.ChildReportFromReply)
		}
	}
	if o.TextOnlyChild {
		if o.Lifecycle != "child" {
			return nil, fmt.Errorf("text completion requires child lifecycle")
		}
		dependencies.AfterResponse = s.commitTextFinish
		// Recover a crash between durable response and completion, without
		// replaying inference or fabricating a Finish tool operation.
		if requestedRework == 0 && s.latestOwnedResponse != "" {
			if err = s.commitTextFinish(ctx, s.latestOwnedResponse); err != nil {
				return nil, err
			}
		}
	}
	if old != nil {
		h.trackSessionMemory(old, false)
		old.mu.Lock()
		old.endDescendantUsage()
		if old.eventObservers == 0 && old.stoppedSize != 0 && !old.evicted {
			old.evictStopped()
		}
		old.mu.Unlock()
		delete(h.stopped, o.ID)
	}
	h.sessions[o.ID] = s
	h.trackSessionMemory(s, true)
	go func() {
		runErr := coordinator.New(dependencies).Run(cctx)
		interrupted := cctx.Err() != nil
		s.mu.Lock()
		if runErr == nil {
			runErr = s.completeStops(context.WithoutCancel(cctx))
		}
		s.mu.Unlock()
		s.background.close()
		if s.runtime.Close != nil {
			runErr = errors.Join(runErr, s.runtime.Close())
		}
		cancel()
		if manager, ok := s.runtime.Operations.(interface{ Done() <-chan struct{} }); ok {
			<-manager.Done()
		}
		runErr = errors.Join(runErr, s.cancelStoppedChildren(context.WithoutCancel(cctx), interrupted))
		s.archiveChildren(context.WithoutCancel(cctx))
		// No writer can be handed over until all canonical writes have stopped.
		s.mu.Lock()
		if checkpointErr := raw.SaveRestoreCheckpoint(o.ID); checkpointErr != nil {
			slog.Debug("save restore checkpoint", "session", o.ID, "error", checkpointErr)
		}
		if s.lifecycle == "interactive" {
			var sizeErr error
			s.stoppedSize, sizeErr = raw.CommittedRecordSize(context.WithoutCancel(cctx), o.ID)
			if sizeErr != nil {
				slog.Debug("read stopped restore boundary", "session", o.ID, "error", sizeErr)
			} else {
				s.captureStoppedHistory(context.WithoutCancel(cctx))
			}
		}
		runErr = errors.Join(runErr, lock.Close())
		s.running = false
		s.observationCache = observationCache{}
		s.progress = nil
		s.replyDraft = nil
		s.usageWait = nil
		s.err = runErr
		s.publishMemory()
		s.broadcast(Event{Kind: "stopped"})
		for id, ch := range s.subscribers {
			s.closeSubscription(id, ch)
		}
		s.mu.Unlock()
		if runErr != nil && h.config.OnFailure != nil {
			h.config.OnFailure(s.ID, runErr)
		}
		h.mu.Lock()
		close(s.done)
		h.releaseLocked(s)
		h.mu.Unlock()
	}()
	return s, nil
}
func (h *Host) Create(ctx context.Context, o Options) (*Session, error) {
	o.Mode = Create
	return h.Open(ctx, o)
}
func (h *Host) Resume(ctx context.Context, o Options) (*Session, error) {
	o.Mode = Resume
	return h.Open(ctx, o)
}
func (h *Host) Attach(id session.ID) (*Session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.attached(id); s != nil {
		return s, nil
	}
	return nil, fs.ErrNotExist
}

// Caller holds h.mu. A stopped handle retains identity and access to history,
// but does not own an executor or a resident history projection.
func (h *Host) attached(id session.ID) *Session {
	if s := h.sessions[id]; s != nil {
		return s
	}
	return h.stopped[id]
}

func (h *Host) Close() error {
	h.mu.Lock()
	h.closed = true
	h.cancel()
	all := make([]*Session, 0, len(h.sessions))
	for _, s := range h.sessions {
		all = append(all, s)
	}
	h.mu.Unlock()
	h.maintenance.close()
	for _, s := range all {
		<-s.done
	}
	return nil
}
func (s *Session) Wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-s.done:
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.err
	}
}
func (s *Session) Done() <-chan struct{} { return s.done }
func canonical(input inbox.Input) (inbox.Input, error) {
	if err := input.Validate(); err != nil {
		return inbox.Input{}, err
	}
	if input.Kind == inbox.InputExternal {
		var text string
		if err := json.Unmarshal(input.Payload, &text); err != nil {
			return inbox.Input{}, fmt.Errorf("external input must be a JSON string: %w", err)
		}
		if input.AnswerTo != "" && strings.TrimSpace(text) == "" {
			return inbox.Input{}, fmt.Errorf("empty question answer")
		}
	}
	input.Payload = input.Payload.Clone()
	if len(input.Payload) > 0 {
		if err := input.Payload.Canonicalize(); err != nil {
			return inbox.Input{}, err
		}
	}
	return input, nil
}
func same(a, b inbox.Input) bool {
	return a.Kind == b.Kind && a.AnswerTo == b.AnswerTo && bytes.Equal(a.Payload, b.Payload)
}
func (s *Session) register(input inbox.Input) (*submission, bool, error) {
	input, err := canonical(input)
	if err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	unload, err := s.loadStopped(context.Background())
	if err != nil {
		s.mu.Unlock()
		return nil, false, err
	}
	if old, exists := s.submissions[input.ID]; exists {
		if old.sequence != 0 {
			stored, err := s.committedInput(context.Background(), old.sequence)
			unload()
			s.mu.Unlock()
			if err != nil {
				return nil, false, err
			}
			if !same(stored, input) {
				return nil, false, ErrConflict
			}
			p := &submission{receipt: s.inputReceipt(stored, old.sequence), done: make(chan struct{}), committed: true}
			close(p.done)
			return p, false, nil
		}
		unload()
		s.mu.Unlock()
		if !same(old.pending.input, input) {
			return nil, false, ErrConflict
		}
		return old.pending, false, nil
	}
	unload()
	if !s.running || s.ctx.Err() != nil {
		s.mu.Unlock()
		return nil, false, ErrStopped
	}
	// Reserve only after the input-ID retry check. Two terminals may both
	// still display the same question while its first answer is in flight.
	if input.AnswerTo != "" {
		q := s.openQuestion(input.AnswerTo)
		if q == nil || q.pending != "" || s.lifecycle == "child" {
			s.mu.Unlock()
			return nil, false, ErrConflict
		}
		q.pending = input.ID
	}
	// Multiple CLI clients can observe the same terminal receipt. Recheck
	// under the submission lock before assigning that attempt to an input.
	if input.Kind == inbox.InputControl {
		if op, e := sessionstore.DecodeOperationIntent(input); e == nil && op.ToolName == "SubagentStart" {
			if plan, ok := childArchivePlan(op); ok && plan.Action == "continue" {
				if s.childArchive.attempts[plan.Handle].rework >= plan.Rework || s.pendingContinuation(plan.Handle) {
					s.mu.Unlock()
					return nil, false, ErrConflict
				}
			}
		}
	}
	p := &submission{input: input, done: make(chan struct{})}
	if s.submissions == nil {
		s.submissions = make(map[inbox.ID]submissionEntry)
	}
	s.submissions[input.ID] = submissionEntry{pending: p}
	s.pendingSubmissions++
	s.publishMemory()
	s.mu.Unlock()
	return p, true, nil
}
func (s *Session) enqueue(input inbox.Input) (*submission, error) {
	p, fresh, err := s.register(input)
	if err != nil || !fresh {
		return p, err
	}
	input = p.input
	if err = s.inbox.Submit(s.ctx, input); err != nil {
		s.mu.Lock()
		if p.committed {
			s.mu.Unlock()
			return p, nil
		}
		s.pendingSubmissions--
		if q := s.openQuestion(input.AnswerTo); q != nil && q.pending == input.ID {
			q.pending = ""
		}
		p.err = err
		close(p.done)
		s.mu.Unlock()
		return nil, err
	}
	return p, nil
}
func (s *Session) Submit(ctx context.Context, generation string, input inbox.Input) (Receipt, error) {
	if input.Kind == inbox.InputPeer {
		return Receipt{}, fmt.Errorf("peer input requires an authenticated channel")
	}
	return s.submit(ctx, generation, input)
}
func (s *Session) submit(ctx context.Context, generation string, input inbox.Input) (Receipt, error) {
	if generation != s.Generation {
		return Receipt{}, ErrStaleGeneration
	}
	if err := context.Cause(ctx); err != nil {
		return Receipt{}, err
	}
	p, err := s.enqueue(input)
	if err != nil {
		return Receipt{}, err
	}
	select {
	case <-p.done:
		return p.receipt, p.err
	case <-ctx.Done():
		return Receipt{}, context.Cause(ctx)
	case <-s.done:
		select {
		case <-p.done:
			return p.receipt, p.err
		default:
			return Receipt{}, ErrStopped
		}
	}
}
func (s *Session) Stop(ctx context.Context, generation string, mode inbox.ControlMode, reason string) (Receipt, error) {
	if mode != inbox.StopHard && mode != inbox.StopWhenIdle {
		return Receipt{}, fmt.Errorf("invalid stop mode")
	}
	payload, _ := json.Marshal(inbox.ControlMessage{Mode: mode, Reason: reason})
	return s.Submit(ctx, generation, inbox.Input{ID: inbox.ID(uuid.New().String()), Kind: inbox.InputControl, Payload: payload})
}

func (s *Session) setOperation(op operation.Operation) {
	s.recordOperation(op, 0)
}

func (s *Session) recordOperation(op operation.Operation, receipt sessionstore.Sequence) {
	previous := s.operations[op.ID]
	if old := len(previous.State); old > 0 {
		s.memoryStates--
		s.memoryStateBytes -= int64(old)
	}
	if terminal(op.Status) {
		delete(s.operations, op.ID)
		if s.terminalOperations == nil {
			s.terminalOperations = make(map[operation.ID]sessionstore.Sequence)
		}
		s.terminalOperations[op.ID] = receipt
	} else {
		delete(s.terminalOperations, op.ID)
		if s.operations == nil {
			s.operations = make(map[operation.ID]operation.Operation)
		}
		s.operations[op.ID] = op
		if size := len(op.State); size > 0 {
			s.memoryStates++
			s.memoryStateBytes += int64(size)
		}
	}
	_, wasRemote := s.remoteOperations[op.ID]
	isRemote := op.Type == operation.TypeRemoteJob
	if isRemote {
		if s.remoteOperations == nil {
			s.remoteOperations = make(map[operation.ID]struct{})
		}
		s.remoteOperations[op.ID] = struct{}{}
		s.remoteLog.mark(op.ID)
	} else if wasRemote {
		delete(s.remoteOperations, op.ID)
		s.remoteLog.reset()
	}
	s.descendantChanges.mark(op.ID, wasRemote || isRemote)
	s.publishMemory()
	s.childReports.ObserveOperation(op)
	s.childArchive.observeOperation(op)
	if isRemote && !terminal(op.Status) && s.archivedChildren != nil {
		if p, ok := childArchivePlan(op); ok && p.Action == "continue" {
			delete(s.archivedChildren, p.Handle)
		}
	}
	if s.lifecycle == "child" {
		s.parentReply.observeOperation(op)
	}
	s.operationRevision++
	s.wakeChildArchive()
}

// OperationRevision changes only with the canonical Operation projection. A
// read-only child observer can reuse decoded identities during progress ticks.
func (s *Session) OperationRevision() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.operationRevision
}

func (s *Session) Inspect(after sessionstore.Sequence, limit int) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	unload, err := s.loadStopped(context.Background())
	if err != nil {
		return View{}, err
	}
	defer unload()
	return s.view(after, limit)
}

// Operation returns the latest owned checkpoint, detached from canonical state.
func (s *Session) Operation(id operation.ID) (operation.Operation, bool) {
	s.mu.Lock()
	unload, err := s.loadStopped(context.Background())
	if err != nil {
		s.mu.Unlock()
		return operation.Operation{}, false
	}
	history := sessionHistory{Session: s}
	op, ok, err := history.operationAt(context.Background(), id)
	history.close()
	unload()
	s.mu.Unlock()
	if !ok || err != nil {
		return operation.Operation{}, false
	}
	return clone(op), true
}

func (s *Session) view(after sessionstore.Sequence, limit int) (View, error) {
	if limit <= 0 {
		return View{}, fmt.Errorf("page limit must be positive")
	}
	if after > s.lastItem {
		return View{}, fmt.Errorf("history cursor beyond session")
	}
	ctx := context.Background()
	history := sessionHistory{Session: s}
	defer history.close()
	page, err := history.itemsPage(ctx, after, limit)
	if err != nil {
		return View{}, err
	}
	v := s.viewPage(ProjectHistoryPage(page))
	if err := history.addViewOperations(ctx, &v); err != nil {
		return View{}, err
	}
	return v, nil
}

// viewPage projects the actual window independently of Operation selection.
func (s *Session) viewPage(page HistoryPage) View {
	v := View{Context: s.contextReport, Progress: s.visibleProgress(), ReplyDraft: s.replyDraft, ProjectInstructions: s.instructions, Session: s.snapshot, Generation: s.Generation, Revision: s.revision, Running: s.running,
		History: page, QuestionsSupported: true, Questions: s.questions}
	if s.permissions != nil {
		v.Permissions = s.permissions.Snapshot()
	}
	if s.err != nil {
		v.Failure = s.err.Error()
	}
	return clone(v)
}

// Subscribe atomically installs a subscriber and captures a snapshot. A gap
// closes that subscription: cancel it, fetch a new snapshot and subscribe again.
// Cancel releases the observation even when its event channel already closed.
func (s *Session) Subscribe(after sessionstore.Sequence, limit, capacity int) (Subscription, error) {
	if capacity < 1 {
		return Subscription{}, fmt.Errorf("event capacity must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unload, err := s.loadStopped(context.Background())
	if err != nil {
		return Subscription{}, err
	}
	defer unload()
	v, err := s.view(after, limit)
	if err != nil {
		return Subscription{}, err
	}
	ch := make(chan Event, capacity)
	s.nextSubscriber++
	id := s.nextSubscriber
	observing := !s.evicted
	if observing {
		s.eventObservers++
	}
	if s.running {
		s.subscribers[id] = ch
		if m := s.subscriptionMemory; m != nil {
			m.active.Add(1)
		}
	} else {
		close(ch)
	}
	return Subscription{Initial: v, Events: ch, Cancel: sync.OnceFunc(func() {
		s.mu.Lock()
		if c, ok := s.subscribers[id]; ok {
			s.closeSubscription(id, c)
		}
		if observing {
			s.eventObservers--
		}
		s.mu.Unlock()
		if observing && s.owner != nil {
			s.owner.release(s)
		}
	})}, nil
}
func (s *Session) broadcast(event Event) {
	progress := s.visibleProgress()
	if event.Kind == "progress" {
		event.Progress = progress
		event.ReplyDraft = s.replyDraft
	}
	phase, until := progress.modelPhase(), progress.UsageRetryAt()
	if phase != s.modelProgress.Phase || !until.Equal(s.modelProgress.UsageRetryAt) {
		s.modelProgress.Phase = phase
		s.modelProgress.UsageRetryAt = until
		s.modelProgressChangedLocked()
	}
	s.revision++
	event.Generation = s.Generation
	event.Revision = s.revision
	for id, ch := range s.subscribers {
		select {
		case ch <- clone(event):
			if m := s.subscriptionMemory; m != nil {
				m.sampleQueue(len(ch))
			}
		default:
			if m := s.subscriptionMemory; m != nil {
				m.sampleQueue(cap(ch))
				m.gaps.Add(1)
			}
			// The subscriber drains concurrently. A len check followed by a
			// receive can block forever while holding the Session mutex.
		drain:
			for {
				select {
				case <-ch:
				default:
					break drain
				}
			}
			ch <- Event{Generation: s.Generation, Revision: s.revision, Kind: "gap"}
			s.closeSubscription(id, ch)
		}
	}
}
func clone[T any](v T) T {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var result T
	if err = json.Unmarshal(data, &result); err != nil {
		panic(err)
	}
	return result
}

// Rebuild Host indexes without retaining the restored slice or its old bodies.
func (s *Session) restoreItems(items []sessionstore.Item) {
	s.items = make([]sessionstore.Item, 0, min(len(items), recentHistoryItems))
	s.historyLoaded = true
	s.historyBackground = make([]bool, 0, len(items))
	s.historyWorkBefore = make([]*HistoryWork, 0, len(items))
	for _, item := range items {
		s.rememberOwnedItem(item, false)
	}
}

func (s *Session) rememberItem(item sessionstore.Item, notify bool) {
	s.rememberOwnedItem(clone(item), notify)
}

// RestoreView.Take hands over canonical values exclusively; live observers
// still detach caller-owned data in rememberItem before entering this method.
func (s *Session) rememberOwnedItem(item sessionstore.Item, notify bool) {
	s.cacheItem(item)
	s.childReports.ObserveItem(item)
	s.observeQuestions(item)
	delta := s.indexHistoryItem(item)
	s.childArchive.observeItem(item)
	if s.lifecycle == "child" {
		s.parentReply.observeItem(item)
	}
	s.conversation.observe(item)
	s.observeRecordTail(item)
	if item.Kind == sessionstore.ItemTurn || item.Kind == sessionstore.ItemModelResponse {
		s.progress = nil
	}
	if item.Kind == sessionstore.ItemFork {
		clear(s.operations)
		clear(s.terminalOperations)
		clear(s.remoteOperations)
		s.remoteLog.reset()
		clear(s.selectionRequests)
		clear(s.stopInputs)
		s.latestOwnedResponse = ""
		s.firstConfiguration = 0
		s.descendantChanges.reset()
		s.memoryStates, s.memoryStateBytes = 0, 0
		s.operationRevision++
		s.finish, s.rework = nil, 0
		s.selection = nil
		s.pendingSelection = nil
	}
	if response, ok := item.Data.(sessionstore.ModelResponse); ok && s.lifecycle == "child" {
		if s.responsePositions == nil {
			s.responsePositions = make(map[session.TurnID]sessionstore.Sequence)
		}
		s.responsePositions[response.TurnID] = item.Sequence
		s.latestOwnedResponse = response.TurnID
	}
	if r, ok := item.Data.(sessionstore.HostRecord); ok {
		if r.Kind == sessionstore.HostReply && r.Reply != nil && s.replyDraft != nil && s.replyDraft.InputID == string(r.Reply.InputID) {
			s.replyDraft = nil
		}
		if a := r.Activity; a != nil {
			switch a.Kind {
			case llm.ActivityModelFailure:
				s.progress = nil
			case "usage_limit_wait":
				s.usageWait = nil
				if !a.RetryAt.IsZero() {
					s.progress = nil
					s.progressEpoch++
					s.usageWait = &Progress{TurnID: s.currentTurn(), Epoch: s.progressEpoch, Mode: "usage_limit_wait", RetryAt: a.RetryAt}
				}
				if notify {
					s.broadcast(Event{Kind: "progress"})
				}
			}
		}
		if r.Kind == "configuration" {
			if s.firstConfiguration == 0 {
				s.firstConfiguration = item.Sequence
			}
			if s.selection == nil {
				s.selection = sessionstore.SelectionFromConfiguration(r.Configuration)
			}
		}
		if r.Kind == "finish" {
			s.finish = r.Finish
		}
		if r.Kind == sessionstore.HostRuntimeSelection {
			s.pendingSelection = r.Selection
			if s.selectionRequests == nil {
				s.selectionRequests = make(map[string]sessionstore.Sequence)
			}
			s.selectionRequests[r.Selection.RequestID] = item.Sequence
		}
		if r.Kind == sessionstore.HostRuntimeApplied {
			s.selection = r.Selection
			if s.pendingSelection != nil && s.pendingSelection.Revision <= r.Selection.Revision {
				s.pendingSelection = nil
			}
		}
		if r.ChildReview != nil {
			if s.childReviews == nil {
				s.childReviews = make(map[inbox.ID]sessionstore.Sequence)
			}
			if _, exists := s.childReviews[r.ChildReview.InputID]; !exists {
				s.childReviews[r.ChildReview.InputID] = item.Sequence
			}
		}
		if r.Kind == "stop_complete" {
			for _, id := range r.Inputs {
				delete(s.stopInputs, id)
			}
		}
		if r.Kind == sessionstore.HostProjectInstructions && s.instructions == nil {
			metadata := r.ProjectInstructions.Metadata()
			s.instructions = &metadata
			snapshot := *r.ProjectInstructions
			s.boundInstructions = &snapshot
		}
	}
	if item.Kind == sessionstore.ItemInput {
		input, err := canonical(item.Data.(inbox.Input))
		if err != nil {
			panic(err)
		}
		// Existing durable settings controls remain authoritative. Their order
		// relative to a runtime activation determines the effective effort, on
		// replay as well as during a live run.
		if control, e := input.DecodeControlMessage(); e == nil {
			if control.Mode == inbox.UpdateSettings && s.selection != nil {
				choice := *s.selection
				choice.Effort = control.Parameters.(inbox.Settings).ReasoningEffort
				s.selection = &choice
			}
			if control.Mode == inbox.InterruptAgent || control.Mode == inbox.StopHard {
				s.progress = nil
			}
			if control.Mode == inbox.StopHard {
				// The call may already have returned while the coordinator
				// is draining outstanding operations. Drop its preview now.
				s.replyDraft = nil
			}
			if control.Mode == inbox.StopHard || control.Mode == inbox.StopWhenIdle {
				if s.stopInputs == nil {
					s.stopInputs = make(map[inbox.ID]inbox.ControlMessage)
				}
				s.stopInputs[input.ID] = control
			}
			if control.Mode == inbox.DispatchOperation {
				if op, e := sessionstore.DecodeOperationIntent(input); e == nil {
					s.setOperation(op)
				}
			}
		}
		if s.submissions == nil {
			s.submissions = make(map[inbox.ID]submissionEntry)
		}
		if s.lifecycle == "child" && input.Kind == inbox.InputPeer {
			if peer, err := input.DecodePeerMessage(); err == nil && peer.Kind == "message" && peer.Rework > s.rework {
				// Only a committed continuation supersedes a report. Ordinary
				// steering, late controls and restarts never reopen the child.
				s.finish, s.rework = nil, peer.Rework
			}
		}
		if entry := s.submissions[input.ID]; entry.sequence == 0 {
			s.submissions[input.ID] = submissionEntry{sequence: item.Sequence}
			if p := entry.pending; p != nil && p.err == nil {
				s.pendingSubmissions--
				p.receipt = s.inputReceipt(input, item.Sequence)
				p.committed = true
				close(p.done)
			}
		}
	}
	if item.Kind == sessionstore.ItemToolCallStatus {
		for _, op := range item.Data.(sessionstore.ToolCallStatus).Operations {
			s.recordOperation(op, item.Sequence)
		}
	}
	s.publishMemory()
	if notify {
		s.wakeChildArchive()
		projected := ProjectHistoryItem(item)
		s.broadcast(Event{Kind: "item", Item: &projected, Records: s.itemReferences(item)})
		if len(delta) > 0 && s.owner != nil && s.owner.config.OnSubscriptionUsage != nil {
			s.owner.config.OnSubscriptionUsage(delta)
		}
	}
}
func (s *Session) configure(ctx context.Context, config jsontext.Value) error {
	if len(config) == 0 {
		config = jsontext.Value("{}")
	}
	config = config.Clone()
	if err := config.Canonicalize(); err != nil {
		return err
	}
	if s.firstConfiguration != 0 {
		history := sessionHistory{Session: s}
		defer history.close()
		item, err := history.itemAt(ctx, s.firstConfiguration)
		if err != nil {
			return err
		}
		prior := item.Data.(sessionstore.HostRecord).Configuration.Clone()
		if err := prior.Canonicalize(); err != nil {
			return err
		}
		if !bytes.Equal(prior, config) {
			return fmt.Errorf("session runtime configuration mismatch")
		}
		return nil
	}
	return s.store.AppendHostRecord(ctx, s.ID, sessionstore.HostRecord{Version: 1, Kind: "configuration", Configuration: config})
}
func (s *Session) inputReceipt(input inbox.Input, seq sessionstore.Sequence) Receipt {
	return Receipt{ID: input.ID, Sequence: seq, Locator: inputLocator(s.ID, seq, input.Kind)}
}

func (s *Session) committedInput(ctx context.Context, seq sessionstore.Sequence) (inbox.Input, error) {
	history := sessionHistory{Session: s}
	defer history.close()
	item, err := history.itemAt(ctx, seq)
	if err != nil {
		return inbox.Input{}, err
	}
	return canonical(item.Data.(inbox.Input))
}

func (s *Session) pendingStop() *inbox.ControlMessage {
	var result *inbox.ControlMessage
	for _, input := range s.stopInputs {
		if result == nil || input.Mode == inbox.StopHard {
			result = &input
		}
	}
	return result
}
func (s *Session) completeStops(ctx context.Context) error {
	if len(s.stopInputs) == 0 {
		return nil
	}
	ids := make([]inbox.ID, 0, len(s.stopInputs))
	for id := range s.stopInputs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return s.store.AppendHostRecord(ctx, s.ID, sessionstore.HostRecord{Version: 1, Kind: "stop_complete", Inputs: ids})
}

// BoundProjectInstructions distinguishes legacy sessions from an explicit none
// binding without exposing internal mutable state.
func (s *Session) BoundProjectInstructions() *projectinstructions.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	unload, err := s.loadStopped(context.Background())
	if err != nil {
		return nil
	}
	defer unload()
	if s.boundInstructions == nil {
		return nil
	}
	snapshot := *s.boundInstructions
	return &snapshot
}

func (h *Host) permissionModePath() string {
	return filepath.Join(h.config.Directory, "permission-mode")
}

func (h *Host) savedPermissionMode() permission.Mode {
	data, err := os.ReadFile(h.permissionModePath())
	if err != nil {
		return ""
	}
	if mode := permission.Mode(strings.TrimSpace(string(data))); mode.Valid() {
		return mode
	}
	return ""
}

func (h *Host) savePermissionMode(mode permission.Mode) {
	path := h.permissionModePath()
	tmp := path + ".tmp"
	if os.WriteFile(tmp, []byte(string(mode)+"\n"), 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}

// CanContinuePendingApproval keeps the tool catalog and the coordinator
// consistent. Child approvals remain decisions of their immediate parent.
func (s *Session) CanContinuePendingApproval() bool {
	return s.permissions != nil && s.lifecycle == "interactive"
}
