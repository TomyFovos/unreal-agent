package coordinator

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// replyPrompt is the single user message sent to the forked reply path. The
// first line carries one classification tag; the rest is the answer shown to
// the user. The working path keeps running in its own process meanwhile.
const replyPrompt = "あなたは答える道。作業は別の process で続いている。読むだけ。1 回で答える。最初の行に分類の札を 1 つだけ書き、2 行目から人への答えを書く。\n" +
	"この会話は作業の会話を分けた写しなので、最後の道具の呼び出しが「中断」「結果なし」「セッション終了」のように見えることがある。それは写しの都合で、作業の道ではその道具はまだ動いている。下の「今の作業の様子」を正として答え、中断や失敗とは言わない。\n" +
	"札は [answer]（質問への答え）・[forward]（方針の変更や頼みごと。答えは「受け取りました。作業の道に渡します。」に要点を1行添える程度）・[stop:main]（統括の今の作業だけを止める指示。答えは「止めます。」程度）・[stop:main+sub]（統括と子の全部を止める指示。「止めて」だけなら [stop:main]）のいずれか。\n" +
	"今の作業の様子:\n%s\n人の入力:\n%s"

// replyPathResult is the forked call's outcome, returned over a channel to
// the coordinator goroutine, which alone writes the kind=reply record. The
// reply goroutine itself writes nothing.
type replyPathResult struct {
	inputID           inbox.ID
	started, returned time.Time
	model             llm.Model
	result            llm.ReplyResult
	err               error
}

// replyPathEligible reports whether the reply path may start for one input.
// All conditions must hold; a missing one leaves the input to the working
// path exactly as before.
func (current *coordinator) replyPathEligible(input inbox.Input, deferred bool) bool {
	// A targeted answer belongs to the working conversation. Classifying
	// it as a new question could suppress the wake for pending work.
	if !current.dependencies.ReplyPath || !deferred || input.Kind != inbox.InputExternal || input.AnswerTo != "" {
		return false
	}
	if current.replyRunningID != "" {
		return false
	}
	if _, ok := current.dependencies.LLM.(llm.Replier); !ok {
		return false
	}
	// A conversation that has never been called cannot be forked.
	return current.idlePending || current.cancelModel != nil
}

// startReplyPath launches the one forked reply call for a deferred user
// input, keeping-alive style: the last real request and options are reused,
// and the conversation lock is deliberately not taken. Only coordinator
// goroutine state is mutated here; result handling happens in acceptReplyPath.
func (current *coordinator) startReplyPath(ctx context.Context, input inbox.Input, results chan<- replyPathResult) {
	replier, ok := current.dependencies.LLM.(llm.Replier)
	if !ok || !current.idlePending && current.cancelModel == nil {
		return
	}
	text := ""
	if err := json.Unmarshal(input.Payload, &text); err != nil {
		slog.Info("reply path failed", "session", current.dependencies.SessionID, "input", input.ID, "reason", err)
		return
	}
	// stopCtx ends only when the coordinator stops the reply; the call itself
	// also has a deadline, and a call that times out still returns its result
	// so the held queue is released.
	stopCtx, cancel := context.WithCancel(ctx)
	callCtx, cancelCall := context.WithTimeout(stopCtx, current.replyTimeout())
	current.cancelReply = cancel
	current.replyDone = make(chan struct{})
	current.replyRunningID = input.ID
	request, options := current.idleRequest, current.idleOptions
	done := current.replyDone
	started := time.Now()
	status := current.replyStatusText()
	prompt := fmt.Sprintf(replyPrompt, status, text)
	// One line per fork, so a real run shows what the reply path was told.
	slog.Info("reply path started", "session", current.dependencies.SessionID, "input", input.ID, "status", status)
	go func() {
		defer close(done)
		defer cancelCall()
		result, err := replier.Reply(callCtx, llm.ReplyRequest{Request: request, Options: options, Prompt: prompt, InputID: string(input.ID)})
		returned := time.Now()
		select {
		case results <- replyPathResult{inputID: input.ID, result: result, err: err, started: started, returned: returned, model: request.Model}:
		case <-stopCtx.Done():
		}
	}()
}

// defaultReplyTimeout bounds a forked reply call when Dependencies leaves
// ReplyTimeout zero.
const defaultReplyTimeout = 2 * time.Minute

func (current *coordinator) replyTimeout() time.Duration {
	if timeout := current.dependencies.ReplyTimeout; timeout > 0 {
		return timeout
	}
	return defaultReplyTimeout
}

// replyStatusText summarizes the working path for the reply prompt from what
// the coordinator already holds: busy state, elapsed seconds and the running
// children (count and titles).
func (current *coordinator) replyStatusText() string {
	var busy []string
	if current.cancelModel != nil {
		busy = append(busy, "モデル呼び出し中")
	}
	if current.bridge != nil || len(current.state.toolCalls) != 0 {
		busy = append(busy, "道具の実行中")
	}
	if len(current.deferredContext) != 0 {
		busy = append(busy, "区切り待ち")
	}
	// A running call counts from its start (a Claude Code call spans its
	// tools); otherwise the working path has been between calls since the
	// last one ended.
	elapsed := int64(0)
	since := current.lastModelCallEnd
	if current.cancelModel != nil {
		since = current.modelCallStarted
	}
	if !since.IsZero() {
		elapsed = int64(current.now().Sub(since).Seconds())
	}
	var children []string
	for _, op := range current.state.operations {
		if operationIsTerminal(op.Status) || !subagentOperation(op) {
			continue
		}
		children = append(children, replyChildTitle(op))
	}
	slices.Sort(children)
	status := "手すき"
	if len(busy) != 0 {
		status = strings.Join(busy, "・")
	}
	summary := fmt.Sprintf("%s（経過 %d 秒）。動いている子: %d 本%s", status, elapsed, len(children), replyChildrenSuffix(children))
	// Count already decoded notices at the fork boundary. An ended notice
	// says nothing about success or acceptance by the parent.
	var pending int
	for _, queued := range current.deferredContext {
		if queued.peer.Kind == "ended" && !queued.peer.AutoAccepted {
			pending++
		}
	}
	if pending > 0 {
		summary += fmt.Sprintf("。作業側に未反映の子の終了通知: %d 件。成功・検証済みとは限らない。", pending)
	}
	return summary
}

func replyChildrenSuffix(children []string) string {
	if len(children) == 0 {
		return ""
	}
	return "（" + strings.Join(children, "、") + "）"
}

// replyChildTitle names a running child from its remote-job plan data when
// present; the operation ID is the stable fallback.
func replyChildTitle(op operation.Operation) string {
	state, err := operation.DecodeRemoteJobState(op)
	if err == nil && state.Plan.Type == "subagent" {
		var plan struct {
			Title  string
			Handle string
		}
		// Best effort: a malformed plan falls back to the operation ID.
		_ = json.Unmarshal(state.Plan.Data, &plan)
		if plan.Title != "" {
			return plan.Title
		}
		if plan.Handle != "" {
			return plan.Handle
		}
	}
	return string(op.ID)
}

// parseReplyTag splits the forked answer into its classification tag and the
// answer text. A missing or unreadable tag is treated as forward, so the
// working path still reads the input.
func parseReplyTag(text string) (string, string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return sessionstore.ReplyClassForward, ""
	}
	line, rest, _ := strings.Cut(text, "\n")
	switch strings.TrimSpace(line) {
	case "[answer]":
		return sessionstore.ReplyClassAnswer, strings.TrimSpace(rest)
	case "[forward]":
		return sessionstore.ReplyClassForward, strings.TrimSpace(rest)
	case "[stop:main]":
		return sessionstore.ReplyClassStopMain, strings.TrimSpace(rest)
	case "[stop:main+sub]":
		return sessionstore.ReplyClassStopMainSub, strings.TrimSpace(rest)
	}
	return sessionstore.ReplyClassForward, text
}

// The working path reads an input the reply path touched in the form its
// class calls for. The wording tells it plainly not to answer again and, for
// forward and stop, that the receipt was already sent to the person.
const (
	replyAnsweredHandoff = "人の入力（答える道が答え済み。もう一度答えないこと）\n質問: %s\n答え: %s"
	replyForwardHandoff  = "人の指示（答える道が受け取りを返事済み。内容に従って作業すること。受け取りの返事は繰り返さない）\n%s"
	replyStopHandoff     = "人の停止の指示（答える道が受け付け済み）\n%s"
)

// replyHandoffText renders one answered input for the working path. An
// unanswered class is forwarded, the safe side, so the working path acts.
func replyHandoffText(reply sessionstore.Reply, text string) string {
	switch reply.Class {
	case sessionstore.ReplyClassAnswer:
		return fmt.Sprintf(replyAnsweredHandoff, text, reply.Text)
	case sessionstore.ReplyClassStopMain, sessionstore.ReplyClassStopMainSub:
		return fmt.Sprintf(replyStopHandoff, text)
	}
	return fmt.Sprintf(replyForwardHandoff, text)
}

// replyHoldsQueue reports that the input the reply path is answering is still
// waiting in the deferred queue. The queue is delivered whole and in inbox
// order, so nothing is delivered and no turn starts for it until the forked
// call ends; the class then decides, answers staying quiet and everything else
// waking the working path.
func (current *coordinator) replyHoldsQueue() bool {
	if !current.dependencies.ReplyPath || current.replyRunningID == "" {
		return false
	}
	for _, queued := range current.deferredContext {
		input, ok := queued.Data.(inbox.Input)
		if ok && input.Kind == inbox.InputExternal && input.ID == current.replyRunningID {
			return true
		}
	}
	return false
}

// replyHandoff renders one queued input in the form its class calls for: an
// answered input becomes a question with its answer, or an instruction whose
// receipt was already sent. An input the reply path never answered — including
// one whose reply failed — is returned unchanged, so it stays the ordinary
// input it was.
func (current *coordinator) replyHandoff(input inbox.Input) inbox.Input {
	if !current.dependencies.ReplyPath || input.Kind != inbox.InputExternal {
		return input
	}
	reply, answered := current.answeredReplies[input.ID]
	if !answered {
		return input
	}
	var text string
	if err := json.Unmarshal(input.Payload, &text); err != nil {
		return input
	}
	payload, err := json.Marshal(replyHandoffText(reply, text))
	if err != nil {
		return input
	}
	input.Payload = payload
	return input
}

// acceptReplyPath runs on the coordinator goroutine: it writes the one
// kind=reply record for a successful reply and, for stop classes, submits
// the same control inputs /stop would. A failed reply writes nothing, so
// the input stays unanswered for the working path.
func (current *coordinator) acceptReplyPath(ctx context.Context, received replyPathResult) error {
	accepted := time.Now()
	if current.cancelReply != nil {
		current.cancelReply()
	}
	current.cancelReply = nil
	current.replyDone = nil
	current.replyRunningID = ""
	if received.err != nil {
		if errors.Is(received.err, errors.ErrUnsupported) {
			// The provider has no fork: reply path unused, not a failure.
			return nil
		}
		slog.Info("reply path failed", "session", current.dependencies.SessionID, "input", received.inputID, "reason", received.err)
		return nil
	}
	class, answer := parseReplyTag(received.result.Text)
	if strings.TrimSpace(answer) == "" {
		slog.Info("reply path failed", "session", current.dependencies.SessionID, "input", received.inputID, "reason", "empty answer")
		return nil
	}
	reply := &sessionstore.Reply{
		InputID:     received.inputID,
		Class:       class,
		Text:        answer,
		Model:       received.model.ID,
		Effort:      received.model.ReasoningEffort.Normalize(),
		FirstTextMS: received.result.FirstTextMS,
		TotalMS:     received.result.TotalMS,
	}
	if reported := llm.ReportedTokens(received.result.Usage); reported.InputKnown || reported.OutputKnown || received.result.Usage.InputTokens != 0 || received.result.Usage.OutputTokens != 0 || received.result.Usage.CachedInputTokens != 0 || received.result.Usage.CacheWriteInputTokens != 0 {
		usage := received.result.Usage
		reply.Usage = &usage
	}
	record := sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostReply, Reply: reply}
	if err := current.persistReply(ctx, record); err != nil {
		return err
	}
	// TotalMS is only the provider's inner call. Record the surrounding
	// intervals separately without logging the user's text or the draft.
	if !received.started.IsZero() && !received.returned.IsZero() {
		slog.Info("reply path timing", "session", current.dependencies.SessionID,
			"input", received.inputID, "path_ms", received.returned.Sub(received.started).Milliseconds(),
			"provider_ms", reply.TotalMS, "first_text_ms", reply.FirstTextMS,
			"dispatch_wait_ms", accepted.Sub(received.returned).Milliseconds(),
			"commit_ms", time.Since(accepted).Milliseconds())
	}
	// A forward or a stop is the working path's to act on, and a failed reply
	// wrote nothing, so both stay ordinary pending inputs that wake the model.
	// An answer is quiet instead: replyOwnsInput keeps it out of the wake
	// decision and the next turn made for another reason reads the pair.
	switch class {
	case sessionstore.ReplyClassStopMain:
		return current.submitReplyControl(ctx, inbox.InterruptAgent)
	case sessionstore.ReplyClassStopMainSub:
		if err := current.submitReplyControl(ctx, inbox.InterruptAgent); err != nil {
			return err
		}
		return current.submitReplyControl(ctx, inbox.CancelChildren)
	}
	return nil
}

// persistReply writes the reply record through the same host-record path
// persistContext uses, and applies it to local state.
func (current *coordinator) persistReply(ctx context.Context, record sessionstore.HostRecord) error {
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
		return fmt.Errorf("session store cannot persist reply records")
	}
	if err := store.AppendHostRecord(ctx, current.dependencies.SessionID, record); err != nil {
		return err
	}
	_, err := current.addItemToLocalState(sessionstore.Item{Kind: sessionstore.ItemHostRecord, Data: record})
	return err
}

// submitReplyControl submits one /stop control input through the Inbox, the
// same path the TUI's stopSession takes into handleInboxInput.
func (current *coordinator) submitReplyControl(ctx context.Context, mode inbox.ControlMode) error {
	payload, err := json.Marshal(inbox.ControlMessage{Mode: mode, Reason: "reply path stop"})
	if err != nil {
		return err
	}
	return current.dependencies.Inbox.Submit(ctx, inbox.Input{
		ID: inbox.ID(uuid.New().String()), Kind: inbox.InputControl, Payload: payload,
	})
}

// stopReplyPath cancels the forked reply call and joins it. It runs on the
// coordinator goroutine when the session stops or runLoop ends; the reply
// writes no record for a canceled call.
func (current *coordinator) stopReplyPath(reason string) {
	if current.cancelReply != nil {
		current.cancelReply()
		<-current.replyDone
		current.cancelReply, current.replyDone = nil, nil
		current.replyRunningID = ""
	}
}
