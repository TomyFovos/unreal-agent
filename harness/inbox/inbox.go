// Package inbox owns input deduplication for one session.
package inbox

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

type ID string

type InputKind string

const (
	InputExternal InputKind = "external"
	InputPeer     InputKind = "peer"
	InputControl  InputKind = "control"
	InputCrash    InputKind = "crash"
)

type Input struct {
	ID      ID
	Kind    InputKind
	Payload jsontext.Value `json:",omitzero"`
	// AnswerTo links this human message to one pending question. It travels
	// with the external input, so a retry cannot record a second answer.
	AnswerTo string `json:",omitzero"`
	// KeepQuestions is stamped by the Session writer only. A pre-upgrade
	// input used to dismiss all questions, even without an answer.
	KeepQuestions bool `json:",omitzero"`
	// Deferred records that the Coordinator queued this input for the next
	// model read boundary. Only the Coordinator sets it.
	Deferred bool `json:",omitzero"`
}

func (input Input) Validate() error {
	if input.ID == "" {
		return fmt.Errorf("input ID is empty")
	}
	if input.AnswerTo != "" && input.Kind != InputExternal {
		return fmt.Errorf("only an external input can answer a user question")
	}
	switch input.Kind {
	case InputExternal, InputCrash:
	case InputPeer:
		if _, err := input.DecodePeerMessage(); err != nil {
			return err
		}
	case InputControl:
		if _, err := input.DecodeControlMessage(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("input %q has unsupported kind %q", input.ID, input.Kind)
	}
	if input.Payload != nil && !input.Payload.IsValid() {
		return fmt.Errorf("input %q payload is not valid JSON", input.ID)
	}
	return nil
}

type ControlMode string

const (
	StopHard          ControlMode = "hard"
	StopWhenIdle      ControlMode = "when_idle"
	Heartbeat         ControlMode = "heartbeat"
	UpdateSettings    ControlMode = "settings"
	CancelOperation   ControlMode = "cancel_operation"
	DispatchOperation ControlMode = "dispatch_operation"
	// InterruptAgent ends the agent's current work, its model call and its own
	// operations, and leaves the Session waiting for the user's next input.
	// Child agents run on.
	InterruptAgent ControlMode = "interrupt"
	// CancelChildren cancels every child agent the Session started.
	CancelChildren ControlMode = "cancel_children"
)

type Settings struct {
	ReasoningEffort llm.ReasoningEffort `json:",omitzero"`
}

type ControlMessage struct {
	Mode       ControlMode
	Reason     string
	Parameters any `json:",omitzero"`
}

func (input Input) DecodeControlMessage() (ControlMessage, error) {
	if input.Kind != InputControl {
		return ControlMessage{}, fmt.Errorf("control message input has kind %q", input.Kind)
	}
	var envelope struct {
		Mode       ControlMode
		Reason     string
		Parameters jsontext.Value
	}
	if err := json.Unmarshal(input.Payload, &envelope, json.RejectUnknownMembers(true)); err != nil {
		return ControlMessage{}, fmt.Errorf("decode control message: %w", err)
	}
	request := ControlMessage{Mode: envelope.Mode, Reason: envelope.Reason}
	if request.Mode != UpdateSettings && request.Mode != CancelOperation && request.Mode != DispatchOperation && len(envelope.Parameters) != 0 {
		return ControlMessage{}, fmt.Errorf("control mode %q does not accept parameters", request.Mode)
	}
	switch request.Mode {
	case StopHard, StopWhenIdle, InterruptAgent, CancelChildren:
	case Heartbeat:
		if request.Reason == "" {
			return ControlMessage{}, fmt.Errorf("heartbeat reason is empty")
		}
	case DispatchOperation:
		var intent OperationIntent
		if err := json.Unmarshal(envelope.Parameters, &intent, json.RejectUnknownMembers(true)); err != nil || intent.OperationID == "" || intent.ToolName == "" || !intent.Spec.IsValid() {
			return ControlMessage{}, fmt.Errorf("invalid operation intent")
		}
		request.Parameters = intent
	case CancelOperation:
		var cancel CancelRequest
		if err := json.Unmarshal(envelope.Parameters, &cancel, json.RejectUnknownMembers(true)); err != nil || cancel.OperationID == "" {
			return ControlMessage{}, fmt.Errorf("invalid cancel operation parameters")
		}
		request.Parameters = cancel
	case UpdateSettings:
		var settings Settings
		if err := json.Unmarshal(envelope.Parameters, &settings, json.RejectUnknownMembers(true)); err != nil {
			return ControlMessage{}, fmt.Errorf("decode settings parameters: %w", err)
		}
		if !settings.ReasoningEffort.Valid() {
			return ControlMessage{}, fmt.Errorf("unsupported reasoning effort %q", settings.ReasoningEffort)
		}
		settings.ReasoningEffort = settings.ReasoningEffort.Normalize()
		request.Parameters = settings
	default:
		return ControlMessage{}, fmt.Errorf("unsupported control mode %q", request.Mode)
	}
	return request, nil
}

type Writer interface {
	Submit(context.Context, Input) error
}
