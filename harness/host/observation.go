package host

import (
	"context"
	"encoding/json/v2"
	"errors"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

// Observe captures the metadata needed by a viewer in one revision. The recent
// transcript remains complete; older message bodies, reasoning and context
// projections are omitted from this disposable observation. Inspect still reads
// the complete canonical transcript when a caller explicitly requests history.
func (s *Session) Observe(ctx context.Context, recent int) (View, error) {
	defer startupPhase(ctx, s.ID, "viewer.observe")()
	if err := context.Cause(ctx); err != nil {
		return View{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unload, err := s.loadStopped(ctx)
	if err != nil {
		return View{}, err
	}
	defer unload()
	v := s.viewPage(HistoryPage{NextAfter: s.lastItem})
	history := sessionHistory{Session: s}
	defer history.close()
	fullFrom := observationFullFrom(s.lastItem, recent)
	v.History.Items = make([]HistoryItem, 0, s.lastItem)
	for after := sessionstore.BeforeFirst; after < s.lastItem; {
		page, err := history.itemsPage(ctx, after, observationPageSize)
		if err != nil {
			return View{}, err
		}
		items, err := observationItems(ctx, page.Items, int(fullFrom)-int(after))
		if err != nil {
			return View{}, err
		}
		v.History.Items = append(v.History.Items, items...)
		after = page.NextAfter
	}
	if err := history.addViewOperations(ctx, &v); err != nil {
		return View{}, err
	}
	return v, nil
}

const observationPageSize = 1024

func observationFullFrom(last sessionstore.Sequence, recent int) sessionstore.Sequence {
	return last - min(sessionstore.Sequence(max(recent, 0)), last)
}

// ObservePages streams a fixed history prefix in bounded pages. The viewer
// subscribes from the final cursor for later commits. The captured inode and
// latest Operation positions remain unchanged while the owner appends.
func (s *Session) ObservePages(ctx context.Context, recent int, send func(View) error) (err error) {
	defer startupPhase(ctx, s.ID, "viewer.observe")()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	unload, err := s.loadStopped(ctx)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	last := s.lastItem
	cached := s.observationSnapshot()
	v := clone(View{Session: s.snapshot, Generation: s.Generation, Revision: s.revision, Running: s.running,
		ProjectInstructions: s.instructions, QuestionsSupported: true, Questions: s.questions})
	if s.err != nil {
		v.Failure = s.err.Error()
	}
	unfinished := maps.Clone(s.operations)
	// A live tool receipt can supply the latest Host checkpoint without a
	// standalone SaveOperation. Capture its position, never its payload.
	var receipts map[operation.ID]sessionstore.Sequence
	for id, sequence := range s.terminalOperations {
		if sequence != 0 {
			if receipts == nil {
				receipts = make(map[operation.ID]sessionstore.Sequence)
			}
			receipts[id] = sequence
		}
	}
	var prefix *localfile.HistoryPrefix
	var release func() error
	switch {
	case s.stoppedHistory != nil:
		stopped := s.stoppedHistory
		stopped.retain()
		prefix, release = stopped.HistoryPrefix, stopped.release
	case !s.running && s.stoppedSize != 0:
		_, _, prefix, err = s.store.ReadStoppedHistory(ctx, s.snapshot, s.stoppedSize)
	case s.store != nil:
		prefix, err = s.store.OpenHistoryPrefix(ctx, s.ID)
	}
	unload()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if prefix != nil {
		if release == nil {
			release = prefix.Close
		}
		defer func() {
			if closeErr := release(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}()
	}
	fullFrom := observationFullFrom(last, recent)
	initialPages := len(cached.pages)
	var encoder observationEncoder
	for after := sessionstore.BeforeFirst; ; {
		end := after + min(observationPageSize, last-after)
		if err := context.Cause(ctx); err != nil {
			return err
		}
		var page []HistoryItem
		if end <= fullFrom {
			page = cached.read(after)
		}
		if page == nil {
			var items []sessionstore.Item
			if end > after {
				p, err := prefix.Items(ctx, after, int(end-after))
				if err != nil {
					return err
				}
				items = p.Items
			}
			page, err = observationItems(ctx, items, int(fullFrom)-int(after))
			if err != nil {
				return err
			}
			if end <= fullFrom {
				cached.add(after, page, &encoder)
			}
		}
		v.History = HistoryPage{Items: page, NextAfter: end, More: end < last}
		selected, err := selectViewOperations(&v, unfinished, func(id operation.ID) (operation.Operation, bool, error) {
			if seq := receipts[id]; seq != 0 {
				item, err := readHistoryItem(ctx, prefix.Items, seq)
				if err != nil {
					return operation.Operation{}, false, err
				}
				op, ok := receiptOperation(item, id)
				return op, ok, nil
			}
			return prefix.Operation(ctx, id)
		})
		if err != nil {
			return err
		}
		v.Operations = cloneViewOperations(selected)
		if err = send(v); err != nil {
			return err
		}
		if !v.History.More {
			if len(cached.pages) > initialPages {
				s.publishObservation(cached)
			}
			return nil
		}
		after = end
	}
}

func observationItems(ctx context.Context, source []sessionstore.Item, fullFrom int) ([]HistoryItem, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	items := make([]HistoryItem, len(source))
	for i, item := range source {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		if i < fullFrom {
			items[i] = observationItem(item)
		} else {
			items[i] = clone(ProjectHistoryItem(item))
		}
	}
	return items, nil
}

// observationItem retains the exact inputs to viewer statistics, activity,
// selection, operation timing and tool-target linkage. It is never persisted or
// used to restore execution, and it does not modify the Session-owned values.
func observationItem(item sessionstore.Item) HistoryItem {
	switch data := item.Data.(type) {
	case session.Turn:
		data.BatchRecords = slices.Clone(data.BatchRecords)
		if data.ContextAdmission != nil {
			admission := *data.ContextAdmission
			data.ContextAdmission = &admission
		}
		item.Data = data
		return HistoryItem(item)
	case sessionstore.ModelResponse:
		response := llm.Response{ID: data.Response.ID, Model: data.Response.Model, Usage: usageMetadata(data.Response.Usage)}
		if data.Response.Generation != nil {
			generation := *data.Response.Generation
			response.Generation = &generation
		}
		var scopes llm.ToolScopes
		scopes.Observe(data.Response.Output)
		for _, output := range data.Response.Output {
			if scopes.Nested(output) {
				continue
			}
			switch value := output.Data.(type) {
			case llm.Message:
				if value.Role == llm.RoleAssistant {
					value.Text = observationText(value.Text)
					response.Output = append(response.Output, llm.Item{Type: llm.ItemMessage, Data: value})
				}
			case llm.ToolCall:
				response.Output = append(response.Output, llm.Item{Type: llm.ItemToolCall, Data: value})
			}
		}
		data.Response = response
		item.Data = data
		return HistoryItem(item)
	case inbox.Input:
		if data.Kind == inbox.InputExternal {
			var text string
			if json.Unmarshal(data.Payload, &text) == nil {
				data.Payload, _ = json.Marshal(observationText(text))
			} else {
				data.Payload = nil
			}
			// Payload is the only mutable member of this input. It was
			// just independently encoded or cleared, so the abbreviated
			// input needs no second JSON round trip.
			item.Data = data
			return HistoryItem(item)
		}
		if data.Kind == inbox.InputCrash {
			data.Payload = nil
		}
		item.Data = data
	case sessionstore.ToolCallStatus:
		ops := make([]operation.Operation, len(data.Operations))
		for i, op := range data.Operations {
			ops[i] = operation.Operation{ID: op.ID, Status: op.Status}
		}
		data.Operations = ops
		item.Data = data
	case sessionstore.HostRecord:
		if data.Kind == sessionstore.HostContext && data.Context != nil {
			context := &sessionstore.ContextRecord{}
			if usage := data.Context.Usage; usage != nil {
				metadata := usageMetadata(*usage)
				context.Usage = &metadata
			}
			if data.Context.Conversation != nil {
				context.Conversation = &llm.ConversationRecord{}
				if usage := data.Context.Conversation.Usage; usage != nil {
					metadata := usageMetadata(*usage)
					context.Conversation.Usage = &metadata
				}
			}
			data.Context = context
			item.Data = data
		}
	}
	return clone(ProjectHistoryItem(item))
}

func usageMetadata(usage llm.Usage) llm.Usage {
	usage.Unknown = slices.Clone(usage.Unknown)
	if len(usage.Raw) != 0 {
		// The viewer only distinguishes reported usage from an absent value.
		if string(usage.Raw) == "null" {
			usage.Raw = []byte("null")
		} else {
			usage.Raw = []byte("{}")
		}
	}
	return usage
}

// Retain the first grapheme crossing the viewer's 160-rune activity boundary.
// The viewer then applies its normal short() exactly once. Returning an already
// ellipsized string would change output at some Unicode grapheme boundaries.
func observationText(text string) string {
	// One additional ASCII rune settles the boundary of the crossing
	// grapheme. Fall back to Unicode segmentation if it might be extended.
	var prefix [162]byte
	size := 0
	for field := range strings.FieldsSeq(text) {
		if size != 0 {
			prefix[size] = ' '
			size++
		}
		for i := 0; i < min(len(field), len(prefix)-size); i++ {
			if field[i] >= utf8.RuneSelf {
				return unicodeObservationText(text)
			}
			prefix[size+i] = field[i]
		}
		size += min(len(field), len(prefix)-size)
		if size == len(prefix) {
			return string(prefix[:161])
		}
	}
	return string(prefix[:size])
}

func unicodeObservationText(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) <= 160 {
		return text
	}
	g := uniseg.NewGraphemes(text)
	runes := 0
	for g.Next() {
		runes += utf8.RuneCountInString(g.Str())
		if runes > 160 {
			_, end := g.Positions()
			return strings.Clone(text[:end])
		}
	}
	return text
}
