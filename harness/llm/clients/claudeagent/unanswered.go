package claudeagent

import (
	"crypto/sha256"
	"slices"
	"sync"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// Claude Code saves a message before it asks the API. A turn that then meets a
// usage limit or an API error leaves its input in the conversation, while the
// Session has no response that acknowledges it. Sending that input again on
// every retry stored one more copy each time: up to 53 in one conversation, and
// the first request after the limit carried all of them.
//
// unanswered holds what such a conversation already has until one of its turns
// succeeds. It is process wide because a Client can be recreated for each
// request. After a Host restart the input goes out once more.
var unanswered = unansweredInput{held: map[string]heldInput{}}

type unansweredInput struct {
	mu   sync.Mutex
	held map[string]heldInput // by Claude conversation ID
}

type heldInput struct {
	items   int               // the window's first items are in the conversation
	text    [sha256.Size]byte // what they read, to notice a changed projection
	results []string          // calls Claude Code ran itself after them, results included
}

func (u *unansweredInput) keep(conversation string, input []llm.Item, results []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.held[conversation] = heldInput{items: len(input), text: promptText(input), results: results}
}

func (u *unansweredInput) forget(conversation string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.held, conversation)
}

// missing returns the items of the window the conversation lacks. A response
// acknowledged the first delivered ones. It reports false when nothing is held.
func (u *unansweredInput) missing(conversation string, input []llm.Item, delivered int) ([]llm.Item, bool) {
	u.mu.Lock()
	held, ok := u.held[conversation]
	u.mu.Unlock()
	if !ok || held.items > len(input) || promptText(input[:held.items]) != held.text {
		return input[delivered:], false
	}
	rest := slices.Clone(input[max(delivered, held.items):])
	return slices.DeleteFunc(rest, func(item llm.Item) bool {
		result, ok := item.Data.(llm.ToolResult)
		return ok && slices.Contains(held.results, result.CallID)
	}), true
}

func promptText(items []llm.Item) [sha256.Size]byte {
	return sha256.Sum256([]byte(WindowPrompt(items)))
}
