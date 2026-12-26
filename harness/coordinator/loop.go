package coordinator

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
	"github.com/unreallabsai/unreal-agent/harness/subagent/reporting"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

const historyPageSize = 256

const (
	slurpIdleTimeout = time.Millisecond
	slurpMaxItems    = 100
)

const toolCallRunGracePeriod = time.Second

const interruptedOperationResult = "中断されたため結果は不明。必要なら状態を確かめてから続けること"

type coordinator struct {
	approvals    approvalWaits
	dependencies Dependencies
	state        loopState
	stop         stopState
	cancelModel  context.CancelFunc
	// modelCallStarted is when the running model call began. A Claude Code
	// call spans its whole turn, tools included, so the reply path's status
	// counts the busy time from here rather than from the last call's end.
	modelCallStarted   time.Time
	pendingCancels     map[operation.ID]string
	bridgeRequests     chan bridgeRequest
	bridge             *bridgeRound
	turnExternals      int
	modelOrigin        session.TurnID
	modelWindow        record.Locator
	windowContinuation bool // a persisted tool boundary still awaiting a response
	modelRevision      uint64
	modelInputs        int
	deferredContext    []deferredInput
	contextRetry       bool
	recordedInputIDs   map[inbox.ID]bool
	childReports       *reporting.Index // only needed to suppress interrupted-child notices during restore
	// idleRequest and idleOptions are the last real request's shape, kept
	// until the next real call replaces them: the cache keep-alive reuses them.
	idleRequest llm.Request
	idleOptions llm.RequestOptions
	// idlePending reports that idleRequest came from a real call, so the
	// keep-alive has a request to repeat.
	idlePending bool
	cancelIdle  context.CancelCauseFunc
	idleDone    chan struct{}
	// replyRunningID names the user input the forked reply path is answering
	// now (empty when none runs). Stage E keeps that input out of the working
	// path until the reply call finishes.
	replyRunningID inbox.ID
	cancelReply    context.CancelFunc
	replyDone      chan struct{}
	replyResults   chan replyPathResult
	// answeredReplies is the InputID → class/text table of inputs the reply
	// path already answered. applyItem rebuilds it from kind=reply records in
	// sequence order, so replay after a restart reaches the same table and an
	// answered input is never handed to the working path a second time.
	answeredReplies map[inbox.ID]sessionstore.Reply
	// lastModelCallEnd is when the last model call, real or keep-alive,
	// returned. keepAliveExpired gives up on a ring that came too late, and
	// keepAliveRungAt names the deadline already rung so it rings once.
	lastModelCallEnd  time.Time // wall clock, monotonic stripped
	keepAliveRungAt   time.Time
	keepAliveExpired  bool
	modelRetry        <-chan time.Time
	backoff           inferenceBackoff
	waitingOnChildren bool
	usageRetryAt      time.Time
	completedChildren []operation.Operation
	failedModel       *failedModelTurn

	restoringOperations bool // replay and restore callbacks can still need the full snapshots
}

type stopState struct {
	request               inbox.ControlMessage
	cancellationRequested bool // Once set, no new nonterminal operations may enter coordinator state.
}

type loopState struct {
	currentTurnID   session.TurnID
	currentTurnType session.TurnType
	toolCalls       map[toolCallKey]toolCallState
	operations      map[operation.ID]operation.Operation // nonterminal or still in use
	operationRefs   map[operation.ID]int                 // live tool calls holding each ID
	settled         map[operation.ID]settledOperation
	settledStarts   int
	availableInputs int
	deliveredInputs int
	// Peer and quiet counts cover inputs still awaiting a model response. The
	// per-turn counts capture only those included in the current request.
	peerInputs      int
	quietInputs     int
	turnPeerInputs  int
	turnQuietInputs int
	// quietAccepted counts the quiet inputs that are a harness-accepted
	// child's ended notice, still undelivered to the model.
	quietAccepted     int
	turnQuietAccepted int
	currentTurnInputs int
	callModel         bool
	grace             <-chan time.Time
	graceToolCalls    map[toolCallKey]struct{}
	instructionsBound bool
	externalInputs    int

	// A stop holds the model until the user's next input, or in a child
	// Session until its parent starts a new attempt.
	interrupted        bool
	interruptExternals int
	childRework        uint64
}

type settledOperation struct {
	status     operation.Status
	childStart bool
}

type toolCallState struct {
	toolCall   llm.ToolCall
	status     *tool.CallStatus
	operations map[operation.ID]struct{}
}

type toolCallKey struct {
	turnID session.TurnID
	callID string
}

type toolCallContext struct {
	withdraw      func(operation.ID) bool
	canFinish     bool
	finishWaiting []string
	operations    []operation.Operation
}

type modelResponseResult struct {
	turnID   session.TurnID
	response llm.Response
	err      error
}

var _ Coordinator = (*coordinator)(nil)

func newLoopState() loopState {
	return loopState{
		toolCalls:      make(map[toolCallKey]toolCallState),
		operations:     make(map[operation.ID]operation.Operation),
		operationRefs:  make(map[operation.ID]int),
		settled:        make(map[operation.ID]settledOperation),
		graceToolCalls: make(map[toolCallKey]struct{}),
	}
}

func (current *coordinator) Run(ctx context.Context) error {
	if current.finished() {
		return nil
	}
	if current.dependencies.ToolHeartbeatInterval < 0 {
		return fmt.Errorf("tool heartbeat interval must not be negative")
	}
	if b, ok := current.dependencies.ContextBuilder.(interface{ ObserveHistory(sessionstore.Item) }); ok {
		id := current.dependencies.Sessions.AddObserver(func(id session.ID, item sessionstore.Item) {
			if id == current.dependencies.SessionID {
				b.ObserveHistory(item)
			}
		})
		defer current.dependencies.Sessions.RemoveObserver(id)
	}
	if err := current.restore(ctx); err != nil {
		return err
	}
	if current.dependencies.AfterRestore != nil {
		current.dependencies.AfterRestore()
	}
	if !current.usageRetryAt.IsZero() {
		current.scheduleUsageRetry()
	}
	defer func() {
		if err := current.clearUsageWait(context.WithoutCancel(ctx)); err != nil {
			slog.Warn("clear usage limit wait", "error", err)
		}
	}()

	err := current.runLoop(ctx)
	if err == nil && current.stop.request.Mode == inbox.StopWhenIdle && current.failedModel != nil {
		return current.failedModel.cause
	}
	return err
}

func (current *coordinator) runLoop(ctx context.Context) error {
	if request := current.dependencies.RestoredStop; request != nil {
		current.acceptStop(*request)
	}
	initialInputs := current.dependencies.InitialInputs
	current.dependencies.InitialInputs = nil
	if err := current.processInputs(ctx, initialInputs); err != nil {
		return err
	}
	if current.stop.request.Mode == inbox.StopHard {
		// The session writer lock proves the old owner is gone. Do not dispatch
		// recovered effects merely to cancel them immediately afterwards.
		for _, op := range current.state.operations {
			if operationIsTerminal(op.Status) {
				continue
			}
			canceled, err := operation.CancelUndispatched(op)
			if err != nil {
				return err
			}
			if err = current.handleOperationUpdate(ctx, canceled); err != nil {
				return err
			}
		}
		if _, err := current.scheduleToolCalls(ctx); err != nil {
			return err
		}
		for _, op := range current.state.operations {
			if operationIsTerminal(op.Status) {
				continue
			}
			canceled, err := operation.CancelUndispatched(op)
			if err != nil {
				return err
			}
			if err = current.handleOperationUpdate(ctx, canceled); err != nil {
				return err
			}
		}
		if _, err := current.reconcileToolCalls(ctx); err != nil {
			return err
		}
		return nil
	}
	// No old local executor is owned by this restored Coordinator. Complete
	// accepted targeted cancellations before an initial-phase actor can restart.
	for _, op := range current.state.operations {
		if op.Status != operation.StatusCanceling || op.Type == operation.TypeRemoteJob {
			continue
		}
		canceled, err := operation.CancelUndispatched(op)
		if err != nil {
			return err
		}
		if err = current.handleOperationUpdate(ctx, canceled); err != nil {
			return err
		}
	}
	modelContext, cancelModels := context.WithCancel(ctx)
	defer cancelModels()
	defer current.interruptModel()
	defer current.stopIdle("session_stopped")
	defer current.stopReplyPath("session_stopped")
	// The reply path's results return here; the coordinator writes every record.
	current.replyResults = make(chan replyPathResult)
	defer func() { current.replyResults = nil }()
	modelResponses := make(chan modelResponseResult)
	current.bridgeRequests = make(chan bridgeRequest)

	inboxOutput := current.dependencies.Inbox.Output()
	operationUpdates := current.dependencies.Operations.Updates()
	statuses, err := current.scheduleToolCalls(ctx)
	if err != nil {
		return err
	}
	if _, err := current.reconcileToolCalls(ctx); err != nil {
		return err
	}
	if err := current.dispatchOperationsToManager(ctx); err != nil {
		return err
	}
	// Startup uses the same event boundary as later turns: queued controls and
	// receipts must be applied before deciding whether to make the first call.
	current.state.callModel = current.state.callModel || toolCallStatusesRequireModelResponse(statuses) ||
		current.windowContinuation && current.failedModel == nil
	callModel, err := current.processEvents(ctx)
	if err != nil {
		return err
	}
	if current.finished() && !current.hasPendingOperations() {
		return nil
	}
	if current.stop.request.Mode == inbox.StopHard {
		stopped, err := current.handleStop(ctx)
		if err != nil {
			return err
		}
		if stopped {
			return ctx.Err()
		}
	} else if callModel {
		if err := current.requestModelResponse(modelContext, modelResponses, false); err != nil {
			return err
		}
	}
	idle := current.isIdle()
	if current.stop.request.Mode == inbox.StopWhenIdle && idle {
		return nil
	}
	setIdle := current.dependencies.SetIdle
	wake := func() bool {
		if !idle {
			return true
		}
		idle = false
		return setIdle == nil || setIdle(false)
	}
	var heartbeat <-chan time.Time
	var keepAlive <-chan time.Time
	var keepAliveAt time.Time
	for {
		current.observeChildWait(ctx)
		if !current.isWaitingForOnlyToolCalls() {
			heartbeat = nil
		} else if heartbeat == nil && current.dependencies.ToolHeartbeatInterval > 0 {
			heartbeat = time.After(current.dependencies.ToolHeartbeatInterval)
		}
		// The cache keep-alive clock runs only while a child is still working
		// or an accepted notice waits, and re-arms from the last call's end.
		if reason := current.keepAliveBlocker(); reason != "" || current.keepAliveAlreadyRung() {
			if keepAlive != nil { // Log disarming once, not on every event while idle.
				current.logKeepAliveSkip(reason, current.now())
			}
			keepAlive = nil
		} else if at := current.keepAliveDeadline(); keepAlive == nil || !at.Equal(keepAliveAt) {
			keepAlive = current.keepAliveTimer()
			keepAliveAt = at
		}
		if idle && setIdle != nil && !setIdle(true) {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-current.approvals.wake:
			current.approvals.wake = nil
			if !wake() {
				return ctx.Err()
			}

		case received := <-current.replyResults:
			if !wake() {
				return ctx.Err()
			}
			if err := current.acceptReplyPath(ctx, received); err != nil {
				return err
			}

		case <-keepAlive:
			keepAlive = nil
			now := current.now()
			if now.Before(keepAliveAt) {
				continue // Wall-clock check only; leave the Session asleep.
			}
			if !wake() {
				return ctx.Err()
			}
			current.ringKeepAlive(modelContext, now)

		case <-current.idleDone:
			if !wake() {
				return ctx.Err()
			}
			current.cancelIdle = nil
			current.idleDone = nil
			current.noteModelCallEnd()

		case <-current.modelRetry:
			if !wake() {
				return ctx.Err()
			}
			current.modelRetry = nil
			current.state.callModel = true

		case <-current.dependencies.ResumeUsageWait:
			if current.usageRetryAt.IsZero() || current.modelRetry == nil {
				continue
			}
			current.modelRetry = nil
			current.state.callModel = true

		case <-current.dependencies.SelectionChanged:
			// processEvents checks whether the pending choice ends a usage wait.

		case received, open := <-inboxOutput:
			if !wake() {
				return ctx.Err()
			}
			if !open {
				return closedInputError(ctx, "inbox output")
			}
			if err := current.processInputs(ctx, []inbox.Input{received}); err != nil {
				return err
			}

		case received, open := <-operationUpdates:
			if !wake() {
				return ctx.Err()
			}
			if !open {
				return closedInputError(ctx, "operation updates")
			}
			if err := current.processOperations(ctx, []operation.Operation{received}); err != nil {
				return err
			}

		case <-heartbeat:
			if !wake() {
				return ctx.Err()
			}
			if err := current.postHeartbeat(ctx); err != nil {
				return err
			}

		case <-current.state.grace:
			if !wake() {
				return ctx.Err()
			}
			current.clearToolGrace()

		case received := <-current.bridgeRequests:
			if !wake() {
				return ctx.Err()
			}
			if err := current.acceptBridgeRequest(ctx, received); err != nil {
				return err
			}

		case received := <-modelResponses:
			if current.cancelModel == nil || received.turnID != current.modelOrigin {
				continue
			}
			if !wake() {
				return ctx.Err()
			}
			received.turnID = current.state.currentTurnID
			if llm.IsContextOverflow(received.err, received.response) {
				if !current.contextRetry && current.usesThreeLayerContext() {
					if err := current.drainInbox(ctx); err != nil {
						return err
					}
					if current.held() || current.stop.request.Mode == inbox.StopHard || current.cancelModel == nil {
						break
					}
					// The overflowing call has returned. Release its context before retrying.
					current.interruptModel()
					if err := current.requestModelResponse(modelContext, modelResponses, true); err != nil {
						return err
					}
					continue
				}
				if received.err == nil {
					received.err = errors.New("provider context window exceeded")
				}
			}
			current.contextRetry = false
			if err := current.processModelResponse(ctx, received); err != nil {
				return err
			}
		}

		callModel, err := current.processEvents(ctx)
		if err != nil {
			return err
		}
		if current.stop.request.Mode == inbox.StopHard {
			stopped, err := current.handleStop(ctx)
			if err != nil {
				return err
			}
			if stopped {
				return ctx.Err()
			}
			continue
		}
		if current.finished() && !current.hasPendingOperations() {
			return nil
		}
		if callModel {
			err = current.requestModelResponse(modelContext, modelResponses, false)
			if err != nil {
				return err
			}
			current.clearToolGrace()
			// heartbeat is cleared immediately at the top of the loop, because now we're waiting for the model response
		}
		idle = current.isIdle()
		if current.stop.request.Mode == inbox.StopWhenIdle && idle {
			return ctx.Err()
		}
	}
}

func (current *coordinator) startIdle(ctx context.Context) {
	if !current.idlePending || current.cancelIdle != nil {
		return
	}
	idle, ok := current.dependencies.LLM.(llm.IdleAdapter)
	if !ok {
		return
	}
	// The last real request stays available for the cache keep-alive clock
	// until the next real call replaces it.
	idleCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	current.cancelIdle, current.idleDone = cancel, done
	request, options := current.idleRequest, current.idleOptions
	go func() {
		defer close(done)
		idle.Idle(idleCtx, request, options)
	}()
}

func (current *coordinator) stopIdle(reason string) {
	if current.cancelIdle != nil {
		current.cancelIdle(errors.New(reason))
		<-current.idleDone
		current.cancelIdle, current.idleDone = nil, nil
	}
}

func (current *coordinator) processEvents(ctx context.Context) (bool, error) {
	// A completed answer need not wait for the next batch of operational
	// updates. The single coordinator still owns durable writes and handoff.
	if current.replyRunningID != "" && ctx.Err() == nil && current.stop.request.Mode != inbox.StopHard {
		select {
		case received := <-current.replyResults:
			if err := current.acceptReplyPath(ctx, received); err != nil {
				return false, err
			}
		default:
		}
	}
	inputs, err := slurpChannel(ctx, current.dependencies.Inbox.Output())
	if err != nil {
		return false, fmt.Errorf("slurp inbox: %w", err)
	}
	if err := current.processInputs(ctx, inputs); err != nil {
		return false, err
	}
	updates, err := slurpChannel(ctx, current.dependencies.Operations.Updates())
	if err != nil {
		return false, fmt.Errorf("slurp operation updates: %w", err)
	}
	if err := current.processOperations(ctx, updates); err != nil {
		return false, err
	}

	if _, err := current.reconcileToolCalls(ctx); err != nil {
		return false, err
	}
	if err := current.deliverBridgeResults(ctx); err != nil {
		return false, err
	}
	if err := current.recordContextRedactions(ctx); err != nil {
		return false, err
	}
	// While Respond owns this turn, only a tool rendezvous may read new
	// inputs. A regular request must wait for the response to be committed.
	if current.cancelModel != nil {
		return false, nil
	}
	if err := current.recordChildCompletions(ctx); err != nil {
		return false, err
	}
	if llm.RequiresToolBatch(current.dependencies.LLM) && len(current.state.toolCalls) != 0 {
		return false, nil
	}
	// Never interpose a completion between a provider's tool calls and
	// the batch of results it requires.
	if err := current.recordApprovalCompletions(ctx); err != nil {
		return false, err
	}
	if current.held() {
		return false, nil
	}
	if err := current.resumeUsageWaitForSelection(ctx); err != nil {
		return false, err
	}
	// Peer inputs are already durable. Keep accepting inputs while maintenance
	// finishes; only user input or explicit control cancels it.
	if current.idleDone != nil || current.modelRetry != nil {
		return false, nil
	}
	callModel := current.state.callModel || (current.wakingInputs() > 0 && len(current.state.graceToolCalls) == 0)
	if callModel && current.replyHoldsQueue() {
		// The reply path is answering an input still waiting in the queue, so
		// this boundary cannot deliver the queue. A turn now would count the
		// held input read without it, losing it, so the turn waits for the
		// forked call to end; the class then decides — an answer stays quiet,
		// a forward, a stop and a failed reply all wake the working path.
		callModel = false
	}
	if callModel {
		if err := current.drainInbox(ctx); err != nil {
			return false, err
		}
		if current.held() {
			return false, nil
		}
	}
	current.state.interrupted = false
	if !callModel && current.isIdle() && !current.finished() && current.failedModel == nil && current.dependencies.OnIdle != nil {
		if err := current.dependencies.OnIdle(ctx, current.state.currentTurnID); err != nil {
			return false, err
		}
	}
	return callModel, nil
}

// held reports whether /stop main keeps the model waiting for the user.
func (current *coordinator) held() bool {
	return current.state.interrupted && current.state.externalInputs == current.state.interruptExternals
}

// interruptAgent ends the agent's current work (/stop main): its model call
// stops and its own operations are canceled, while child agents run on. The
// model is called again for the user's next input, with what arrived since.
func (current *coordinator) interruptAgent(ctx context.Context, reason string) error {
	current.stopIdle("user_interrupt")
	current.backoff = inferenceBackoff{}
	current.modelRetry = nil
	if err := current.clearUsageWait(ctx); err != nil {
		return err
	}
	current.interruptModel()
	current.state.interrupted, current.state.interruptExternals = true, current.state.externalInputs
	for id, op := range current.state.operations {
		if operationIsTerminal(op.Status) || subagentOperation(op) {
			continue
		}
		if err := current.cancelOperation(ctx, id, reason); err != nil {
			return err
		}
	}
	return nil
}

// cancelChildren cancels every child agent this Session started (/stop sub).
func (current *coordinator) cancelChildren(ctx context.Context, reason string) error {
	for id, op := range current.state.operations {
		if operationIsTerminal(op.Status) || !subagentOperation(op) {
			continue
		}
		if err := current.cancelOperation(ctx, id, reason); err != nil {
			return err
		}
	}
	return nil
}

func subagentOperation(op operation.Operation) bool {
	if op.Type != operation.TypeRemoteJob {
		return false
	}
	state, err := operation.DecodeRemoteJobState(op)
	return err == nil && state.Plan.Type == "subagent"
}

func (current *coordinator) processInputs(ctx context.Context, inputs []inbox.Input) error {
	return current.handleInboxInputs(ctx, inputs)
}

func (current *coordinator) drainInbox(ctx context.Context) error {
	inputs, err := current.dependencies.Inbox.Drain(ctx)
	if err != nil {
		return err
	}
	return current.processInputs(ctx, inputs)
}

func (current *coordinator) processOperations(ctx context.Context, updates []operation.Operation) error {
	for _, update := range updates {
		if err := current.handleOperationUpdate(ctx, update); err != nil {
			return err
		}
	}
	return nil
}

func (current *coordinator) processModelResponse(ctx context.Context, modelResponse modelResponseResult) error {
	current.interruptModel()
	// Respond has returned: the cache keep-alive clock counts from here.
	current.noteModelCallEnd()
	if modelResponse.err == nil {
		current.backoff = inferenceBackoff{}
	}
	if modelResponse.err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if modelResponse.response.Stop == llm.StopMaxOutputTokens && modelResponse.response.Failure != nil {
			// A CLI can report both observed output and a terminal execution error.
			result := sessionstore.ModelResponse{TurnID: modelResponse.turnID, Response: modelResponse.response, AdapterError: true}
			if err := current.recordModelResponse(ctx, result); err != nil {
				return err
			}
		}
		var limited llm.UsageLimitFailure
		if errors.As(modelResponse.err, &limited) {
			if until, reached := limited.UsageLimitReset(); reached {
				current.backoff = inferenceBackoff{}
				return current.waitForUsage(ctx, until)
			}
		}
	}
	if err := current.clearUsageWait(ctx); err != nil {
		return err
	}
	if modelResponse.err == nil && modelResponse.response.Stop == llm.StopWindowBoundary && current.windowContinuation {
		current.state.callModel = true
		return nil
	}
	if modelResponse.err != nil {
		var retryable interface{ RetryableModelFailure() bool }
		if current.dependencies.RetryModelFailures && !llm.IsContextOverflow(modelResponse.err, modelResponse.response) && errors.As(modelResponse.err, &retryable) && retryable.RetryableModelFailure() {
			delay := current.backoff.next(current.modelRevision)
			at := time.Now().UTC()
			if record := current.dependencies.RecordActivity; record != nil {
				if err := record(ctx, llm.ActivityRecord{Kind: "model_retry", ID: string(modelResponse.turnID), StartedAt: at, RetryAt: at.Add(delay), Reason: modelResponse.err.Error()}); err != nil {
					slog.Warn("record model retry", "error", err)
				}
			}
			// The failed response has not executed tools. Retry from canonical
			// history in this Session; committed Operations are never replayed.
			current.state.callModel = false
			current.modelRetry = time.After(delay)
			return nil
		}
		current.backoff = inferenceBackoff{}
		return current.failModelTurn(ctx, modelResponse.turnID, fmt.Errorf("call model for turn %q: %w", modelResponse.turnID, modelResponse.err))
	}
	statuses, err := current.handleModelResponse(ctx, sessionstore.ModelResponse{
		TurnID:   modelResponse.turnID,
		Response: modelResponse.response,
	})
	if err != nil {
		return err
	}
	for _, status := range statuses {
		for _, value := range status.Operations {
			if err := current.dispatchOperationToManager(ctx, value); err != nil {
				return err
			}
		}
	}
	// Input received before this response ends tool grace just like input
	// received after dispatch. A batch that already read it advanced turnExternals.
	if !current.state.callModel && len(statuses) > 0 && current.state.externalInputs == current.turnExternals {
		for _, status := range statuses {
			current.state.graceToolCalls[toolCallKey{turnID: status.TurnID, callID: status.CallID}] = struct{}{}
		}
		current.state.grace = time.After(toolCallRunGracePeriod)
	}
	if current.dependencies.AfterResponse != nil {
		if err := current.dependencies.AfterResponse(ctx, modelResponse.turnID); err != nil {
			return err
		}
	}
	return nil
}

func (current *coordinator) clearToolGrace() {
	clear(current.state.graceToolCalls)
	current.state.grace = nil
}

func (current *coordinator) handleStop(ctx context.Context) (bool, error) {
	if !current.stop.cancellationRequested {
		current.modelRetry = nil
		if err := current.clearUsageWait(ctx); err != nil {
			return false, err
		}
		current.interruptModel()
		if err := current.cancelOperations(ctx); err != nil {
			return false, err
		}
		current.stop.cancellationRequested = true
	}
	return !current.hasPendingOperations(), nil
}

func (current *coordinator) isIdle() bool {
	// A forked reply is quiet for model scheduling, but StopWhenIdle must
	// still wait for its result to be recorded or handed back.
	return current.replyRunningID == "" && current.cancelModel == nil && current.modelRetry == nil &&
		!current.state.callModel && len(current.completedChildren) == 0 && current.wakingInputs() == 0 &&
		len(current.state.toolCalls) == 0 && !current.hasPendingOperations()
}

func (current *coordinator) isWaitingForOnlyToolCalls() bool {
	return current.cancelModel == nil && current.stop.request.Mode != inbox.StopHard &&
		current.wakingInputs() == 0 && len(current.state.toolCalls) != 0
}

func (current *coordinator) postHeartbeat(ctx context.Context) error {
	calls := make([]llm.ToolCall, 0, len(current.state.toolCalls))
	for _, call := range current.state.toolCalls {
		calls = append(calls, call.toolCall)
	}
	slices.SortFunc(calls, func(a, b llm.ToolCall) int {
		return cmp.Compare(a.CallID, b.CallID)
	})
	runningCalls, err := json.Marshal(calls)
	if err != nil {
		return fmt.Errorf("encode heartbeat tool calls: %w", err)
	}
	payload, err := json.Marshal(inbox.ControlMessage{
		Mode:   inbox.Heartbeat,
		Reason: fmt.Sprintf("Heartbeat: waited %g seconds for tool calls.\nRunning: %s", current.dependencies.ToolHeartbeatInterval.Seconds(), runningCalls),
	})
	if err != nil {
		return fmt.Errorf("encode heartbeat: %w", err)
	}
	return current.dependencies.Inbox.Submit(ctx, inbox.Input{
		ID: inbox.ID(uuid.New().String()), Kind: inbox.InputControl, Payload: payload,
	})
}

func (current *coordinator) interruptModel() {
	current.bridge = nil
	if current.cancelModel != nil {
		current.cancelModel()
		current.cancelModel = nil
	}
}

func (current *coordinator) acceptStop(request inbox.ControlMessage) {
	if current.stop.request.Mode == inbox.StopHard {
		return
	}
	current.stop.request = request
	if request.Mode == inbox.StopHard {
		// Disable both new forks and late results while Operations drain.
		// Cancel now and join at runLoop exit so a slow provider cannot
		// delay cancellation of the other work.
		current.replyResults = nil
		if current.cancelReply != nil {
			current.cancelReply()
		}
	}
}

func (current *coordinator) pendingInputs() int {

	return current.state.availableInputs - current.state.deliveredInputs
}

// wakingInputs are the pending inputs that call the model.
func (current *coordinator) wakingInputs() int {
	if current.held() {
		return 0
	}
	pending, peers, quiet := current.pendingInputs(), current.state.peerInputs, current.state.quietInputs
	if failed := current.failedModel; failed != nil {
		pending -= failed.inputs
		peers -= failed.peers
		quiet -= failed.quiet
	}
	if current.waitingForOwnToolBatch() {
		quiet = peers
	}
	// Inputs the reply path owns join the same quiet count: they alone start
	// no turn, and a turn begun for another reason reads them.
	quiet += current.replyQuietInputs()
	return max(pending-quiet, 0)
}

// replyQuietInputs counts the deferred inputs the reply path keeps out of the
// working path's wake decision: the one it is answering now and the ones it
// answered with class answer, which the person has already read. Only inputs
// still waiting in the deferred queue count, so a handed-over input stops
// counting in the request that carried it.
func (current *coordinator) replyQuietInputs() int {
	if !current.dependencies.ReplyPath {
		return 0
	}
	quiet := 0
	for _, queued := range current.deferredContext {
		input, ok := queued.Data.(inbox.Input)
		if !ok || input.Kind != inbox.InputExternal {
			continue
		}
		if current.replyOwnsInput(input.ID) {
			quiet++
		}
	}
	return quiet
}

// replyOwnsInput reports an input the reply path owns: it is answering it now,
// or it answered it with class answer. A forward, a stop or a failed reply
// leaves the input to the working path as usual.
func (current *coordinator) replyOwnsInput(id inbox.ID) bool {
	if !current.dependencies.ReplyPath || id == "" {
		return false
	}
	if current.replyRunningID == id {
		return true
	}
	reply, answered := current.answeredReplies[id]
	return answered && reply.Class == sessionstore.ReplyClassAnswer
}

// Peer input alone never starts inference during the parent's tool batch.
// Child operations are asynchronous and may need a parent reply to finish.
func (current *coordinator) waitingForOwnToolBatch() bool {
	for key, call := range current.state.toolCalls {
		if key.turnID != current.state.currentTurnID {
			continue
		}
		for id := range call.operations {
			op := current.state.operations[id]
			if !operationIsTerminal(op.Status) && !subagentOperation(op) {
				return true
			}
		}
	}
	return false
}

// Ready notices, progress updates and a child's notice of work the harness
// already checked and accepted never wake an idle parent. The parent reads
// them with the next request it makes for another reason.
func quietPeerMessage(peer inbox.PeerMessage) bool {
	return peer.Kind == "ready" || peer.Kind == "progress" || peer.Kind == "ended" && peer.AutoAccepted
}

// acceptedNotice marks the quiet notice that counts toward the keep-alive
// clock: a child's end that the harness checked and accepted.
func acceptedNotice(peer inbox.PeerMessage) bool {
	return peer.Kind == "ended" && peer.AutoAccepted
}

func (current *coordinator) hasPendingOperations() bool {
	for _, value := range current.state.operations {
		if !operationIsTerminal(value.Status) {
			return true
		}
	}
	return false
}

func (current *coordinator) cancelOperations(ctx context.Context) error {
	// Commit the whole stop decision before effects. On any storage error no
	// cancellation effect is delivered and recovery can finish the intent.
	for id, value := range current.state.operations {
		if operationIsTerminal(value.Status) || value.Status == operation.StatusCanceling {
			continue
		}
		value.Status = operation.StatusCanceling
		if err := current.storeOperationInSessionStore(ctx, value); err != nil {
			return err
		}
		current.state.operations[id] = value
	}
	var result error
	for id, value := range current.state.operations {
		if operationIsTerminal(value.Status) {
			continue
		}
		if err := current.dependencies.Operations.Cancel(id, current.stop.request.Reason); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (current *coordinator) requestModelResponse(
	ctx context.Context,
	results chan<- modelResponseResult,
	providerOverflow bool,
) error {
	if current.idleDone != nil {
		return nil
	}
	if current.finished() {
		return nil
	}

	// Reconciliation may discover an uncertain terminal result after the event
	// phase. Persist its projection boundary before applying the batch barrier.

	// Recheck the transport barrier after reconciliation, before context/Turn
	// creation or network I/O.
	if len(current.state.toolCalls) != 0 && llm.RequiresToolBatch(current.dependencies.LLM) {
		return nil
	}
	// A pending switch waits for the model's own tool batch. A running child
	// can still send a question and receive an answer on the new selection.
	boundary := !providerOverflow
	if boundary && current.waitingForOwnToolBatch() {
		if current.pendingRuntimeChange() {
			return nil
		}
		boundary = false
	}
	var runtimeRevision uint64
	if current.dependencies.BeforeTurn != nil {
		var err error
		runtimeRevision, err = current.dependencies.BeforeTurn(ctx, boundary)
		if err != nil {
			return err
		}
	}

	if len(current.deferredContext) > 0 {
		if err := current.persistContext(ctx, sessionstore.ContextRecord{Kind: "deferred_inputs"}); err != nil {
			return err
		}
	}
	if b, ok := current.dependencies.ContextBuilder.(interface {
		PrepareContext(context.Context, func(sessionstore.ContextRecord) error, bool) error
	}); ok {
		persist := func(r sessionstore.ContextRecord) error {
			return current.persistContext(ctx, r)
		}
		if err := b.PrepareContext(ctx, persist, providerOverflow); err != nil {
			cause := fmt.Errorf("prepare context: %w", err)
			if contextengine.IsBudgetError(err) {
				return current.failModelTurn(ctx, "", cause)
			}
			return cause
		}
	}
	built, err := current.dependencies.ContextBuilder.Build()
	if recordErr := current.recordContextRedactions(ctx); recordErr != nil {
		return recordErr
	}
	if err != nil {
		cause := fmt.Errorf("build model request: %w", err)
		if contextengine.IsBudgetError(err) {
			return current.failModelTurn(ctx, "", cause)
		}
		return cause
	}
	if built.Report.Context != nil && current.dependencies.ContextBuilt != nil {
		current.dependencies.ContextBuilt(*built.Report.Context)
	}
	turn := session.Turn{
		ID:              session.TurnID(uuid.New().String()),
		PreviousTurnID:  current.state.currentTurnID,
		Type:            session.TurnRegular,
		RuntimeRevision: runtimeRevision,
	}
	if b, ok := current.dependencies.ContextBuilder.(interface{ ContextStrategy() string }); ok {
		turn.ContextStrategy = b.ContextStrategy()
		if turn.ContextStrategy == "" {
			turn.ContextStrategy = "unknown"
		}
	}

	if d := built.Report.Context; d != nil {
		turn.ContextAdmission = &session.ContextAdmission{
			InputTokens: d.InputTokens, EstimatedInputTokens: d.EstimatedInputTokens,
			MeasuredPrefixTokens: d.MeasuredInputTokens, EstimatedDeltaTokens: d.EstimatedDeltaTokens,
			BudgetTokens: d.Budget.Input, WindowTokens: d.Budget.Window,
			RequestBytes: d.RequestBytes, Measurement: d.Measurement,
			Estimator: d.Estimator, WindowSource: d.Budget.WindowSource, HeaderFingerprint: d.HeaderFingerprint,
		}
		if b, ok := current.dependencies.ContextBuilder.(interface{ FirstWindowRequest() record.Locator }); ok {
			turn.ContextAdmission.WindowBoundary = b.FirstWindowRequest()
		}
	}
	item, err := current.addItemToLocalState(sessionstore.Item{
		Kind: sessionstore.ItemTurn,
		Data: turn,
	})
	if err != nil {
		return err
	}
	if err := current.storeItemInSessionStore(ctx, item); err != nil {
		return err
	}

	requestContext, cancel := context.WithCancel(ctx)
	current.cancelModel = cancel
	current.modelCallStarted = current.now()
	current.contextRetry = providerOverflow
	current.modelOrigin, current.modelRevision, current.modelInputs = turn.ID, turn.RuntimeRevision, current.state.currentTurnInputs
	current.modelWindow = ""
	if turn.ContextAdmission != nil {
		current.modelWindow = turn.ContextAdmission.WindowBoundary
	}
	current.state.callModel = false
	current.idlePending = false
	current.idleRequest = built.Request
	current.idleOptions = llm.RequestOptions{
		CacheKey: current.cacheKey(),
		Identity: llm.RequestIdentity{SessionID: string(current.dependencies.SessionID), TurnID: string(turn.ID), RuntimeRevision: turn.RuntimeRevision},
	}
	go func() {
		options := llm.RequestOptions{
			CacheKey:   current.cacheKey(),
			Identity:   llm.RequestIdentity{SessionID: string(current.dependencies.SessionID), TurnID: string(turn.ID), RuntimeRevision: turn.RuntimeRevision},
			Tools:      current.toolRendezvous(requestContext, turn.ID),
			BeginTools: current.beginToolRendezvous(requestContext, turn.ID),
			Steering:   current.steeringRendezvous(requestContext, turn.ID),
		}
		if built.Request.Window != nil {
			options.AfterToolBatch = current.toolBatchRendezvous(requestContext, turn.ID, true)
		}
		response, err := current.dependencies.LLM.Respond(requestContext, built.Request, options)
		select {
		case results <- modelResponseResult{
			turnID:   turn.ID,
			response: response,
			err:      err,
		}:
		case <-ctx.Done():
		}
	}()
	return nil
}

func (current *coordinator) cacheKey() string {
	if current.dependencies.CacheKey != "" {
		return current.dependencies.CacheKey
	}
	return string(current.dependencies.SessionID)
}

func (current *coordinator) persistContext(ctx context.Context, r sessionstore.ContextRecord) error {
	record := sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostContext, Context: &r}
	if store, ok := current.dependencies.Sessions.(interface {
		AppendHostRecordRecorded(context.Context, session.ID, sessionstore.HostRecord) (sessionstore.Item, error)
	}); ok {
		item, err := store.AppendHostRecordRecorded(ctx, current.dependencies.SessionID, record)
		if err != nil {
			return err
		}
		_, err = current.addItemToLocalState(item)
		return err
	}
	store, ok := current.dependencies.Sessions.(interface {
		AppendHostRecord(context.Context, session.ID, sessionstore.HostRecord) error
	})
	if !ok {
		return fmt.Errorf("session store cannot persist context records")
	}
	if err := store.AppendHostRecord(ctx, current.dependencies.SessionID, record); err != nil {
		return err
	}
	_, err := current.addItemToLocalState(sessionstore.Item{Kind: sessionstore.ItemHostRecord, Data: record})
	return err
}

func (current *coordinator) handleInboxInput(ctx context.Context, input inbox.Input) error {
	// Capture deferral when the input is written so replay can use the same
	// projection boundary even though no provider or executor is live then.
	input.Deferred = (input.Kind == inbox.InputExternal || input.Kind == inbox.InputPeer) &&
		(current.cancelModel != nil || len(current.deferredContext) > 0 ||
			input.Kind == inbox.InputPeer && current.waitingForOwnToolBatch())
	if input.Kind == inbox.InputPeer {
		if b, ok := current.dependencies.ContextBuilder.(interface {
			PeerInputFormatRecord() *sessionstore.ContextRecord
		}); ok {
			if r := b.PeerInputFormatRecord(); r != nil {
				if err := current.persistContext(ctx, *r); err != nil {
					return err
				}
			}
		}
	}
	if input.Kind == inbox.InputExternal {
		current.stopIdle("user_input")
		current.modelRetry = nil
	}
	item, err := current.addItemToLocalState(sessionstore.Item{
		Kind: sessionstore.ItemInput,
		Data: input,
	})
	if err != nil {
		return err
	}
	if err := current.storeItemInSessionStore(ctx, item); err != nil {
		return err
	}
	// The reply path forks only after this input is durable and deferred;
	// every failure below leaves it for the working path to read as usual.
	if current.replyResults != nil && current.replyPathEligible(input, input.Deferred) {
		current.startReplyPath(ctx, input, current.replyResults)
	}
	if current.recordedInputIDs == nil {
		current.recordedInputIDs = map[inbox.ID]bool{}
	}
	current.recordedInputIDs[input.ID] = true
	if input.Kind == inbox.InputControl {
		request, err := input.DecodeControlMessage()
		if err != nil {
			return err
		}
		switch request.Mode {
		case inbox.DispatchOperation:
			current.stopIdle("user_operation")
			op, err := sessionstore.DecodeOperationIntent(input)
			if err != nil {
				return err
			}
			return current.dispatchOperationToManager(ctx, op)
		case inbox.CancelOperation:
			return current.cancelOperation(ctx, operation.ID(request.Parameters.(inbox.CancelRequest).OperationID), request.Reason)
		case inbox.UpdateSettings:
			return nil
		case inbox.InterruptAgent:
			return current.interruptAgent(ctx, request.Reason)
		case inbox.CancelChildren:
			return current.cancelChildren(ctx, request.Reason)
		case inbox.StopHard, inbox.StopWhenIdle:
			current.stopIdle("user_stop")
			current.acceptStop(request)
		}
	}
	if input.Kind != inbox.InputPeer {
		current.clearToolGrace()
	}
	return nil
}

func (current *coordinator) handleInboxInputs(ctx context.Context, inputs []inbox.Input) error {
	for _, input := range inputs {
		if input.Kind == inbox.InputPeer && current.recordedInputIDs[input.ID] {
			continue
		}
		// Applying one peer input already validates and classifies its full
		// payload. Reuse that result rather than decoding a long report again.
		quietBefore := current.state.quietInputs
		if err := current.handleInboxInput(ctx, input); err != nil {
			return err
		}
		if input.Kind == inbox.InputExternal && current.cancelModel == nil && !current.replyOwnsInput(input.ID) {
			current.state.callModel = true
		}
		if input.Kind == inbox.InputPeer && current.state.quietInputs == quietBefore && current.cancelModel == nil && !current.waitingForOwnToolBatch() {
			current.stopIdle("peer_input")
			if current.usageRetryAt.IsZero() {
				current.modelRetry = nil
			}
			current.state.callModel = true
		}
	}
	return nil
}

func slurpChannel[T any](
	ctx context.Context,
	output <-chan T,
) ([]T, error) {
	var inputs []T
	idle := time.NewTimer(slurpIdleTimeout)
	defer idle.Stop()
	for len(inputs) < slurpMaxItems {
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case input, open := <-output:
			if !open {
				return inputs, nil
			}
			inputs = append(inputs, input)
			idle.Reset(slurpIdleTimeout)
		case <-idle.C:
			return inputs, nil
		}
	}
	return inputs, nil
}

func (current *coordinator) handleModelResponse(
	ctx context.Context,
	response sessionstore.ModelResponse,
) ([]scheduledToolCall, error) {
	if err := current.recordModelResponse(ctx, response); err != nil {
		return nil, err
	}
	if current.state.currentTurnType == session.TurnCompaction && response.TurnID == current.state.currentTurnID {
		return nil, nil
	}
	statuses, err := current.scheduleToolCalls(ctx)
	if err != nil {
		return nil, err
	}
	current.state.callModel = toolCallStatusesRequireModelResponse(statuses)
	return statuses, nil
}

func (current *coordinator) recordModelResponse(ctx context.Context, response sessionstore.ModelResponse) error {
	if current.usesThreeLayerContext() {
		output := make([]llm.Item, 0, len(response.Response.Output))
		for _, item := range response.Response.Output {
			if item.Type != llm.ItemReasoning {
				output = append(output, item)
			}
		}
		response.Response.Output = output
	}
	if current.modelWindow != "" && (response.TurnID == current.modelOrigin || response.TurnID == current.state.currentTurnID) {
		usage := response.Response.Usage
		reported := llm.ReportedTokens(usage).InputKnown || len(usage.Raw) > 0 && string(usage.Raw) != "null"
		if first := response.Response.FirstRequestUsage; first != nil {
			usage, reported = *first, true
		}
		cache := sessionstore.WindowCache{Boundary: current.modelWindow}
		cache.ReadKnown = (reported || usage.CachedInputTokens > 0) && usage.CachedInputTokens >= 0 && !slices.Contains(usage.Unknown, llm.UsageCachedInput)
		cache.WriteKnown = (reported || usage.CacheWriteInputTokens > 0) && usage.CacheWriteInputTokens >= 0 && !slices.Contains(usage.Unknown, llm.UsageCacheWriteInput)
		if cache.ReadKnown {
			cache.Read = usage.CachedInputTokens
		}
		if cache.WriteKnown {
			cache.Write = usage.CacheWriteInputTokens
		}
		response.WindowCache = cache
	}
	item := sessionstore.Item{Kind: sessionstore.ItemModelResponse, Data: response}
	if err := current.storeItemInSessionStore(ctx, item); err != nil {
		return err
	}
	if response.WindowCache.Boundary != "" {
		current.modelWindow = ""
	}
	if _, err := current.addItemToLocalState(item); err != nil {
		return err
	}
	if notice := current.dependencies.BudgetInput; notice != nil {
		if input := notice(ctx); input != nil && !current.recordedInputIDs[input.ID] {
			return current.handleInboxInputs(ctx, []inbox.Input{*input})
		}
	}
	return nil
}

func (current *coordinator) handleOperationUpdate(
	ctx context.Context,
	update operation.Operation,
) error {
	// The owner serializes outcomes. A committed terminal is immutable; an
	// accepted cancellation cannot be overwritten by a late worker completion.
	if _, settled := current.state.settled[update.ID]; settled {
		return nil
	}
	if prior, ok := current.state.operations[update.ID]; ok {
		if operationIsTerminal(prior.Status) {
			return nil
		}
		if prior.Status == operation.StatusCanceling {
			if operationIsTerminal(update.Status) {
				if update.Type == operation.TypeRemoteJob && update.Status != operation.StatusCanceled {
					step, err := operation.CancelRemoteJob(update)
					if err != nil {
						return err
					}
					update = *step.Operation
				} else {
					update.Status = operation.StatusCanceled
				}
			} else {
				update.Status = operation.StatusCanceling
			}
		}
	}
	current.addOperationToLocalState(update)
	if err := current.storeOperationInSessionStore(ctx, update); err != nil {
		return err
	}
	current.queueChildCompletion(update)
	current.releaseSettledOperation(update.ID)
	return nil
}

func (current *coordinator) queueChildCompletion(op operation.Operation) {
	if current.dependencies.CompletedInput != nil && subagentOperation(op) && operationIsTerminal(op.Status) {
		current.completedChildren = append(current.completedChildren, op)
	}
}

func (current *coordinator) recordChildCompletions(ctx context.Context) error {
	for len(current.completedChildren) > 0 {
		input, err := current.dependencies.CompletedInput(current.completedChildren[0])
		if err != nil {
			return err
		}
		if input != nil {
			if err := current.handleInboxInputs(ctx, []inbox.Input{*input}); err != nil {
				return err
			}
		}
		current.completedChildren[0] = operation.Operation{}
		current.completedChildren = current.completedChildren[1:]
	}
	current.completedChildren = nil
	return nil
}

func (current *coordinator) restore(ctx context.Context) error {
	current.restoringOperations = true
	defer func() { current.restoringOperations = false }()
	current.pendingCancels = map[operation.ID]string{}
	current.recordedInputIDs = map[inbox.ID]bool{}
	if current.dependencies.InterruptedInput != nil {
		current.childReports = &reporting.Index{}
		defer func() { current.childReports = nil }()
	}
	if err := current.loadHistory(ctx); err != nil {
		return err
	}
	// A native call whose owner ended before recording any result has a fixed
	// unknown receipt. Resume does not execute that abandoned call again.
	if current.usesThreeLayerContext() {
		for key, call := range current.state.toolCalls {
			if call.status != nil {
				continue
			}
			status := sessionstore.ToolCallStatus{TurnID: key.turnID, CallID: key.callID, Status: tool.CallStatus{Error: interruptedOperationResult}}
			item := sessionstore.Item{Kind: sessionstore.ItemToolCallStatus, Data: status}
			if err := current.storeItemInSessionStore(ctx, item); err != nil {
				return err
			}
			if _, err := current.addItemToLocalState(item); err != nil {
				return err
			}
			current.state.callModel = true
		}
	}
	for _, value := range current.dependencies.Restored.Operations {
		current.addOperationToLocalState(value)
	}
	current.dependencies.Restored = sessionstore.ResumeState{}
	// The previous executor lifetime ended. Close its unfinished operations once,
	// without dispatching them again; normal reconciliation publishes the result.
	for _, value := range current.state.operations {
		if retain := current.dependencies.RetainOperation; retain != nil {
			live, err := retain(ctx, value)
			if err != nil {
				return err
			}
			if live {
				continue
			}
		}
		if !operationIsTerminal(value.Status) {
			if notice := current.dependencies.InterruptedInput; notice != nil && !current.childReports.Has(value.ID) {
				input, err := notice(value)
				if err != nil {
					return err
				}
				// Before the terminal checkpoint: if this Host also dies here,
				// the stable input ID prevents another notice on restoration.
				if input != nil && !current.recordedInputIDs[input.ID] {
					if err := current.handleInboxInputs(ctx, []inbox.Input{*input}); err != nil {
						return err
					}
				}
			}
			value.Status = operation.StatusCanceled
			if subagentOperation(value) {
				var err error
				value, err = operation.CancelUndispatched(value)
				if err != nil {
					return err
				}
			}
			// Persist the unknown receipt before closing the operation so another
			// crash cannot lose its explanation. This status grants no execution.
			for key, call := range current.state.toolCalls {
				if _, ok := call.operations[value.ID]; ok && call.status != nil && call.status.Error != interruptedOperationResult {
					status := *call.status
					status.Error = interruptedOperationResult
					if err := current.storeItemInSessionStore(ctx, sessionstore.Item{Kind: sessionstore.ItemToolCallStatus, Data: sessionstore.ToolCallStatus{TurnID: key.turnID, CallID: key.callID, Status: status}}); err != nil {
						return err
					}
					call.status = &status
					current.state.toolCalls[key] = call
				}
			}
			if err := current.handleOperationUpdate(ctx, value); err != nil {
				return err
			}
		} else {
			if b, ok := current.dependencies.ContextBuilder.(interface{ ObserveOperation(operation.Operation) }); ok {
				b.ObserveOperation(value)
			}
			current.queueChildCompletion(value)
		}
	}
	// Rebuild rather than delete from the replay map so its backing storage
	// is not sized for all historical snapshots for the rest of the session.
	current.restoringOperations = false
	operations := current.state.operations
	current.state.operations = make(map[operation.ID]operation.Operation)
	for id, value := range operations {
		if !current.settleOperation(value) {
			current.state.operations[id] = value
		}
	}
	return nil
}

func (current *coordinator) loadHistory(ctx context.Context) (result error) {
	if b, ok := current.dependencies.ContextBuilder.(interface{ BeginHistoryReplay() }); ok {
		b.BeginHistoryReplay()
	}
	if b, ok := current.dependencies.ContextBuilder.(interface{ EndHistoryReplay() }); ok {
		defer b.EndHistoryReplay()
	}
	var history interface {
		Items(context.Context, session.ID, sessionstore.Sequence, int) (sessionstore.Page, error)
	} = current.dependencies.Sessions
	if store, ok := current.dependencies.Sessions.(sessionstore.HistoryViewStore); ok {
		view, err := store.OpenHistoryView(ctx, current.dependencies.SessionID)
		if err != nil {
			return err
		}
		defer func() {
			if closeErr := view.Close(); closeErr != nil {
				result = errors.Join(result, closeErr)
			}
		}()
		history = view
	}
	after := sessionstore.BeforeFirst
	var peer replayedPeerInput
	for {
		page, err := history.Items(
			ctx,
			current.dependencies.SessionID,
			after,
			historyPageSize,
		)
		if err != nil {
			return fmt.Errorf("load session history after %d: %w", after, err)
		}
		for _, item := range page.Items {
			if item.Sequence != after+1 {
				return llm.ErrToolRecoveryRequired
			}
			if err := current.restoreItem(item, &peer); err != nil {
				return fmt.Errorf("load session item %d: %w", item.Sequence, err)
			}
			after = item.Sequence
		}
		if page.NextAfter != after {
			return llm.ErrToolRecoveryRequired
		}
		if !page.More {
			// Replay reconstructs the same projections; it is not a new
			// redaction event and must not inflate the recorded counts.
			if b, ok := current.dependencies.ContextBuilder.(interface {
				RecordRedactions(func(llm.ActivityRecord) error) error
			}); ok {
				if err := b.RecordRedactions(func(llm.ActivityRecord) error { return nil }); err != nil {
					return err
				}
			}
			return nil
		}
		if len(page.Items) == 0 {
			return fmt.Errorf("load session history did not advance after %d", after)
		}
	}
}

// Replay can encounter the same canonical peer payload in distinct inputs.
type replayedPeerInput struct {
	payload []byte
	message inbox.PeerMessage
}

func (current *coordinator) restoreItem(item sessionstore.Item, previousPeer *replayedPeerInput) error {
	if item.Kind == sessionstore.ItemContextEvent {
		// The Session store replays L2. These items have no model projection.
		return nil
	}
	if record, ok := item.Data.(sessionstore.HostRecord); ok && record.Activity != nil {
		switch a := record.Activity; a.Kind {
		case "usage_limit_wait":
			current.usageRetryAt = a.RetryAt
		case llm.ActivityModelFailure:
			current.noteModelFailure(session.TurnID(a.ID), errors.New(a.Reason))
		}
	}
	if input, ok := item.Data.(inbox.Input); ok && current.recordedInputIDs != nil {
		current.recordedInputIDs[input.ID] = true
	}
	status, ok := item.Data.(sessionstore.ToolCallStatus)
	if item.Kind == sessionstore.ItemToolCallStatus && ok && toolCallRequiresTranslator(status) {
		call, exists := current.state.toolCalls[toolCallKey{turnID: status.TurnID, callID: status.CallID}]
		if exists {
			if _, available := tool.ResolveHistory(current.dependencies.Tools, call.toolCall.Name); !available {
				return fmt.Errorf("tool %q required by recorded call %q is not available", call.toolCall.Name, status.CallID)
			}
		}
	}
	var decodedPeer *inbox.PeerMessage
	if input, ok := item.Data.(inbox.Input); ok && item.Kind == sessionstore.ItemInput && input.Kind == inbox.InputPeer && input.ID != "" {
		if previousPeer.payload == nil || !bytes.Equal(input.Payload, previousPeer.payload) {
			peer, err := input.DecodePeerMessage()
			if err != nil {
				return fmt.Errorf("invalid input: %w", err)
			}
			*previousPeer = replayedPeerInput{payload: bytes.Clone(input.Payload), message: peer}
		}
		decodedPeer = &previousPeer.message
	}
	_, err := current.applyItem(item, decodedPeer)
	if err == nil {
		if turn, ok := item.Data.(session.Turn); ok && turn.ToolContinuation != "" && turn.ExternalInputWatermark > 0 {
			current.turnExternals = turn.ExternalInputWatermark
		}
		switch b := current.dependencies.ContextBuilder.(type) {
		case interface{ ObserveReplayedHistory(sessionstore.Item) }:
			b.ObserveReplayedHistory(item)
		case interface{ ObserveHistory(sessionstore.Item) }:
			b.ObserveHistory(item)
		}
	}
	return err
}

func toolCallRequiresTranslator(status sessionstore.ToolCallStatus) bool {
	return status.Status.Error == "" || len(status.Status.WaitingFor) != 0 || len(status.Operations) != 0
}

func (current *coordinator) projectPeerInput(input inbox.Input, peer inbox.PeerMessage, batch bool) (string, error) {
	if b, ok := current.dependencies.ContextBuilder.(interface {
		ProjectPeerMessage(inbox.PeerMessage) (string, error)
	}); ok {
		return b.ProjectPeerMessage(peer)
	}
	if batch {
		b, ok := current.dependencies.ContextBuilder.(interface {
			ProjectPeerInput(inbox.Input) (string, error)
		})
		if !ok {
			return "", errors.New("context builder cannot project peer input through the tool bridge")
		}
		return b.ProjectPeerInput(input)
	}
	b, ok := current.dependencies.ContextBuilder.(interface{ AddPeerInput(inbox.Input) error })
	if !ok {
		return "", errors.New("context builder does not support peer provenance")
	}
	return "", b.AddPeerInput(input)
}

func (current *coordinator) addItemToLocalState(
	item sessionstore.Item,
) (sessionstore.Item, error) {
	return current.applyItem(item, nil)
}

func (current *coordinator) applyItem(item sessionstore.Item, decodedPeer *inbox.PeerMessage) (sessionstore.Item, error) {
	if b, ok := current.dependencies.ContextBuilder.(interface{ SetHistoryItem(sessionstore.Item) }); ok {
		b.SetHistoryItem(item)
	}
	switch item.Kind {
	case sessionstore.ItemHostRecord:
		r, ok := item.Data.(sessionstore.HostRecord)
		if !ok {
			return sessionstore.Item{}, fmt.Errorf("invalid host record")
		}
		if r.Kind == sessionstore.HostContext && r.Context != nil {
			if r.Context.Kind == "deferred_inputs" {
				_, _, err := current.projectDeferredContext(false)
				return item, err
			}
			if b, ok := current.dependencies.ContextBuilder.(interface {
				ApplyContext(sessionstore.ContextRecord)
			}); ok {
				b.ApplyContext(*r.Context)
			}
			if r.Context.Kind == sessionstore.ContextSelectionContinuation ||
				(r.Context.Kind == sessionstore.ContextWindowBoundary || r.Context.Kind == sessionstore.ContextWindowFallback) && r.Context.Window != nil &&
					slices.Contains(r.Context.Window.Causes, sessionstore.WindowCauseMidTurn) {
				current.windowContinuation = true
			}
		}
		if r.Kind == sessionstore.HostReply && r.Reply != nil && r.Reply.InputID != "" {
			if current.answeredReplies == nil {
				current.answeredReplies = map[inbox.ID]sessionstore.Reply{}
			}
			// The reply record for an input is written once; a repeated
			// record keeps the first, so replay cannot change the hand-off.
			if _, seen := current.answeredReplies[r.Reply.InputID]; !seen {
				current.answeredReplies[r.Reply.InputID] = *r.Reply
			}
		}
		if b, ok := current.dependencies.ContextBuilder.(interface{ SetHistoryRuntime(string, string) }); ok {
			if r.Kind == "configuration" {
				if s := sessionstore.SelectionFromConfiguration(r.Configuration); s != nil {
					b.SetHistoryRuntime(s.Provider, s.Model)
				}
			}
			if r.Kind == sessionstore.HostRuntimeApplied && r.Selection != nil {
				b.SetHistoryRuntime(r.Selection.Provider, r.Selection.Model)
			}
		}
		// The creation-time snapshot is replayed, never rediscovered, so resume,
		// restart, and fork keep the revision the session started with.

		if r.Kind == sessionstore.HostProjectInstructions {
			if current.state.instructionsBound {
				return sessionstore.Item{}, fmt.Errorf("duplicate project instructions record")
			}
			if err := current.dependencies.ContextBuilder.SetProjectInstructions(*r.ProjectInstructions); err != nil {
				return sessionstore.Item{}, fmt.Errorf("bind project instructions: %w", err)
			}
			current.state.instructionsBound = true
		}
	case sessionstore.ItemFork:
		if _, ok := item.Data.(sessionstore.Fork); !ok {
			return sessionstore.Item{}, fmt.Errorf(
				"fork data is %T, want sessionstore.Fork",
				item.Data,
			)
		}
		// FIXME: Forks leave inherited calls without results and retain pending-input accounting.
		clear(current.state.toolCalls)
		current.approvals = approvalWaits{}
		current.windowContinuation = false
		current.state.operations = make(map[operation.ID]operation.Operation)
		clear(current.state.operationRefs)
		clear(current.state.settled)
		current.state.settledStarts = 0
		clear(current.pendingCancels)
		current.clearToolGrace()
		current.failedModel = nil

	case sessionstore.ItemInput:
		input, ok := item.Data.(inbox.Input)
		if !ok {
			return sessionstore.Item{}, fmt.Errorf(
				"input data is %T, want inbox.Input",
				item.Data,
			)
		}
		var peer inbox.PeerMessage
		var err error
		// Decode the complete peer payload once for delivery, scheduling and
		// context projection. Other input kinds use their ordinary validation.
		if decodedPeer != nil {
			peer = *decodedPeer
		} else if input.Kind == inbox.InputPeer && input.ID != "" {
			peer, err = input.DecodePeerMessage()
		} else {
			err = input.Validate()
		}
		if err != nil {
			return sessionstore.Item{}, fmt.Errorf("invalid input: %w", err)
		}
		if input.Deferred && (input.Kind == inbox.InputExternal || input.Kind == inbox.InputPeer) {
			current.deferredContext = append(current.deferredContext, deferredInput{Item: item, peer: peer})
		}
		if input.Kind == inbox.InputExternal {
			if !input.Deferred {
				if err := current.dependencies.ContextBuilder.AddExternalInput(input); err != nil {
					return sessionstore.Item{}, fmt.Errorf(
						"add input %q to context: %w",
						input.ID,
						err,
					)
				}
			}
			current.state.availableInputs++
			current.state.externalInputs++
		}
		if input.Kind == inbox.InputPeer {
			// A child can persist StopHard before its owner reaps it. Only a
			// newer assignment from its own parent supersedes that stop. Apply
			// in history order so a subsequent stop still wins on replay.
			if peer.Kind == "message" && peer.Rework > current.state.childRework &&
				peer.Target == string(current.dependencies.SessionID) &&
				identity.ChildID(session.ID(peer.Sender), operation.ID(peer.Handle)) == current.dependencies.SessionID {
				current.state.childRework = peer.Rework
				current.state.interrupted = false
			}
			if current.childReports != nil {
				current.childReports.ObservePeer(peer)
			}
			if !input.Deferred {
				if _, err := current.projectPeerInput(input, peer, false); err != nil {
					return sessionstore.Item{}, err
				}
			}
			current.state.availableInputs++
			current.state.peerInputs++
			if quietPeerMessage(peer) {
				current.state.quietInputs++
				if acceptedNotice(peer) {
					current.state.quietAccepted++
				}
			}
		}
		if input.Kind == inbox.InputControl {
			request, err := input.DecodeControlMessage()
			if err != nil {
				return sessionstore.Item{}, err
			}
			// Work a stop ended stays ended: after a restart, the model waits
			// for the user's next input instead of resending the interrupted
			// request (seen on devlore after /stop session and resume).
			if request.Mode == inbox.StopHard || request.Mode == inbox.InterruptAgent {
				current.state.interrupted, current.state.interruptExternals = true, current.state.externalInputs
			}
			if request.Mode == inbox.DispatchOperation {
				op, err := sessionstore.DecodeOperationIntent(input)
				if err != nil {
					return sessionstore.Item{}, err
				}
				// Inherited restrictions have no child-owned Operation for the
				// Store's ownership check. Reject retyping before either local
				// state or canonical input can replace the original evidence.

				current.addOperationToLocalState(op)
			}
			if request.Mode == inbox.CancelOperation {
				if current.pendingCancels == nil {
					current.pendingCancels = map[operation.ID]string{}
				}
				current.pendingCancels[operation.ID(request.Parameters.(inbox.CancelRequest).OperationID)] = request.Reason
			}
			current.dependencies.ContextBuilder.AddControlMessage(request)
			if request.Mode == inbox.Heartbeat {
				current.state.availableInputs++
			}
		}

	case sessionstore.ItemTurn:
		turn, ok := item.Data.(session.Turn)
		if !ok {
			return sessionstore.Item{}, fmt.Errorf(
				"turn data is %T, want session.Turn",
				item.Data,
			)
		}
		current.state.currentTurnID = turn.ID
		current.state.currentTurnType = turn.Type
		current.state.currentTurnInputs = current.state.availableInputs
		if turn.Type == session.TurnRegular && turn.ToolContinuation == "" {
			current.state.turnPeerInputs, current.state.turnQuietInputs = current.state.peerInputs, current.state.quietInputs
			current.state.turnQuietAccepted = current.state.quietAccepted
			current.turnExternals = current.state.externalInputs
		}

		if turn.ToolContinuation != "" {
			if turn.InputWatermark < 0 || turn.InputWatermark > current.state.availableInputs {
				return sessionstore.Item{}, errors.New("invalid tool continuation input watermark")
			}
			current.state.currentTurnInputs = turn.InputWatermark
		}
		if turn.BatchInputs && len(current.deferredContext) > 0 {
			if _, _, err := current.projectDeferredContext(true); err != nil {
				return sessionstore.Item{}, err
			}
			if b, ok := current.dependencies.ContextBuilder.(interface{ SetHistoryItem(sessionstore.Item) }); ok {
				b.SetHistoryItem(item)
			}
		}
		current.dependencies.ContextBuilder.Commit()

	case sessionstore.ItemModelResponse:
		response, ok := item.Data.(sessionstore.ModelResponse)
		if !ok {
			return sessionstore.Item{}, fmt.Errorf(
				"model response data is %T, want sessionstore.ModelResponse",
				item.Data,
			)
		}
		if current.state.currentTurnType == session.TurnCompaction && response.TurnID == current.state.currentTurnID {
			return item, nil
		}

		current.dependencies.ContextBuilder.AddModelResponse(response.Response)
		if failure := response.Response.Failure; response.AdapterError && failure != nil {
			current.noteModelFailure(response.TurnID, errors.New(failure.Message))
			return item, nil
		}
		if response.TurnID == current.state.currentTurnID {
			current.windowContinuation = false
			current.failedModel = nil
			current.state.deliveredInputs = current.state.currentTurnInputs
			current.state.peerInputs -= current.state.turnPeerInputs
			current.state.quietInputs -= current.state.turnQuietInputs
			current.state.quietAccepted -= current.state.turnQuietAccepted
			current.state.turnPeerInputs, current.state.turnQuietInputs = 0, 0
			current.state.turnQuietAccepted = 0
		}
		current.addToolCallsToLocalState(response)

	case sessionstore.ItemToolCallStatus:
		status, ok := item.Data.(sessionstore.ToolCallStatus)
		if !ok {
			return sessionstore.Item{}, fmt.Errorf(
				"tool-call status data is %T, want sessionstore.ToolCallStatus",
				item.Data,
			)
		}

		if current.childReports != nil {
			current.childReports.ObserveItem(item)
		}
		for _, value := range status.Operations {
			current.setOperation(value)
		}
		current.addToolCallOperationsToLocalState(status)
		if err := current.addToolResultToLocalState(status); err != nil {
			return sessionstore.Item{}, err
		}
		for _, value := range status.Operations {
			current.releaseSettledOperation(value.ID)
		}

	default:
		return sessionstore.Item{}, fmt.Errorf("unsupported item kind %q", item.Kind)
	}

	return item, nil
}

func (current *coordinator) addToolCallsToLocalState(response sessionstore.ModelResponse) {
	for _, output := range response.Response.Output {
		if output.Type != llm.ItemToolCall {
			continue
		}
		call := output.Data.(llm.ToolCall)
		if call.Incomplete {
			continue
		}
		key := toolCallKey{turnID: response.TurnID, callID: call.CallID}
		current.removeToolCall(key)
		current.state.toolCalls[key] = toolCallState{
			toolCall:   call,
			operations: make(map[operation.ID]struct{}),
		}
	}
}

func (current *coordinator) addToolCallOperationsToLocalState(
	status sessionstore.ToolCallStatus,
) {
	call, exists := current.state.toolCalls[toolCallKey{
		turnID: status.TurnID,
		callID: status.CallID,
	}]
	if !exists {
		return
	}
	statusValue := status.Status
	call.status = &statusValue
	for _, id := range status.Status.WaitingFor {
		if _, tracked := call.operations[id]; !tracked {
			call.operations[id] = struct{}{}
			current.state.operationRefs[id]++
		}
	}
	current.state.toolCalls[toolCallKey{
		turnID: status.TurnID,
		callID: status.CallID,
	}] = call
}

func (current *coordinator) finishToolCall(
	turnID session.TurnID,
	callID string,
) {
	key := toolCallKey{turnID: turnID, callID: callID}
	current.removeToolCall(key)

	delete(current.state.graceToolCalls, key)
	if len(current.state.graceToolCalls) == 0 {
		current.clearToolGrace()
	}
	current.state.availableInputs++
}

func (current *coordinator) removeToolCall(key toolCallKey) {
	call := current.state.toolCalls[key]
	delete(current.state.toolCalls, key)
	for id := range call.operations {
		if refs := current.state.operationRefs[id]; refs > 1 {
			current.state.operationRefs[id] = refs - 1
		} else {
			delete(current.state.operationRefs, id)
			current.releaseSettledOperation(id)
		}
	}
}

func (current *coordinator) toolCallOperationsAreTerminal(
	turnID session.TurnID,
	callID string,
) bool {
	call := current.state.toolCalls[toolCallKey{
		turnID: turnID,
		callID: callID,
	}]
	for id := range call.operations {
		value, exists := current.state.operations[id]
		if !exists || !operationIsTerminal(value.Status) {
			return false
		}
	}
	return true
}

func (current *coordinator) addToolResultToLocalState(
	status sessionstore.ToolCallStatus,
) error {
	call, exists := current.state.toolCalls[toolCallKey{
		turnID: status.TurnID,
		callID: status.CallID,
	}]
	if !exists {
		return nil
	}
	if id := status.Status.WithdrawnApproval; id != "" && call.toolCall.Name == tool.WithdrawApprovalName {
		// The withdrawal result already informs the model. Do not bill
		// another turn for the canceled operation, including after replay.
		delete(current.approvals.background, id)
	}
	if accepted := status.Status.AcceptedResult; accepted != nil {
		if id := status.Status.AwaitingApproval; id != "" {
			current.approvals.track(id, call.toolCall.Name)
		}
		if err := current.projectToolResult(status, *accepted, nil, false); err != nil {
			return err
		}
		current.rememberBridgeResult(status, *accepted, nil)
		current.finishToolCall(status.TurnID, status.CallID)
		return nil
	}
	translator, exists := current.dependencies.Tools.Resolve(call.toolCall.Name)
	if toolCallRequiresTranslator(status) {
		translator, exists = tool.ResolveHistory(current.dependencies.Tools, call.toolCall.Name)
	}
	if !exists {
		if !toolCallRequiresTranslator(status) {
			if err := current.projectToolResult(status, llm.ToolResult{CallID: status.CallID, Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: status.Status.Error}}}, nil, false); err != nil {
				return err
			}
			current.rememberBridgeResult(status, llm.ToolResult{CallID: status.CallID, Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: status.Status.Error}}}, nil)
			current.finishToolCall(status.TurnID, status.CallID)
		}
		return nil
	}

	operations := make([]operation.Operation, 0, len(status.Status.WaitingFor))
	for _, id := range status.Status.WaitingFor {
		if _, exists := call.operations[id]; !exists {
			return nil
		}
		value, exists := current.state.operations[id]
		if !exists {
			return nil
		}
		operations = append(operations, value)
	}
	var result llm.ToolResult
	var err error
	if status.Status.Error == interruptedOperationResult {
		result = llm.ToolResult{CallID: status.CallID, Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: status.Status.Error}}}
	} else {
		result, err = translator.TranslateResult(status.CallID, status.Status, operations)
	}
	if err != nil {
		return fmt.Errorf("add tool call %q result to context: %w", status.CallID, err)
	}
	running := !current.toolCallOperationsAreTerminal(status.TurnID, status.CallID)
	if err := current.projectToolResult(status, result, translator, running); err != nil {
		return err
	}
	if !running {
		current.rememberBridgeResult(status, result, translator)
		current.finishToolCall(status.TurnID, status.CallID)
	}
	return nil
}

func (current *coordinator) usesThreeLayerContext() bool {
	b, ok := current.dependencies.ContextBuilder.(interface{ UsesThreeLayerContext() bool })
	return ok && b.UsesThreeLayerContext()
}

func (current *coordinator) addOperationToLocalState(
	value operation.Operation,
) operation.Operation {
	current.setOperation(value)
	if current.childReports != nil {
		current.childReports.ObserveOperation(value)
	}
	return value
}

func (current *coordinator) setOperation(value operation.Operation) {
	// A canonical snapshot/intent (unlike a worker update) replaces the
	// last known value, including the child-start classification.
	if settled, ok := current.state.settled[value.ID]; ok {
		if settled.childStart {
			current.state.settledStarts--
		}
		delete(current.state.settled, value.ID)
	}
	current.state.operations[value.ID] = value
	current.approvals.observe(value)
}

func (current *coordinator) settleOperation(value operation.Operation) bool {
	if current.restoringOperations || !operationIsTerminal(value.Status) || current.state.operationRefs[value.ID] != 0 {
		return false
	}
	childStart := isChildStart(value)
	current.state.settled[value.ID] = settledOperation{status: value.Status, childStart: childStart}
	if childStart {
		current.state.settledStarts++
	}
	return true
}

func (current *coordinator) releaseSettledOperation(id operation.ID) {
	if value, ok := current.state.operations[id]; ok && current.settleOperation(value) {
		delete(current.state.operations, id)
	}
}

func (current *coordinator) scheduleToolCalls(
	ctx context.Context,
) ([]scheduledToolCall, error) {
	statuses := make([]scheduledToolCall, 0)
	for key, call := range current.state.toolCalls {
		if call.status != nil {
			continue
		}
		status, err := current.scheduleToolCall(ctx, key, call.toolCall)
		if err != nil {
			return nil, err
		}
		statuses = append(statuses, toolCallHandoff(status))
	}
	return statuses, nil
}

func (current *coordinator) scheduleToolCall(
	ctx context.Context,
	key toolCallKey,
	call llm.ToolCall,
) (sessionstore.ToolCallStatus, error) {
	translator, exists := current.dependencies.Tools.Resolve(call.Name)
	toolContext := &toolCallContext{canFinish: len(current.state.toolCalls) == 1 && !current.hasPendingOperations()}
	if call.Name == tool.WithdrawApprovalName {
		toolContext.withdraw = func(id operation.ID) bool {
			if _, ok := current.approvals.background[id]; !ok {
				return false
			}
			control := permission.ControllerFromContext(ctx)
			return control != nil && control.Withdraw(string(id))
		}
	}
	if !toolContext.canFinish && call.Name == "Finish" {
		for otherKey, other := range current.state.toolCalls {
			if otherKey != key {
				toolContext.finishWaiting = append(toolContext.finishWaiting, fmt.Sprintf("call %s (%s)", otherKey.callID, other.toolCall.Name))
			}
		}
		for id, op := range current.state.operations {
			if !operationIsTerminal(op.Status) {
				toolContext.finishWaiting = append(toolContext.finishWaiting, fmt.Sprintf("operation %s (%s, %s)", id, op.ToolName, op.Status))
			}
		}
		slices.Sort(toolContext.finishWaiting)
	}
	var status tool.CallStatus
	if err := permission.FromContext(ctx).CheckTool(call.Name); err != nil {
		status = tool.CallStatus{Error: err.Error(), Denial: permission.Failure(err)}
	} else if exists {
		status = translator.Translate(toolContext, call)
	} else {
		status = tool.ErrorStatus(fmt.Sprintf("tool %q is not available", call.Name), 0)
	}

	operations := make([]operation.Operation, 0, len(toolContext.operations))
	for _, value := range toolContext.operations {
		value.ToolName = call.Name
		operations = append(operations, current.addOperationToLocalState(value))
	}
	toolCallStatus := sessionstore.ToolCallStatus{
		TurnID:     key.turnID,
		CallID:     key.callID,
		Status:     status,
		Operations: operations,
	}
	item, err := current.addItemToLocalState(sessionstore.Item{
		Kind: sessionstore.ItemToolCallStatus,
		Data: toolCallStatus,
	})
	if err != nil {
		return sessionstore.ToolCallStatus{}, err
	}
	if err := current.storeItemInSessionStore(ctx, item); err != nil {
		return sessionstore.ToolCallStatus{}, err
	}
	return toolCallStatus, nil
}

func (current *toolCallContext) Submit(spec operation.Spec) operation.ID {
	id := operation.ID(uuid.New().String())
	current.operations = append(current.operations, operation.WithIdempotency(operation.WithDependencies(operation.Operation{
		MaxOutputLength: spec.MaxOutputLength,
		ID:              id,
		Type:            spec.Type,
		Version:         spec.Version,
		Status:          operation.StatusReady,
		State:           spec.State,
	}, spec.DependencyIDs()), spec.Idempotency))
	return id
}

func (current *coordinator) reconcileToolCalls(
	ctx context.Context,
) ([]scheduledToolCall, error) {
	completed := make([]scheduledToolCall, 0)
	for key := range current.state.toolCalls {

		terminal := current.toolCallOperationsAreTerminal(key.turnID, key.callID)
		call := current.state.toolCalls[key]
		if !terminal && (call.status == nil || len(call.status.WaitingFor) != 1) {
			continue
		}
		if call.status == nil {
			return nil, fmt.Errorf("reconcile untranslated tool call %q in turn %q", key.callID, key.turnID)
		}
		operations := make([]operation.Operation, 0, len(call.status.WaitingFor))
		for _, id := range call.status.WaitingFor {
			operations = append(operations, current.state.operations[id])
		}
		status := sessionstore.ToolCallStatus{
			TurnID:     key.turnID,
			CallID:     key.callID,
			Status:     *call.status,
			Operations: operations,
		}
		if !terminal {
			translator, _ := current.dependencies.Tools.Resolve(call.toolCall.Name)
			var result *llm.ToolResult
			if acceptance, ok := translator.(tool.AcceptanceTranslator); ok {
				var err error
				result, err = acceptance.AcceptedResult(key.callID, operations[0])
				if err != nil {
					return nil, err
				}
			} else if current.handoffApproval(ctx, operations[0]) {
				status.Status.AwaitingApproval = operations[0].ID
				result = current.approvalResult(ctx, key.callID, operations[0].ID)
			}
			if result == nil {
				continue
			}
			status.Status.AcceptedResult = result
			status.Status.WaitingFor = nil
			status.Operations = nil
		}
		item, err := current.addItemToLocalState(sessionstore.Item{
			Kind: sessionstore.ItemToolCallStatus,
			Data: status,
		})
		if err != nil {
			return nil, err
		}
		if err := current.storeItemInSessionStore(ctx, item); err != nil {
			return nil, err
		}
		if _, exists := current.state.toolCalls[key]; !exists {
			completed = append(completed, toolCallHandoff(status))
		}
	}
	return completed, nil
}

func (current *coordinator) storeItemInSessionStore(
	ctx context.Context,
	item sessionstore.Item,
) error {
	switch item.Kind {
	case sessionstore.ItemInput:
		input := item.Data.(inbox.Input)
		if store, ok := current.dependencies.Sessions.(interface {
			AppendInputRecorded(context.Context, session.ID, inbox.Input) (sessionstore.Sequence, error)
		}); ok {
			seq, err := store.AppendInputRecorded(ctx, current.dependencies.SessionID, input)
			if err != nil {
				return fmt.Errorf("store input %q: %w", input.ID, err)
			}
			if input.Deferred && len(current.deferredContext) > 0 {
				current.deferredContext[len(current.deferredContext)-1].Sequence = seq
			}
			return nil
		}
		if err := current.dependencies.Sessions.AppendInput(
			ctx,
			current.dependencies.SessionID,
			input,
		); err != nil {
			return fmt.Errorf("store input %q: %w", input.ID, err)
		}

	case sessionstore.ItemTurn:
		turn := item.Data.(session.Turn)
		if err := current.dependencies.Sessions.AppendTurn(
			ctx,
			current.dependencies.SessionID,
			turn,
		); err != nil {
			return fmt.Errorf("store turn %q: %w", turn.ID, err)
		}

	case sessionstore.ItemModelResponse:
		response := item.Data.(sessionstore.ModelResponse)
		if err := current.dependencies.Sessions.AppendModelResponse(
			ctx,
			current.dependencies.SessionID,
			response,
		); err != nil {
			return fmt.Errorf("store turn %q response: %w", response.TurnID, err)
		}

	case sessionstore.ItemToolCallStatus:
		status := item.Data.(sessionstore.ToolCallStatus)
		if err := current.dependencies.Sessions.AppendToolCallStatus(
			ctx,
			current.dependencies.SessionID,
			status,
		); err != nil {
			return fmt.Errorf("store tool call %q status: %w", status.CallID, err)
		}

	default:
		return fmt.Errorf("unsupported local item kind %q", item.Kind)
	}
	return nil
}

func (current *coordinator) storeOperationInSessionStore(
	ctx context.Context,
	value operation.Operation,
) error {
	if err := current.dependencies.Sessions.SaveOperation(
		ctx,
		current.dependencies.SessionID,
		value,
	); err != nil {
		return fmt.Errorf("store operation %q: %w", value.ID, err)
	}
	if b, ok := current.dependencies.ContextBuilder.(interface{ ObserveOperation(operation.Operation) }); ok {
		b.ObserveOperation(value)
	}

	return nil
}

func (current *coordinator) dispatchOperationsToManager(ctx context.Context) error {
	for _, value := range current.state.operations {
		if err := current.dispatchOperationToManager(ctx, value); err != nil {
			return err
		}
	}
	return nil
}

func (current *coordinator) dispatchOperationToManager(ctx context.Context, value operation.Operation) error {
	if _, settled := current.state.settled[value.ID]; settled {
		return nil
	}
	if latest, ok := current.state.operations[value.ID]; ok {
		value = latest
	}

	if _, requested := current.pendingCancels[value.ID]; requested && !operationIsTerminal(value.Status) && value.Status != operation.StatusCanceling {
		value.Status = operation.StatusCanceling
		if err := current.storeOperationInSessionStore(ctx, value); err != nil {
			return err
		}
		current.addOperationToLocalState(value)
	}
	if value.Status == operation.StatusCanceling && value.Type != operation.TypeRemoteJob {
		canceled, err := operation.CancelUndispatched(value)
		if err != nil {
			return err
		}
		return current.handleOperationUpdate(ctx, canceled)
	}
	if operationIsTerminal(value.Status) {
		return nil
	}
	value.State = value.State.Clone()
	value = operation.CloneExecutionMetadata(value)
	if err := current.dependencies.Operations.Add(value); err != nil {
		return fmt.Errorf("dispatch operation %q: %w", value.ID, err)
	}
	return nil
}

func operationIsTerminal(status operation.Status) bool {
	switch status {
	case operation.StatusCompleted, operation.StatusFailed, operation.StatusCanceled:
		return true
	default:
		return false
	}
}

func closedInputError(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("%s closed", name)
}

func (current *toolCallContext) CanFinish() bool            { return current.canFinish }
func (current *toolCallContext) FinishWaitingFor() []string { return current.finishWaiting }
func (current *coordinator) finished() bool {
	return current.dependencies.Finished != nil && current.dependencies.Finished()
}
func (current *coordinator) cancelOperation(ctx context.Context, id operation.ID, reason string) error {
	op, ok := current.state.operations[id]
	if !ok || operationIsTerminal(op.Status) {
		return nil
	}
	if op.Status != operation.StatusCanceling {
		op.Status = operation.StatusCanceling
		if err := current.storeOperationInSessionStore(ctx, op); err != nil {
			return err
		}
		current.addOperationToLocalState(op)
	}
	return current.dependencies.Operations.Cancel(id, reason)
}
