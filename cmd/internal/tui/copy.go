package tui

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// MessageChoice retains only a canonical reference and a safe first line.
// Part distinguishes separate public statements in one model response.
type MessageChoice struct {
	Sequence      sessionstore.Sequence
	Part          int
	Role, Preview string
}

func walkCopyMessages(ctx context.Context, r Reader, id session.ID, through sessionstore.Sequence, visit func(MessageChoice, string)) error {
	walker := copyMessageWalker{internal: map[session.TurnID]bool{}}
	return readHistory(ctx, r, id, 0, through, func(item host.HistoryItem) bool {
		walker.apply(item, visit)
		return true
	})
}

// The walker copies the conversation: the user's input and the main agent's
// public text, including turns that a child's message started. Compaction
// turns are not part of the conversation.
type copyMessageWalker struct {
	internal map[session.TurnID]bool
}

func copyPageWalker(page host.HistoryPage) copyMessageWalker {
	w := copyMessageWalker{internal: map[session.TurnID]bool{}}
	if c := page.CopyContext; c != nil {
		for _, turn := range c.InternalTurns {
			w.internal[turn] = true
		}
	}
	return w
}

func (w *copyMessageWalker) apply(item host.HistoryItem, visit func(MessageChoice, string)) {
	emit := func(part int, role, text string) {
		if text == "" {
			return
		}
		visit(MessageChoice{Sequence: item.Sequence, Part: part, Role: role}, text)
	}
	switch data := item.Data.(type) {
	case session.Turn:
		w.internal[data.ID] = data.Type == session.TurnCompaction
	case inbox.Input:
		if data.Kind == inbox.InputExternal {
			emit(0, "You", publicUserText(data))
		}
	case sessionstore.HostRecord:
		if isPublicReply(data) {
			emit(0, "Agent", exportText(data.Reply.Text))
		}
	case sessionstore.ModelResponse:
		if w.internal[data.TurnID] || publicAgentText(data) == "" {
			break
		}
		for part, output := range data.Response.Output {
			if message, ok := publicAgentPart(output); ok {
				emit(part, "Agent", exportText(message.Text))
			}
		}
	}
}

// publicPage reads from a fixed, exclusive boundary. A nil page asks the
// caller to use a forward scan. Older Hosts can lack the context needed to
// distinguish a response from a compaction whose turn is outside this page.
func publicPage(ctx context.Context, r Reader, id session.ID, before sessionstore.Sequence, limit int) (*host.HistoryPage, error) {
	backward, ok := r.(BackwardReader)
	if !ok || before <= 1 {
		return nil, nil
	}
	if ctx.Err() != nil {
		return nil, &ExportError{Code: "canceled"}
	}
	v, err := backward.InspectBefore(ctx, id, before, limit)
	if err != nil || ctx.Err() != nil {
		return nil, exportFailure(ctx, err, "history_unavailable")
	}
	page := &v.History
	n := len(page.Items)
	if n == 0 || n > limit || sessionstore.Sequence(n) >= before {
		return nil, &ExportError{Code: "history_unavailable"}
	}
	first := before - sessionstore.Sequence(n)
	for i, item := range page.Items {
		if item.Sequence != first+sessionstore.Sequence(i) {
			return nil, &ExportError{Code: "history_unavailable"}
		}
		if page.CopyContext == nil && first > 1 {
			if response, ok := item.Data.(sessionstore.ModelResponse); ok && response.TurnID != "" {
				return nil, nil
			}
		}
	}
	page.Older = first > 1
	return page, nil
}

type copyPage struct {
	messages []MessageChoice
	before   sessionstore.Sequence
	older    bool
}

// Read from the fixed, exclusive boundary. Only scroll requests move it toward
// the beginning; live appends cannot change an already opened copy picker.
func loadCopyPage(ctx context.Context, r Reader, id session.ID, before sessionstore.Sequence) (copyPage, error) {
	var page copyPage
	collect := func(choice MessageChoice, text string) {
		first, _, _ := strings.Cut(text, "\n")
		choice.Preview = strings.Clone(clipBytes(first, 240))
		page.messages = append(page.messages, choice)
	}
	for {
		history, err := publicPage(ctx, r, id, before, historyPageItems)
		if err != nil {
			return copyPage{}, err
		}
		if history == nil {
			if err := walkCopyMessages(ctx, r, id, before-1, collect); err != nil {
				return copyPage{}, exportFailure(ctx, err, "history_unavailable")
			}
			page.older = false
			break
		}
		w := copyPageWalker(*history)
		for _, item := range history.Items {
			w.apply(item, collect)
		}
		page.before, page.older = history.Items[0].Sequence, history.Older
		if len(page.messages) > 0 || !page.older {
			break
		}
		before = page.before
	}
	slices.Reverse(page.messages)
	return page, nil
}

// CopyChoices returns the recent page. The picker loads older choices on scroll.
func CopyChoices(ctx context.Context, r Reader, id session.ID, through sessionstore.Sequence) ([]MessageChoice, error) {
	page, err := loadCopyPage(ctx, r, id, through+1)
	return page.messages, err
}

func CopyMessagesText(ctx context.Context, r Reader, id session.ID, choices []MessageChoice) (string, error) {
	if len(choices) == 0 {
		return "", &ExportError{Code: "no_conversation"}
	}
	type reference struct {
		sequence sessionstore.Sequence
		part     int
	}
	selected := map[reference]bool{}
	var through sessionstore.Sequence
	var sequences []sessionstore.Sequence
	seen := map[sessionstore.Sequence]bool{}
	for _, choice := range choices {
		selected[reference{choice.Sequence, choice.Part}] = true
		through = max(through, choice.Sequence)
		if !seen[choice.Sequence] {
			seen[choice.Sequence] = true
			sequences = append(sequences, choice.Sequence)
		}
	}
	var bodies []string
	collect := func(choice MessageChoice, text string) {
		key := reference{choice.Sequence, choice.Part}
		if !selected[key] {
			return
		}
		delete(selected, key)
		if len(choices) > 1 {
			text = "## " + choice.Role + "\n\n" + text
		}
		bodies = append(bodies, text)
	}
	// Batch only adjacent selections. A large gap must not pull in unrelated history.
	slices.Sort(sequences)
	for i := 0; i < len(sequences); {
		j := i + 1
		for j < len(sequences) && j-i < historyPageItems && sequences[j] == sequences[j-1]+1 {
			j++
		}
		page, err := publicPage(ctx, r, id, sequences[j-1]+1, j-i)
		if err != nil {
			return "", err
		}
		if page == nil || len(page.Items) != j-i {
			// A reader can return fewer records than requested. Rescan the
			// remaining selection in order without duplicating completed runs.
			if err := walkCopyMessages(ctx, r, id, through, collect); err != nil {
				return "", exportFailure(ctx, err, "history_unavailable")
			}
			break
		}
		w := copyPageWalker(*page)
		for _, item := range page.Items {
			w.apply(item, collect)
		}
		i = j
	}
	if len(selected) > 0 {
		return "", &ExportError{Code: "response_unavailable"}
	}
	return strings.Join(bodies, "\n\n"), nil
}

func copyPicker(choices []MessageChoice) *Picker {
	p := &Picker{Kind: "copy", Title: "クリップボードにコピー", Hint: "Space 選択・解除　L 最新の応答をコピー", Messages: choices, Checked: map[int]bool{}, Options: []string{"会話の発言すべて"}}
	for _, choice := range choices {
		p.Options = append(p.Options, fmt.Sprintf("%s  %s", choice.Role, choice.Preview))
	}
	return p
}

func loadCopyPicker(ctx context.Context, r Reader, id session.ID, through sessionstore.Sequence) (*Picker, error) {
	page, err := loadCopyPage(ctx, r, id, through+1)
	p := copyPicker(page.messages)
	p.CopyBefore, p.CopyThrough, p.CopyOlder = page.before, through, page.older
	return p, err
}

func copyPickerText(ctx context.Context, r Reader, id session.ID, p *Picker) (string, error) {
	if !p.copyAll() {
		return CopyMessagesText(ctx, r, id, p.copySelection())
	}
	var text strings.Builder
	start, err := writePickerConversation(ctx, r, id, p.CopyThrough, &text)
	if err != nil {
		return "", err
	}
	return text.String()[start:], nil
}

// Stage the first heading with the body without buffering the first message or
// making a second pass. A one-message result starts just after that heading.
func writePickerConversation(ctx context.Context, r Reader, id session.ID, through sessionstore.Sequence, w io.Writer) (start int, err error) {
	var messages, firstBody int
	var writeErr error
	walker := copyMessageWalker{internal: map[session.TurnID]bool{}}
	write := func(choice MessageChoice, text string) {
		if writeErr != nil {
			return
		}
		heading := "## " + choice.Role + "\n\n"
		if messages == 0 {
			firstBody = len(heading)
		} else {
			heading = "\n\n" + heading
		}
		messages++
		if _, writeErr = io.WriteString(w, heading); writeErr == nil {
			_, writeErr = io.WriteString(w, text)
		}
	}
	if err := readHistory(ctx, r, id, 0, through, func(item host.HistoryItem) bool {
		walker.apply(item, write)
		return writeErr == nil
	}); err != nil {
		return 0, exportFailure(ctx, err, "history_unavailable")
	}
	if writeErr != nil {
		return 0, writeErr
	}
	switch messages {
	case 0:
		return 0, &ExportError{Code: "no_conversation"}
	case 1:
		return firstBody, nil
	default:
		return 0, nil
	}
}

func loadOlderCopyPicker(ctx context.Context, r Reader, id session.ID, p *Picker, delta int) (*Picker, error) {
	page, err := loadCopyPage(ctx, r, id, p.CopyBefore)
	if err != nil {
		return nil, err
	}
	n := *p
	n.Messages = append(slices.Clone(p.Messages), page.messages...)
	n.Options = slices.Clone(p.Options)
	for _, choice := range page.messages {
		n.Options = append(n.Options, fmt.Sprintf("%s  %s", choice.Role, choice.Preview))
	}
	n.CopyBefore, n.CopyOlder = page.before, page.older
	n.move(delta)
	return &n, nil
}

func (p *Picker) copyAll() bool {
	return p.Checked[0] || len(p.Checked) == 0 && p.Selection == 0
}

func (p *Picker) toggleCopy() {
	if p.Checked[p.Selection] {
		delete(p.Checked, p.Selection)
		return
	}
	if p.Selection == 0 {
		clear(p.Checked)
	} else {
		delete(p.Checked, 0)
	}
	p.Checked[p.Selection] = true
}

func (p *Picker) copySelection() []MessageChoice {
	if p.copyAll() {
		return p.Messages
	}
	var selected []MessageChoice
	for i, choice := range p.Messages {
		if p.Checked[i+1] || len(p.Checked) == 0 && p.Selection == i+1 {
			selected = append(selected, choice)
		}
	}
	return selected
}
