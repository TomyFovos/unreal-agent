package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/markdown"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
	"github.com/unreallabsai/unreal-agent/internal/usertext"
)

// Older Hosts send only first-line reminders. Recover actual questions
// from new canonical items (including the initial tail), never from streamed
// drafts, reminders or scrollback. Legacy chat clears them on user input.
func (s *Snapshot) observeLegacyQuestions(item sessionstore.Item) {
	switch v := item.Data.(type) {
	case sessionstore.Fork:
		s.Questions = nil
	case inbox.Input:
		if v.Kind == inbox.InputExternal {
			s.Questions = nil
		}
	case sessionstore.ModelResponse, sessionstore.HostRecord:
		for q, text := range item.UserQuestions(string(s.ID)) {
			if q.Marker && text != "" {
				s.Questions = append(s.Questions, host.Question{ID: q.ID, Text: strings.Clone(text)})
			}
		}
	}
}

// attentionBand is drawn across both panes, directly above the keybar. It uses
// the current conversation, independent of a scrolled transcript page.
func attentionBand(s Snapshot, u UIState, l layout) []line {
	type notice struct {
		text     string
		role     colorRole
		question bool
	}
	var notices []notice
	if s.Selection != nil && buildfeatures.Disabled(s.Selection.Provider) || s.PendingSelection != nil && buildfeatures.Disabled(s.PendingSelection.Provider) {
		notices = append(notices, notice{text: "▲ " + buildfeatures.OpenCodeGoDisabledMessage, role: bandBad})
	}
	if s.Failure != "" || strings.Contains(s.Status, "failed") {
		reason := s.Failure
		if reason == "" {
			reason = strings.TrimPrefix(s.Status, "session failed: ")
		}
		provider := ""
		if s.Selection != nil {
			provider = s.Selection.Provider
		}
		notices = append(notices, notice{text: "✗ " + usertext.Failure("", reason, provider), role: bandBad})
	}
	approvalOpen := u.Picker != nil && (u.Picker.Kind == "permissions" || u.Picker.Kind == "permission-once")
	if n := len(s.Permissions.Pending); n > 0 && !approvalOpen && u.Review == nil {
		notices = append(notices, notice{text: fmt.Sprintf("▲ 承認待ち %d件  /permissions", n), role: bandWarn})
	}
	messages := s.Attention
	if u.Review != nil && s.QuestionsSupported {
		messages = nil
	} else if !s.LazyHistory {
		messages = nil
		for _, e := range s.Entries {
			if e.Role == "you" {
				messages = nil
			}
			if e.Role == "agent" && strings.HasPrefix(strings.TrimSpace(e.Text), "【要確認】") {
				messages = append(messages, firstLine(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(e.Text), "【要確認】"))))
			}
		}
	}
	for _, message := range messages {
		// Keep unread legacy summaries outside the loaded tail, but do
		// not show a second prompt for a question already in the modal.
		if u.Review != nil && slices.ContainsFunc(s.Questions, func(q host.Question) bool {
			return firstLine(q.Text) == message
		}) {
			continue
		}
		notices = append(notices, notice{text: message, role: bandWarn, question: true})
	}
	if len(notices) == 0 {
		return nil
	}
	extra := ""
	if len(notices) > 1 {
		extra = fmt.Sprintf(" +%d", len(notices)-1)
	}
	n := notices[0]
	// Measure the actual fallback delimiters as well as the reserved count.
	width := max(0, l.width-u.Theme.roleLine(extra, n.role).width())
	if n.question {
		const prefix = "▲ 要確認  "
		if !u.Theme.Plain {
			n.text = markdown.Preview(terminaltext.Clean(n.text), max(0, width-textLine(prefix, normal).width()), false)
		}
		n.text = prefix + n.text + "  ↑ 会話で確認"
	}
	text := tail(u.Theme.chrome(n.text), width, u.Theme) + extra
	return []line{u.Theme.roleLine(text, n.role).clip(l.width)}
}

func firstLine(text string) string {
	first, _, _ := strings.Cut(text, "\n")
	return SafeText(first)
}
