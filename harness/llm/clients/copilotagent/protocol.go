package copilotagent

import "encoding/json/jsontext"

// The RPCs and events Unreal uses, and only the fields it reads. Names follow
// the Copilot SDK v2.0.8 (types.go, rpc/zrpc.go, rpc/zsession_events.go) and
// the CLI 1.0.121 wire records of 2026-12-07. Unknown fields are skipped.

// protocolVersion is the only CLI protocol Unreal speaks; SDK v2.0.8 accepts
// only 4 as well.
const protocolVersion = 4

const (
	methodConnect            = "connect"
	methodAuthStatus         = "auth.getStatus"
	methodModelsList         = "models.list"
	methodQuota              = "account.getQuota"
	methodSessionCreate      = "session.create"
	methodSessionResume      = "session.resume"
	methodSessionSend        = "session.send"
	methodSessionAbort       = "session.abort"
	methodModelSwitchTo      = "session.model.switchTo"
	methodModelGetCurrent    = "session.model.getCurrent"
	methodOptionsUpdate      = "session.options.update"
	methodInstructions       = "session.instructions.getSources"
	methodPermissionAnswer   = "session.permissions.handlePendingPermissionRequest"
	methodShutdown           = "runtime.shutdown"
	notificationSessionEvent = "session.event"
	// methodHooksInvoke is the CLI's request to Unreal for one hook, sent
	// when session.create or session.resume had hooks: true.
	methodHooksInvoke = "hooks.invoke"
)

// connectParams is what the SDK and the stage-0 probe send.
type connectParams struct {
	SupportedTaskKinds []string `json:"supportedTaskKinds"`
}

func defaultConnectParams() connectParams {
	return connectParams{SupportedTaskKinds: []string{"agent", "client", "shell"}}
}

type connectResult struct {
	OK              bool    `json:"ok"`
	ProtocolVersion float64 `json:"protocolVersion"`
	Version         string  `json:"version"`
}

type authStatus struct {
	IsAuthenticated bool   `json:"isAuthenticated"`
	AuthType        string `json:"authType"`
	Host            string `json:"host"`
	Login           string `json:"login"`
	StatusMessage   string `json:"statusMessage"`
}

// modelList is the models.list result. Each model, the auto object and each
// tier are decoded on their own, so one part of an unexpected shape cannot
// hide the rest.
type modelList struct {
	Models []jsontext.Value `json:"models"`
	Auto   jsontext.Value   `json:"auto,omitzero"`
}

// autoTier is one tier of the synthetic auto model (auto.tiers[]); Copilot
// Fusion's tiers are among them.
type autoTier struct {
	ID string `json:"id"`
}

type listedModel struct {
	ID                        string            `json:"id"`
	Name                      string            `json:"name"`
	Vendor                    string            `json:"vendor"`
	Capabilities              modelCapabilities `json:"capabilities"`
	Policy                    *modelPolicy      `json:"policy"`
	Billing                   modelBilling      `json:"billing"`
	SupportedReasoningEfforts []string          `json:"supportedReasoningEfforts"`
	DefaultReasoningEffort    string            `json:"defaultReasoningEffort"`
	Utility                   bool              `json:"utility"`
}

type modelCapabilities struct {
	Type   string `json:"type"`
	Family string `json:"family"`
	Limits struct {
		MaxPromptTokens        int64 `json:"max_prompt_tokens"`
		MaxContextWindowTokens int64 `json:"max_context_window_tokens"`
		MaxOutputTokens        int64 `json:"max_output_tokens"`
	} `json:"limits"`
	// Supports mixes lists and booleans across models; it stays raw.
	Supports jsontext.Value `json:"supports,omitzero"`
}

type modelPolicy struct {
	State string `json:"state"`
}

// modelBilling prices are AI credits per batchSize tokens
// (models.listTokenPriceUnits says ai_credits).
type modelBilling struct {
	TokenPrices *struct {
		InputPrice      float64 `json:"inputPrice"`
		OutputPrice     float64 `json:"outputPrice"`
		CacheReadPrice  float64 `json:"cacheReadPrice"`
		CacheWritePrice float64 `json:"cacheWritePrice"`
		BatchSize       float64 `json:"batchSize"`
		// MaxPromptTokens is the prompt limit of the default context tier. A
		// model that prices longer prompts apart has a higher limit in its
		// capabilities, which only a session in the long tier can use.
		MaxPromptTokens int64 `json:"maxPromptTokens"`
	} `json:"tokenPrices,omitzero"`
	Promo *struct {
		DiscountPercent float64 `json:"discountPercent"`
		EndsAt          string  `json:"endsAt"`
	} `json:"promo,omitzero"`
}

// quotaResult is the account.getQuota result. The same snapshots arrive in
// each assistant.usage event.
type quotaResult struct {
	QuotaSnapshots map[string]quotaSnapshot `json:"quotaSnapshots"`
}

type quotaSnapshot struct {
	IsUnlimitedEntitlement           bool     `json:"isUnlimitedEntitlement"`
	RemainingPercentage              *float64 `json:"remainingPercentage"`
	ResetDate                        string   `json:"resetDate"`
	UsageAllowedWithExhaustedQuota   bool     `json:"usageAllowedWithExhaustedQuota"`
	OverageAllowedWithExhaustedQuota bool     `json:"overageAllowedWithExhaustedQuota"`
}

// sessionOptions are the flat session.create and session.resume parameters
// (SDK createSessionRequest and resumeSessionRequest; allowedModels is a flat
// runtime field the SDK does not declare).
type sessionOptions struct {
	SessionID             string            `json:"sessionId"`
	ClientName            string            `json:"clientName,omitzero"`
	Model                 string            `json:"model,omitzero"`
	ReasoningEffort       string            `json:"reasoningEffort,omitzero"`
	WorkingDirectory      string            `json:"workingDirectory,omitzero"`
	RequestPermission     bool              `json:"requestPermission"`
	IncludedBuiltinAgents []string          `json:"includedBuiltinAgents"` // empty: none
	ExcludedTools         []string          `json:"excludedTools,omitempty"`
	SystemMessage         *systemMessage    `json:"systemMessage,omitzero"`
	Streaming             bool              `json:"streaming"`
	DisabledMCPServers    []string          `json:"disabledMcpServers,omitempty"`
	InfiniteSessions      *infiniteSessions `json:"infiniteSessions,omitzero"`
	AllowedModels         []string          `json:"allowedModels,omitempty"`
	// Hooks makes the CLI ask Unreal through hooks.invoke around each tool
	// call. Without it no hook reaches Unreal (2026-12-07).
	Hooks bool `json:"hooks,omitzero"`
}

type systemMessage struct {
	Mode    string `json:"mode"` // "append"
	Content string `json:"content"`
}

// infiniteSessions is the CLI's own compaction. The thresholds are shares of
// the context window (0–1): at the first the CLI summarizes in the background,
// at the second it blocks the turn to summarize.
type infiniteSessions struct {
	Enabled                       bool    `json:"enabled"`
	BackgroundCompactionThreshold float64 `json:"backgroundCompactionThreshold,omitzero"`
	BufferExhaustionThreshold     float64 `json:"bufferExhaustionThreshold,omitzero"`
}

// sessionResult answers session.create and session.resume.
type sessionResult struct {
	SessionID         string     `json:"sessionId"`
	CreatedFromEvents bool       `json:"createdFromEvents"`
	ModelState        modelState `json:"modelState"`
}

// modelState is also the session.model.getCurrent result.
type modelState struct {
	ModelID         string `json:"modelId"`
	ReasoningEffort string `json:"reasoningEffort"`
}

type sessionRef struct {
	SessionID string `json:"sessionId"`
}

type sendParams struct {
	SessionID string `json:"sessionId"`
	Prompt    string `json:"prompt"`
	Mode      string `json:"mode,omitzero"` // "enqueue" or "immediate"
}

type sendResult struct {
	MessageID string `json:"messageId"`
}

type switchModelParams struct {
	SessionID       string `json:"sessionId"`
	ModelID         string `json:"modelId"`
	ReasoningEffort string `json:"reasoningEffort,omitzero"`
}

type switchModelResult struct {
	ModelID    string      `json:"modelId"`
	ModelState *modelState `json:"modelState,omitzero"`
}

type optionsUpdateParams struct {
	SessionID    string              `json:"sessionId"`
	Execution    *executionOptions   `json:"execution,omitzero"`
	Instructions *instructionOptions `json:"instructions,omitzero"`
}

// instructionOptions turns off instruction sources by their getSources id.
type instructionOptions struct {
	DisabledSources []string `json:"disabledSources"`
}

// instructionSources is the session.instructions.getSources result.
type instructionSources struct {
	Sources []instructionSource `json:"sources"`
}

// instructionSource location is "repository" for the git root and the
// folders between it and the working directory, "working-directory" for the
// working directory below the root, and user or plugin for the rest.
type instructionSource struct {
	ID       string `json:"id"`
	Location string `json:"location"`
}

type executionOptions struct {
	ContinueOnAutoMode *bool `json:"continueOnAutoMode,omitzero"`
}

type optionsUpdateResult struct {
	Success bool `json:"success"`
}

type permissionAnswerParams struct {
	SessionID string           `json:"sessionId"`
	RequestID string           `json:"requestId"`
	Result    permissionAnswer `json:"result"`
}

const (
	permissionApproveOnce = "approve-once"
	permissionReject      = "reject"
)

type permissionAnswer struct {
	Kind     string `json:"kind"`
	Feedback string `json:"feedback,omitzero"` // reaches the model with a reject
}

// sessionEventParams is the session.event notification. The CLI also sends
// session.lifecycle and host.event notifications, which Unreal skips.
type sessionEventParams struct {
	SessionID string       `json:"sessionId"`
	Event     sessionEvent `json:"event"`
}

type sessionEvent struct {
	Type      string         `json:"type"`
	Data      jsontext.Value `json:"data,omitzero"`
	ID        string         `json:"id"`
	Timestamp string         `json:"timestamp"`
	ParentID  string         `json:"parentId"`
	Ephemeral bool           `json:"ephemeral"`
}

// Event types Unreal reads; it skips the rest.
const (
	eventMessageDelta        = "assistant.message_delta"
	eventMessage             = "assistant.message"
	eventReasoningDelta      = "assistant.reasoning_delta"
	eventReasoning           = "assistant.reasoning"
	eventToolStart           = "tool.execution_start"
	eventToolComplete        = "tool.execution_complete"
	eventPermissionRequested = "permission.requested"
	eventPermissionCompleted = "permission.completed"
	eventUsage               = "assistant.usage"
	eventUsageInfo           = "session.usage_info"
	eventIdle                = "session.idle"
	eventError               = "session.error"
	eventMCPServersLoaded    = "session.mcp_servers_loaded"
	eventMCPServerStatus     = "session.mcp_server_status_changed"
	eventModelChange         = "session.model_change"
	eventCompactionComplete  = "session.compaction_complete"
	eventTruncation          = "session.truncation"
)

type messageDeltaData struct {
	MessageID    string `json:"messageId"`
	DeltaContent string `json:"deltaContent"`
}

type messageData struct {
	MessageID        string        `json:"messageId"`
	Content          string        `json:"content"`
	ToolRequests     []toolRequest `json:"toolRequests"`
	Model            string        `json:"model"`
	Phase            string        `json:"phase"`
	ParentToolCallID string        `json:"parentToolCallId"`
}

type toolRequest struct {
	ToolCallID       string         `json:"toolCallId"`
	Name             string         `json:"name"`
	Arguments        jsontext.Value `json:"arguments,omitzero"`
	IntentionSummary string         `json:"intentionSummary"`
}

type reasoningDeltaData struct {
	ReasoningID  string `json:"reasoningId"`
	DeltaContent string `json:"deltaContent"`
}

type reasoningData struct {
	ReasoningID string `json:"reasoningId"`
	Content     string `json:"content"`
}

type toolStartData struct {
	ToolCallID string         `json:"toolCallId"`
	ToolName   string         `json:"toolName"`
	Arguments  jsontext.Value `json:"arguments,omitzero"`
	Model      string         `json:"model"`
	// MCPServerName is set for a tool an MCP server provides.
	MCPServerName string `json:"mcpServerName"`
}

type toolCompleteData struct {
	ToolCallID string      `json:"toolCallId"`
	Success    bool        `json:"success"`
	Result     *toolResult `json:"result,omitzero"`
	Error      *toolError  `json:"error,omitzero"`
}

type toolResult struct {
	Content         string `json:"content"`
	DetailedContent string `json:"detailedContent"`
}

type toolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type permissionRequestedData struct {
	RequestID         string            `json:"requestId"`
	PermissionRequest permissionRequest `json:"permissionRequest"`
	// ResolvedByHook marks a request a user's permissionRequest hook already
	// decided; answering it fails (2026-12-07, with config discovery on).
	ResolvedByHook bool `json:"resolvedByHook"`
}

// permissionRequest kinds include shell, write, read, url and mcp, each with
// its own fields (SDK v2.0.8 rpc/zsession_events.go PermissionRequest*).
type permissionRequest struct {
	Kind       string `json:"kind"`
	ToolCallID string `json:"toolCallId"`
	Intention  string `json:"intention"`
	// shell
	FullCommandText string           `json:"fullCommandText"`
	Commands        []shellCommandID `json:"commands"`
	PossiblePaths   []string         `json:"possiblePaths"`
	PossibleURLs    []possibleURL    `json:"possibleUrls"`
	// write: the file and its diff
	FileName string `json:"fileName"`
	Diff     string `json:"diff"`
	// read
	Path string `json:"path"`
	// url
	URL string `json:"url"`
	// mcp, custom-tool and hook
	ServerName string `json:"serverName"`
	ToolName   string `json:"toolName"`
}

type shellCommandID struct {
	Identifier string `json:"identifier"`
	ReadOnly   bool   `json:"readOnly"`
}

type possibleURL struct {
	URL string `json:"url"`
}

// Permission results the CLI reports in permission.completed.
const (
	permissionApproved          = "approved"
	permissionDeniedByRules     = "denied-by-rules"
	permissionDeniedByExclusion = "denied-by-content-exclusion-policy"
)

type permissionCompletedData struct {
	RequestID  string `json:"requestId"`
	ToolCallID string `json:"toolCallId"`
	Result     struct {
		Kind string `json:"kind"` // approved, denied-interactively-by-user, ...
	} `json:"result"`
}

// hookParams is the hooks.invoke request. The answer is {"output": {...}};
// an answer without output decides nothing.
type hookParams struct {
	SessionID string         `json:"sessionId"`
	HookType  string         `json:"hookType"`
	Input     jsontext.Value `json:"input,omitzero"`
}

// The hooks Unreal answers; the CLI also sends sessionStart,
// userPromptSubmitted, userPromptTransformed, agentStop and sessionEnd, which
// get an answer without output.
const (
	hookPreToolUse         = "preToolUse"
	hookPostToolUse        = "postToolUse"
	hookPostToolUseFailure = "postToolUseFailure"
	hookPreMCPToolCall     = "preMcpToolCall"
)

// toolHookInput is the input of preToolUse, postToolUse and
// postToolUseFailure. toolArgs are the arguments the model gave.
type toolHookInput struct {
	ToolCallID string         `json:"toolCallId"`
	ToolName   string         `json:"toolName"`
	ToolArgs   jsontext.Value `json:"toolArgs,omitzero"`
	Cwd        string         `json:"cwd"`
	// postToolUse: what the model reads as the result
	ToolResult *hookToolResult `json:"toolResult,omitzero"`
	// postToolUseFailure: the failure message
	Error string `json:"error"`
}

type hookToolResult struct {
	TextResultForLlm string `json:"textResultForLlm"`
	ResultType       string `json:"resultType"` // success, ...
}

// hookAnswer is the hooks.invoke result.
type hookAnswer struct {
	Output any `json:"output,omitzero"`
}

// preToolUseOutput answers preToolUse. Leaving permissionDecision empty lets
// the CLI ask Unreal through permission.requested; "allow" would skip that
// and the CLI's own rules, so Unreal never sends it. modifiedArgs replaces
// the arguments the tool runs with and the permission request shows.
type preToolUseOutput struct {
	PermissionDecision       string         `json:"permissionDecision,omitzero"` // "deny"
	PermissionDecisionReason string         `json:"permissionDecisionReason,omitzero"`
	ModifiedArgs             jsontext.Value `json:"modifiedArgs,omitzero"`
}

// postToolUseOutput adds text after the tool's result in the CLI's
// conversation; it stays there after a resume (2026-12-07).
type postToolUseOutput struct {
	AdditionalContext string `json:"additionalContext,omitzero"`
}

// usageData is one model call. copilotUsage.totalNanoAiu is the billed amount
// (10^9 nano-AIU make one AI credit); cost is not.
type usageData struct {
	Model              string                   `json:"model"`
	ResponseModel      string                   `json:"responseModel"`
	IsAuto             bool                     `json:"isAuto"`
	InputTokens        int64                    `json:"inputTokens"`
	OutputTokens       int64                    `json:"outputTokens"`
	CacheReadTokens    int64                    `json:"cacheReadTokens"`
	CacheWriteTokens   int64                    `json:"cacheWriteTokens"`
	ReasoningTokens    *int64                   `json:"reasoningTokens"`
	Initiator          string                   `json:"initiator"` // user or agent
	Duration           *float64                 `json:"duration"`  // milliseconds, including the first token's wait
	TimeToFirstTokenMs float64                  `json:"timeToFirstTokenMs"`
	AICreditsStatus    string                   `json:"aiCreditsStatus"`
	CopilotUsage       *copilotUsage            `json:"copilotUsage,omitzero"`
	QuotaSnapshots     map[string]quotaSnapshot `json:"quotaSnapshots"`
}

type copilotUsage struct {
	TotalNanoAiu float64 `json:"totalNanoAiu"`
}

type usageInfoData struct {
	TokenLimit            int64 `json:"tokenLimit"`
	CurrentTokens         int64 `json:"currentTokens"`
	SystemTokens          int64 `json:"systemTokens"`
	ToolDefinitionsTokens int64 `json:"toolDefinitionsTokens"`
	ConversationTokens    int64 `json:"conversationTokens"`
}

type idleData struct {
	Aborted bool `json:"aborted"`
}

// errorData errorType is authentication, authorization, policy, quota,
// rate_limit, context_limit or query; a model's context length error came as
// query with providerErrorCode context_length_exceeded.
type errorData struct {
	ErrorType         string `json:"errorType"`
	ErrorCode         string `json:"errorCode"`
	Message           string `json:"message"`
	StatusCode        int64  `json:"statusCode"`
	ProviderErrorCode string `json:"providerErrorCode"`
}

type mcpServersLoadedData struct {
	Servers []mcpServer `json:"servers"`
}

// mcpServer status is connected, pending, disabled, failed, ...
type mcpServer struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Source string `json:"source"`
}

type mcpServerStatusData struct {
	ServerName string `json:"serverName"`
	Status     string `json:"status"`
}

// modelChangeData source is automatic for the CLI's own switch; cause names
// why (rate_limit_auto_switch, auto_mode_recovery, refusal_fallback).
type modelChangeData struct {
	NewModel        string `json:"newModel"`
	PreviousModel   string `json:"previousModel"`
	ReasoningEffort string `json:"reasoningEffort"`
	Source          string `json:"source"`
	Cause           string `json:"cause"`
}

// compactionCompleteData is session.compaction_complete: the CLI replaced
// earlier messages with its summary. postCompactionTokens is not read: it
// came out larger than preCompactionTokens in all four logs (an estimate,
// 2026-12-07). summaryContent is the summary itself and is never kept.
// session.compaction_start and session.compaction_summarized come before it
// and change nothing yet.
type compactionCompleteData struct {
	Success             bool   `json:"success"`
	Outcome             string `json:"outcome"`   // applied
	Execution           string `json:"execution"` // background or turn_blocking
	MessagesRemoved     int64  `json:"messagesRemoved"`
	PreCompactionTokens int64  `json:"preCompactionTokens"`
	TokenLimit          int64  `json:"tokenLimit"`
}

// truncationData is session.truncation: the CLI dropped its oldest messages,
// after a summary (with its compactionAttemptId) or alone.
type truncationData struct {
	TokenLimit                      int64  `json:"tokenLimit"`
	MessagesRemovedDuringTruncation int64  `json:"messagesRemovedDuringTruncation"`
	TokensRemovedDuringTruncation   int64  `json:"tokensRemovedDuringTruncation"`
	CompactionAttemptID             string `json:"compactionAttemptId"`
}
