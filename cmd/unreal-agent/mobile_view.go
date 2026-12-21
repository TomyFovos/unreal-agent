//go:build linux || darwin

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/usage"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// The kinds of parts (8.1).
const (
	mobileKindMessage  = "message"
	mobileKindTools    = "tools"
	mobileKindStatus   = "status"
	mobileKindApproval = "approval"
	mobileKindDraft    = "draft"
)

// mobilePart is one part of a session's display (8, 12). Data is the JSON
// object of 8章, carrying the id and the kind.
type mobilePart struct {
	// The projected calls provide source and ID for detail requests. The
	// snapshot owns these immutable receipts. They never go on the wire.
	calls   []tui.Receipt
	ID      string
	Kind    string
	Data    []byte
	Created uint64 // the change number the part was created at (9.3)
	Changed uint64 // the change number the part last changed at (9.3)
}

// mobileReader is what one view asks the Host: the reads Watch and LoadOlder
// make (7.1, 10.1).
type mobileReader interface {
	tui.Reader
	tui.BackwardReader
}

// mobileHost is the part of a Host the bridge's commands use (10章). A
// gateway.Client satisfies it; the tests replace it to drive the pickers and
// the commands without a Host.
type mobileHost interface {
	Submit(ctx context.Context, id session.ID, generation string, input inbox.Input) (host.Receipt, error)
	Open(ctx context.Context, mode host.Mode, id session.ID) (host.View, error)
	Extension(ctx context.Context, value jsontext.Value) (jsontext.Value, error)
}

// mobileView is the display of one opened session (7, 12).
type mobileView struct {
	id   string     // <state>.<name>, the ID the app uses
	name session.ID // the Host's session name

	model *tui.Model
	// take returns the snapshot the parts are rebuilt from; tests replace it
	// to drive a view without a Host (7.3).
	take func() tui.Snapshot

	reader mobileReader
	poll   time.Duration

	// host carries the exchange with the Host the commands use (10章).
	host mobileHost

	// viewer is the client of 5.4: one per display, made with it and kept
	// until the display ends, so the orchestration stream's child reads
	// continue across connections.
	viewer *viewer.Client

	// permissions carries the exchange with the Host the approvals and the
	// mode changes use (4章). Tests replace it to drive 5.2 in order.
	permissions mobilePermissionHost

	// watch is the one permission watch this view holds (4.1).
	watch        *mobilePermissionWatch
	permissionMu sync.Mutex

	ctx      context.Context
	stopFunc context.CancelFunc

	// rebuildMu serializes a whole rebuild, the snapshot read and the
	// stamping together (7.3): a rebuild that took an older snapshot cannot
	// finish after the one that took a newer one.
	rebuildMu sync.Mutex

	mu      sync.Mutex
	epoch   string
	serial  uint64
	parts   []mobilePart
	adopted mobileAdopted
	wake    chan struct{}
	mark    chan struct{}
	subs    int
	panels  int

	// Suspend Host observation after the reconnect grace period. Keep the
	// projection, stream epoch and unsent input for the next connection.
	idleAfter         time.Duration
	idle              *time.Timer
	cancelObservation context.CancelFunc
	idleGeneration    uint64
	observationMu     sync.Mutex

	// Live values observed while chat streams are open (2.2, 2.3).
	spend         []usage.Spend
	childUsage    llm.SubscriptionObservations
	liveCancel    context.CancelFunc
	spendInterval time.Duration
	displayFile   string

	// Each paired device owns its pending input and its open picker.
	retryMu sync.Mutex
	retry   map[mobileDeviceRef][]*mobileRetry

	pickMu  sync.Mutex
	pickers map[mobileDeviceRef]*mobilePickerState
}

// mobileRetry is the input whose send may or may not have reached the Host
// (5.4). /retry sends it again with the same input IDs.
type mobileRetry struct {
	id         inbox.ID
	inputs     []inbox.Input
	generation string
	retrying   bool
}

// The kinds of picker (6.1, 6.4, 7.1, 7.3).
const (
	mobilePickerCommand  = "command"
	mobilePickerRetry    = "retry"
	mobilePickerProvider = "provider"
	mobilePickerModel    = "model"
	mobilePickerEffort   = "effort"
	mobilePickerFast     = "fast"
	mobilePickerExport   = "export"
)

// mobilePickerState is the picker a device has open (6.1). data is what the
// choice needs after the picker: the next stage's lists and revision, the lines
// the choices run, or the export choices (7章).
type mobilePickerState struct {
	id         string
	kind       string
	title      string
	hint       string
	detail     string
	options    []string
	selection  int
	back       bool
	generation string
	revision   uint64
	data       any
}

// mobileAdopted is the permission state the poll of 7.4 took.
type mobileAdopted struct {
	generation string
	state      permission.ModeSnapshot
}

// mobileMessageData is one message part (8.3).
type mobileMessageData struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Role        string `json:"role,omitzero"`
	Text        string `json:"text,omitzero"`
	At          string `json:"at,omitzero"`
	Clipped     bool   `json:"clipped"`
	UnsafeLinks bool   `json:"unsafeLinks"`
	Code        string `json:"code,omitzero"`
	PeerID      string `json:"peerId,omitzero"`
	PeerKind    string `json:"peerKind,omitzero"`
}

// mobileToolCallData is one call of a tools part (8.4).
type mobileToolCallData struct {
	Name   string `json:"name"`
	Target string `json:"target,omitzero"`
	Status string `json:"status"`
}

// mobileToolsData is one tools part (8.4).
type mobileToolsData struct {
	ID    string               `json:"id"`
	Kind  string               `json:"kind"`
	Calls []mobileToolCallData `json:"calls"`
}

// mobileModelData is the model a session runs with (8.5).
type mobileModelData struct {
	Provider    string `json:"provider,omitzero"`
	Model       string `json:"model,omitzero"`
	Name        string `json:"name,omitzero"`
	Effort      string `json:"effort,omitzero"`
	Fast        bool   `json:"fast,omitzero"`
	DisplayName string `json:"displayName,omitzero"`
	RouteMark   string `json:"routeMark,omitzero"`
}

// mobileStatusData is the one status part (8.5).
type mobileStatusData struct {
	ID             string             `json:"id"`
	Kind           string             `json:"kind"`
	Connected      bool               `json:"connected"`
	Running        bool               `json:"running"`
	Busy           bool               `json:"busy"`
	Failure        string             `json:"failure,omitzero"`
	Model          *mobileModelData   `json:"model,omitzero"`
	PermissionMode string             `json:"permissionMode,omitzero"`
	OlderHistory   bool               `json:"olderHistory"`
	Stats          *mobileStatusStats `json:"stats,omitzero"`
	PendingModel   *mobileModelData   `json:"pendingModel,omitzero"`
	Wait           *mobileWaitData    `json:"wait,omitzero"`
}

// mobileWaitData is the wait object of the status part (8.5).
type mobileWaitData struct {
	Kind  string `json:"kind"`
	Until string `json:"until,omitzero"`
}

// mobileApprovalData is one pending approval (8.6).
type mobileApprovalData struct {
	Generation string `json:"generation,omitzero"`
	Revision   uint64 `json:"revision,omitzero"`
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Operation  string `json:"operation"`
	Tool       string `json:"tool,omitzero"`
	Scope      string `json:"scope,omitzero"`
	Deadline   string `json:"deadline,omitzero"`
	Caution    string `json:"caution,omitzero"`
}

// mobileDraftData is the answer in progress (8.7).
type mobileDraftData struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// The live parts carry these IDs (8.1).
const (
	mobileStatusID = "status"
	mobileDraftID  = "draft"
)

// mobilePartText makes a part's string encodable: text that is not valid UTF-8
// becomes U+FFFD, so the part keeps its place (8.8).
func mobilePartText(text string) string {
	return strings.ToValidUTF8(text, "\uFFFD")
}

// mobilePartTime formats a recorded time as 8.3 and 8.6 ask: UTC, to the
// second, RFC 3339.
func mobilePartTime(at time.Time) string {
	return at.UTC().Format(time.RFC3339)
}

// mobilePartData encodes a part. A value that cannot be encoded still yields a
// part with its id and kind (8.8).
func mobilePartData(value any, id, kind string) []byte {
	data, err := json.Marshal(value)
	if err == nil {
		return data
	}
	bare, _ := json.Marshal(struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	}{ID: id, Kind: kind})
	return bare
}

// mobileParts builds the parts of one snapshot (8章): the history parts in the
// order of 8.2, then status, approvals and the draft.
func mobileParts(snapshot tui.Snapshot, permissions permission.ModeSnapshot) []mobilePart {
	return mobilePartsAt(snapshot, permissions, mobileLiveState{}, time.Now())
}

func mobilePartsAt(snapshot tui.Snapshot, permissions permission.ModeSnapshot, live mobileLiveState, now time.Time) []mobilePart {
	parts := make([]mobilePart, 0, len(snapshot.Entries)+len(permissions.Pending)+2)
	// order counts the entries already seen with the same sequence (8.2).
	order := make(map[int64]int, len(snapshot.Entries))
	for _, entry := range snapshot.Entries {
		// The TUI advances Sequence when it groups calls from one turn.
		// Anchor both message and tools to the group's original response,
		// so appending a call replaces the part instead of duplicating it.
		sequence := entry.Sequence
		if len(entry.Calls) > 0 && entry.Calls[0].Source != 0 {
			sequence = entry.Calls[0].Source
		}
		position := order[int64(sequence)]
		order[int64(sequence)] = position + 1
		if entry.Text != "" || entry.Code != "" {
			id := fmt.Sprintf("m%d.%d", sequence, position)
			value := mobileMessageData{
				ID:          id,
				Kind:        mobileKindMessage,
				Role:        mobilePartText(entry.Role),
				Text:        mobilePartText(entry.Text),
				At:          mobilePartTime(entry.At),
				Clipped:     entry.Clipped,
				UnsafeLinks: entry.UnsafeLinks,
				Code:        mobilePartText(entry.Code),
				PeerID:      mobilePartText(entry.PeerID),
				PeerKind:    mobilePartText(entry.PeerKind),
			}
			parts = append(parts, mobilePart{ID: id, Kind: mobileKindMessage, Data: mobilePartData(value, id, mobileKindMessage)})
		}
		if len(entry.Calls) > 0 {
			id := fmt.Sprintf("t%d.%d", sequence, position)
			calls := make([]mobileToolCallData, 0, len(entry.Calls))
			for _, call := range entry.Calls {
				name, target := tui.DisplayTool(call.Name, call.Target)
				calls = append(calls, mobileToolCallData{
					Name:   mobilePartText(name),
					Target: mobilePartText(target),
					Status: mobilePartText(string(mobileToolCallStatus(call, snapshot.Operations, permissions))),
				})
			}
			value := mobileToolsData{ID: id, Kind: mobileKindTools, Calls: calls}
			parts = append(parts, mobilePart{ID: id, Kind: mobileKindTools, calls: entry.Calls, Data: mobilePartData(value, id, mobileKindTools)})
		}
	}
	// The parts are in 8.2 order even if the entries are not.
	slices.SortStableFunc(parts, func(a, b mobilePart) int {
		switch {
		case mobileHistoryBefore(a.ID, b.ID):
			return -1
		case mobileHistoryBefore(b.ID, a.ID):
			return 1
		}
		return 0
	})

	status := mobileStatusData{
		ID:           mobileStatusID,
		Kind:         mobileKindStatus,
		Connected:    snapshot.Connected,
		Running:      snapshot.Running,
		Busy:         snapshot.MainBusy(),
		Failure:      mobilePartText(snapshot.Failure),
		OlderHistory: snapshot.OlderDropped,
	}
	if snapshot.Selection != nil {
		status.Model = mobileSelectionModel(snapshot.Selection)
	}
	if snapshot.PendingSelection != nil {
		status.PendingModel = mobileSelectionModel(snapshot.PendingSelection)
	}
	status.Wait = mobileStatusWait(snapshot)
	status.Stats = mobileStatusStatsData(snapshot, live, now)
	if permissions.Enabled {
		status.PermissionMode = mobilePartText(string(permissions.Mode))
	}
	parts = append(parts, mobilePart{ID: status.ID, Kind: mobileKindStatus, Data: mobilePartData(status, status.ID, mobileKindStatus)})

	for _, pending := range permissions.Pending {
		id := "a." + mobilePartText(pending.ID)
		value := mobileApprovalData{
			Generation: snapshot.Generation,
			Revision:   permissions.Revision,
			ID:         id,
			Kind:       mobileKindApproval,
			Operation:  mobilePartText(pending.ID),
			Tool:       mobilePartText(pending.Tool),
			Scope:      mobilePartText(pending.Scope),
		}
		if !pending.Deadline.IsZero() {
			value.Deadline = mobilePartTime(pending.Deadline)
		}
		if pending.Tool == "Bash" {
			value.Caution = "あなたの権限で、ファイル、ネットワーク、ログイン情報を使って動きます。OS の隔離はありません"
		}
		parts = append(parts, mobilePart{ID: id, Kind: mobileKindApproval, Data: mobilePartData(value, id, mobileKindApproval)})
	}

	if draft := snapshot.DraftText(); draft != "" {
		value := mobileDraftData{ID: mobileDraftID, Kind: mobileKindDraft, Text: mobilePartText(draft)}
		parts = append(parts, mobilePart{ID: value.ID, Kind: mobileKindDraft, Data: mobilePartData(value, value.ID, mobileKindDraft)})
	}
	return parts
}

func mobileSelectionModel(selection *sessionstore.RuntimeSelection) *mobileModelData {
	if selection == nil {
		return nil
	}
	return &mobileModelData{
		Provider: mobilePartText(selection.Provider),
		Model:    mobilePartText(selection.Model),
		Name:     mobilePartText(selection.Name),
		Effort:   mobilePartText(string(selection.Effort)),
		Fast:     selection.Fast,
	}
}

func mobileStatusWait(snapshot tui.Snapshot) *mobileWaitData {
	progress := snapshot.Progress
	if progress == nil || progress.Done {
		return nil
	}
	switch progress.Mode {
	case "usage_limit_wait":
		wait := &mobileWaitData{Kind: "usage_limit"}
		if !progress.RetryAt.IsZero() {
			wait.Until = mobilePartTime(progress.RetryAt)
		}
		return wait
	case "claude_code_update_wait":
		return &mobileWaitData{Kind: "claude_code_update"}
	}
	return nil
}

// mobileTerminalStatus is tui's terminalStatus: the operations that ended.
func mobileTerminalStatus(status operation.Status) bool {
	return status == operation.StatusCompleted || status == operation.StatusFailed || status == operation.StatusCanceled
}

// mobileAdopts reports whether a reply from 7.4 replaces the snapshot's
// permission state: the same generation and a newer revision.
func mobileAdopts(view host.View, snapshot tui.Snapshot) bool {
	return view.Generation == snapshot.Generation && view.Permissions.Revision > snapshot.Permissions.Revision
}

// mobileHistoryPart reports whether a part is a history part (8.1).
func mobileHistoryPart(kind string) bool {
	return kind == mobileKindMessage || kind == mobileKindTools
}

// mobileHistoryKey splits a history part ID into its sequence and its order
// inside the sequence (8.2).
func mobileHistoryKey(id string) (kind string, sequence int64, order int, ok bool) {
	if len(id) < 3 {
		return "", 0, 0, false
	}
	switch id[0] {
	case 'm':
		kind = mobileKindMessage
	case 't':
		kind = mobileKindTools
	default:
		return "", 0, 0, false
	}
	number, position, found := strings.Cut(id[1:], ".")
	if !found || !mobileDecimal(number) || !mobileDecimal(position) {
		return "", 0, 0, false
	}
	value, err := strconv.ParseInt(number, 10, 64)
	if err != nil || value < 0 {
		return "", 0, 0, false
	}
	positionValue, err := strconv.ParseInt(position, 10, 32)
	if err != nil || positionValue < 0 {
		return "", 0, 0, false
	}
	return kind, value, int(positionValue), true
}

// mobileDecimal reports whether s is a decimal number: digits only, no sign and
// no space.
func mobileDecimal(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// mobileHistoryBefore reports whether a history part sorts before another
// (8.2); IDs that do not parse have no place in the order.
func mobileHistoryBefore(a, b string) bool {
	aKind, aSequence, aOrder, aOK := mobileHistoryKey(a)
	bKind, bSequence, bOrder, bOK := mobileHistoryKey(b)
	if !aOK || !bOK {
		return false
	}
	return mobileHistoryLess(aKind, aSequence, aOrder, bKind, bSequence, bOrder)
}

// mobileHistoryLess orders two parsed history part keys: the sequence, then the
// order inside it, then the kind, so the message of an Entry comes before its
// tools (8.2).
func mobileHistoryLess(aKind string, aSequence int64, aOrder int, bKind string, bSequence int64, bOrder int) bool {
	if aSequence != bSequence {
		return aSequence < bSequence
	}
	if aOrder != bOrder {
		return aOrder < bOrder
	}
	return aKind == mobileKindMessage && bKind == mobileKindTools
}

// mobileEpoch draws the epoch of a new view: 16 hex digits (9.3).
func mobileEpoch() string {
	var value [8]byte
	if _, err := rand.Read(value[:]); err != nil {
		// A fixed epoch would merge two displays after a restart.
		panic("mobile: cannot draw the display epoch: " + err.Error())
	}
	return hex.EncodeToString(value[:])
}

// mobileNewView starts the display of one session (7.1). A nil reader keeps
// it without a Host, driven by take alone.
func mobileNewView(ctx context.Context, id string, name session.ID, reader mobileReader, poll time.Duration) *mobileView {
	ctx, stopFunc := context.WithCancel(ctx)
	view := &mobileView{
		id:       id,
		name:     name,
		model:    tui.NewModel(name),
		reader:   reader,
		poll:     poll,
		ctx:      ctx,
		stopFunc: stopFunc,
		epoch:    mobileEpoch(),
		wake:     make(chan struct{}),
		mark:     make(chan struct{}, 1),
	}
	view.take = view.model.Snapshot
	if reader != nil {
		view.idleAfter = 2 * time.Minute
		view.touch()
	}
	return view
}

// stop ends the view's goroutines and closes its permission watch; the Host and
// the session are left alone (7.2, 4.3).
func (v *mobileView) stop() {
	v.stopFunc()
	v.mu.Lock()
	if v.idle != nil {
		v.idle.Stop()
		v.idle = nil
	}
	watch := v.watch
	v.watch = nil
	v.mu.Unlock()
	mobileCloseWatch(watch)
}

// touch wakes a suspended view on any request, including /open and /retry.
func (v *mobileView) touch() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.observeLocked()
}

func (v *mobileView) observeLocked() {
	if v.idleAfter <= 0 || v.ctx.Err() != nil {
		return
	}
	if v.cancelObservation == nil {
		ctx, cancel := context.WithCancel(v.ctx)
		v.cancelObservation = cancel
		go v.observe(ctx)
	}
	if v.idle != nil {
		v.idle.Stop()
		v.idle = nil
	}
	if v.subs == 0 && v.panels == 0 {
		v.idleGeneration++
		generation := v.idleGeneration
		v.idle = time.AfterFunc(v.idleAfter, func() { v.suspend(generation) })
	}
}

func (v *mobileView) suspend(generation uint64) {
	// A permission decision may be using the control connection.
	v.permissionMu.Lock()
	defer v.permissionMu.Unlock()
	v.mu.Lock()
	if v.idle == nil || v.idleGeneration != generation || v.subs != 0 || v.panels != 0 {
		v.mu.Unlock()
		return
	}
	v.idle = nil
	v.cancelObservation()
	v.cancelObservation = nil
	watch := v.watch
	v.watch = nil
	v.mu.Unlock()
	mobileCloseWatch(watch)
}

func (v *mobileView) observe(ctx context.Context) {
	// A reconnect can race cancellation. Finish the previous subscription
	// before asking Watch to continue at the model's canonical cursor.
	v.observationMu.Lock()
	defer v.observationMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	var workers sync.WaitGroup
	workers.Go(func() { v.rebuild(ctx) })
	workers.Go(func() { v.pollApprovals(ctx) })
	_ = tui.Watch(ctx, v.reader, v.model, v.markChanged)
	workers.Wait()
}

// markChanged marks the view changed without waiting (7.1.5).
func (v *mobileView) markChanged() {
	select {
	case v.mark <- struct{}{}:
	default:
	}
}

// rebuild coalesces the marks into one rebuild at a time (7.3).
func (v *mobileView) rebuild(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-v.mark:
			v.refresh()
		}
	}
}

// pollApprovals asks the Host for newer pending approvals (7.4).
func (v *mobileView) pollApprovals(ctx context.Context) {
	ticker := time.NewTicker(v.poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// A change nobody connected can see is not worth a read (7.4).
		v.mu.Lock()
		subs := v.subs
		v.mu.Unlock()
		if subs == 0 || v.reader == nil {
			continue
		}
		snapshot := v.take()
		// A watch is for one generation: once the display follows another one,
		// it is given up (4.3).
		v.dropStaleWatch(snapshot.Generation)
		if !snapshot.Connected || !snapshot.Running {
			continue
		}
		view, err := v.reader.Inspect(ctx, v.name, snapshot.After, 1)
		if err != nil {
			// The next poll asks again (7.4).
			continue
		}
		if !mobileAdopts(view, snapshot) {
			continue
		}
		v.mu.Lock()
		v.adopted = mobileAdopted{generation: view.Generation, state: view.Permissions}
		v.mu.Unlock()
		// Only a mark: the coalesced rebuild of 7.3 does the work.
		v.markChanged()
	}
}

// refresh rebuilds the parts and advances the change number (7.3, 9.3).
func (v *mobileView) refresh() {
	v.rebuildParts(false)
}

// permissionState is the permission state the display shows: the snapshot's
// own, or the newer state the poll of 7.4 took for the same generation (7.4,
// 4.4). Snapshot takes the model's lock, so it is read outside v.mu.
func (v *mobileView) permissionState(snapshot tui.Snapshot) permission.ModeSnapshot {
	v.mu.Lock()
	adopted := v.adopted
	v.mu.Unlock()
	permissions := snapshot.Permissions
	if adopted.generation == snapshot.Generation && adopted.state.Revision > permissions.Revision {
		permissions = adopted.state
	}
	return permissions
}

// rebuildParts rebuilds the parts from one snapshot and stamps the change
// numbers of 9.3: a kept part keeps its numbers, a changed part takes the next
// one, a new live part is created at it, and a history part that older made
// appear is 0/0 and advances nothing.
func (v *mobileView) rebuildParts(older bool) {
	// One rebuild at a time, from the snapshot to the stamped parts: two of
	// them overlapping could stamp the older snapshot last, and its history
	// parts would vanish from the display (8.1).
	v.rebuildMu.Lock()
	defer v.rebuildMu.Unlock()

	snapshot := v.take()
	next := mobilePartsAt(snapshot, v.permissionState(snapshot), v.liveState(), time.Now())

	v.mu.Lock()
	defer v.mu.Unlock()
	kept := make(map[string]mobilePart, len(v.parts))
	earliest := ""
	for _, part := range v.parts {
		kept[part.ID] = part
		// The earliest history part the display already held: with older,
		// the parts that sort before it are the ones the load added (9.3,
		// 10.1).
		if mobileHistoryPart(part.Kind) && (earliest == "" || mobileHistoryBefore(part.ID, earliest)) {
			earliest = part.ID
		}
	}
	changed := false
	for index := range next {
		part := &next[index]
		old, ok := kept[part.ID]
		if ok {
			delete(kept, part.ID)
		}
		switch {
		case ok && slices.Equal(old.Data, part.Data):
			part.Created, part.Changed = old.Created, old.Changed
		case ok && part.ID == mobileStatusID && mobileStatusPartsEqual(old.Data, part.Data):
			part.Created, part.Changed = old.Created, old.Changed
			part.Data = old.Data
		case ok:
			part.Created = old.Created
			part.Changed = v.serial + 1
			changed = true
		case older && mobileHistoryPart(part.Kind) && (earliest == "" || mobileHistoryBefore(part.ID, earliest)):
			// The older page made this history part appear: it is old, so
			// both numbers are 0 and adding it advances nothing (9.3). A
			// history part that sorts after the earliest one the display
			// held came from elsewhere, so it is new like any other (10.1).
			part.Created, part.Changed = 0, 0
		default:
			part.Created, part.Changed = v.serial+1, v.serial+1
			changed = true
		}
	}
	// A part that is gone changed the display too.
	if len(kept) != 0 {
		changed = true
	}
	if changed {
		v.serial++
	}
	v.parts = next
	if changed {
		// Wake the connections: a rebuild that changed nothing sends
		// nothing (9.1, 9.3).
		close(v.wake)
		v.wake = make(chan struct{})
	}
}

// refreshOlder rebuilds the parts after LoadOlder; the history parts that load
// added are old parts, created and changed at 0, and anything else that shows
// up is new (9.3, 10.1).
func (v *mobileView) refreshOlder() {
	v.rebuildParts(true)
}

// subscribe counts one stream connection and returns its release (7.4).
func (v *mobileView) subscribe() func() {
	v.mu.Lock()
	v.subs++
	v.observeLocked()
	if v.subs == 1 && v.host != nil && v.ctx != nil {
		liveCtx, cancel := context.WithCancel(v.ctx)
		v.liveCancel = cancel
		go v.mobileWatchSpend(liveCtx, v.spendInterval)
		go v.mobileWatchChildSubscriptions(liveCtx)
	}
	v.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			v.mu.Lock()
			v.subs--
			v.observeLocked()
			if v.subs == 0 && v.liveCancel != nil {
				v.liveCancel()
				v.liveCancel = nil
			}
			v.mu.Unlock()
		})
	}
}

// A topology-only connection needs the main model, but not the chat's
// spend, subscription or approval polling.
func (v *mobileView) subscribePanel() func() {
	v.mu.Lock()
	v.panels++
	v.observeLocked()
	v.mu.Unlock()
	return sync.OnceFunc(func() {
		v.mu.Lock()
		v.panels--
		v.observeLocked()
		v.mu.Unlock()
	})
}

// changed returns the channel that is closed at the next rebuild (7.3).
func (v *mobileView) changed() <-chan struct{} {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.wake
}

// state returns the parts, the change number and the epoch under one lock.
func (v *mobileView) state() ([]mobilePart, uint64, string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]mobilePart(nil), v.parts...), v.serial, v.epoch
}

// Keep independent failures for a paired device. The bridge is a temporary
// retry buffer, not an unbounded transcript. Never evict an earlier failure.
const mobileRetryLimit = 16

func (v *mobileView) rememberRetry(ctx context.Context, retry *mobileRetry) bool {
	key := mobileRequestDevice(ctx)
	v.retryMu.Lock()
	if v.retry == nil {
		v.retry = make(map[mobileDeviceRef][]*mobileRetry)
	}
	for _, current := range v.retry[key] {
		if current.id == retry.id {
			v.retryMu.Unlock()
			return true
		}
	}
	if len(v.retry[key]) >= mobileRetryLimit {
		v.retryMu.Unlock()
		return false
	}
	v.retry[key] = append(v.retry[key], retry)
	v.retryMu.Unlock()
	mobileTrackPending(ctx, v)
	return true
}

func (v *mobileView) retryChoices(ctx context.Context) []*mobileRetry {
	v.retryMu.Lock()
	defer v.retryMu.Unlock()
	return slices.Clone(v.retry[mobileRequestDevice(ctx)])
}

// Do not hold a lock across a Host call. A picker may refer to an earlier
// version of a partial stop. Claim it only while that exact version is pending.
func (v *mobileView) claimRetry(ctx context.Context, retry *mobileRetry) bool {
	v.retryMu.Lock()
	defer v.retryMu.Unlock()
	if retry.retrying || !slices.Contains(v.retry[mobileRequestDevice(ctx)], retry) {
		return false
	}
	retry.retrying = true
	return true
}

func (v *mobileView) finishRetry(ctx context.Context, retry *mobileRetry, remaining []inbox.Input) {
	key := mobileRequestDevice(ctx)
	v.retryMu.Lock()
	defer v.retryMu.Unlock()
	pending := v.retry[key]
	i := slices.Index(pending, retry)
	if i < 0 {
		return
	}
	if len(remaining) != 0 {
		pending[i] = &mobileRetry{id: retry.id, generation: retry.generation, inputs: remaining}
	} else if len(pending) == 1 {
		delete(v.retry, key)
	} else {
		v.retry[key] = slices.Delete(pending, i, i+1)
	}
}

// The device watcher calls this under its own lock. Register pending state
// only after releasing view locks, so there is no inverse lock order.
func (v *mobileView) devicePending(key mobileDeviceRef, revoke bool) bool {
	v.retryMu.Lock()
	if revoke {
		delete(v.retry, key)
	}
	pending := len(v.retry[key]) > 0
	v.retryMu.Unlock()
	v.pickMu.Lock()
	if revoke {
		delete(v.pickers, key)
	}
	pending = pending || v.pickers[key] != nil
	v.pickMu.Unlock()
	return pending
}

// startPicker stores a picker and returns its part (6.1, 6.2).
func (v *mobileView) startPicker(ctx context.Context, state *mobilePickerState) mobilePickerReply {
	if state.id == "" {
		state.id = mobileNewPickerID()
	}
	options := append([]string{}, state.options...)
	v.pickMu.Lock()
	if v.pickers == nil {
		v.pickers = make(map[mobileDeviceRef]*mobilePickerState)
	}
	v.pickers[mobileRequestDevice(ctx)] = state
	v.pickMu.Unlock()
	mobileTrackPending(ctx, v)
	return mobilePickerReply{
		Kind:      mobilePartPicker,
		Picker:    state.id,
		Title:     state.title,
		Hint:      state.hint,
		Detail:    state.detail,
		Options:   options,
		Selection: state.selection,
		Back:      state.back,
	}
}

// takePicker returns the open picker with this ID and closes it (6.3).
func (v *mobileView) takePicker(ctx context.Context, id string) (*mobilePickerState, bool) {
	key := mobileRequestDevice(ctx)
	v.pickMu.Lock()
	defer v.pickMu.Unlock()
	picker := v.pickers[key]
	if picker == nil || picker.id != id {
		return nil, false
	}
	delete(v.pickers, key)
	return picker, true
}

// mobileNewPickerID draws the ID of a picker: 16 hexadecimal digits (6.1).
func mobileNewPickerID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(raw[:])
}

// mobileNewInputID draws the ID of an input the bridge sends for a command
// chosen in a picker (6.4).
func mobileNewInputID() inbox.ID { return inbox.ID(mobileRandomID()) }

// mobileRandomID draws a UUID-shaped hex ID.
func mobileRandomID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ""
	}
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	var text [36]byte
	hex.Encode(text[0:8], raw[0:4])
	text[8] = '-'
	hex.Encode(text[9:13], raw[4:6])
	text[13] = '-'
	hex.Encode(text[14:18], raw[6:8])
	text[18] = '-'
	hex.Encode(text[19:23], raw[8:10])
	text[23] = '-'
	hex.Encode(text[24:36], raw[10:16])
	return string(text[:])
}

// mobileNewViewer makes the viewer client of 5.4 together with the display.
// It starts no goroutine and no exchange, so it is ready before any
// connection can use it.
func (v *mobileView) mobileNewViewer() {
	remote := viewer.Remote{ParentID: v.name, Parent: v.reader, Call: v.host.Extension}
	if pages, ok := v.host.(interface {
		ExtensionPages(context.Context, jsontext.Value, func(jsontext.Value) error) error
	}); ok {
		remote.CallPages = pages.ExtensionPages
	}
	v.viewer = viewer.NewClient(remote, viewer.New(viewer.SubagentOptions()), nil)
}
