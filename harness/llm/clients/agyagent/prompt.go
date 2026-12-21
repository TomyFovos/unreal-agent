package agyagent

import (
	"fmt"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

// itemPrefix marks history items this adapter produced. agy's own session
// already holds them, so a later turn sends only what came after.
const itemPrefix = ProviderID + "/"

// receiptPrefix starts a history message that records an Unreal tool receipt.
// It is context for agy, not a new message from the user.
const receiptPrefix = "Prior Unreal tool receipt"

// planPrompt splits the projected history into what the resumed agy session has
// already seen and what it has not: turns another provider
// answered after agy's last turn, and the new user input at the end.
func planPrompt(input []llm.Item, mode string) promptPlan {
	last, session := -1, ""
	ownCalls := map[string]bool{}
	for i, item := range input {
		if strings.HasPrefix(item.ProviderID, itemPrefix) {
			last = i
			session, _, _ = strings.Cut(strings.TrimPrefix(item.ProviderID, itemPrefix), "/")
			if call, ok := item.Data.(llm.ToolCall); ok {
				ownCalls[call.CallID] = true
			}
		}
	}
	start := len(input)
	for start > last+1 {
		m, ok := input[start-1].Data.(llm.Message)
		if !ok || m.Role != llm.RoleUser || strings.HasPrefix(m.Text, receiptPrefix) {
			break
		}
		start--
	}
	var request []string
	for _, item := range input[start:] {
		if text := strings.TrimSpace(item.Data.(llm.Message).Text); text != "" {
			request = append(request, text)
		}
	}
	ask := strings.Join(request, "\n\n")
	if ask == "" {
		ask = "Unreal Agent resumed this turn after an interruption. Continue the task."
	}
	render := func(items []llm.Item) string {
		var lines []string
		for _, item := range items {
			if line := transcriptLine(item, ownCalls); line != "" {
				lines = append(lines, line)
			}
		}
		if len(lines) == 0 {
			return ask
		}
		return "Conversation in Unreal Agent that you have not seen yet (it already happened; use it as context):\n\n" + strings.Join(lines, "\n\n") + "\n\nNew message:\n" + ask
	}
	full := fullPrompt(input[:start], ownCalls, ask, mode)
	plan := promptPlan{full: full}
	if session != "" {
		plan.session = session
		plan.prompt = render(input[last+1 : start])
	} else {
		plan.prompt = full
	}
	return plan
}

// agyFirstPromptLimit is the byte limit for the first prompt of a new agy
// session: the Antigravity CLI truncates each input beyond 150,000 bytes.
const agyFirstPromptLimit = 150_000

type promptPart struct {
	line string
	user bool
}

// capPrompt joins head, parts and tail with sep. A prompt over the limit keeps
// the head, the first part and the trailing run of user messages (or the last
// part when none is a user message), and drops the earlier parts right after
// the first kept part oldest first until it fits, leaving one marker line
// where they were dropped. When those kept parts alone exceed the limit it is
// sent as is.
func capPrompt(head string, parts []promptPart, tail, sep string) string {
	compose := func(parts []promptPart) string {
		lines := make([]string, len(parts))
		for i, part := range parts {
			lines[i] = part.line
		}
		return head + sep + strings.Join(lines, sep) + tail
	}
	fullSize := len(head) + len(sep) + len(tail)
	for i, part := range parts {
		if i > 0 {
			fullSize += len(sep)
		}
		fullSize += len(part.line)
	}
	if fullSize <= agyFirstPromptLimit {
		return compose(parts)
	}
	tailStart := len(parts)
	for tailStart > 0 && parts[tailStart-1].user {
		tailStart--
	}
	if tailStart == len(parts) {
		tailStart = len(parts) - 1
	}
	if tailStart <= 1 {
		return compose(parts)
	}
	marker := func(dropped int) promptPart {
		return promptPart{line: fmt.Sprintf("[Unreal Agent left out %d earlier items here to fit the Antigravity CLI's input limit.]", dropped)}
	}
	kept := func(dropEnd int) []promptPart {
		out := make([]promptPart, 0, len(parts)-dropEnd+1)
		out = append(out, parts[0], marker(dropEnd))
		out = append(out, parts[dropEnd+1:]...)
		return out
	}
	size := fullSize
	for dropEnd := 1; dropEnd < tailStart; dropEnd++ {
		size -= len(parts[dropEnd].line) + len(sep)
		if size+len(marker(dropEnd).line)+len(sep) <= agyFirstPromptLimit {
			return compose(kept(dropEnd))
		}
	}
	return compose(kept(tailStart - 1))
}

// fullPrompt is planPrompt's full transcript prompt, capped for a new agy
// session while keeping the Unreal block, the introduction and the new
// message whole.
func fullPrompt(input []llm.Item, ownCalls map[string]bool, ask, mode string) string {
	var parts []promptPart
	for _, item := range input {
		line := transcriptLine(item, ownCalls)
		if line == "" {
			continue
		}
		message, isMessage := item.Data.(llm.Message)
		parts = append(parts, promptPart{line: line, user: isMessage && message.Role == llm.RoleUser})
	}
	if len(parts) == 0 {
		return unrealBlock(mode) + "\n\n" + ask
	}
	head := unrealBlock(mode) + "\n\n" + "Conversation in Unreal Agent that you have not seen yet (it already happened; use it as context):"
	return capPrompt(head, parts, "\n\nNew message:\n"+ask, llm.WindowPromptSeparator)
}

func transcriptLine(item llm.Item, ownCalls map[string]bool) string {
	switch v := item.Data.(type) {
	case llm.Message:
		if v.Role == llm.RoleSystem || strings.TrimSpace(v.Text) == "" {
			return ""
		}
		return "[" + string(v.Role) + "] " + v.Text
	case llm.ToolCall:
		return "[tool call] " + v.Name + " " + v.Arguments
	case llm.ToolResult:
		if ownCalls[v.CallID] {
			return ""
		}
		var parts []string
		for _, output := range v.Output {
			if output.Kind == llm.ToolResultText {
				parts = append(parts, output.Value)
			}
		}
		return "[tool result] " + strings.Join(parts, "\n")
	}
	return ""
}

// unrealBlock tells agy how Unreal Agent treats its turns (design 7). It adds
// no rule of its own about denials and no subagent guidance: agy's own
// guidance applies. It is sent only when a new agy session starts, never on a
// resumed turn. agy has no AskUserQuestion tool, so that sentence is
// left out.
func unrealBlock(mode string) string {
	if mode == "" {
		mode = "set by the operator"
	}
	return fmt.Sprintf("You are running inside Unreal Agent. Unreal Agent records this conversation and decides tool approvals with its permission mode (now: %s).\n"+
		"When you ask the user something, start that message with 【要確認】, including in ordinary foreground turns, and write choices as numbered prose. Ask once: Unreal Agent keeps an unanswered 【要確認】 on screen until the user replies, so do not repeat the question in later turns; a background turn that only notes progress ends with one short line and no 【要確認】.", mode)
}

func modeLabel(controller *permission.Controller) string {
	if controller == nil {
		return ""
	}
	return controller.Snapshot().Mode.Label()
}
