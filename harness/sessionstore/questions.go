package sessionstore

import (
	"iter"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/internal/displaytext"
)

// Only public assistant prose can create a question. Child tool transcripts,
// reasoning blocks, quoted user messages and peer inputs are not questions.
func questionText(item llm.Item) string {
	m, ok := item.Data.(llm.Message)
	if !ok || item.Type != llm.ItemMessage || item.ParentCallID != "" ||
		(m.Role != llm.RoleAssistant && m.Role != "") || !strings.Contains(m.Text, contextstate.QuestionMarker) {
		return ""
	}
	switch m.Phase {
	case "", "commentary", "final", "final_answer":
		if !llm.LegacyAgentMessage(item) {
			return displaytext.Clean(m.Text)
		}
	}
	return ""
}

// UserQuestions feeds the same item/part/line identity to the Host and L2.
// L2 keeps the first line and evidence only. The Host retains the body through
// the next marker so numbered choices stay with the question they belong to.
func (item Item) UserQuestions(session string) iter.Seq2[contextstate.Question, string] {
	return func(yield func(contextstate.Question, string) bool) {
		const marker = contextstate.QuestionMarker
		emit := func(loc record.Locator, text string, visible bool) bool {
			first, _, _ := strings.Cut(text, "\n")
			return yield(contextstate.Question{
				ID: string(loc), TS: item.RecordedAt, FirstLine: strings.TrimSpace(first),
				Status: contextstate.QuestionOpen, Locator: loc, Marker: visible,
			}, strings.TrimSpace(strings.TrimPrefix(text, marker)))
		}
		switch r := item.Data.(type) {
		case HostRecord:
			if r.Kind != HostReply || r.Reply == nil || !strings.Contains(r.Reply.Text, marker) {
				return
			}
			text := strings.TrimSpace(displaytext.Clean(r.Reply.Text))
			if strings.HasPrefix(text, marker) {
				emit(record.Item(session, uint64(item.Sequence)), text, true)
			}
		case ModelResponse:
			for part, output := range r.Response.Output {
				text := questionText(output)
				if text == "" {
					continue
				}
				visible := strings.HasPrefix(strings.TrimSpace(text), marker)
				var start, offset int
				addr := record.Address{Session: session, Sequence: uint64(item.Sequence), Kind: record.AssistantMessage, Part: part}
				var line int64
				for row := range strings.SplitAfterSeq(text, "\n") {
					line++
					if strings.HasPrefix(strings.TrimSpace(row), marker) {
						if addr.Line != 0 && !emit(addr.Locator(), strings.TrimSpace(text[start:offset]), visible) {
							return
						}
						start, addr.Line = offset, line
					}
					offset += len(row)
				}
				if addr.Line != 0 && !emit(addr.Locator(), strings.TrimSpace(text[start:]), visible) {
					return
				}
			}
		}
	}
}
