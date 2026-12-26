// Package tool defines model-visible tool selection and pure translation
// between model tool calls and durable operations.
package tool

import (
	"encoding/json/jsontext"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

type CallStatus struct {
	Denial         *permission.Error `json:",omitzero"`
	Error          string
	ErrorTruncated bool           `json:",omitzero"`
	OriginalError  []byte         `json:",omitzero"`
	WaitingFor     []operation.ID `json:",omitzero"`
	// These IDs link a provisional answer and any later withdrawal to
	// the original operation. Only the live Host can issue a permit.
	WithdrawnApproval operation.ID    `json:",omitzero"`
	AwaitingApproval  operation.ID    `json:",omitzero"`
	AcceptedResult    *llm.ToolResult `json:",omitzero"`
}

// Context is turn-local and coordinator-owned. Submit allocates an ID and
// records inert data without performing I/O or handing work to another queue.
type Context interface {
	Submit(operation.Spec) operation.ID
}

type ResultTranslator interface {
	TranslateResult(string, CallStatus, []operation.Operation) (llm.ToolResult, error)
}

// AcceptanceTranslator can acknowledge a durable background Operation before
// it ends. The Coordinator persists that result once for replay.
type AcceptanceTranslator interface {
	AcceptedResult(string, operation.Operation) (*llm.ToolResult, error)
}

// ResultFailureClassifier optionally interprets a tool's typed terminal receipt.
// A completed Operation may still report unsuccessful work (for example an edit
// with no matching text). This derived observation does not rewrite its status.
type ResultFailureClassifier interface {
	ResultFailed(CallStatus, []operation.Operation) bool
}

type Translator interface {
	ResultTranslator
	Translate(Context, llm.ToolCall) CallStatus
}

type Definition struct {
	Tool     llm.Tool
	Metadata jsontext.Value
}

type RegistrationID = uuid.UUID

type Registry interface {
	StaticDefinitions() []Definition
	Resolve(string) (Translator, bool)
	RegisterSkill(Skill) (RegistrationID, error)
	UnregisterSkill(RegistrationID)
	Skills() []Skill
}

type Skill struct {
	Name        string
	Description string
	Path        string
}
