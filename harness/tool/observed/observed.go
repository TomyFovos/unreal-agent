// Package observed records tool calls that a CLI ran itself: Claude Code (U21),
// the Copilot CLI, or the Antigravity CLI. Unreal never executes them. The result
// the CLI reported becomes a value Operation, so the call has a canonical receipt
// like every other tool call.
package observed

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"sync"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// Arguments is the canonical tool call: which of the CLI's tools ran, with
// what.
type Arguments struct {
	Tool  string         `json:"tool"`
	Input jsontext.Value `json:"input,omitzero"`
}

// Result is what the CLI reported to the model for the call.
type Result struct {
	Tool    string `json:"tool"`
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitzero"`
	// Complete marks canonical values persisted before model-display bounding.
	Complete     bool     `json:"complete,omitzero"`
	WrittenPaths []string `json:"-"`
}

// Results hands reported results from a CLI adapter to the Translator. The
// adapter puts a result before submitting the call; Translate takes it.
type Results struct {
	mu      sync.Mutex
	pending map[string]Result
}

func NewResults() *Results { return &Results{pending: map[string]Result{}} }

func (r *Results) Put(callID string, result Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending[callID] = result
}

// Drop discards results whose calls were never submitted, such as when the
// rendezvous failed.
func (r *Results) Drop(callIDs ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range callIDs {
		delete(r.pending, id)
	}
}

func (r *Results) take(callID string) (Result, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	result, ok := r.pending[callID]
	delete(r.pending, callID)
	return result, ok
}

// Translator turns one CLI's record tool calls into value Operations. cli
// names the CLI in messages and name is its record tool.
type Translator struct {
	results   *Results
	cli, name string
}

// New records Claude Code's calls as claude_code.
func New(results *Results) *Translator { return NewFor(results, "Claude Code", tool.ClaudeCodeName) }

// NewFor records the calls of the CLI named cli as the record tool name, such
// as "Copilot CLI" and tool.CopilotCLIName or "Antigravity CLI" and tool.AntigravityCLIName.
func NewFor(results *Results, cli, name string) *Translator {
	return &Translator{results: results, cli: cli, name: name}
}

func (t Translator) Translate(ctx tool.Context, call llm.ToolCall) tool.CallStatus {
	var arguments Arguments
	if err := json.Unmarshal([]byte(call.Arguments), &arguments); err != nil || arguments.Tool == "" {
		return tool.CallStatus{Error: t.name + " call has no tool name"}
	}
	if t.results == nil {
		return tool.CallStatus{Error: t.cli + " results are not recorded in this session"}
	}
	result, ok := t.results.take(call.CallID)
	if !ok {
		return tool.CallStatus{Error: t.cli + " reported no result for this call"}
	}
	result.Tool = arguments.Tool
	content := strings.ToValidUTF8(result.Content, "�")
	if result.IsError {
		// A denied or failed call is a failed receipt carrying the reason the
		// model read, so the TUI shows it as failed rather than as a completed
		// record.
		if strings.TrimSpace(content) == "" {
			content = t.cli + " reported that the call failed"
		}
		return tool.ErrorStatus(content, operation.DefaultMaxOutputLength)
	}
	result.Content, result.Complete = content, true
	value, err := json.Marshal(result)
	if err != nil {
		return tool.CallStatus{Error: fmt.Sprintf("encode %s result: %v", t.cli, err)}
	}
	spec, err := operation.NewRecordedValueSpec(value, result.WrittenPaths)
	if err != nil {
		return tool.CallStatus{Error: err.Error()}
	}
	return tool.CallStatus{WaitingFor: []operation.ID{ctx.Submit(spec)}}
}

func (t Translator) TranslateResult(callID string, status tool.CallStatus, operations []operation.Operation) (llm.ToolResult, error) {
	text := func(value string) llm.ToolResult {
		return llm.ToolResult{CallID: callID, Output: []llm.ToolResultOutput{{Kind: llm.ToolResultText, Value: value}}}
	}
	if status.Error != "" {
		return text(status.Error), nil
	}
	if len(operations) != 1 {
		return llm.ToolResult{}, fmt.Errorf("%s call %q has %d operations, want 1", t.name, callID, len(operations))
	}
	result, err := decode(operations[0])
	if err != nil {
		return llm.ToolResult{}, fmt.Errorf("decode %s call %q result: %w", t.name, callID, err)
	}
	content := result.Content
	if result.Complete {
		content, _ = operation.BoundOutput(content, operation.DefaultMaxOutputLength)
	}
	return text(content), nil
}

func (t Translator) ResultFailed(status tool.CallStatus, operations []operation.Operation) bool {
	if status.Error != "" || len(operations) != 1 {
		return true
	}
	result, err := decode(operations[0])
	return err != nil || result.IsError
}

func decode(current operation.Operation) (Result, error) {
	value, err := operation.DecodeValue(current)
	if err != nil {
		return Result{}, err
	}
	var result Result
	if err = json.Unmarshal(value, &result); err != nil {
		return Result{}, err
	}
	return result, nil
}
