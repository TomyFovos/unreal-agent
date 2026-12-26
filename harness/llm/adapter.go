package llm

import (
	"context"
	"errors"
)

var ErrToolIdentityConflict = errors.New("conflicting canonical tool request identity")
var ErrToolRecoveryRequired = errors.New("canonical tool request requires operation recovery")

type RequestOptions struct {
	CacheKey string
	// Identity correlates this request with its already persisted canonical turn.
	// It is private request metadata and is never serialized to the provider.
	Identity RequestIdentity
	// Progress is optional, ephemeral and never canonical history. Callbacks must be fast.
	Progress func(Progress)
	// ConversationTokens is the last provider-reported context size, restored
	// by the Host. It describes the provider's private conversation, not the
	// canonical input projection.
	ConversationTokens map[string]int64
	// RecordConversation appends a small observation without replacing history.
	RecordConversation func(context.Context, ConversationRecord) error
	// ConversationBindings are the current private conversation IDs restored
	// from the owning Session, keyed by provider.
	ConversationBindings      map[string]ConversationBinding
	RecordConversationBinding func(context.Context, ConversationBinding) error
	RecordActivity            func(context.Context, ActivityRecord) error
	// StartBackground optionally starts work in the owning Session/Runtime.
	// Its context outlives request/Idle cancellation. The owner cancels it and
	// joins the work before closing the runtime; work must return on cancellation.
	// False means the owner is closing; nil means background work is unsupported.
	StartBackground func(func(context.Context)) bool
	// Tools is a host-owned rendezvous for protocols that keep inference open
	// while caller-owned tools execute. The host commits this public response,
	// runs its Registry/Permission/Operation path and returns terminal receipts.
	// The adapter never executes work or treats progress as a receipt.
	Tools func(context.Context, Response) ([]ToolOutcome, error)
	// BeginTools checks that a tool rendezvous still belongs to the active
	// request. Child waits, like other tools, read queued inputs at a boundary.
	BeginTools func(ctx context.Context, waitingForChildren bool) error
	// Steering supplies queued user and peer inputs in inbox order at a
	// provider's tool-batch boundary. The response confirms their delivery.
	Steering func(context.Context) ([]BatchInput, error)
	// AfterToolBatch is the window-aware steering path for the main agent. Input tokens are
	// measured for the last main model call, or zero if unavailable. A
	// rotation leaves queued inputs for the first request of the new window.
	AfterToolBatch func(ctx context.Context, inputTokens int64) (ToolBatchContinuation, error)
}

type ToolBatchContinuation struct {
	Inputs       []BatchInput
	RotateWindow bool
}

type BatchInput struct {
	Text string
	Peer bool
}

type RequestIdentity struct {
	SessionID       string
	TurnID          string
	RuntimeRevision uint64
}

type ToolOutcome struct {
	Result ToolResult
	Failed bool
}

type Adapter interface {
	Respond(context.Context, Request, RequestOptions) (Response, error)
}

// IdleAdapter performs optional provider maintenance after Respond has returned
// and the Coordinator has no model call or pending tool/operation. The owner
// joins Idle before starting peer work; user input cancels and joins it.
type IdleAdapter interface {
	Idle(context.Context, Request, RequestOptions)
}

// Replier is an optional capability: fork the working conversation and answer
// one prompt once, while Respond continues elsewhere. Only adapters whose
// transport can fork a conversation implement it; the coordinator treats an
// error (errors.ErrUnsupported when there is no fork) as "reply path unused".
type Replier interface {
	Reply(context.Context, ReplyRequest) (ReplyResult, error)
}

// ReplyRequest is the single forked answer call. Request and Options are the
// working path's last real call (same conversation, model, effort and options);
// Prompt is the one user message that asks for this single reply.
type ReplyRequest struct {
	Request Request
	Options RequestOptions
	Prompt  string
	// InputID ties transient reply output to the original input. Progress is
	// separate from the working call and must never record tool activity.
	InputID  string
	Progress func(Progress)
}

// ReplyResult carries the forked call's answer and its measured timing/usage.
// FirstTextMS is callable-to-first-text milliseconds; TotalMS is the whole
// call. Usage is whatever of input/output/cache read/cache write the provider
// reported.
type ReplyResult struct {
	Text        string
	FirstTextMS int64
	TotalMS     int64
	Usage       Usage
}

// RequiresToolBatch is an opt-in transport requirement, not execution authority.
// Legacy providers retain their existing asynchronous continuation semantics.
func RequiresToolBatch(adapter Adapter) bool {
	capability, ok := adapter.(interface{ RequiresFullToolBatch() bool })
	return ok && capability.RequiresFullToolBatch()
}

// IsContextOverflow recognizes the provider's structured context-window error.
func IsContextOverflow(err error, response Response) bool {
	var coded interface{ ContextOverflow() bool }
	if errors.As(err, &coded) && coded.ContextOverflow() {
		return true
	}
	return response.Failure != nil && (response.Failure.Code == "context_length_exceeded" || response.Failure.Code == "context_window_exceeded")
}
