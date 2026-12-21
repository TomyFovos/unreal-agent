package agyagent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

type harness struct {
	t           *testing.T
	client      *Client
	results     *observed.Results
	workspace   string
	argsBase    string
	journalBase string
	pidBase     string
	child       string

	mu        sync.Mutex
	progress  []llm.Progress
	responses []llm.Response
	observed  []observed.Result
}

func newHarness(t *testing.T, scenario string, env ...string) *harness {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	records := t.TempDir()
	h := &harness{
		t:           t,
		results:     observed.NewResults(),
		workspace:   t.TempDir(),
		argsBase:    filepath.Join(records, "args"),
		journalBase: filepath.Join(records, "journal"),
		pidBase:     filepath.Join(records, "pid"),
		child:       filepath.Join(records, "child"),
	}
	env = append(env,
		"AGYAGENT_FAKE="+scenario,
		"AGYAGENT_ARGS="+h.argsBase,
		"AGYAGENT_JOURNAL="+h.journalBase,
		"AGYAGENT_PID="+h.pidBase,
		"AGYAGENT_CHILD="+h.child,
	)
	h.client, err = NewClient(Config{
		Binary:    binary,
		Directory: h.workspace,
		Results:   h.results,
		Environ:   func() []string { return append(os.Environ(), env...) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { assertNoConnGoroutines(t) })
	return h
}

// assertNoConnGoroutines fails when a previous Respond left transport
// goroutines behind. The fake agent is a separate process, so any stack frame
// naming acpConn belongs to this test binary.
func assertNoConnGoroutines(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		if !strings.Contains(string(buf[:n]), "agyagent.(*acpConn)") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("transport goroutines survived Respond:\n%s", buf[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (h *harness) progressOption() llm.RequestOptions {
	return llm.RequestOptions{Progress: func(progress llm.Progress) {
		h.mu.Lock()
		h.progress = append(h.progress, progress)
		h.mu.Unlock()
	}}
}

func (h *harness) progressDeltas() []string {
	h.mu.Lock()
	progress := slices.Clone(h.progress)
	h.mu.Unlock()
	deltas := make([]string, 0, len(progress))
	for _, p := range progress {
		if p.Attempt != 1 {
			h.t.Fatalf("progress Attempt = %d, want 1", p.Attempt)
		}
		deltas = append(deltas, p.Delta)
	}
	return deltas
}

func (h *harness) progressText() string { return strings.Join(h.progressDeltas(), "") }

// tools stands in for the coordinator: it records each committed batch and
// turns agy's reported result into a value receipt.
func (h *harness) tools(ctx context.Context, response llm.Response) ([]llm.ToolOutcome, error) {
	h.mu.Lock()
	h.responses = append(h.responses, response)
	h.mu.Unlock()
	translator := observed.New(h.results)
	var outcomes []llm.ToolOutcome
	for _, item := range response.Output {
		call, ok := item.Data.(llm.ToolCall)
		if !ok || call.Name != tool.AntigravityCLIName {
			continue
		}
		var arguments observed.Arguments
		if err := json.Unmarshal([]byte(call.Arguments), &arguments); err != nil {
			return nil, err
		}
		var submitted operation.Spec
		status := translator.Translate(specs(func(s operation.Spec) { submitted = s }), call)
		if status.Error != "" {
			// A failed reported call becomes a failed receipt whose reason is
			// the content the CLI read.
			result, err := translator.TranslateResult(call.CallID, status, nil)
			if err != nil {
				return nil, err
			}
			h.mu.Lock()
			h.observed = append(h.observed, observed.Result{Tool: arguments.Tool, Content: status.Error, IsError: true})
			h.mu.Unlock()
			outcomes = append(outcomes, llm.ToolOutcome{Result: result, Failed: translator.ResultFailed(status, nil)})
			continue
		}
		op := operation.Operation{ID: "op", Type: submitted.Type, Version: submitted.Version, Status: operation.StatusCompleted, State: submitted.State}
		ops := []operation.Operation{op}
		result, err := translator.TranslateResult(call.CallID, status, ops)
		if err != nil {
			return nil, err
		}
		value, err := operation.DecodeValue(op)
		if err != nil {
			return nil, err
		}
		var seen observed.Result
		if err := json.Unmarshal(value, &seen); err != nil {
			return nil, err
		}
		h.mu.Lock()
		h.observed = append(h.observed, seen)
		h.mu.Unlock()
		outcomes = append(outcomes, llm.ToolOutcome{Result: result, Failed: translator.ResultFailed(status, ops)})
	}
	return outcomes, nil
}

type specs func(operation.Spec)

func (s specs) Submit(spec operation.Spec) operation.ID { s(spec); return "op" }

func (h *harness) recordedResponses() []llm.Response {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.responses)
}

func (h *harness) recordedResults() []observed.Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.observed)
}

func (h *harness) journal(n int) []rpcMessage {
	h.t.Helper()
	data, err := os.ReadFile(h.journalBase + "." + strconv.Itoa(n))
	if err != nil {
		h.t.Fatalf("launch %d recorded no journal: %v", n, err)
	}
	var msgs []rpcMessage
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var msg rpcMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			h.t.Fatalf("launch %d journal line %q: %v", n, line, err)
		}
		msgs = append(msgs, msg)
	}
	return msgs
}

func (h *harness) requests(n int) []rpcMessage {
	var out []rpcMessage
	for _, msg := range h.journal(n) {
		if msg.Method != "" {
			out = append(out, msg)
		}
	}
	return out
}

func (h *harness) requestMethods(n int) []string {
	var methods []string
	for _, msg := range h.requests(n) {
		methods = append(methods, msg.Method)
	}
	return methods
}

func (h *harness) hasRequest(n int, method string) bool {
	for _, msg := range h.requests(n) {
		if msg.Method == method {
			return true
		}
	}
	return false
}

func (h *harness) request(n int, method string) rpcMessage {
	h.t.Helper()
	for _, msg := range h.requests(n) {
		if msg.Method == method {
			return msg
		}
	}
	h.t.Fatalf("launch %d has no %s request; methods: %v", n, method, h.requestMethods(n))
	return rpcMessage{}
}

// response returns the client's answer to a fake agent request, such as
// "perm-1"; the raw id bytes must echo the string id exactly.
func (h *harness) response(n int, id string) (rpcMessage, bool) {
	want := `"` + id + `"`
	for _, msg := range h.journal(n) {
		if msg.Method == "" && string(msg.ID) == want {
			return msg, true
		}
	}
	return rpcMessage{}, false
}

func (h *harness) notification(n int, method string) (rpcMessage, bool) {
	for _, msg := range h.journal(n) {
		if msg.Method == method && len(msg.ID) == 0 {
			return msg, true
		}
	}
	return rpcMessage{}, false
}

func paramsOf[T any](t *testing.T, msg rpcMessage) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(msg.Params, &value); err != nil {
		t.Fatalf("decode %s params %s: %v", msg.Method, msg.Params, err)
	}
	return value
}

func promptText(t *testing.T, msg rpcMessage) string {
	t.Helper()
	params := paramsOf[promptParams](t, msg)
	if len(params.Prompt) != 1 || params.Prompt[0].Type != "text" {
		t.Fatalf("prompt blocks = %+v, want one text block", params.Prompt)
	}
	return params.Prompt[0].Text
}

func (h *harness) launch(n int) launchRecord {
	h.t.Helper()
	data, err := os.ReadFile(h.argsBase + "." + strconv.Itoa(n))
	if err != nil {
		h.t.Fatalf("launch %d was not recorded: %v", n, err)
	}
	var record launchRecord
	if err := json.Unmarshal(data, &record); err != nil {
		h.t.Fatalf("launch %d record %q: %v", n, data, err)
	}
	return record
}

func (h *harness) launches() int {
	paths, err := filepath.Glob(h.argsBase + ".*")
	if err != nil {
		h.t.Fatal(err)
	}
	return len(paths)
}

func (h *harness) waitPID(n int) int {
	h.t.Helper()
	return h.waitFile(h.pidBase+"."+strconv.Itoa(n), "fake agy pid")
}

func (h *harness) waitChildPID() int {
	h.t.Helper()
	return h.waitFile(h.child, "fake agy child pid")
}

func (h *harness) waitFile(path, what string) int {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && len(data) > 0 {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("the fake agy did not record its %s", what)
	return 0
}

func waitGone(t *testing.T, pid int, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s %d is still running", what, pid)
}

func TestNewSessionUsesACPProtocolAndFixedArgv(t *testing.T) {
	h := newHarness(t, "basic")
	input := []llm.Item{agyTestUser("hello")}
	response, err := h.client.Respond(context.Background(), llm.Request{Model: llm.Model{ID: "gemini-current"}, Input: input}, h.progressOption())
	if err != nil {
		t.Fatal(err)
	}
	record := h.launch(1)
	wantArgs := []string{"--settings", `{"useG1Credits":false,"toolPermission":"request-review"}`, "acp", "--stdio", "--disable-telemetry"}
	if !slices.Equal(record.Args, wantArgs) {
		t.Fatalf("argv = %q, want %q", record.Args, wantArgs)
	}
	wantDir, err := filepath.EvalSymlinks(h.workspace)
	if err != nil {
		t.Fatal(err)
	}
	gotDir, err := filepath.EvalSymlinks(record.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if gotDir != wantDir {
		t.Fatalf("cwd = %q, want the workspace %q", record.Dir, h.workspace)
	}
	if got := h.requestMethods(1); !slices.Equal(got, []string{methodInitialize, methodSessionNew, methodPrompt}) {
		t.Fatalf("methods = %v", got)
	}
	init := paramsOf[initializeParams](t, h.request(1, methodInitialize))
	if init.ProtocolVersion != 1 || init.ClientCapabilities.FS.ReadTextFile || init.ClientCapabilities.FS.WriteTextFile || init.ClientCapabilities.Terminal || init.ClientInfo.Name != "unreal-agent" {
		t.Fatalf("initialize params = %+v", init)
	}
	newParams := paramsOf[newSessionParams](t, h.request(1, methodSessionNew))
	if newParams.Cwd != h.workspace || newParams.McpServers == nil || len(newParams.McpServers) != 0 {
		t.Fatalf("session/new params = %+v", newParams)
	}
	if raw := string(h.request(1, methodSessionNew).Params); !strings.Contains(raw, `"mcpServers":[]`) {
		t.Fatalf("session/new params = %s, want an empty mcpServers array", raw)
	}
	if got, want := promptText(t, h.request(1, methodPrompt)), planPrompt(input, "").full; got != want {
		t.Fatalf("prompt = %q, want %q", got, want)
	}
	if response.Stop != llm.StopComplete || response.Model != "gemini-current" || response.ID == "" {
		t.Fatalf("response = %+v", response)
	}
	if len(response.Output) != 1 || response.Output[0].Type != llm.ItemMessage {
		t.Fatalf("Output = %+v", response.Output)
	}
	item := response.Output[0]
	if !strings.HasPrefix(item.ProviderID, "antigravity/sess-1/") {
		t.Fatalf("ProviderID = %q", item.ProviderID)
	}
	if suffix := strings.TrimPrefix(item.ProviderID, "antigravity/sess-1/"); suffix == "" || strings.Contains(suffix, "/") {
		t.Fatalf("ProviderID = %q, want a uuid suffix", item.ProviderID)
	}
	if message, ok := item.Data.(llm.Message); !ok || message.Role != llm.RoleAssistant || message.Text != "ok" {
		t.Fatalf("message = %+v", item.Data)
	}
	usage := response.Usage
	if usage.InputTokens != 100 || usage.CachedInputTokens != 30 || usage.OutputTokens != 20 || usage.ReasoningTokens != 7 || usage.Unknown != nil {
		t.Fatalf("Usage = %+v", usage)
	}
	if deltas := h.progressDeltas(); !slices.Equal(deltas, []string{"ok"}) {
		t.Fatalf("progress = %q", deltas)
	}
}

func TestResumeSessionSendsOnlyNewInput(t *testing.T) {
	h := newHarness(t, "basic")
	input := []llm.Item{agyTestUser("first"), agyTestAssistant("first answer", "sess-1"), agyTestUser("second")}
	if _, err := h.client.Respond(context.Background(), llm.Request{Model: llm.Model{ID: "gemini-current"}, Input: input}, llm.RequestOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := h.requestMethods(1); !slices.Equal(got, []string{methodInitialize, methodSessionResume, methodPrompt}) {
		t.Fatalf("methods = %v", got)
	}
	resume := paramsOf[resumeSessionParams](t, h.request(1, methodSessionResume))
	if resume.SessionID != "sess-1" || resume.Cwd != h.workspace || resume.McpServers == nil {
		t.Fatalf("session/resume params = %+v", resume)
	}
	prompt := promptText(t, h.request(1, methodPrompt))
	if want := planPrompt(input, "").prompt; prompt != want {
		t.Fatalf("prompt = %q, want %q", prompt, want)
	}
	for _, unwanted := range []string{"You are running inside Unreal Agent", "first question", "first answer"} {
		if strings.Contains(prompt, unwanted) {
			t.Fatalf("resumed prompt repeats %q: %q", unwanted, prompt)
		}
	}
	if !strings.Contains(prompt, "second") {
		t.Fatalf("resumed prompt drops the new message: %q", prompt)
	}
	if _, ok := h.response(1, "1"); ok {
		t.Fatal("an agent response was journaled as a client response")
	}
}

func TestSetModelCalledOnlyWhenDifferent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		model    string
		wantCall bool
	}{
		{"different", "other-model", true},
		{"same", "gemini-current", false},
		{"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "basic")
			response, err := h.client.Respond(context.Background(), llm.Request{Model: llm.Model{ID: tc.model}, Input: []llm.Item{agyTestUser("hello")}}, llm.RequestOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := h.hasRequest(1, methodSetModel); got != tc.wantCall {
				t.Fatalf("set_model called = %v, want %v; methods = %v", got, tc.wantCall, h.requestMethods(1))
			}
			if tc.wantCall {
				params := paramsOf[setModelParams](t, h.request(1, methodSetModel))
				if params.SessionID != "sess-1" || params.ModelID != tc.model {
					t.Fatalf("set_model params = %+v", params)
				}
			}
			if h.hasRequest(1, methodSetMode) {
				t.Fatalf("set_mode called with default mode: %v", h.requestMethods(1))
			}
			if response.Model != tc.model {
				t.Fatalf("response.Model = %q, want %q", response.Model, tc.model)
			}
		})
	}
}

func TestModelSlugMapsBaseEffortAndKeepsSpecialSlugs(t *testing.T) {
	listed := map[string]bool{
		"gemini-4-neon-low":            true,
		"gemini-4-neon-medium":         true,
		"gemini-4-neon-high":           true,
		"gemini-4-neon-xhigh":          true,
		"gemini-4-carbon-low":          true,
		"gemini-4-carbon-medium":       true,
		"gemini-4-carbon-high":         true,
		"gemini-pro-orchestrator":      true,
		"gemini-pro-orchestrator-neon": true,
	}
	for _, tc := range []struct {
		name   string
		id     string
		effort llm.ReasoningEffort
		want   string
	}{
		{"base with listed low", "gemini-4-neon", llm.ReasoningEffortLow, "gemini-4-neon-low"},
		{"base with listed high", "gemini-4-neon", llm.ReasoningEffortHigh, "gemini-4-neon-high"},
		{"base with unlisted effort", "gemini-4-carbon", llm.ReasoningEffortXHigh, "gemini-4-carbon"},
		{"base without effort", "gemini-4-neon", "", "gemini-4-neon"},
		{"orchestrator without effort", "gemini-pro-orchestrator", "", "gemini-pro-orchestrator"},
		{"orchestrator ignores effort", "gemini-pro-orchestrator", llm.ReasoningEffortHigh, "gemini-pro-orchestrator"},
		{"orchestrator suffixed row ignores effort", "gemini-pro-orchestrator-neon", llm.ReasoningEffortHigh, "gemini-pro-orchestrator-neon"},
		{"old full slug", "gemini-4-neon-low", "", "gemini-4-neon-low"},
		{"unknown model", "other-model", llm.ReasoningEffortHigh, "other-model"},
		{"empty id", "", llm.ReasoningEffortHigh, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := modelSlug(tc.id, tc.effort, listed); got != tc.want {
				t.Fatalf("modelSlug(%q, %q) = %q, want %q", tc.id, tc.effort, got, tc.want)
			}
		})
	}
}

func TestSetModelMapsGroupedModelsAndEffort(t *testing.T) {
	const available = "gemini-4-neon-low,gemini-4-neon-medium,gemini-4-neon-high,gemini-4-neon-xhigh," +
		"gemini-4-carbon-low,gemini-4-carbon-medium,gemini-4-carbon-high," +
		"gemini-pro-orchestrator-neon,gemini-pro-orchestrator,custom-low,custom-medium"
	for _, tc := range []struct {
		name     string
		id       string
		effort   llm.ReasoningEffort
		current  string
		wantSlug string
		wantCall bool
	}{
		{"base model uses effort level", "gemini-4-neon", llm.ReasoningEffortLow, "gemini-current", "gemini-4-neon-low", true},
		{"base model skips when level slug is current", "gemini-4-neon", llm.ReasoningEffortHigh, "gemini-4-neon-high", "", false},
		{"base model without effort uses default high", "gemini-4-neon", "", "gemini-current", "gemini-4-neon-high", true},
		{"base model without effort resolves to current default", "gemini-4-neon", "", "gemini-4-neon-high", "", false},
		{"base model without high uses highest listed", "custom", "", "gemini-current", "custom-medium", true},
		{"base model with unlisted effort uses default high", "gemini-4-carbon", llm.ReasoningEffortXHigh, "gemini-current", "gemini-4-carbon-high", true},
		{"orchestrator with effort keeps its slug", "gemini-pro-orchestrator", llm.ReasoningEffortHigh, "gemini-current", "gemini-pro-orchestrator", true},
		{"orchestrator without effort keeps its slug", "gemini-pro-orchestrator", "", "gemini-current", "gemini-pro-orchestrator", true},
		{"old full slug works unchanged", "gemini-4-neon-low", "", "gemini-current", "gemini-4-neon-low", true},
		{"old full slug skips when current", "gemini-4-neon-low", "", "gemini-4-neon-low", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "basic", "AGYAGENT_MODEL="+tc.current, "AGYAGENT_AVAILABLE_MODELS="+available)
			response, err := h.client.Respond(context.Background(), llm.Request{Model: llm.Model{ID: tc.id, ReasoningEffort: tc.effort}, Input: []llm.Item{agyTestUser("hello")}}, llm.RequestOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if response.Model != tc.id {
				t.Fatalf("response.Model = %q, want %q", response.Model, tc.id)
			}
			if got := h.hasRequest(1, methodSetModel); got != tc.wantCall {
				t.Fatalf("set_model called = %v, want %v; methods = %v", got, tc.wantCall, h.requestMethods(1))
			}
			if tc.wantCall {
				params := paramsOf[setModelParams](t, h.request(1, methodSetModel))
				if params.SessionID != "sess-1" || params.ModelID != tc.wantSlug {
					t.Fatalf("set_model params = %+v, want model %q", params, tc.wantSlug)
				}
				if params.ModelID == tc.id && (tc.id == "gemini-4-neon" || tc.id == "gemini-4-carbon" || tc.id == "custom") {
					t.Fatalf("base model ID %q reached set_model without a level", params.ModelID)
				}
			}
		})
	}
}

func TestInvalidModelIsReported(t *testing.T) {
	h := newHarness(t, "invalid_model")
	_, err := h.client.Respond(context.Background(), llm.Request{Model: llm.Model{ID: "bad-model"}, Input: []llm.Item{agyTestUser("hello")}}, llm.RequestOptions{})
	var agyErr *Error
	if !errors.As(err, &agyErr) || agyErr.Code != "invalid_model" {
		t.Fatalf("err = %v, want invalid_model", err)
	}
	if !strings.Contains(agyErr.Message, "Unknown model ID") {
		t.Fatalf("message = %q", agyErr.Message)
	}
}

func TestSetModeCalledOnlyWhenNotDefault(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     string
		wantCall bool
	}{
		{"plan", "plan", true},
		{"default", "default", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "basic", "AGYAGENT_MODE="+tc.mode)
			if _, err := h.client.Respond(context.Background(), llm.Request{Model: llm.Model{ID: "gemini-current"}, Input: []llm.Item{agyTestUser("hello")}}, llm.RequestOptions{}); err != nil {
				t.Fatal(err)
			}
			if got := h.hasRequest(1, methodSetMode); got != tc.wantCall {
				t.Fatalf("set_mode called = %v, want %v; methods = %v", got, tc.wantCall, h.requestMethods(1))
			}
			if tc.wantCall {
				params := paramsOf[setModeParams](t, h.request(1, methodSetMode))
				if params.SessionID != "sess-1" || params.ModeID != "default" {
					t.Fatalf("set_mode params = %+v", params)
				}
			}
		})
	}
}

func TestTextStreamsToProgressAndFinalMessage(t *testing.T) {
	h := newHarness(t, "text")
	response, err := h.client.Respond(context.Background(), llm.Request{Model: llm.Model{ID: "gemini-current"}, Input: []llm.Item{agyTestUser("hello")}}, h.progressOption())
	if err != nil {
		t.Fatal(err)
	}
	if deltas := h.progressDeltas(); !slices.Equal(deltas, []string{"Hel", "lo"}) {
		t.Fatalf("progress = %q", deltas)
	}
	if len(response.Output) != 1 {
		t.Fatalf("Output = %+v", response.Output)
	}
	message, ok := response.Output[0].Data.(llm.Message)
	if !ok || message.Role != llm.RoleAssistant || message.Text != "Hello" {
		t.Fatalf("final message = %+v", response.Output[0])
	}
	if !strings.HasPrefix(response.Output[0].ProviderID, "antigravity/sess-1/") {
		t.Fatalf("ProviderID = %q", response.Output[0].ProviderID)
	}
	usage := response.Usage
	if usage.InputTokens != 100 || usage.CachedInputTokens != 30 || usage.OutputTokens != 20 || usage.ReasoningTokens != 7 {
		t.Fatalf("Usage = %+v", usage)
	}
}

func TestUnknownUsageIsMarkedUnknown(t *testing.T) {
	h := newHarness(t, "text", "AGYAGENT_NOUSAGE=1")
	response, err := h.client.Respond(context.Background(), llm.Request{Input: []llm.Item{agyTestUser("hello")}}, llm.RequestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := []llm.UsageField{llm.UsageInput, llm.UsageCachedInput, llm.UsageOutput, llm.UsageReasoning}
	if !slices.Equal(response.Usage.Unknown, want) {
		t.Fatalf("Usage.Unknown = %v, want %v", response.Usage.Unknown, want)
	}
	if response.Usage.InputTokens != 0 || response.Usage.OutputTokens != 0 {
		t.Fatalf("Usage = %+v, want zeros beside the unknown marks", response.Usage)
	}
}

func TestStopReasons(t *testing.T) {
	for _, tc := range []struct {
		stop     string
		wantStop llm.StopReason
		wantCode string
	}{
		{stop: "max_output_tokens", wantStop: llm.StopMaxOutputTokens},
		{stop: "max_tokens", wantStop: llm.StopMaxOutputTokens},
		{stop: "cancelled", wantCode: "canceled"},
		{stop: "weird", wantCode: "turn_failed"},
	} {
		t.Run(tc.stop, func(t *testing.T) {
			h := newHarness(t, "stop", "AGYAGENT_STOP="+tc.stop)
			response, err := h.client.Respond(context.Background(), llm.Request{Input: []llm.Item{agyTestUser("hello")}}, llm.RequestOptions{})
			if tc.wantCode != "" {
				var agyErr *Error
				if !errors.As(err, &agyErr) || agyErr.Code != tc.wantCode {
					t.Fatalf("err = %v, want code %s", err, tc.wantCode)
				}
				if tc.wantCode == "turn_failed" && !strings.Contains(agyErr.Message, "weird") {
					t.Fatalf("message = %q, want the stopReason", agyErr.Message)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if response.Stop != tc.wantStop {
				t.Fatalf("Stop = %q, want %q", response.Stop, tc.wantStop)
			}
			if len(response.Output) != 1 {
				t.Fatalf("Output = %+v", response.Output)
			}
			if message := response.Output[0].Data.(llm.Message); message.Text != "partial" {
				t.Fatalf("message = %+v, want the text produced so far", message)
			}
		})
	}
}

func TestRecordedToolCallsAndCommits(t *testing.T) {
	h := newHarness(t, "tools")
	opt := h.progressOption()
	opt.Tools = h.tools
	response, err := h.client.Respond(context.Background(), llm.Request{Model: llm.Model{ID: "gemini-current"}, Input: []llm.Item{agyTestUser("do it")}}, opt)
	if err != nil {
		t.Fatal(err)
	}
	// Final response carries only text after the last commit.
	if response.Stop != llm.StopComplete || len(response.Output) != 1 {
		t.Fatalf("final response = %+v", response)
	}
	if message := response.Output[0].Data.(llm.Message); message.Text != "End" {
		t.Fatalf("final message = %+v, want only post-commit text", message)
	}
	batches := h.recordedResponses()
	if len(batches) != 2 {
		t.Fatalf("committed batches = %d, want 2", len(batches))
	}
	for i, batch := range batches {
		if batch.Stop != llm.StopComplete || batch.Model != "gemini-current" || batch.ID == "" {
			t.Fatalf("batch %d = %+v", i, batch)
		}
		usage := batch.Usage
		if usage.InputTokens != 0 || usage.CachedInputTokens != 0 || usage.OutputTokens != 0 || usage.ReasoningTokens != 0 || usage.Unknown != nil {
			t.Fatalf("batch %d carries usage %+v, want none", i, usage)
		}
	}
	first := batches[0].Output
	if len(first) != 2 || first[0].Type != llm.ItemMessage || first[1].Type != llm.ItemToolCall {
		t.Fatalf("first batch output = %+v", first)
	}
	if message := first[0].Data.(llm.Message); message.Role != llm.RoleAssistant || message.Text != "Before " {
		t.Fatalf("first batch text = %+v", message)
	}
	if suffix := strings.TrimPrefix(first[0].ProviderID, "antigravity/sess-1/"); suffix == "" || strings.Contains(suffix, "/") {
		t.Fatalf("text ProviderID = %q", first[0].ProviderID)
	}
	call1 := first[1]
	if call1.ProviderID != "antigravity/sess-1/tc1" {
		t.Fatalf("tool ProviderID = %q", call1.ProviderID)
	}
	toolCall1, ok := call1.Data.(llm.ToolCall)
	if !ok || toolCall1.CallID != "tc1" || toolCall1.Name != tool.AntigravityCLIName {
		t.Fatalf("tool call = %+v", call1.Data)
	}
	var args1 observed.Arguments
	if err := json.Unmarshal([]byte(toolCall1.Arguments), &args1); err != nil || args1.Tool != "run_command" || !strings.Contains(string(args1.Input), `"CommandLine":"echo hi"`) {
		t.Fatalf("arguments = %q (%v)", toolCall1.Arguments, err)
	}

	second := batches[1].Output
	if len(second) != 2 || second[0].Type != llm.ItemMessage || second[1].Type != llm.ItemToolCall {
		t.Fatalf("second batch output = %+v", second)
	}
	if message := second[0].Data.(llm.Message); message.Text != "After " {
		t.Fatalf("second batch text = %+v", message)
	}
	call2 := second[1]
	if call2.ProviderID != "antigravity/sess-1/tc2" {
		t.Fatalf("tool ProviderID = %q", call2.ProviderID)
	}
	var args2 observed.Arguments
	if err := json.Unmarshal([]byte(call2.Data.(llm.ToolCall).Arguments), &args2); err != nil || args2.Tool != "write_file" || !strings.Contains(string(args2.Input), `"Path":"/tmp/example.txt"`) {
		t.Fatalf("arguments = %+v (%v)", args2, err)
	}

	seen := h.recordedResults()
	if len(seen) != 2 {
		t.Fatalf("observed results = %+v, want 2", seen)
	}
	if seen[0].Tool != "run_command" || seen[0].Content != "hi\n" || seen[0].IsError {
		t.Fatalf("first result = %+v", seen[0])
	}
	if seen[1].Tool != "write_file" || seen[1].Content != "boom\nmore" || !seen[1].IsError {
		t.Fatalf("second result = %+v", seen[1])
	}
	wantProgress := []string{
		"Before ",
		"\n› run_command echo hi",
		"After ",
		"\n› write_file /tmp/example.txt",
		"\n› run_command sleep 1",
		"End",
	}
	if got := h.progressDeltas(); !slices.Equal(got, wantProgress) {
		t.Fatalf("progress = %q, want %q", got, wantProgress)
	}
}

// TestRecordedToolCallsWithObjectRawOutput pins the shapes agy 1.5.30 really
// sends: rawOutput is an object for run_command ({exit_code, output}) and
// write_file ({}), and a write's text is only in a diff content block. Each
// call's line appears when it starts; every terminal update becomes a record.
func TestRecordedToolCallsWithObjectRawOutput(t *testing.T) {
	h := newHarness(t, "tools_object")
	opt := h.progressOption()
	opt.Tools = h.tools
	response, err := h.client.Respond(context.Background(), llm.Request{Model: llm.Model{ID: "gemini-current"}, Input: []llm.Item{agyTestUser("do it")}}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if response.Stop != llm.StopComplete || len(response.Output) != 1 {
		t.Fatalf("final response = %+v", response)
	}
	if message := response.Output[0].Data.(llm.Message); message.Text != "Done" {
		t.Fatalf("final message = %+v, want only post-commit text", message)
	}
	batches := h.recordedResponses()
	if len(batches) != 2 {
		t.Fatalf("committed batches = %d, want 2", len(batches))
	}
	// The text before the first record is committed with it; the second record
	// carries only its tool call.
	if len(batches[0].Output) != 2 || batches[0].Output[0].Type != llm.ItemMessage || batches[0].Output[1].Type != llm.ItemToolCall {
		t.Fatalf("first batch output = %+v", batches[0].Output)
	}
	if message := batches[0].Output[0].Data.(llm.Message); message.Text != "Doing " {
		t.Fatalf("first batch text = %+v", message)
	}
	if len(batches[1].Output) != 1 || batches[1].Output[0].Type != llm.ItemToolCall {
		t.Fatalf("second batch output = %+v", batches[1].Output)
	}
	calls := []llm.ToolCall{batches[0].Output[1].Data.(llm.ToolCall), batches[1].Output[0].Data.(llm.ToolCall)}
	if calls[0].CallID != "call_cmd" || calls[1].CallID != "call_write" {
		t.Fatalf("recorded calls = %+v", calls)
	}
	seen := h.recordedResults()
	if len(seen) != 2 {
		t.Fatalf("observed results = %+v, want 2", seen)
	}
	if seen[0].Tool != "run_command" || seen[0].Content != "Command exited with code 0.\n\nCommand output:\nacp\n" || seen[0].IsError {
		t.Fatalf("run_command result = %+v", seen[0])
	}
	if seen[1].Tool != "write_file" || seen[1].Content != "written\n" || seen[1].IsError {
		t.Fatalf("write_file result = %+v", seen[1])
	}
	wantProgress := []string{
		"Doing ",
		"\n› run_command echo acp",
		"\n› write_file /tmp/out.txt",
		"Done",
	}
	if got := h.progressDeltas(); !slices.Equal(got, wantProgress) {
		t.Fatalf("progress = %q, want %q", got, wantProgress)
	}
}

func TestToolCallsWithoutToolsOptionAreProgressOnly(t *testing.T) {
	h := newHarness(t, "tools")
	response, err := h.client.Respond(context.Background(), llm.Request{Input: []llm.Item{agyTestUser("do it")}}, h.progressOption())
	if err != nil {
		t.Fatal(err)
	}
	if len(h.recordedResponses()) != 0 {
		t.Fatalf("committed without opt.Tools: %+v", h.recordedResponses())
	}
	if len(response.Output) != 1 {
		t.Fatalf("Output = %+v", response.Output)
	}
	if message := response.Output[0].Data.(llm.Message); message.Text != "Before After End" {
		t.Fatalf("final text = %q, want all buffered text", message.Text)
	}
	progress := h.progressText()
	for _, want := range []string{"\n› run_command echo hi", "\n› write_file /tmp/example.txt"} {
		if !strings.Contains(progress, want) {
			t.Fatalf("progress = %q, want %q", progress, want)
		}
	}
	translator := observed.New(h.results)
	status := translator.Translate(specs(func(operation.Spec) {}), llm.ToolCall{CallID: "tc1", Name: tool.AntigravityCLIName, Arguments: `{"tool":"run_command"}`})
	if status.Error == "" {
		t.Fatal("a result was left dangling without opt.Tools")
	}
}

func TestToolsCommitErrorFailsTurn(t *testing.T) {
	h := newHarness(t, "tools")
	opt := h.progressOption()
	opt.Tools = func(context.Context, llm.Response) ([]llm.ToolOutcome, error) {
		return nil, errors.New("rendezvous failed")
	}
	_, err := h.client.Respond(context.Background(), llm.Request{Input: []llm.Item{agyTestUser("do it")}}, opt)
	var agyErr *Error
	if !errors.As(err, &agyErr) || agyErr.Code != "turn_failed" {
		t.Fatalf("err = %v, want turn_failed", err)
	}
	if !strings.Contains(agyErr.Message, "rendezvous failed") {
		t.Fatalf("message = %q", agyErr.Message)
	}
	translator := observed.New(h.results)
	status := translator.Translate(specs(func(operation.Spec) {}), llm.ToolCall{CallID: "tc1", Name: tool.AntigravityCLIName, Arguments: `{"tool":"run_command"}`})
	if status.Error == "" {
		t.Fatal("a result was left dangling after opt.Tools failed")
	}
}

func TestUnknownSessionResumeRetriesOnceAsNew(t *testing.T) {
	for _, scenario := range []string{"rejected", "rejected_notfound"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t, scenario)
			input := []llm.Item{agyTestUser("first question"), agyTestAssistant("first answer", "gone"), agyTestUser("second question")}
			response, err := h.client.Respond(context.Background(), llm.Request{Input: input}, llm.RequestOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := h.launches(); got != 2 {
				t.Fatalf("launches = %d, want one retry", got)
			}
			if got := h.requestMethods(1); !slices.Equal(got, []string{methodInitialize, methodSessionResume}) {
				t.Fatalf("first launch methods = %v", got)
			}
			resume := paramsOf[resumeSessionParams](t, h.request(1, methodSessionResume))
			if resume.SessionID != "gone" {
				t.Fatalf("resumed session = %q, want gone", resume.SessionID)
			}
			if got := h.requestMethods(2); !slices.Equal(got, []string{methodInitialize, methodSessionNew, methodPrompt}) {
				t.Fatalf("second launch methods = %v", got)
			}
			if !slices.Equal(h.launch(2).Args, h.launch(1).Args) {
				t.Fatalf("second launch argv = %q, want the same fixed argv", h.launch(2).Args)
			}
			prompt := promptText(t, h.request(2, methodPrompt))
			if want := planPrompt(input, "").full; prompt != want {
				t.Fatalf("retry prompt = %q, want the full transcript %q", prompt, want)
			}
			for _, want := range []string{"You are running inside Unreal Agent", "[user] first question", "[assistant] first answer", "New message:\nsecond question"} {
				if !strings.Contains(prompt, want) {
					t.Fatalf("retry prompt misses %q: %q", want, prompt)
				}
			}
			if len(response.Output) != 1 || !strings.HasPrefix(response.Output[0].ProviderID, "antigravity/sess-1/") {
				t.Fatalf("response output = %+v", response.Output)
			}
		})
	}
}

func TestUnknownSessionResumeInternalErrorFailsWithoutRetry(t *testing.T) {
	h := newHarness(t, "rejected_internal")
	input := []llm.Item{agyTestUser("first question"), agyTestAssistant("first answer", "gone"), agyTestUser("second question")}
	_, err := h.client.Respond(context.Background(), llm.Request{Input: input}, llm.RequestOptions{})
	var agyErr *Error
	if !errors.As(err, &agyErr) || agyErr.Code != "turn_failed" || !strings.Contains(agyErr.Message, "internal error") {
		t.Fatalf("err = %v, want turn_failed", err)
	}
	if got := h.launches(); got != 1 {
		t.Fatalf("launches = %d, want no retry", got)
	}
}

func TestAuthRequiredSignIn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		scenario string
		input    []llm.Item
	}{
		{"session_new_code", "auth", []llm.Item{agyTestUser("hello")}},
		{"session_new_message", "auth_message", []llm.Item{agyTestUser("hello")}},
		{"session_resume_code", "auth_resume", []llm.Item{agyTestUser("hello"), agyTestAssistant("hi", "sess-1"), agyTestUser("again")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.scenario)
			_, err := h.client.Respond(context.Background(), llm.Request{Input: tc.input}, llm.RequestOptions{})
			if err == nil {
				t.Fatal("Respond succeeded without a login")
			}
			var agyErr *Error
			if !errors.As(err, &agyErr) || agyErr.Code != "external_reauth_required" {
				t.Fatalf("err = %v, want external_reauth_required", err)
			}
			var credentialErr *credential.Error
			if !errors.As(err, &credentialErr) || credentialErr.Code != "external_reauth_required" {
				t.Fatalf("err = %v, want a credential error", err)
			}
			if !strings.Contains(err.Error(), "agy") {
				t.Fatalf("err = %v, want it to tell the user to run agy", err)
			}
			if got := h.launches(); got != 1 {
				t.Fatalf("launches = %d, want 1 (an auth failure is not retried)", got)
			}
		})
	}
}

func TestMalformedLineIsProtocolFailure(t *testing.T) {
	h := newHarness(t, "malformed")
	_, err := h.client.Respond(context.Background(), llm.Request{Input: []llm.Item{agyTestUser("hello")}}, llm.RequestOptions{})
	var agyErr *Error
	if !errors.As(err, &agyErr) || agyErr.Code != "protocol_failed" {
		t.Fatalf("err = %v, want protocol_failed", err)
	}
	if !strings.Contains(agyErr.Message, `{"broken":`) {
		t.Fatalf("message = %q, want the malformed line", agyErr.Message)
	}
}

func TestEarlyExitIsSubprocessFailure(t *testing.T) {
	h := newHarness(t, "exit")
	_, err := h.client.Respond(context.Background(), llm.Request{Input: []llm.Item{agyTestUser("hello")}}, llm.RequestOptions{})
	var agyErr *Error
	if !errors.As(err, &agyErr) || agyErr.Code != "subprocess_failed" {
		t.Fatalf("err = %v, want subprocess_failed", err)
	}
	for _, want := range []string{"status 2", "fake agy: prompt exploded"} {
		if !strings.Contains(agyErr.Message, want) {
			t.Fatalf("message = %q, want it to contain %q", agyErr.Message, want)
		}
	}
	if strings.Contains(agyErr.Message, "Warning:") {
		t.Fatalf("message = %q, want the last non-warning stderr line", agyErr.Message)
	}
}

func TestCancelKillsProcessGroup(t *testing.T) {
	h := newHarness(t, "block")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := h.client.Respond(ctx, llm.Request{Input: []llm.Item{agyTestUser("hello")}}, llm.RequestOptions{})
		done <- err
	}()
	parent := h.waitPID(1)
	child := h.waitChildPID()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Respond did not return after the cancellation")
	}
	waitGone(t, parent, "agy process")
	waitGone(t, child, "agy child process")
}
