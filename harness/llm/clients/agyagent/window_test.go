package agyagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

func TestRespondStartsANewConversationAtAWindowBoundary(t *testing.T) {
	h := newHarness(t, "basic", "AGYAGENT_SESSION=agy-session-7")
	boundary := "b1"
	input := []llm.Item{agyTestUser("first")}
	var mu sync.Mutex
	var bindings []llm.ConversationBinding
	promptBeforeBinding := false
	opt := h.progressOption()
	opt.RecordConversationBinding = func(_ context.Context, binding llm.ConversationBinding) error {
		mu.Lock()
		bindings = append(bindings, binding)
		mu.Unlock()
		data, err := os.ReadFile(h.journalBase + ".1")
		if err != nil {
			t.Errorf("read journal at binding: %v", err)
			return nil
		}
		if strings.Contains(string(data), `"session/prompt"`) {
			promptBeforeBinding = true
		}
		return nil
	}
	response, err := h.client.Respond(context.Background(), llm.Request{
		Model:  llm.Model{ID: "gemini-current"},
		Input:  input,
		Window: &llm.ConversationWindow{Boundary: boundary},
	}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if response.Stop != llm.StopComplete {
		t.Fatalf("Stop = %q, want complete", response.Stop)
	}
	if !h.hasRequest(1, methodSessionNew) || h.hasRequest(1, methodSessionResume) {
		t.Fatalf("methods = %v, want session/new without session/resume", h.requestMethods(1))
	}
	mu.Lock()
	got := append([]llm.ConversationBinding(nil), bindings...)
	mu.Unlock()
	want := llm.ConversationBinding{Provider: ProviderID, Boundary: boundary, ID: "agy-session-7"}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("recorded bindings = %+v, want [%+v]", got, want)
	}
	if promptBeforeBinding {
		t.Fatal("conversation binding was recorded after session/prompt")
	}
	if prompt := promptText(t, h.request(1, methodPrompt)); prompt != newWindowPrompt(input, "") {
		t.Fatalf("prompt = %q, want the new-session window prompt", prompt)
	}
}

func TestRespondRecordingBindingFailureStartsNoPrompt(t *testing.T) {
	h := newHarness(t, "basic")
	opt := h.progressOption()
	opt.RecordConversationBinding = func(context.Context, llm.ConversationBinding) error {
		return errors.New("disk full")
	}
	_, err := h.client.Respond(context.Background(), llm.Request{
		Model:  llm.Model{ID: "gemini-current"},
		Input:  []llm.Item{agyTestUser("first")},
		Window: &llm.ConversationWindow{Boundary: "b1"},
	}, opt)
	var agyErr *Error
	if !errors.As(err, &agyErr) || agyErr.Code != "record_conversation_binding" || agyErr.Message != "disk full" {
		t.Fatalf("err = %v, want record_conversation_binding with disk full", err)
	}
	if h.hasRequest(1, methodPrompt) {
		t.Fatal("session/prompt was sent after the binding failure")
	}
}

func TestRespondSameWindowResumesBoundConversation(t *testing.T) {
	h := newHarness(t, "basic", "AGYAGENT_SESSION=agy-session-7")
	boundary := "b2"
	var mu sync.Mutex
	var recorded []llm.ConversationBinding
	firstOpt := h.progressOption()
	firstOpt.RecordConversationBinding = func(_ context.Context, binding llm.ConversationBinding) error {
		mu.Lock()
		recorded = append(recorded, binding)
		mu.Unlock()
		return nil
	}
	if _, err := h.client.Respond(context.Background(), llm.Request{
		Model:  llm.Model{ID: "gemini-current"},
		Input:  []llm.Item{agyTestUser("first")},
		Window: &llm.ConversationWindow{Boundary: boundary},
	}, firstOpt); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	bindings := append([]llm.ConversationBinding(nil), recorded...)
	mu.Unlock()
	if len(bindings) != 1 {
		t.Fatalf("first turn recorded %d bindings, want 1", len(bindings))
	}
	input := []llm.Item{
		agyTestUser("first"),
		agyTestAssistant("agy answer", bindings[0].ID),
		agyTestUser("second"),
	}
	secondOpt := h.progressOption()
	secondOpt.ConversationBindings = map[string]llm.ConversationBinding{ProviderID: bindings[0]}
	secondOpt.RecordConversationBinding = func(context.Context, llm.ConversationBinding) error {
		t.Error("recorded a binding on resume")
		return nil
	}
	response, err := h.client.Respond(context.Background(), llm.Request{
		Model:  llm.Model{ID: "gemini-current"},
		Input:  input,
		Window: &llm.ConversationWindow{Boundary: boundary, DeliveredItems: 2},
	}, secondOpt)
	if err != nil {
		t.Fatal(err)
	}
	if response.Stop != llm.StopComplete {
		t.Fatalf("Stop = %q, want complete", response.Stop)
	}
	if !h.hasRequest(2, methodSessionResume) || h.hasRequest(2, methodSessionNew) {
		t.Fatalf("methods = %v, want session/resume without session/new", h.requestMethods(2))
	}
	resumed := paramsOf[resumeSessionParams](t, h.request(2, methodSessionResume))
	if resumed.SessionID != bindings[0].ID {
		t.Fatalf("resumed session = %q, want %q", resumed.SessionID, bindings[0].ID)
	}
	if prompt := promptText(t, h.request(2, methodPrompt)); prompt != "second" {
		t.Fatalf("resumed prompt = %q, want only the new user message %q", prompt, "second")
	}
}

func TestRespondRetriesRejectedWindowResumeAsNewSession(t *testing.T) {
	h := newHarness(t, "rejected")
	boundary := "b3"
	input := []llm.Item{agyTestUser("first"), agyTestUser("second")}
	var mu sync.Mutex
	var recorded []llm.ConversationBinding
	opt := h.progressOption()
	opt.ConversationBindings = map[string]llm.ConversationBinding{
		ProviderID: {Provider: ProviderID, ID: "gone-session", Boundary: boundary},
	}
	opt.RecordConversationBinding = func(_ context.Context, binding llm.ConversationBinding) error {
		mu.Lock()
		recorded = append(recorded, binding)
		mu.Unlock()
		return nil
	}
	if _, err := h.client.Respond(context.Background(), llm.Request{
		Model:  llm.Model{ID: "gemini-current"},
		Input:  input,
		Window: &llm.ConversationWindow{Boundary: boundary, DeliveredItems: 1},
	}, opt); err != nil {
		t.Fatal(err)
	}
	if !h.hasRequest(1, methodSessionResume) || h.hasRequest(1, methodSessionNew) {
		t.Fatalf("launch 1 methods = %v, want session/resume without session/new", h.requestMethods(1))
	}
	if !h.hasRequest(2, methodSessionNew) || h.hasRequest(2, methodSessionResume) {
		t.Fatalf("launch 2 methods = %v, want session/new without session/resume", h.requestMethods(2))
	}
	if prompt := promptText(t, h.request(2, methodPrompt)); prompt != newWindowPrompt(input, "") {
		t.Fatalf("retry prompt = %q, want the new-session window prompt", prompt)
	}
	mu.Lock()
	bindings := append([]llm.ConversationBinding(nil), recorded...)
	mu.Unlock()
	want := llm.ConversationBinding{Provider: ProviderID, Boundary: boundary, ID: "sess-1"}
	if len(bindings) != 1 || bindings[0] != want {
		t.Fatalf("recorded bindings = %+v, want [%+v]", bindings, want)
	}
}

func TestWithoutAWindowInputGoesThroughSteering(t *testing.T) {
	h := newHarness(t, "steering")
	h.client.config.Subagents = testAgySubagents(nil, nil)
	var mu sync.Mutex
	steeringCalls := 0
	afterCalls := 0
	opt := h.progressOption()
	opt.Steering = func(context.Context) ([]llm.BatchInput, error) {
		mu.Lock()
		steeringCalls++
		mu.Unlock()
		return nil, nil
	}
	opt.AfterToolBatch = func(context.Context, int64) (llm.ToolBatchContinuation, error) {
		mu.Lock()
		afterCalls++
		mu.Unlock()
		return llm.ToolBatchContinuation{}, nil
	}
	opt.RecordConversationBinding = func(context.Context, llm.ConversationBinding) error {
		t.Error("recorded a binding without a window")
		return nil
	}
	input := []llm.Item{agyTestUser("hello")}
	response, err := h.client.Respond(context.Background(), llm.Request{
		Model: llm.Model{ID: "gemini-current"},
		Input: input,
	}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if response.Stop != llm.StopComplete {
		t.Fatalf("Stop = %q, want complete", response.Stop)
	}
	mu.Lock()
	gotSteering, gotAfter := steeringCalls, afterCalls
	mu.Unlock()
	if gotAfter != 0 {
		t.Fatalf("AfterToolBatch calls = %d, want 0 without a window", gotAfter)
	}
	if gotSteering != 2 {
		t.Fatalf("Steering calls = %d, want 2", gotSteering)
	}
	if prompt := promptText(t, h.request(1, methodPrompt)); prompt != planPrompt(input, "").full {
		t.Fatalf("prompt = %q, want the full plan prompt", prompt)
	}
}

func TestWindowHookAfterToolBatchGetsLatestUsedAndInputs(t *testing.T) {
	base := filepath.Join(t.TempDir(), "hooks")
	h := newHarness(t, "window_steering", "AGYAGENT_HOOK_LOG="+base)
	h.client.config.Subagents = testAgySubagents(nil, nil)
	var mu sync.Mutex
	var tokens []int64
	steeringCalls := 0
	opt := h.progressOption()
	opt.Steering = func(context.Context) ([]llm.BatchInput, error) {
		mu.Lock()
		steeringCalls++
		mu.Unlock()
		return nil, nil
	}
	opt.AfterToolBatch = func(_ context.Context, used int64) (llm.ToolBatchContinuation, error) {
		mu.Lock()
		tokens = append(tokens, used)
		n := len(tokens)
		mu.Unlock()
		if n == 1 {
			return llm.ToolBatchContinuation{}, nil
		}
		return llm.ToolBatchContinuation{Inputs: []llm.BatchInput{{Text: "next step"}}}, nil
	}
	response, err := h.client.Respond(context.Background(), llm.Request{
		Model:  llm.Model{ID: "gemini-current"},
		Input:  []llm.Item{agyTestUser("hello")},
		Window: &llm.ConversationWindow{Boundary: "b"},
	}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if text := response.Output[0].Data.(llm.Message).Text; text != "after window hook" {
		t.Fatalf("response text = %q, want after window hook", text)
	}
	mu.Lock()
	gotTokens := append([]int64(nil), tokens...)
	gotSteering := steeringCalls
	mu.Unlock()
	wantTokens := []int64{0, 9975}
	if !reflect.DeepEqual(gotTokens, wantTokens) {
		t.Fatalf("AfterToolBatch input tokens = %v, want %v", gotTokens, wantTokens)
	}
	if gotSteering != 0 {
		t.Fatalf("Steering calls = %d, want 0 when AfterToolBatch is set", gotSteering)
	}
	hooks := readHookCalls(t, base+".1")
	if len(hooks) != 2 || hooks[0].Tag != "before" || hooks[1].Tag != "after" {
		t.Fatalf("hook calls = %+v, want before and after", hooks)
	}
	if len(hooks[0].Messages) != 0 {
		t.Fatalf("before hook messages = %q, want none", hooks[0].Messages)
	}
	want := fmt.Sprintf("The user wrote while you were working: %q. Answer the user first, then continue if still appropriate.", "next step")
	if len(hooks[1].Messages) != 1 || hooks[1].Messages[0] != want {
		t.Fatalf("after hook messages = %q, want [%q]", hooks[1].Messages, want)
	}
}

func notificationCount(h *harness, launch int, method string) int {
	h.t.Helper()
	count := 0
	for _, msg := range h.journal(launch) {
		if msg.Method == method && len(msg.ID) == 0 {
			count++
		}
	}
	return count
}

func TestRotateWindowStopsAfterTheWholeBatch(t *testing.T) {
	base := filepath.Join(t.TempDir(), "hooks")
	h := newHarness(t, "rotate", "AGYAGENT_HOOK_LOG="+base)
	h.client.config.Subagents = testAgySubagents(nil, nil)
	var mu sync.Mutex
	afterCalls := 0
	opt := h.progressOption()
	opt.Steering = func(context.Context) ([]llm.BatchInput, error) { return nil, nil }
	opt.AfterToolBatch = func(context.Context, int64) (llm.ToolBatchContinuation, error) {
		mu.Lock()
		afterCalls++
		mu.Unlock()
		return llm.ToolBatchContinuation{RotateWindow: true}, nil
	}
	response, err := h.client.Respond(context.Background(), llm.Request{
		Model:  llm.Model{ID: "gemini-current"},
		Input:  []llm.Item{agyTestUser("hello")},
		Window: &llm.ConversationWindow{Boundary: "b"},
	}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if response.Stop != llm.StopWindowBoundary {
		t.Fatalf("Stop = %q, want window_boundary", response.Stop)
	}
	if len(response.Output) != 0 {
		t.Fatalf("Output = %+v, want none", response.Output)
	}
	if response.Usage.InputTokens != 0 || response.Usage.OutputTokens != 0 || response.Usage.CachedInputTokens != 0 || response.Usage.ReasoningTokens != 0 || response.Generation != nil {
		t.Fatalf("response = %+v, want no usage and no generation", response)
	}
	mu.Lock()
	gotAfter := afterCalls
	mu.Unlock()
	if gotAfter != 1 {
		t.Fatalf("AfterToolBatch calls = %d, want 1 after RotateWindow", gotAfter)
	}
	hooks := readHookCalls(t, base+".1")
	if len(hooks) != 2 {
		t.Fatalf("hook calls = %+v, want two", hooks)
	}
	for _, hook := range hooks {
		if !hook.Terminate || len(hook.Messages) != 0 {
			t.Fatalf("%s hook = %+v, want terminate with no messages", hook.Tag, hook)
		}
	}
	if got := notificationCount(h, 1, methodCancel); got != 1 {
		t.Fatalf("session/cancel notifications = %d, want 1", got)
	}
}

func TestRotateWindowWaitsForRunningTool(t *testing.T) {
	base := filepath.Join(t.TempDir(), "hooks")
	h := newHarness(t, "rotate_running_tool", "AGYAGENT_HOOK_LOG="+base)
	h.client.config.Subagents = testAgySubagents(nil, nil)
	var mu sync.Mutex
	var events []string
	steeringCalls, afterCalls := 0, 0
	opt := h.progressOption()
	opt.Tools = func(ctx context.Context, response llm.Response) ([]llm.ToolOutcome, error) {
		mu.Lock()
		for _, item := range response.Output {
			if call, ok := item.Data.(llm.ToolCall); ok {
				events = append(events, "tools:"+call.CallID)
			}
		}
		mu.Unlock()
		return h.tools(ctx, response)
	}
	opt.Steering = func(context.Context) ([]llm.BatchInput, error) {
		mu.Lock()
		steeringCalls++
		n := steeringCalls
		events = append(events, fmt.Sprintf("steering:%d", n))
		mu.Unlock()
		if n == 1 {
			return []llm.BatchInput{{Text: "still waiting"}}, nil
		}
		return nil, nil
	}
	opt.AfterToolBatch = func(context.Context, int64) (llm.ToolBatchContinuation, error) {
		mu.Lock()
		afterCalls++
		events = append(events, fmt.Sprintf("after:%d", afterCalls))
		mu.Unlock()
		return llm.ToolBatchContinuation{RotateWindow: true}, nil
	}
	response, err := h.client.Respond(context.Background(), llm.Request{
		Model:  llm.Model{ID: "gemini-current"},
		Input:  []llm.Item{agyTestUser("hello")},
		Window: &llm.ConversationWindow{Boundary: "b"},
	}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if response.Stop != llm.StopWindowBoundary {
		t.Fatalf("Stop = %q, want window_boundary", response.Stop)
	}
	if len(response.Output) != 0 {
		t.Fatalf("Output = %+v, want none", response.Output)
	}
	mu.Lock()
	gotEvents := append([]string(nil), events...)
	gotSteering, gotAfter := steeringCalls, afterCalls
	mu.Unlock()
	if gotSteering != 1 {
		t.Fatalf("Steering calls = %d, want 1 at the hook while the tool ran", gotSteering)
	}
	if gotAfter != 1 {
		t.Fatalf("AfterToolBatch calls = %d, want 1 at the second hook", gotAfter)
	}
	wantEvents := []string{"steering:1", "tools:tc-run", "after:1"}
	if !reflect.DeepEqual(gotEvents, wantEvents) {
		t.Fatalf("events = %v, want %v (AfterToolBatch only after the running tool's record)", gotEvents, wantEvents)
	}
	hooks := readHookCalls(t, base+".1")
	if len(hooks) != 2 || hooks[0].Tag != "first" || hooks[1].Tag != "second" {
		t.Fatalf("hook calls = %+v, want first and second", hooks)
	}
	if hooks[0].Terminate {
		t.Fatalf("first hook = %+v, want no terminate while the tool ran", hooks[0])
	}
	want := fmt.Sprintf("The user wrote while you were working: %q. Answer the user first, then continue if still appropriate.", "still waiting")
	if len(hooks[0].Messages) != 1 || hooks[0].Messages[0] != want {
		t.Fatalf("first hook messages = %q, want [%q]", hooks[0].Messages, want)
	}
	if !hooks[1].Terminate || len(hooks[1].Messages) != 0 {
		t.Fatalf("second hook = %+v, want terminate with no messages", hooks[1])
	}
	if got := notificationCount(h, 1, methodCancel); got != 1 {
		t.Fatalf("session/cancel notifications = %d, want 1", got)
	}
}

func TestWindowStopTakesPrecedenceOverPromptError(t *testing.T) {
	h := newHarness(t, "rotate_error")
	h.client.config.Subagents = testAgySubagents(nil, nil)
	opt := h.progressOption()
	opt.Steering = func(context.Context) ([]llm.BatchInput, error) { return nil, nil }
	opt.AfterToolBatch = func(context.Context, int64) (llm.ToolBatchContinuation, error) {
		return llm.ToolBatchContinuation{RotateWindow: true}, nil
	}
	response, err := h.client.Respond(context.Background(), llm.Request{
		Model:  llm.Model{ID: "gemini-current"},
		Input:  []llm.Item{agyTestUser("hello")},
		Window: &llm.ConversationWindow{Boundary: "b"},
	}, opt)
	if err != nil {
		t.Fatalf("Respond err = %v, want nil", err)
	}
	if response.Stop != llm.StopWindowBoundary {
		t.Fatalf("Stop = %q, want window_boundary", response.Stop)
	}
	if got := notificationCount(h, 1, methodCancel); got != 1 {
		t.Fatalf("session/cancel notifications = %d, want 1", got)
	}
}

func TestUsageUpdateWithoutUsedLeavesContextUnchanged(t *testing.T) {
	tr := &turn{ctx: context.Background()}
	update := func(used int64, set bool) {
		u := sessionUpdate{SessionUpdate: "usage_update"}
		if set {
			u.Used = used
		}
		tr.handleUpdate(sessionUpdateParams{Update: u})
	}
	check := func(want int64, wantKnown bool) {
		t.Helper()
		tr.mu.Lock()
		used, known := tr.contextUsed, tr.contextKnown
		tr.mu.Unlock()
		if used != want || known != wantKnown {
			t.Fatalf("contextUsed, contextKnown = %d, %v; want %d, %v", used, known, want, wantKnown)
		}
	}
	update(0, false)
	check(0, false)
	update(0, true)
	check(0, false)
	update(9975, true)
	check(9975, true)
	update(0, false)
	check(9975, true)
	update(0, true)
	check(9975, true)
}

func TestUsageUpdateReportsContextInput(t *testing.T) {
	h := newHarness(t, "usage")
	response, err := h.client.Respond(context.Background(), llm.Request{
		Model: llm.Model{ID: "gemini-current"},
		Input: []llm.Item{agyTestUser("hello")},
	}, h.progressOption())
	if err != nil {
		t.Fatal(err)
	}
	generation := response.Generation
	if generation == nil {
		t.Fatal("Generation is nil, want usage_update context size")
	}
	if generation.Model != "gemini-current" || generation.ContextTokens != 9975 || !generation.ContextKnown {
		t.Fatalf("Generation = %+v, want model gemini-current context 9975 known", generation)
	}
	if !generation.Valid() {
		t.Fatalf("Generation.Valid() = false; Generation = %+v", generation)
	}
	if generation.Source != "client_clock" {
		t.Fatalf("Generation.Source = %q, want client_clock", generation.Source)
	}
	if generation.DurationMicros <= 0 {
		t.Fatalf("Generation.DurationMicros = %d, want > 0", generation.DurationMicros)
	}
	if used, ok := generation.ContextInput(); !ok || used != 9975 {
		t.Fatalf("ContextInput() = %d, %v; want 9975, true", used, ok)
	}
	if !reflect.DeepEqual(generation.Tokens, llm.ReportedTokens(response.Usage)) {
		t.Fatalf("Generation.Tokens = %+v, want ReportTokens(usage) %+v", generation.Tokens, llm.ReportedTokens(response.Usage))
	}
}

func TestWithoutUsageUpdateLeavesGenerationUnset(t *testing.T) {
	h := newHarness(t, "basic")
	response, err := h.client.Respond(context.Background(), llm.Request{
		Model: llm.Model{ID: "gemini-current"},
		Input: []llm.Item{agyTestUser("hello")},
	}, h.progressOption())
	if err != nil {
		t.Fatal(err)
	}
	if response.Generation != nil {
		t.Fatalf("Generation = %+v, want nil without usage_update", response.Generation)
	}
}

func TestNewWindowPromptUnderLimitIsUnchanged(t *testing.T) {
	input := []llm.Item{
		{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleSystem, Text: "system"}},
		agyTestUser("window state"),
		agyTestAssistant("done", ""),
		agyTestUser("next"),
	}
	want := unrealBlock("") + "\n\n" + windowNote + "\n\n" + windowRenderer(input).Render(input)
	if got := newWindowPrompt(input, ""); got != want {
		t.Fatalf("prompt = %q, want unchanged %q", got, want)
	}
}

func TestNewWindowPromptCapsAtInputLimit(t *testing.T) {
	big := func(label string) string { return label + ":" + strings.Repeat("x", 30_000) }
	input := []llm.Item{
		{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleSystem, Text: "system"}},
		agyTestUser("window state"),
	}
	for i := 1; i <= 5; i++ {
		input = append(input, agyTestAssistant(big(fmt.Sprintf("old%d", i)), ""))
	}
	input = append(input, agyTestUser("recent question"), agyTestUser("latest question"))
	got := newWindowPrompt(input, "")
	if len(got) > agyFirstPromptLimit {
		t.Fatalf("prompt bytes = %d, want <= %d", len(got), agyFirstPromptLimit)
	}
	head := unrealBlock("") + "\n\n" + windowNote
	if !strings.HasPrefix(got, head+"\n\nwindow state\n\n") {
		t.Fatalf("prompt does not start with the head and first item: %q", got[:min(len(got), 200)])
	}
	wantMarker := "[Unreal Agent left out 1 earlier items here to fit the Antigravity CLI's input limit.]"
	if !strings.Contains(got, wantMarker) {
		t.Fatalf("prompt lacks marker %q", wantMarker)
	}
	if strings.Contains(got, "old1:") {
		t.Fatal("prompt kept the oldest dropped item old1")
	}
	if !strings.Contains(got, "old2:") {
		t.Fatal("prompt dropped old2 even though dropping old1 was enough")
	}
	if !strings.HasSuffix(got, "recent question\n\nlatest question") {
		t.Fatalf("prompt does not keep the trailing user messages whole: %q", got[len(got)-120:])
	}
}

func TestNewWindowPromptKeepsLastItemWhenNoTrailingUser(t *testing.T) {
	big := func(label string) string { return label + ":" + strings.Repeat("x", 30_000) }
	input := []llm.Item{agyTestUser("window state")}
	for i := 1; i <= 5; i++ {
		input = append(input, agyTestAssistant(big(fmt.Sprintf("old%d", i)), ""))
	}
	got := newWindowPrompt(input, "")
	if len(got) > agyFirstPromptLimit {
		t.Fatalf("prompt bytes = %d, want <= %d", len(got), agyFirstPromptLimit)
	}
	if strings.Contains(got, "old1:") || !strings.Contains(got, "old5:") {
		t.Fatalf("prompt dropped oldest=%v kept last=%v", strings.Contains(got, "old1:"), strings.Contains(got, "old5:"))
	}
}

func TestNewWindowPromptSendsKeptPartsWhenStillOverLimit(t *testing.T) {
	huge := strings.Repeat("s", 150_000)
	input := []llm.Item{agyTestUser(huge), agyTestAssistant("tail", "")}
	got := newWindowPrompt(input, "")
	want := unrealBlock("") + "\n\n" + windowNote + "\n\n" + huge + "\n\n[assistant] tail"
	if got != want {
		t.Fatalf("prompt bytes = %d, want the kept parts unchanged", len(got))
	}
	if len(got) <= agyFirstPromptLimit {
		t.Fatalf("prompt bytes = %d, test requires it over the limit", len(got))
	}
}

func TestFullPromptCapsTranscriptAtInputLimit(t *testing.T) {
	big := func(label string) string { return label + ":" + strings.Repeat("y", 30_000) }
	input := []llm.Item{
		{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleSystem, Text: "system"}},
		agyTestUser("start"),
	}
	for i := 1; i <= 5; i++ {
		input = append(input, agyTestAssistant(big(fmt.Sprintf("old%d", i)), ""))
	}
	input = append(input, agyTestUser(receiptPrefix+": earlier receipt"), agyTestUser("final question"))
	plan := planPrompt(input, "")
	if plan.session != "" || plan.prompt != plan.full {
		t.Fatalf("plan = {session: %q, prompt==full: %v}, want a new session prompt", plan.session, plan.prompt == plan.full)
	}
	full := plan.full
	if len(full) > agyFirstPromptLimit {
		t.Fatalf("prompt bytes = %d, want <= %d", len(full), agyFirstPromptLimit)
	}
	head := unrealBlock("") + "\n\n" + "Conversation in Unreal Agent that you have not seen yet (it already happened; use it as context):"
	if !strings.HasPrefix(full, head+"\n\n[user] start\n\n") {
		t.Fatalf("prompt does not start with the block, intro and first line: %q", full[:min(len(full), 200)])
	}
	wantMarker := "[Unreal Agent left out 1 earlier items here to fit the Antigravity CLI's input limit.]"
	if !strings.Contains(full, wantMarker) {
		t.Fatalf("prompt lacks marker %q", wantMarker)
	}
	if strings.Contains(full, "old1:") {
		t.Fatal("prompt kept the oldest dropped line old1")
	}
	if !strings.Contains(full, "old2:") {
		t.Fatal("prompt dropped old2 even though dropping old1 was enough")
	}
	if !strings.Contains(full, "[user] "+receiptPrefix+": earlier receipt") {
		t.Fatal("prompt dropped the trailing user transcript line")
	}
	if !strings.HasSuffix(full, "\n\nNew message:\nfinal question") {
		t.Fatalf("prompt does not keep the new message whole: %q", full[len(full)-120:])
	}
}
