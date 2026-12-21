package agyagent

import (
	"encoding/json/jsontext"
)

// ACP is JSON-RPC 2.0 with one JSON object per line on stdin and stdout.
// agy's own ids are strings, so a reply echoes back the exact bytes it
// received: jsontext.Value keeps them untouched, and a numeric id can never be
// mistaken for a string one.

// The ACP agent starts after the global flags: settings come before the
// subcommand. --settings overrides the saved settings for this process only,
// so agy never spends paid AI credits and asks Unreal for every tool decision
// (design 4).
const (
	agentSettings = `{"useG1Credits":false,"toolPermission":"request-review"}`
	telemetryFlag = "--disable-telemetry"
	agentCommand  = "acp"
	stdioFlag     = "--stdio"
)

// ACP method names this adapter sends.
const (
	methodInitialize = "initialize"
	methodSessionNew = "session/new"
	// methodSessionResume continues a session agy still has. It returns the
	// session's models and modes; it replays no history. The real CLI accepts
	// it (probe 2026-12-14) and rejects an unknown session with -32603.
	methodSessionResume = "session/resume"
	methodSetModel      = "session/set_model"
	methodSetMode       = "session/set_mode"
	methodPrompt        = "session/prompt"
	methodCancel        = "session/cancel"
)

// ACP method names agy sends.
const (
	methodRequestPermission = "session/request_permission"
	methodSessionUpdate     = "session/update"
)

// rpcError is a JSON-RPC error object. agy reports a rejected session, an
// unknown model and a missing login with it.
type rpcError struct {
	Code    int            `json:"code"`
	Message string         `json:"message"`
	Data    jsontext.Value `json:"data,omitzero"`
}

// rpcMessage is one line in either direction. A request has Method and ID, a
// notification has Method only, and a response has ID with Result or Error.
type rpcMessage struct {
	JSONRPC string         `json:"jsonrpc,omitzero"`
	ID      jsontext.Value `json:"id,omitzero"`
	Method  string         `json:"method,omitzero"`
	Params  jsontext.Value `json:"params,omitzero"`
	Result  jsontext.Value `json:"result,omitzero"`
	Error   *rpcError      `json:"error,omitzero"`
}

type initializeParams struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientCapabilities clientCapabilities `json:"clientCapabilities"`
	ClientInfo         clientInfo         `json:"clientInfo"`
}

// clientCapabilities tells agy Unreal offers no filesystem and no terminal:
// the CLI reads and writes files itself and shows its own permission prompt.
type clientCapabilities struct {
	FS       fsCapabilities `json:"fs"`
	Terminal bool           `json:"terminal"`
}

type fsCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

type clientInfo struct {
	Name string `json:"name"`
}

type initializeResult struct {
	ProtocolVersion   int `json:"protocolVersion"`
	AgentCapabilities struct {
		LoadSession bool `json:"loadSession"`
	} `json:"agentCapabilities"`
	AgentInfo struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"agentInfo"`
}

// sessionMeta carries client system instructions for agy >= 1.4.0.
// _meta.antigravity.systemPrompt.append applies on session/new and each
// session/resume; a non-empty append on resume replaces the session's earlier
// append for that turn.
type sessionMeta struct {
	Antigravity antigravityMeta `json:"antigravity"`
}

type antigravityMeta struct {
	SystemPrompt systemPromptMeta `json:"systemPrompt"`
}

type systemPromptMeta struct {
	Append string `json:"append"`
}

// newSessionParams asks for a fresh agy session in the workspace.
type newSessionParams struct {
	Cwd        string      `json:"cwd"`
	McpServers []any       `json:"mcpServers"`
	Meta       sessionMeta `json:"_meta"`
}

// resumeSessionParams continues an agy session the CLI still has.
type resumeSessionParams struct {
	SessionID  string      `json:"sessionId"`
	Cwd        string      `json:"cwd"`
	McpServers []any       `json:"mcpServers"`
	Meta       sessionMeta `json:"_meta"`
}

// sessionResult is what session/new and session/resume return.
type sessionResult struct {
	SessionID string        `json:"sessionId"`
	Models    sessionModels `json:"models"`
	Modes     sessionModes  `json:"modes"`
}

type sessionModels struct {
	AvailableModels []modelInfo `json:"availableModels"`
	CurrentModelID  string      `json:"currentModelId"`
}

type modelInfo struct {
	ModelID string `json:"modelId"`
	Name    string `json:"name"`
}

type sessionModes struct {
	CurrentModeID  string     `json:"currentModeId"`
	AvailableModes []modeInfo `json:"availableModes"`
}

type modeInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type setModelParams struct {
	SessionID string `json:"sessionId"`
	ModelID   string `json:"modelId"`
}

type setModeParams struct {
	SessionID string `json:"sessionId"`
	ModeID    string `json:"modeId"`
}

type promptParams struct {
	SessionID string         `json:"sessionId"`
	Prompt    []contentBlock `json:"prompt"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type cancelParams struct {
	SessionID string `json:"sessionId"`
}

// promptResult is the response to session/prompt. agy reports the token usage
// of the turn here; nothing else in the stream carries it.
type promptResult struct {
	StopReason string       `json:"stopReason"`
	Usage      *promptUsage `json:"usage,omitzero"`
}

type promptUsage struct {
	InputTokens       int64 `json:"inputTokens"`
	OutputTokens      int64 `json:"outputTokens"`
	CachedReadTokens  int64 `json:"cachedReadTokens"`
	CachedWriteTokens int64 `json:"cachedWriteTokens"`
	ThoughtTokens     int64 `json:"thoughtTokens"`
	TotalTokens       int64 `json:"totalTokens"`
}

// sessionUpdateParams carries one session/update notification.
type sessionUpdateParams struct {
	SessionID string        `json:"sessionId"`
	Update    sessionUpdate `json:"update"`
}

// sessionUpdate is one progress notification. Content is kept as bytes: a
// message chunk carries a text block, a tool update carries an array, and the
// kinds this adapter ignores carry whatever agy sends.
type sessionUpdate struct {
	SessionUpdate string         `json:"sessionUpdate"`
	Content       jsontext.Value `json:"content,omitzero"`
	MessageID     string         `json:"messageId,omitzero"`
	ToolCallID    string         `json:"toolCallId,omitzero"`
	Title         string         `json:"title,omitzero"`
	Kind          string         `json:"kind,omitzero"`
	Status        string         `json:"status,omitzero"`
	Name          string         `json:"name,omitzero"`
	RawInput      jsontext.Value `json:"rawInput,omitzero"`
	RawOutput     jsontext.Value `json:"rawOutput,omitzero"`
	Locations     []toolLocation `json:"locations,omitzero"`
	Used          int64          `json:"used,omitzero"`
}

type toolLocation struct {
	Path string `json:"path"`
}

// toolContent is one element of a tool update's content array.
type toolContent struct {
	Content contentBlock `json:"content"`
}

// permissionParams is agy's request-review prompt: the tool call it wants to
// run and the outcomes it offers. Only allow_once and reject_once are used;
// an allow_always option is never chosen (design 6).
type permissionParams struct {
	SessionID string             `json:"sessionId"`
	Options   []permissionOption `json:"options"`
	ToolCall  toolCallPayload    `json:"toolCall"`
}

type permissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// toolCallPayload is the tool call a permission request is about.
type toolCallPayload struct {
	ToolCallID string         `json:"toolCallId"`
	Title      string         `json:"title"`
	Kind       string         `json:"kind"`
	Name       string         `json:"name"`
	Status     string         `json:"status"`
	RawInput   jsontext.Value `json:"rawInput,omitzero"`
	RawOutput  jsontext.Value `json:"rawOutput,omitzero"`
	Content    []toolContent  `json:"content,omitzero"`
	Locations  []toolLocation `json:"locations,omitzero"`
}

// permissionResult is the answer to a permission request.
type permissionResult struct {
	Outcome permissionOutcome `json:"outcome"`
}

type permissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitzero"`
}
