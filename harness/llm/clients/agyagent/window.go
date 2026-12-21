package agyagent

import (
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// windowNote tells the model what a window's first prompt is.
// Copied from copilotagent/window.go.
const windowNote = "Use recorded tool calls and results as conversation history. Continue the user's work from the next unfinished step."

// windowRenderer and WindowPromptLine are copied from claudeagent/window.go:
// a window's prompt is the L2 copy and the public L1 items as text.
func windowRenderer(items []llm.Item) llm.WindowPrompt {
	var scopes llm.ToolScopes
	scopes.Observe(items)
	return func(item llm.Item) (string, bool) {
		if scopes.Nested(item) {
			return "", false
		}
		return WindowPromptLine(item)
	}
}

// WindowPromptLine renders one history item for a window's prompt.
func WindowPromptLine(item llm.Item) (string, bool) {
	switch v := item.Data.(type) {
	case llm.Message:
		switch v.Role {
		case llm.RoleUser:
			return v.Text, true
		case llm.RoleAssistant:
			return "[assistant] " + v.Text, true
		}
	case llm.ToolCall:
		return "[recorded tool call] " + v.Name + " " + v.Arguments, true
	case llm.ToolResult:
		var parts []string
		for _, output := range v.Output {
			if output.Kind == llm.ToolResultText {
				parts = append(parts, output.Value)
			}
		}
		return "[recorded tool result] " + strings.Join(parts, "\n"), true
	}
	return "", false
}

// newWindowPrompt renders the first prompt of a new agy session in a window.
// The prompt is capped like planPrompt's full prompt.
func newWindowPrompt(input []llm.Item, mode string) string {
	render := windowRenderer(input)
	parts := make([]promptPart, 0, len(input))
	for _, item := range input {
		line, ok := render(item)
		if !ok {
			continue
		}
		message, isMessage := item.Data.(llm.Message)
		parts = append(parts, promptPart{line: line, user: isMessage && message.Role == llm.RoleUser})
	}
	head := unrealBlock(mode) + "\n\n" + windowNote
	if len(parts) == 0 {
		return head + "\n\n" + llm.EmptyWindowPrompt
	}
	return capPrompt(head, parts, "", llm.WindowPromptSeparator)
}
