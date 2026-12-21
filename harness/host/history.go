package host

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// HistoryState carries current display metadata and outstanding question heads.
// A terminal can attach at the tail without replaying old message bodies.
// The Host derives it once while restoring/appending canonical items.
type HistoryState struct {
	Replies                                      ReplyMeter `json:",omitzero"`
	Attention                                    []string
	Configuration                                jsontext.Value                 `json:",omitzero"`
	Selection, PendingSelection                  *sessionstore.RuntimeSelection `json:",omitzero"`
	TurnID                                       session.TurnID
	LatestKind                                   sessionstore.ItemKind
	LatestAt                                     time.Time
	LastUserAt                                   time.Time
	WaitingForModel, MainInterrupted, Background bool
	CacheLatest, CacheTotal                      llm.Usage
	UsageResponses                               int
	UsagePartial                                 bool
	Generations                                  []llm.GenerationStatistics
	SubscriptionUsage                            llm.SubscriptionObservations `json:",omitzero"`
}

// HistoryReceipt supplies the latest call linkage for calls in a backward
// page, including a status recorded after that page. It contains no new work.
type HistoryReceipt struct {
	Status        sessionstore.ToolCallStatus
	At, StartedAt time.Time
}

// Only the position and first ready timestamp belong to the Host index. The
// receipt payload, including the original Operation snapshots, stays on disk.
type historyReceiptPosition struct {
	sequence  sessionstore.Sequence
	startedAt time.Time
}

type historyCopyIndex struct {
	internal map[session.TurnID]sessionstore.Sequence
}

func (h *historyCopyIndex) apply(item sessionstore.Item) {
	if d, ok := item.Data.(session.Turn); ok && d.Type == session.TurnCompaction {
		if h.internal == nil {
			h.internal = make(map[session.TurnID]sessionstore.Sequence)
		}
		h.internal[d.ID] = item.Sequence
	}
}

func (s *Session) indexHistoryItem(item sessionstore.Item) llm.SubscriptionObservations {
	h := &s.historyState
	var delta llm.SubscriptionObservations
	s.historyBackground = append(s.historyBackground, h.Background)
	s.historyCopy.apply(item)
	s.historyWorkBefore = append(s.historyWorkBefore, s.historyWorkCurrent)
	s.observeDisplay(item)
	h.LatestKind, h.LatestAt = item.Kind, item.RecordedAt
	addUsage := func(u llm.Usage) {
		h.CacheLatest = u
		h.UsageResponses++
		total := &h.CacheTotal
		known := len(u.Raw) > 0 && string(u.Raw) != "null" || u.InputTokens != 0 || u.OutputTokens != 0 || u.CachedInputTokens != 0 || u.CacheWriteInputTokens != 0 || u.ReasoningTokens != 0
		h.UsagePartial = h.UsagePartial || !known || len(u.Unknown) > 0
		for _, f := range u.Unknown {
			if !slices.Contains(total.Unknown, f) {
				total.Unknown = append(total.Unknown, f)
			}
		}
		if known {
			total.Raw = jsontext.Value(`{}`)
			total.InputTokens += u.InputTokens
			total.CachedInputTokens += u.CachedInputTokens
			total.CacheWriteInputTokens += u.CacheWriteInputTokens
			total.OutputTokens += u.OutputTokens
			total.ReasoningTokens += u.ReasoningTokens
		}
	}
	if item.Kind == sessionstore.ItemFork {
		h.Replies, h.Generations = ReplyMeter{}, nil
		h.Configuration = nil
		h.Selection = nil
		h.PendingSelection = nil
	}
	stats, completed := h.Replies.Observe(item.Data)
	switch d := item.Data.(type) {
	case session.Turn:
		h.TurnID, s.turnContinuation = d.ID, d.ToolContinuation
	case sessionstore.HostRecord:
		switch d.Kind {
		case sessionstore.HostActivity:
			if d.Activity != nil {
				delta.Observe(*d.Activity, item.RecordedAt)
				if len(delta) > 0 {
					h.SubscriptionUsage.Merge(delta)
				}
				if d.Activity.Kind == llm.ActivityModelFailure {
					h.WaitingForModel = false
				}
			}
		case "configuration":
			h.Configuration = projectConfiguration(d.Configuration)
			if h.Selection == nil {
				h.Selection = sessionstore.SelectionFromConfiguration(d.Configuration)
			}
		case sessionstore.HostRuntimeSelection:
			h.PendingSelection = d.Selection
		case sessionstore.HostRuntimeApplied:
			if DifferentRuntime(h.Selection, d.Selection) {
				h.Replies, h.Generations = ReplyMeter{}, nil
			}
			h.Selection = d.Selection
			if h.PendingSelection != nil && d.Selection != nil && h.PendingSelection.Revision <= d.Selection.Revision {
				h.PendingSelection = nil
			}
		case sessionstore.HostContext:
			if d.Context != nil && d.Context.Usage != nil {
				addUsage(*d.Context.Usage)
			}
			if d.Context != nil && d.Context.Conversation != nil && d.Context.Conversation.Usage != nil {
				addUsage(*d.Context.Conversation.Usage)
			}
		}
	case inbox.Input:
		if d.Kind == inbox.InputExternal {
			h.LastUserAt = item.RecordedAt
			h.WaitingForModel = true
			h.MainInterrupted = false
		}
		if control, err := d.DecodeControlMessage(); err == nil {
			if control.Mode == inbox.InterruptAgent || control.Mode == inbox.StopHard {
				h.MainInterrupted = true
				h.WaitingForModel = false
			}
			if control.Mode == inbox.UpdateSettings && h.Selection != nil {
				choice := *h.Selection
				choice.Effort = control.Parameters.(inbox.Settings).ReasoningEffort
				h.Selection = &choice
			}
		}
	case sessionstore.ModelResponse:
		d.ObserveSubscriptionSuccess(&delta, h.Selection, item.RecordedAt)
		if len(delta) > 0 {
			h.SubscriptionUsage.Merge(delta)
		}
		addUsage(d.Response.Usage)
		h.WaitingForModel = false
		if completed {
			if len(h.Generations) < 8 {
				h.Generations = append(h.Generations, stats)
			} else {
				copy(h.Generations, h.Generations[1:])
				h.Generations[len(h.Generations)-1] = stats
			}
		}
	case sessionstore.ToolCallStatus:
		if s.historyReceipts == nil {
			s.historyReceipts = make(map[string]historyReceiptPosition)
		}
		receipt := s.historyReceipts[d.CallID]
		receipt.sequence = item.Sequence
		ready, blocked := false, d.Status.Error != "" || d.Status.Denial != nil
		for _, op := range d.Operations {
			ready = ready || op.Status == operation.StatusReady
			blocked = blocked || op.Status == operation.StatusFailed || op.Status == operation.StatusCanceled || op.Status == operation.StatusCanceling
		}
		if ready && !blocked && receipt.startedAt.IsZero() {
			receipt.startedAt = item.RecordedAt
		}
		s.historyReceipts[d.CallID] = receipt
		for _, op := range d.Operations {
			if !h.MainInterrupted && (op.Status == operation.StatusCompleted || op.Status == operation.StatusFailed || op.Status == operation.StatusCanceled) {
				h.WaitingForModel = true
			}
		}
	}
	return delta
}

// InspectBefore returns up to limit items strictly before before, in canonical
// ascending order. Zero means the current tail. Forward More/NextAfter keep
// their usual meanings; Older describes the omitted prefix independently.
func (s *Session) InspectBefore(before sessionstore.Sequence, limit int) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()
	unload, err := s.loadStopped(ctx)
	if err != nil {
		return View{}, err
	}
	defer unload()
	end := int(s.lastItem)
	if before > 0 && before-1 < sessionstore.Sequence(end) {
		end = int(before - 1)
	}
	if limit <= 0 {
		return View{}, fmt.Errorf("page limit must be positive")
	}
	start := max(0, end-limit)
	history := sessionHistory{Session: s}
	defer history.close()
	page := sessionstore.Page{NextAfter: sessionstore.Sequence(end), More: end < int(s.lastItem)}
	if start < end {
		page, err = history.itemsPage(ctx, sessionstore.Sequence(start), end-start)
		if err != nil {
			return View{}, err
		}
	}
	v := s.viewPage(ProjectHistoryPage(page))
	v.History.Older = start > 0
	copyContext := &HistoryCopyContext{}
	seenInternal := make(map[session.TurnID]bool)
	for _, item := range v.History.Items {
		if response, ok := item.Data.(sessionstore.ModelResponse); ok {
			if sequence, internal := s.historyCopy.internal[response.TurnID]; internal && sequence < item.Sequence && !seenInternal[response.TurnID] {
				copyContext.InternalTurns = append(copyContext.InternalTurns, response.TurnID)
				seenInternal[response.TurnID] = true
			}
		}
	}
	v.History.CopyContext = copyContext
	if start < len(s.historyBackground) {
		v.History.Background = s.historyBackground[start]
	} else {
		v.History.Background = s.historyState.Background
	}
	if start < len(s.historyWorkBefore) && s.historyWorkBefore[start] != nil {
		prefix := clone(*s.historyWorkBefore[start])
		v.History.WorkPrefix = &prefix
	}
	state := clone(s.historyState)
	v.HistoryState = &state
	seen := make(map[string]bool)
	for _, item := range v.History.Items {
		response, ok := item.Data.(sessionstore.ModelResponse)
		if !ok {
			continue
		}
		for _, output := range response.Response.Output {
			call, ok := output.Data.(llm.ToolCall)
			if !ok || seen[call.CallID] {
				continue
			}
			seen[call.CallID] = true
			if position, ok := s.historyReceipts[call.CallID]; ok {
				item, err := history.itemAt(ctx, position.sequence)
				if err != nil {
					return View{}, err
				}
				receipt := HistoryReceipt{Status: item.Data.(sessionstore.ToolCallStatus), At: item.RecordedAt, StartedAt: position.startedAt}
				v.HistoryReceipts = append(v.HistoryReceipts, clone(receipt))
			}
		}
	}
	if err := history.addViewOperations(ctx, &v); err != nil {
		return View{}, err
	}
	return v, nil
}
