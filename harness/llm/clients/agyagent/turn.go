package agyagent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

// Respond runs one ACP agy process for this turn. A Session with Antigravity
// history resumes its session and sends only what agy has not seen; otherwise
// it starts a new session with the whole transcript. When agy no longer knows
// the session it was asked to resume, the turn retries once as a new session
// with the full transcript.
func (c *Client) Respond(ctx context.Context, request llm.Request, opt llm.RequestOptions) (llm.Response, error) {
	unlock, err := c.lockConversation(ctx, opt.Identity.SessionID)
	if err != nil {
		return llm.Response{}, err
	}
	defer unlock()
	if opt.BeginTools != nil {
		if err := opt.BeginTools(ctx, false); err != nil {
			return llm.Response{}, err
		}
	}
	mode := modeLabel(permission.ControllerFromContext(ctx))
	if request.Window == nil {
		opt.AfterToolBatch = nil
		plan := planPrompt(request.Input, mode)
		if plan.session == "" {
			return c.runOnce(ctx, request, opt, plan.full, "")
		}
		response, err := c.runOnce(ctx, request, opt, plan.prompt, plan.session)
		var rejected *resumeRejected
		if !errors.As(err, &rejected) {
			return response, err
		}
		return c.runOnce(ctx, request, opt, plan.full, "")
	}
	previous := opt.ConversationBindings[ProviderID]
	if previous.ID != "" && previous.Boundary == request.Window.Boundary && request.Window.DeliveredItems > 0 && request.Window.DeliveredItems <= len(request.Input) {
		render := windowRenderer(request.Input)
		response, err := c.runOnce(ctx, request, opt, render.Render(request.Input[request.Window.DeliveredItems:]), previous.ID)
		var rejected *resumeRejected
		if !errors.As(err, &rejected) {
			return response, err
		}
	}
	return c.runOnce(ctx, request, opt, newWindowPrompt(request.Input, mode), "")
}

// resumeRejected marks a session/resume agy no longer knows. The caller
// restarts once as a new session with the full transcript.
type resumeRejected struct{ err error }

func (e *resumeRejected) Error() string { return e.err.Error() }
func (e *resumeRejected) Unwrap() error { return e.err }

// sessionGone reports whether agy refused to resume a session it no longer
// has: code -32002, "Failed to read session" or "Session not found".
func sessionGone(err error) bool {
	var rpcErr *rpcResponseError
	if !errors.As(err, &rpcErr) {
		return false
	}
	if rpcErr.Code == -32002 {
		return true
	}
	lower := strings.ToLower(rpcErr.Message)
	return strings.Contains(lower, "failed to read session") || strings.Contains(lower, "session not found")
}

// establishError maps an initialize or session error. An auth-required answer
// asks the user to sign in; any other JSON-RPC error fails the turn.
func establishError(err error) error {
	var rpcErr *rpcResponseError
	if !errors.As(err, &rpcErr) {
		return err
	}
	if rpcErr.Code == -32000 || authRequired(strings.ToLower(rpcErr.Message)) {
		return SignIn()
	}
	return &Error{Code: "turn_failed", Message: clip(rpcErr.Message, 2000)}
}

func authRequired(lower string) bool {
	for _, needle := range []string{"authentication required", "sign in", "log in", "login"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func turnError(err error) error {
	var rpcErr *rpcResponseError
	if errors.As(err, &rpcErr) {
		return &Error{Code: "turn_failed", Message: clip(rpcErr.Message, 2000)}
	}
	return err
}

func modelError(err error) error {
	var rpcErr *rpcResponseError
	if errors.As(err, &rpcErr) {
		lower := strings.ToLower(rpcErr.Message)
		if rpcErr.Code == -32602 || strings.Contains(lower, "unknown model") || strings.Contains(lower, "invalid model") {
			return &Error{Code: "invalid_model", Message: clip(rpcErr.Message, 2000)}
		}
		return &Error{Code: "turn_failed", Message: clip(rpcErr.Message, 2000)}
	}
	return err
}

// listedModelIDs indexes the model IDs agy listed for the session.
func listedModelIDs(models []modelInfo) map[string]bool {
	listed := make(map[string]bool, len(models))
	for _, model := range models {
		if model.ModelID != "" {
			listed[model.ModelID] = true
		}
	}
	return listed
}

// modelSlug maps a model ID and effort to the slug agy accepts for
// session/set_model. agy names each effort level as its own slug, so
// "<id>-<effort>" is used when the session lists it; otherwise id is used as
// is (an Orchestrator model, a full slug stored before models were grouped, or
// an effort agy did not list for that model).
func modelSlug(id string, effort llm.ReasoningEffort, listed map[string]bool) string {
	if id == "" {
		return ""
	}
	if effort != "" {
		if slug := id + "-" + string(effort); listed[slug] {
			return slug
		}
	}
	return id
}

// baseModelDefaultEffort returns the level agy defaults to for a base model
// ID: high when the session lists it, otherwise the highest listed level. ok
// is false when id is not a base model with listed effort slugs.
func baseModelDefaultEffort(id string, listed map[string]bool) (llm.ReasoningEffort, bool) {
	if id == "" || listed[id] {
		return "", false
	}
	for _, effort := range []llm.ReasoningEffort{llm.ReasoningEffortHigh, llm.ReasoningEffortXHigh, llm.ReasoningEffortMedium, llm.ReasoningEffortLow} {
		if listed[id+"-"+string(effort)] {
			return effort, true
		}
	}
	return "", false
}

// turn is one agy process answering one Unreal model request.
type turn struct {
	ctx     context.Context
	cancel  context.CancelFunc
	config  Config
	conn    *acpConn
	request llm.Request
	opt     llm.RequestOptions

	approver *approver

	mu            sync.Mutex
	sessionID     string
	text          strings.Builder
	toolNames     map[string]string
	toolInputs    map[string]jsontext.Value
	recorded      map[string]bool
	announced     map[string]bool
	running       []string
	waits         map[string]bool
	failErr       error
	cancelSent    bool
	ending        bool
	contextUsed   int64
	contextKnown  bool
	windowStopped bool
}

func newTurn(ctx context.Context, cancel context.CancelFunc, config Config, conn *acpConn, approver *approver, request llm.Request, opt llm.RequestOptions) *turn {
	return &turn{
		ctx:        ctx,
		cancel:     cancel,
		config:     config,
		conn:       conn,
		request:    request,
		opt:        opt,
		approver:   approver,
		toolNames:  map[string]string{},
		toolInputs: map[string]jsontext.Value{},
		recorded:   map[string]bool{},
		announced:  map[string]bool{},
		waits:      map[string]bool{},
	}
}

// runOnce runs one agy process from initialize to teardown. session is the
// session to resume, or empty for session/new; prompt is what session/prompt
// sends.
func (c *Client) runOnce(parent context.Context, request llm.Request, opt llm.RequestOptions, prompt, session string) (llm.Response, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	var steering *steeringServer
	if opt.Steering != nil && c.config.Subagents.Binary != "" {
		if server, err := newSteeringServer(); err == nil {
			steering = server
			defer steering.close()
		}
	}
	subagents, appendPrompt := c.turnSubagents(ctx, opt.Identity.SessionID)
	env := environment(c.config.Environ())
	env = append(env, subagents.Environment(opt.Identity.SessionID)...)
	if steering != nil {
		env = append(env, HookBinaryEnv+"="+c.config.Subagents.Binary, SteeringSocketEnv+"="+steering.path)
	}
	var stderr tail
	conn, err := startACP(c.config, env, &stderr)
	if err != nil {
		return llm.Response{}, err
	}
	t := newTurn(ctx, cancel, c.config, conn, &c.approver, request, opt)
	if steering != nil {
		steering.setHandler(t.handleSteeringHook)
	}
	conn.serve(ctx, t.handleUpdate, t.handlePermission)
	sentPrompt := false
	defer func() {
		t.endTurn()
		if ctx.Err() != nil {
			t.sendCancel()
		}
		cancel()
		conn.shutdown()
		if sentPrompt {
			startUsageObservation(parent, c.config, request.Model, opt)
		}
	}()

	var initResult initializeResult
	if err := conn.call(ctx, methodInitialize, initializeParams{
		ProtocolVersion: 1,
		ClientCapabilities: clientCapabilities{
			FS:       fsCapabilities{ReadTextFile: false, WriteTextFile: false},
			Terminal: false,
		},
		ClientInfo: clientInfo{Name: "unreal-agent"},
	}, &initResult); err != nil {
		return llm.Response{}, establishError(err)
	}

	meta := sessionMeta{Antigravity: antigravityMeta{SystemPrompt: systemPromptMeta{Append: appendPrompt}}}
	var result sessionResult
	if session == "" {
		if err := conn.call(ctx, methodSessionNew, newSessionParams{Cwd: c.config.Directory, McpServers: []any{}, Meta: meta}, &result); err != nil {
			return llm.Response{}, establishError(err)
		}
		if request.Window != nil && opt.RecordConversationBinding != nil {
			binding := llm.ConversationBinding{Provider: ProviderID, Boundary: request.Window.Boundary, ID: result.SessionID}
			if err := opt.RecordConversationBinding(ctx, binding); err != nil {
				return llm.Response{}, &Error{Code: "record_conversation_binding", Message: err.Error()}
			}
		}
	} else {
		if err := conn.call(ctx, methodSessionResume, resumeSessionParams{SessionID: session, Cwd: c.config.Directory, McpServers: []any{}, Meta: meta}, &result); err != nil {
			if sessionGone(err) {
				return llm.Response{}, &resumeRejected{err: err}
			}
			return llm.Response{}, establishError(err)
		}
	}
	t.setSession(result.SessionID)

	listed := listedModelIDs(result.Models.AvailableModels)
	effort := request.Model.ReasoningEffort
	if defaultEffort, ok := baseModelDefaultEffort(request.Model.ID, listed); ok && !listed[request.Model.ID+"-"+string(effort)] {
		effort = defaultEffort
		request.Model.ReasoningEffort = effort
		t.request.Model.ReasoningEffort = effort
	}
	slug := modelSlug(request.Model.ID, effort, listed)
	if slug != "" && slug != result.Models.CurrentModelID {
		if err := conn.call(ctx, methodSetModel, setModelParams{SessionID: result.SessionID, ModelID: slug}, nil); err != nil {
			if ctx.Err() != nil {
				return llm.Response{}, ctx.Err()
			}
			return llm.Response{}, modelError(err)
		}
	}
	if result.Modes.CurrentModeID != "default" {
		if err := conn.call(ctx, methodSetMode, setModeParams{SessionID: result.SessionID, ModeID: "default"}, nil); err != nil {
			if ctx.Err() != nil {
				return llm.Response{}, ctx.Err()
			}
			return llm.Response{}, turnError(err)
		}
	}

	var promptResult promptResult
	promptStart := time.Now()
	sentPrompt = true
	err = conn.call(ctx, methodPrompt, promptParams{
		SessionID: result.SessionID,
		Prompt:    []contentBlock{{Type: "text", Text: prompt}},
	}, &promptResult)
	promptDuration := time.Since(promptStart)
	t.endTurn()
	if err != nil {
		if failure := t.failed(); failure != nil {
			return llm.Response{}, failure
		}
		if ctx.Err() != nil {
			return llm.Response{}, ctx.Err()
		}
		if t.isWindowStopped() {
			conn.sync(ctx)
			return llm.Response{Stop: llm.StopWindowBoundary}, nil
		}
		return llm.Response{}, turnError(err)
	}
	// Every notification read before the prompt response has been handled
	// before the turn settles.
	conn.sync(ctx)
	if failure := t.failed(); failure != nil {
		return llm.Response{}, failure
	}
	if ctx.Err() != nil {
		return llm.Response{}, ctx.Err()
	}
	if t.isWindowStopped() {
		return llm.Response{Stop: llm.StopWindowBoundary}, nil
	}

	response, err := t.finish(promptResult, promptDuration)
	if err != nil {
		return llm.Response{}, err
	}
	if ctx.Err() != nil {
		return llm.Response{}, ctx.Err()
	}
	return response, nil
}

func (t *turn) setSession(id string) {
	t.mu.Lock()
	t.sessionID = id
	t.mu.Unlock()
}

func (t *turn) endTurn() {
	t.mu.Lock()
	t.ending = true
	t.mu.Unlock()
}

func (t *turn) session() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sessionID
}

// sendCancel tells agy to cancel the running turn; it is sent once.
func (t *turn) sendCancel() {
	session := t.session()
	if session == "" {
		return
	}
	t.mu.Lock()
	if t.cancelSent {
		t.mu.Unlock()
		return
	}
	t.cancelSent = true
	t.mu.Unlock()
	_ = t.conn.notify(methodCancel, cancelParams{SessionID: session})
}

func (t *turn) fail(err error) {
	t.mu.Lock()
	if t.failErr == nil {
		t.failErr = err
	}
	t.mu.Unlock()
	t.cancel()
}

func (t *turn) failed() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failErr
}

func (t *turn) latestContextUsed() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.contextUsed
}

func (t *turn) isWindowStopped() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.windowStopped
}

func (t *turn) stopWindow() {
	t.mu.Lock()
	t.windowStopped = true
	t.mu.Unlock()
}

// beginChildWait pins the turn as waiting on children when a run_command is a
// subagent wait, once per tool call.
func (t *turn) beginChildWait(u sessionUpdate) bool {
	if u.ToolCallID == "" {
		return true
	}
	t.mu.Lock()
	if t.waits[u.ToolCallID] {
		t.mu.Unlock()
		return true
	}
	name := u.Name
	if name == "" {
		name = t.toolNames[u.ToolCallID]
	}
	rawInput := u.RawInput
	if len(rawInput) == 0 || string(rawInput) == "null" {
		rawInput = t.toolInputs[u.ToolCallID]
	}
	if !waitCommand(name, rawInput) {
		t.mu.Unlock()
		return true
	}
	t.waits[u.ToolCallID] = true
	t.mu.Unlock()
	if err := t.beginTools(true); err != nil {
		t.mu.Lock()
		delete(t.waits, u.ToolCallID)
		t.mu.Unlock()
		return false
	}
	return true
}

// endChildWait releases the child-wait flag after the wait's tool call settles.
func (t *turn) endChildWait(id string) {
	t.mu.Lock()
	waiting := t.waits[id]
	delete(t.waits, id)
	t.mu.Unlock()
	if waiting {
		t.beginTools(false)
	}
}

// beginTools reports a tool rendezvous state change. A canceled wait is the
// turn ending as canceled; other errors fail the turn like a tool receipt.
func (t *turn) beginTools(waiting bool) error {
	if t.opt.BeginTools == nil {
		return nil
	}
	if err := t.opt.BeginTools(t.ctx, waiting); err != nil {
		if errors.Is(err, context.Canceled) {
			t.fail(err)
		} else {
			t.fail(&Error{Code: "turn_failed", Message: "begin Antigravity CLI tool rendezvous: " + err.Error()})
		}
		return err
	}
	return nil
}

// handleUpdate processes one session/update notification in stream order.
func (t *turn) handleUpdate(params sessionUpdateParams) {
	if t.ctx.Err() != nil {
		return
	}
	u := params.Update
	switch u.SessionUpdate {
	case "agent_message_chunk":
		var block contentBlock
		if len(u.Content) == 0 || json.Unmarshal(u.Content, &block) != nil || block.Type != "text" || block.Text == "" {
			return
		}
		t.mu.Lock()
		t.text.WriteString(block.Text)
		t.mu.Unlock()
		if t.opt.Progress != nil {
			t.opt.Progress(llm.Progress{Attempt: 1, Delta: block.Text})
		}
	case "tool_call":
		t.startTool(u)
		if !t.beginChildWait(u) {
			return
		}
	case "tool_call_update":
		if !t.beginChildWait(u) {
			return
		}
		t.handleToolUpdate(u)
	case "usage_update":
		if u.Used <= 0 {
			return
		}
		t.mu.Lock()
		t.contextUsed = u.Used
		t.contextKnown = true
		t.mu.Unlock()
	default:
		// Thought chunks, plans, available commands, mode/config/session
		// updates carry nothing this adapter reports.
	}
}

// rememberToolLocked keeps a call's latest name and input from any update.
func (t *turn) rememberToolLocked(u sessionUpdate) {
	if u.Name != "" {
		t.toolNames[u.ToolCallID] = u.Name
	}
	if len(u.RawInput) > 0 && string(u.RawInput) != "null" {
		t.toolInputs[u.ToolCallID] = u.RawInput.Clone()
	}
}

// startTool reports the call's progress line on its first pending or
// in-progress update, once per call; terminal updates report it.
func (t *turn) startTool(u sessionUpdate) {
	if u.ToolCallID == "" {
		return
	}
	t.mu.Lock()
	t.rememberToolLocked(u)
	if t.announced[u.ToolCallID] || t.recorded[u.ToolCallID] || (u.Status != "" && u.Status != "pending" && u.Status != "in_progress") {
		t.mu.Unlock()
		return
	}
	t.announced[u.ToolCallID] = true
	t.running = append(t.running, u.ToolCallID)
	name := t.toolNames[u.ToolCallID]
	rawInput := t.toolInputs[u.ToolCallID]
	t.mu.Unlock()
	if t.opt.Progress != nil {
		t.opt.Progress(llm.Progress{Attempt: 1, Delta: toolProgressLine(name, rawInput)})
	}
}

// toolProgressLine is the "› tool detail" line shown when a call starts.
func toolProgressLine(name string, rawInput jsontext.Value) string {
	line := "\n› " + name
	if detail := toolCallDetail(rawInput); detail != "" {
		line += " " + clip(detail, 80)
	}
	return line
}

// handleToolUpdate starts a call on its first non-terminal update and reports
// a terminal tool_call_update once per tool call. A terminal update commits a
// record-only antigravity_cli tool call when results are recorded.
func (t *turn) handleToolUpdate(u sessionUpdate) {
	if u.ToolCallID == "" {
		return
	}
	if u.Status != "completed" && u.Status != "failed" {
		t.startTool(u)
		return
	}
	t.mu.Lock()
	if t.recorded[u.ToolCallID] {
		t.mu.Unlock()
		t.endChildWait(u.ToolCallID)
		return
	}
	t.recorded[u.ToolCallID] = true
	t.rememberToolLocked(u)
	name := t.toolNames[u.ToolCallID]
	rawInput := t.toolInputs[u.ToolCallID]
	for i, id := range t.running {
		if id == u.ToolCallID {
			t.running = append(t.running[:i], t.running[i+1:]...)
			break
		}
	}
	t.mu.Unlock()

	if t.config.Results == nil || t.opt.Tools == nil {
		t.endChildWait(u.ToolCallID)
		return
	}

	t.config.Results.Put(u.ToolCallID, observed.Result{Content: toolOutputText(u.RawOutput, u.Content), IsError: u.Status == "failed"})

	output := make([]llm.Item, 0, 2)
	if text := t.takeText(); text != "" {
		output = append(output, t.messageItem(text))
	}
	arguments, _ := json.Marshal(observed.Arguments{Tool: name, Input: rawInput})
	output = append(output, llm.Item{
		ProviderID: ProviderID + "/" + t.session() + "/" + u.ToolCallID,
		Type:       llm.ItemToolCall,
		Data: llm.ToolCall{
			CallID:    u.ToolCallID,
			Name:      tool.AntigravityCLIName,
			Arguments: string(arguments),
		},
	})
	if _, err := t.opt.Tools(t.ctx, llm.Response{
		ID:     uuid.New().String(),
		Model:  t.request.Model.ID,
		Stop:   llm.StopComplete,
		Output: output,
	}); err != nil {
		t.config.Results.Drop(u.ToolCallID)
		t.endChildWait(u.ToolCallID)
		t.fail(&Error{Code: "turn_failed", Message: "record Antigravity CLI tool call: " + err.Error()})
		return
	}
	t.config.Results.Drop(u.ToolCallID)
	t.endChildWait(u.ToolCallID)
}

// handlePermission answers one permission request: allow selects allow_once,
// deny selects reject_once, and never an always option. A cancelled turn
// answers cancelled.
func (t *turn) handlePermission(ctx context.Context, params permissionParams) permissionResult {
	allowed, denial := t.approver.decide(ctx, params)
	if ctx.Err() != nil {
		return permissionResult{Outcome: permissionOutcome{Outcome: "cancelled"}}
	}
	if !allowed && denial != "" && t.opt.Progress != nil {
		t.opt.Progress(llm.Progress{Attempt: 1, Delta: "\n" + denial})
	}
	return permissionResult{Outcome: outcomeFor(allowed, params.Options)}
}

func (t *turn) takeText() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	text := t.text.String()
	t.text.Reset()
	return text
}

func (t *turn) messageItem(text string) llm.Item {
	return llm.Item{
		ProviderID: ProviderID + "/" + t.session() + "/" + uuid.New().String(),
		Type:       llm.ItemMessage,
		Data:       llm.Message{Role: llm.RoleAssistant, Text: text},
	}
}

// finish maps the prompt result's stop reason and usage into the final
// response, carrying only the text after the last committed batch.
func (t *turn) finish(result promptResult, duration time.Duration) (llm.Response, error) {
	var stop llm.StopReason
	switch result.StopReason {
	case "end_turn":
		stop = llm.StopComplete
	case "cancelled":
		if err := t.ctx.Err(); err != nil {
			return llm.Response{}, err
		}
		return llm.Response{}, &Error{Code: "canceled", Message: "cancelled"}
	case "max_tokens", "max_output_tokens":
		stop = llm.StopMaxOutputTokens
	default:
		return llm.Response{}, &Error{Code: "turn_failed", Message: "unexpected stopReason " + clip(result.StopReason, 200)}
	}
	output := []llm.Item{}
	if text := t.takeText(); text != "" {
		output = append(output, t.messageItem(text))
	}
	usage := usageOf(result.Usage)
	response := llm.Response{
		ID:     uuid.New().String(),
		Model:  t.request.Model.ID,
		Stop:   stop,
		Output: output,
		Usage:  usage,
	}
	t.mu.Lock()
	used, known := t.contextUsed, t.contextKnown
	t.mu.Unlock()
	micros := duration.Microseconds()
	if known && micros > 0 {
		response.Generation = &llm.GenerationStatistics{
			Model:          t.request.Model.ID,
			Tokens:         llm.ReportedTokens(usage),
			ContextTokens:  used,
			ContextKnown:   true,
			DurationMicros: micros,
			Source:         "client_clock",
		}
	}
	return response, nil
}

// usageOf maps agy's prompt token counters; absent usage is unknown, never
// zero.
func usageOf(usage *promptUsage) llm.Usage {
	if usage == nil {
		return llm.Usage{Unknown: []llm.UsageField{llm.UsageInput, llm.UsageCachedInput, llm.UsageOutput, llm.UsageReasoning}}
	}
	return llm.Usage{
		InputTokens:       usage.InputTokens,
		CachedInputTokens: usage.CachedReadTokens,
		OutputTokens:      usage.OutputTokens,
		ReasoningTokens:   usage.ThoughtTokens,
	}
}

// toolCallDetail is the line that follows a tool name in progress: the
// command line or path the tool call carries.
func toolCallDetail(raw jsontext.Value) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var fields struct {
		CommandLine string `json:"CommandLine"`
		Path        string `json:"Path"`
	}
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	if fields.CommandLine != "" {
		return fields.CommandLine
	}
	return fields.Path
}

// toolOutputText is the recorded content of a finished agy tool call. agy
// sends rawOutput as a string for some tools and as an object for others
// (read: text, run_command: {exit_code, output}, write_file: {} with a diff in
// content), so the text comes from whichever shape carries it.
func toolOutputText(raw, content jsontext.Value) string {
	if text := rawOutputText(raw); text != "" {
		return text
	}
	return toolContentText(content)
}

// rawOutputText reads rawOutput when it is a string or when it is an object
// with a text output.
func rawOutputText(raw jsontext.Value) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var object struct {
		Output string `json:"output"`
	}
	if json.Unmarshal(raw, &object) == nil {
		return object.Output
	}
	return ""
}

// toolContentText joins the text of a tool update's content blocks: a text
// block or a diff block's new text.
func toolContentText(raw jsontext.Value) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var blocks []struct {
		Type    string       `json:"type"`
		Text    string       `json:"text"`
		NewText string       `json:"newText"`
		Content contentBlock `json:"content"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, block := range blocks {
		switch {
		case block.Content.Text != "":
			parts = append(parts, block.Content.Text)
		case block.Type == "text" && block.Text != "":
			parts = append(parts, block.Text)
		case block.NewText != "":
			parts = append(parts, block.NewText)
		}
	}
	return strings.Join(parts, "\n")
}

// tail keeps the end of agy's stderr for failure messages.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 16<<10 {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-8<<10:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" && !strings.HasPrefix(line, "Warning:") {
			return clip(line, 500)
		}
	}
	return ""
}

// clip keeps one line of at most limit bytes, cut on a rune boundary.
func clip(text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, "�"))
	if len(text) <= limit {
		return text
	}
	cut := limit - len("…")
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}
