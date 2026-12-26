package tui

import (
	"encoding/json/v2"
	"fmt"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/internal/displaytext"
)

const clippedMessage = "[表示を省略。全文は履歴に残っています]"
const olderMessage = "前の会話があります。PgUp で読み込めます"

const messageDisplayBytes = displaytext.MessageBytes
const transcriptDisplayBytes = 2 << 20
const transcriptDisplayEntries = 1024

// Entry is bounded frontend data, derived only from canonical history. It is
// never written back to the Host, Session, or delegated task.
type Entry struct {
	Role, Text, Code string
	InputID          string // Only human inputs and their matching forked replies.
	PeerID, PeerKind string
	// PeerQuiet marks a child's notice of work the harness already checked and
	// accepted: it never starts a parent turn, as ready and progress do not.
	PeerQuiet bool
	TurnID    session.TurnID
	At        time.Time
	Sequence  sessionstore.Sequence
	Clipped   bool
	// Sanitization must not turn a rejected provider URL into a clickable one.
	UnsafeLinks bool
	Calls       []Receipt
}

func cloneEntries(in []Entry) []Entry {
	out := append([]Entry(nil), in...)
	for i := range out {
		out[i].Calls = append([]Receipt(nil), out[i].Calls...)
		for j := range out[i].Calls {
			out[i].Calls[j].Operations = append([]operation.ID(nil), out[i].Calls[j].Operations...)
		}
	}
	return out
}

func clipBytes(s string, bound int) string {
	return displaytext.ClipBytes(SafeText(s), bound)
}

func entriesFor(item host.HistoryItem) []Entry {
	var scopes llm.ToolScopes
	return projectEntries(item, &scopes)
}

func projectEntries(item host.HistoryItem, scopes *llm.ToolScopes) []Entry {
	var result []Entry
	add := func(role, text, code string) {
		safe := terminaltext.Clean(text)
		result = append(result, Entry{Role: role, Text: clipBytes(safe, messageDisplayBytes), Code: code, At: item.RecordedAt, Sequence: item.Sequence, Clipped: len(safe) > messageDisplayBytes, UnsafeLinks: safe != text})
	}
	switch d := item.Data.(type) {
	case sessionstore.HostRecord:
		if a := d.Activity; a != nil && a.Kind == llm.ActivityModelFailure {
			add("error", a.Reason, llm.ActivityModelFailure)
			result[len(result)-1].TurnID = session.TurnID(a.ID)
		} else if a != nil && a.Kind == llm.ActivityFastUnsupported {
			add("host", a.Reason, "")
		} else if a != nil && (a.Kind == llm.ActivityModelVersionRewrite || a.Kind == llm.ActivityModelVersionOld || a.Kind == llm.ActivityChildModelUnavailable) && a.Reason != "" {
			// Job 4, sections 4-a/5: the one-line notice in the conversation,
			// built from the canonical record the resolver wrote.
			add("host", a.Reason, "")
		}
		if d.Kind == sessionstore.HostReply && d.Reply != nil && d.Reply.Text != "" {
			add("agent", d.Reply.Text, "reply")
			result[len(result)-1].InputID = string(d.Reply.InputID)
		}
		if d.Kind == sessionstore.HostContext && d.Context != nil && d.Context.Conversation != nil {
			r := d.Context.Conversation
			if r.Compacted {
				after := "不明"
				if r.AfterTokens > 0 {
					after = fmt.Sprint(r.AfterTokens)
				} else if r.InputKnown {
					after = fmt.Sprint(r.InputTokens)
				}
				add("host", fmt.Sprintf("会話を圧縮しました: %d → %s トークン", r.BeforeTokens, after), "")
			} else if r.Interrupted {
				add("host", "会話の圧縮を中断しました", "")
			} else if r.Error != "" {
				add("host", "会話の圧縮に失敗しました: "+r.Error, "")
			}
		}
	case inbox.Input:
		switch d.Kind {
		case inbox.InputExternal:
			var value string
			if json.Unmarshal(d.Payload, &value) == nil {
				add("you", value, "")
				result[len(result)-1].InputID = string(d.ID)
			}
		case inbox.InputPeer:
			if peer, err := d.DecodePeerMessage(); err == nil {
				add("peer", peer.Text, "")
				result[0].PeerID, result[0].PeerKind = SafeText(peer.Sender), SafeText(peer.Kind)
				result[0].PeerQuiet = peer.Kind == "ended" && peer.AutoAccepted
			}
		case inbox.InputControl:
			if control, err := d.DecodeControlMessage(); err == nil {
				switch control.Mode {
				case inbox.DispatchOperation:
					intent := control.Parameters.(inbox.OperationIntent)
					add("agent", "", "")
					result[0].Calls = []Receipt{{Source: item.Sequence, Name: clipBytes(intent.ToolName, 128), Operations: []operation.ID{operation.ID(intent.OperationID)}, Status: operation.StatusAwaiting, StartedAt: item.RecordedAt}}
				case inbox.Heartbeat:
				case inbox.StopHard, inbox.StopWhenIdle:
					add("host", "停止要求", "")
				case inbox.InterruptAgent:
					add("host", "中断要求", "")
				case inbox.CancelChildren:
					add("host", "子をすべて取消", "")
				case inbox.CancelOperation:
					add("host", "操作の取消", "")
				case inbox.UpdateSettings:
					settings := control.Parameters.(inbox.Settings)
					if settings.ReasoningEffort != "" {
						add("host", "推論の深さを変更: "+string(settings.ReasoningEffort), "")
					}
				}
			}
		case inbox.InputCrash:
			add("host", "crash recorded", "")
		}
	case sessionstore.ModelResponse:
		var calls []Receipt
		scopes.Observe(d.Response.Output)
		for _, output := range d.Response.Output {
			if scopes.Nested(output) {
				continue
			}
			if msg, ok := output.Data.(llm.Message); ok {
				if output.Type != llm.ItemMessage || msg.Role != "" && msg.Role != llm.RoleAssistant || msg.Phase != "" && msg.Phase != "commentary" && msg.Phase != "final" && msg.Phase != "final_answer" {
					continue
				}
				add("agent", msg.Text, "")
				result[len(result)-1].TurnID = d.TurnID
			}
			if call, ok := output.Data.(llm.ToolCall); ok {
				r := newReceipt(call)
				r.Source = item.Sequence
				r.NestedTools = scopes.Count(call.CallID)
				calls = append(calls, r)
			}
		}
		if len(calls) > 0 {
			if len(result) == 0 {
				add("agent", "", "")
				result[0].TurnID = d.TurnID
			}
			result[len(result)-1].Calls = calls
		}
		if f := d.Response.Failure; f != nil {
			add("error", f.Message, f.Code)
			result[len(result)-1].TurnID = d.TurnID
		}
	}
	return result
}

// Older pages may supply the nested IDs and counts for receipts already shown.
func updateToolScopes(entries []Entry, scopes *llm.ToolScopes) []Entry {
	kept := entries[:0]
	for _, entry := range entries {
		if len(entry.Calls) != 0 {
			calls := entry.Calls[:0]
			for _, call := range entry.Calls {
				if scopes.Parent(call.CallID) == "" {
					call.NestedTools = scopes.Count(call.CallID)
					calls = append(calls, call)
				}
			}
			clear(entry.Calls[len(calls):])
			entry.Calls = calls
			if len(calls) == 0 && entry.Text == "" {
				continue
			}
		}
		kept = append(kept, entry)
	}
	clear(entries[len(kept):])
	return kept
}

// appendEntries appends incoming entries to a projection list. A call-only
// agent entry joins the previous call-bearing agent entry when both belong to
// the same non-empty turn, keeping the call order.
func appendEntries(entries []Entry, incoming ...Entry) []Entry {
	for _, e := range incoming {
		if n := len(entries); n > 0 && e.Role == "agent" && e.Text == "" && len(e.Calls) > 0 && e.TurnID != "" &&
			entries[n-1].Role == "agent" && len(entries[n-1].Calls) > 0 && entries[n-1].TurnID == e.TurnID {
			merged := entries[n-1]
			merged.Calls = append(append([]Receipt(nil), merged.Calls...), e.Calls...)
			if e.Sequence > merged.Sequence {
				merged.Sequence = e.Sequence
			}
			entries[n-1] = merged
			continue
		}
		entries = append(entries, e)
	}
	return entries
}

// The terminal retains a bounded page; older canonical data is loaded through
// Reader, independently of Context Engine selection or the live model cursor.
func boundEntries(entries []Entry, limit int) ([]Entry, bool) {
	bytes, start := 0, len(entries)
	for start > 0 && len(entries)-start < limit {
		n := len(entries[start-1].Text) + len(entries[start-1].Calls)*512 + 128
		if bytes+n > transcriptDisplayBytes {
			break
		}
		bytes += n
		start--
	}
	if start == 0 {
		return entries, false
	}
	return append([]Entry(nil), entries[start:]...), true
}
