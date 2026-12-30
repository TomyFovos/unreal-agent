//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/internal/displaytext"
)

// The kinds of an event (3.5).
const (
	mobileNotifyTurn     = "turn"
	mobileNotifyApproval = "approval"
)

// The fixed body text a push notification carries for each kind.
const (
	mobilePushApproval = "承認待ちがあります"
	mobilePushConfirm  = "確認が必要です"
	mobilePushFailure  = "エラーが発生しました"
	mobilePushDone     = "応答が完了しました"
)

// mobileNotifyLimit is the history page every watch read asks for (10章の結果).
const mobileNotifyLimit = 128

// mobileNotifyBuffer is how far one connection may fall behind before its
// events are dropped (3.6).
const mobileNotifyBuffer = 64

// mobileNotifyReadLimit is the longest one read of a session may take.
const mobileNotifyReadLimit = 5 * time.Second

// mobileNotifyEvent is one event of 3.5.
type mobileNotifyEvent struct {
	Kind    string `json:"kind"`    // "turn" or "approval"
	Session string `json:"session"` // the same ID GET /sessions lists
}

// mobilePushEvent is one event of the push side, with the session name for
// the notification title and the fixed text for its kind.
type mobilePushEvent struct {
	Kind        string
	Session     string
	SessionName string
	Body        string
}

// Inspect and the optional InspectBefore neither start a Host nor resume a session.
type mobileNotifyReader interface {
	Inspect(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int) (host.View, error)
}

// mobileNotifyState is what the watch remembers of one session (3.3).
type mobileNotifyState struct {
	generation string
	after      sessionstore.Sequence
	pending    map[string]struct{}
	background bool
}

// mobileNotifier watches the ledger's sessions while at least one
// GET /notifications is connected (3.1).
type mobileNotifier struct {
	bridge *mobileBridge

	// Hooks the tests replace (7.1).
	poll   time.Duration
	limit  time.Duration
	list   func(context.Context) ([]mobileSession, error)
	reader func(socket string) mobileNotifyReader

	mu  sync.Mutex
	run *mobileNotifyRun
}

// mobileNotifyRun is one stretch of watching: it starts with the first
// connection and ends with the last (3.1). A run's subscribers belong to the
// run, so a restarted watch never receives an event of the one before it.
type mobileNotifyRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	subs   map[*mobileNotifySub]struct{}
}

// mobileNotifySub is one acquired connection (3.6). A sub listens to exactly
// one of the two channels: events for an SSE connection, push for the sender.
type mobileNotifySub struct {
	events chan mobileNotifyEvent
	push   chan mobilePushEvent
	run    *mobileNotifyRun
}

// newMobileNotifier builds the watcher. It does not start the loop yet.
func newMobileNotifier(b *mobileBridge) *mobileNotifier {
	return &mobileNotifier{
		bridge: b,
		poll:   time.Second, // 3.2
		limit:  mobileNotifyReadLimit,
		list:   b.listSessions,
		reader: func(socket string) mobileNotifyReader { return b.client(socket) },
	}
}

// acquire returns the channel of events for one connection and the function
// that releases it. The first acquire starts the watcher; the last release
// stops it and drops everything it remembered (3.1). Events are handed to
// every acquired channel in the order found; a connection that is behind
// loses its event and never blocks the others (3.6).
func (n *mobileNotifier) acquire() (<-chan mobileNotifyEvent, func()) {
	sub := &mobileNotifySub{events: make(chan mobileNotifyEvent, mobileNotifyBuffer)}
	n.subscribe(sub)
	var once sync.Once
	return sub.events, func() {
		once.Do(func() { n.release(sub) })
	}
}

// acquirePush returns the channel of push events for the sender and the
// function that releases it. It shares the run and its once-guarded release.
func (n *mobileNotifier) acquirePush() (<-chan mobilePushEvent, func()) {
	sub := &mobileNotifySub{push: make(chan mobilePushEvent, mobileNotifyBuffer)}
	n.subscribe(sub)
	var once sync.Once
	return sub.push, func() {
		once.Do(func() { n.release(sub) })
	}
}

// subscribe adds one connection to the run, starting the watch on the first.
func (n *mobileNotifier) subscribe(sub *mobileNotifySub) {
	n.mu.Lock()
	if n.run == nil {
		ctx, cancel := context.WithCancel(n.bridge.ctx)
		n.run = &mobileNotifyRun{cancel: cancel, done: make(chan struct{}), subs: map[*mobileNotifySub]struct{}{}}
		go n.watch(ctx, n.run)
	}
	sub.run = n.run
	n.run.subs[sub] = struct{}{}
	n.mu.Unlock()
}

// readLimit is the timeout of one read; a zero limit means the default.
func (n *mobileNotifier) readLimit() time.Duration {
	if n.limit <= 0 {
		return mobileNotifyReadLimit
	}
	return n.limit
}

// release drops one connection and, for the last, stops the watcher and waits
// for everything it remembered to be dropped (3.1).
func (n *mobileNotifier) release(sub *mobileNotifySub) {
	run := sub.run
	if run == nil {
		return
	}
	n.mu.Lock()
	if _, ok := run.subs[sub]; !ok {
		n.mu.Unlock()
		return
	}
	delete(run.subs, sub)
	var done chan struct{}
	if len(run.subs) == 0 {
		run.cancel()
		done = run.done
		if n.run == run {
			n.run = nil
		}
	}
	n.mu.Unlock()
	if done != nil {
		<-done
	}
}

// watch is the loop of 3.2. What it remembers lives and dies with the run
// (3.1).
func (n *mobileNotifier) watch(ctx context.Context, run *mobileNotifyRun) {
	defer close(run.done)
	states := map[string]*mobileNotifyState{}
	for {
		n.round(ctx, run, states)
		select {
		case <-ctx.Done():
			return
		case <-time.After(n.poll):
		}
	}
}

// round is one pass of 3.2: one session's failure never stops the others.
func (n *mobileNotifier) round(ctx context.Context, run *mobileNotifyRun, states map[string]*mobileNotifyState) {
	sessions, err := n.list(ctx)
	if err != nil {
		// A ledger that cannot be read leaves what is remembered untouched.
		return
	}
	seen := make(map[string]struct{}, len(sessions))
	for _, entry := range sessions {
		if ctx.Err() != nil {
			return
		}
		seen[mobileSessionID(entry.state, entry.name)] = struct{}{}
		n.observe(ctx, run, states, entry)
	}
	for id := range states {
		if _, present := seen[id]; !present {
			delete(states, id)
		}
	}
}

// mobileNotifySeedTail takes the cursor, background mode and pending approvals from the
// same observation. The first connection must not replay old notifications.
// Only readers without backward history or its metadata need the page scan.
func mobileNotifySeedTail(ctx context.Context, reader mobileNotifyReader, name session.ID) (*mobileNotifyState, bool) {
	back, ok := reader.(tui.BackwardReader)
	if !ok {
		return nil, false
	}
	tail, err := back.InspectBefore(ctx, name, 0, 1)
	if err != nil {
		var e *gateway.Error
		if errors.As(err, &e) && e.Code == "unknown_method" {
			return nil, false
		}
		return nil, true
	}
	if !tail.Running {
		return nil, true
	}
	if tail.HistoryState == nil || tail.History.More {
		return nil, false
	}
	return &mobileNotifyState{
		generation: tail.Generation,
		after:      tail.History.NextAfter,
		background: tail.HistoryState.Background,
		pending:    mobileNotifyPending(tail.Permissions.Pending),
	}, true
}

// observe reads one session and publishes the events it found (3.2-3.4).
func (n *mobileNotifier) observe(ctx context.Context, run *mobileNotifyRun, states map[string]*mobileNotifyState, entry mobileSession) {
	id := mobileSessionID(entry.state, entry.name)
	socket, ok := n.targetSocket(ctx, entry)
	if !ok {
		delete(states, id)
		return
	}
	n.observeReader(ctx, run, states, entry, n.reader(socket))
}

func (n *mobileNotifier) observeReader(ctx context.Context, run *mobileNotifyRun, states map[string]*mobileNotifyState, entry mobileSession, reader mobileNotifyReader) {
	id := mobileSessionID(entry.state, entry.name)
	state := states[id]
	name := session.ID(entry.name)
	var view host.View
	var err error
	if state != nil {
		readCtx, cancel := context.WithTimeout(ctx, n.readLimit())
		view, err = reader.Inspect(readCtx, name, state.after, mobileNotifyLimit)
		cancel()
		if err != nil || !view.Running {
			delete(states, id)
			return
		}
		if state.generation != view.Generation {
			delete(states, id)
			state = nil
		}
	}
	if state == nil {
		seedCtx, seedCancel := context.WithTimeout(ctx, n.readLimit())
		seed, supported := mobileNotifySeedTail(seedCtx, reader, name)
		seedCancel()
		if supported {
			if seed != nil {
				states[id] = seed
			}
			return
		}
		readCtx, cancel := context.WithTimeout(ctx, n.readLimit())
		view, err = reader.Inspect(readCtx, name, 0, mobileNotifyLimit)
		cancel()
	}
	if err != nil || !view.Running {
		// 3.2 step 2: a session that cannot be read, or that the Host let go,
		// is forgotten. The next sight of it is a first sight.
		delete(states, id)
		return
	}
	if state == nil {
		state = &mobileNotifyState{generation: view.Generation}
		latest, err := n.read(ctx, reader, entry, state, nil, view)
		if err != nil {
			delete(states, id)
			return
		}
		state.pending = mobileNotifyPending(latest.Permissions.Pending)
		states[id] = state
		return
	}
	var events []mobilePushEvent
	latest, err := n.read(ctx, reader, entry, state, &events, view)
	if err != nil {
		// Events of the pages before the failure go with what is forgotten.
		delete(states, id)
		return
	}
	pending := mobileNotifyPending(latest.Permissions.Pending)
	for _, waiting := range latest.Permissions.Pending {
		if _, known := state.pending[waiting.ID]; !known {
			events = append(events, mobilePushEvent{Kind: mobileNotifyApproval, Session: id, SessionName: entry.name, Body: mobilePushApproval})
		}
	}
	state.pending = pending
	for _, event := range events {
		n.publish(run, event)
	}
}

// read consumes one page and every page after it, so a round reads the rest
// of what it found (3.3, 3.4).
func (n *mobileNotifier) read(ctx context.Context, reader mobileNotifyReader, entry mobileSession, state *mobileNotifyState, events *[]mobilePushEvent, view host.View) (host.View, error) {
	id := mobileSessionID(entry.state, entry.name)
	for {
		if err := ctx.Err(); err != nil {
			return host.View{}, err
		}
		// Discard partial events if a restart races a multi-page read, and
		// never loop on a malformed cursor.
		if !view.Running || view.Generation != state.generation || (view.History.More && view.History.NextAfter <= state.after) {
			return host.View{}, errors.New("mobile: notification history changed during scan")
		}
		for _, item := range view.History.Items {
			n.merge(item, state, id, entry.name, events)
		}
		state.after = view.History.NextAfter
		if !view.History.More {
			return view, nil
		}
		readCtx, cancel := context.WithTimeout(ctx, n.readLimit())
		next, err := reader.Inspect(readCtx, session.ID(entry.name), view.History.NextAfter, mobileNotifyLimit)
		cancel()
		if err != nil {
			return host.View{}, err
		}
		view = next
	}
}

// mobileForHuman reports a message the agent addressed to the user. It keeps
// the condition of displaytext.ForHuman, which upstream a35d331 removed when
// the main agent's text stopped folding into the background line.
func mobileForHuman(text string) bool {
	text = strings.TrimSpace(text)
	return strings.HasPrefix(text, "【報告】") || strings.HasPrefix(text, "【要確認】")
}

// merge folds one history item into the watch (3.4).
func (n *mobileNotifier) merge(item host.HistoryItem, state *mobileNotifyState, id, sessionName string, events *[]mobilePushEvent) {
	switch item.Kind {
	case sessionstore.ItemInput:
		input, ok := item.Data.(inbox.Input)
		if !ok {
			return
		}
		switch input.Kind {
		case inbox.InputPeer:
			state.background = true
		case inbox.InputExternal:
			state.background = false
		}
	case sessionstore.ItemModelResponse:
		if events == nil {
			return
		}
		response, ok := item.Data.(sessionstore.ModelResponse)
		if !ok {
			return
		}
		tools, human, confirm := false, false, false
		for _, output := range response.Response.Output {
			if _, ok := output.Data.(llm.ToolCall); ok {
				tools = true
			}
			// The condition of observeDisplay (history_work.go): a message the
			// PC's screen would show as the agent's own words.
			if message, ok := output.Data.(llm.Message); ok && output.Type == llm.ItemMessage &&
				(message.Role == "" || message.Role == llm.RoleAssistant) &&
				(message.Phase == "" || message.Phase == "commentary" || message.Phase == "final" || message.Phase == "final_answer") {
				text := displaytext.Message(message.Text)
				if mobileForHuman(text) {
					human = true
					if strings.HasPrefix(strings.TrimSpace(text), "【要確認】") {
						confirm = true
					}
				}
			}
		}
		if tools {
			return
		}
		// A response inside background work rings only when it reports to a
		// human or fails; the PC's screen shows those without folding them.
		if state.background && response.Response.Failure == nil && !human {
			return
		}
		body := mobilePushDone
		switch {
		case confirm:
			body = mobilePushConfirm
		case response.Response.Failure != nil:
			body = mobilePushFailure
		}
		*events = append(*events, mobilePushEvent{Kind: mobileNotifyTurn, Session: id, SessionName: sessionName, Body: body})
	}
}

// publish hands an event to every acquired connection in the order found. A
// connection that is behind loses the event and never blocks the others
// (3.6). A dropped push event is reported once after unlocking.
func (n *mobileNotifier) publish(run *mobileNotifyRun, event mobilePushEvent) {
	dropped := false
	n.mu.Lock()
	for sub := range run.subs {
		if sub.events != nil {
			select {
			case sub.events <- mobileNotifyEvent{Kind: event.Kind, Session: event.Session}:
			default:
			}
		}
		if sub.push != nil {
			select {
			case sub.push <- event:
			default:
				dropped = true
			}
		}
	}
	n.mu.Unlock()
	if dropped && n.bridge != nil && n.bridge.output != nil {
		fmt.Fprint(n.bridge.output, "mobile: the push notification queue is full; one notification was dropped\n")
	}
}

// mobileNotifyPending collects the IDs of the approvals that wait (3.3).
func mobileNotifyPending(pending []permission.Pending) map[string]struct{} {
	waiting := make(map[string]struct{}, len(pending))
	for _, approval := range pending {
		waiting[approval.ID] = struct{}{}
	}
	return waiting
}
