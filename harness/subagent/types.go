// Package subagent composes separate agent processes using durable operations
// and parent-child Inbox channels. It does not own another scheduler or task DB.
package subagent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/projectinstructions"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
	"github.com/unreallabsai/unreal-agent/harness/subagent/machinecheck"
	"io"
	"path/filepath"
	"strings"
	"time"
)

const PlanType operation.RemoteJobPlanType = "subagent"
const PlanVersion operation.RemoteJobPlanVersion = 1

// Template is resolved by the Host, not supplied by model arguments. Runtime is
// non-secret versioned provider/profile selection and configuration references.
type Template struct {
	// Frozen selection metadata, separate from the execution role and layer.
	PurposeID           string            `json:",omitzero"`
	PurposeRevision     uint64            `json:",omitzero"`
	PurposeChoice       *PurposeCandidate `json:",omitzero"`
	PurposeMaxActive    int               `json:",omitzero"`
	PurposeMaxPerParent int               `json:",omitzero"`
	// Consulted only during fresh runtime resolution. Retrying a queued or
	// resumed job must not select another candidate.
	PurposeFallbacks []PurposeCandidate `json:"-"`
	nextChoice       *PurposeCandidate
	// Layer is the role resolved at start, independent of the template name.
	Layer                  string `json:",omitzero"`
	Workspace              string
	MutationStateDirectory string `json:",omitzero"`
	Runtime                jsontext.Value
	// Policy is the child's ceiling. With permission modes the child follows
	// its parent's mode: Baseline is what it may do in Read Only and without
	// approval in Ask, Policy what Full Access and approvals allow.
	Policy   permission.Config
	Baseline *permission.Config `json:",omitzero"`
	// Default is the runtime a start without one uses, instead of the
	// parent's current selection.
	Default *RuntimeRequest `json:",omitzero"`
	// Subagents are the workers this child may start itself: one level.
	Subagents map[string]Template `json:",omitzero"`
}
type Plan struct {
	WorkID        string `json:",omitzero"`
	Version       uint32
	Action        string
	Rework        uint64 `json:",omitzero"`
	ParentID      session.ID
	ChildID       session.ID `json:",omitzero"`
	Template      string     `json:",omitzero"`
	Configuration *Template  `json:",omitzero"`
	// VersionNotes are the model-version lines the start's resolver recorded
	// on the parent Session (Job 4, sections 4-a/5): a rewritten superseded
	// model, a superseded model kept under "all", or a missing configured
	// worker model. They travel with the
	// canonical start Operation so the CLI start output and a later replay
	// show the same line without reading history again. Older plans simply
	// have none.
	VersionNotes []ModelVersionNote         `json:",omitzero"`
	Handle       operation.ID               `json:",omitzero"`
	Text         string                     `json:",omitzero"`
	Brief        BriefFields                `json:",omitzero"`
	Result       *sessionstore.FinishResult `json:",omitzero"`
	RuntimeBound bool                       `json:",omitzero"`
	// RuntimeOverride records the original start arguments for stable retries.
	// Older unbound plans record only a template's model or effort override.
	RuntimeOverride *RuntimeRequest `json:",omitzero"`
	// Progress marks a parent message that waits for the parent's next turn.
	Progress bool `json:",omitzero"`
	// Request and Allow answer a child's approval request.
	Request string `json:",omitzero"`
	Allow   bool   `json:",omitzero"`
	Review  string `json:",omitzero"`
	// Notify tells the parent when the child ends, as a message that wakes
	// it. A child started without a tool call (the subagent command) has no
	// tool result to do that.
	Notify       bool `json:",omitzero"`
	UsageReceipt bool `json:",omitzero"`
	InspectAll   bool `json:",omitzero"`
	PlannedCount int  `json:",omitzero"`
	WaitSeconds  int  `json:",omitzero"`
}
type ChildConfig struct {
	PurposeID              string `json:",omitzero"`
	PurposeRevision        uint64 `json:",omitzero"`
	Version                uint32
	ParentID               session.ID
	Template               string `json:",omitzero"`
	Layer                  string `json:",omitzero"`
	ChildID                session.ID
	OperationID            operation.ID
	SessionDirectory       string
	Workspace              string
	Runtime                jsontext.Value
	Policy                 permission.Config
	ReadyID                inbox.ID
	Task                   string
	Brief                  *DelegationBrief              `json:",omitzero"`
	MutationStateDirectory string                        `json:",omitzero"`
	ProjectInstructions    *projectinstructions.Snapshot `json:",omitzero"`
	Baseline               *permission.Config            `json:",omitzero"`
	Subagents              map[string]Template           `json:",omitzero"`
	// A text-only child completes from a canonical model response, without a
	// synthetic tool call. ProviderProcess authorizes only its isolated CLI.
	TextOnly        bool `json:",omitzero"`
	ProviderProcess bool `json:",omitzero"`
}
type Handle struct {
	Version       uint32
	ParentID      session.ID
	ChildID       session.ID
	OperationID   operation.ID
	Finish        *sessionstore.FinishRecord `json:",omitzero"`
	FinishLocator record.Locator             `json:",omitzero"`
	Brief         *DelegationBrief           `json:",omitzero"`
	QueuedAhead   *int                       `json:",omitzero"` // initial position, even after starting
	Started       bool                       `json:",omitzero"`
	UsageAtStart  []string                   `json:",omitzero"`
	// Approvals are the child's requests waiting for this parent (U17).
	Approvals []Approval `json:",omitzero"`
	// CheckStart is the work root before the child's process started. It is
	// recorded once and kept across restarts, so the check at the end compares
	// against the state the child actually began from.
	CheckStart *machinecheck.Start `json:",omitzero"`
	// Check is what the harness found when the child finished: whether its
	// work stayed inside the allowed paths, what it committed, and how the
	// check command ended. It is kept so "subagent show" can report it.
	Check *machinecheck.Result `json:",omitzero"`
}

// ModelVersionNote is one model-version line recorded for a child start
// (Job 4, sections 4-a/5). Text is the rendered line the CLI start output
// prints verbatim; the structured fields are the same facts the parent
// Session's model_version_rewrite / model_version_old activity records carry.
type ModelVersionNote struct {
	Kind        string // model version or unavailable role notice
	Text        string // rendered one-line notice
	Source      string `json:",omitzero"` // "role worker", "template worker-high", "inherited", "role worker (lead)"
	Provider    string `json:",omitzero"`
	FromModel   string `json:",omitzero"` // rewrite: original ID
	ToModel     string `json:",omitzero"` // rewrite: newest ID
	UsedID      string `json:",omitzero"` // old: model actually used
	LatestModel string `json:",omitzero"` // old: newest ID it is behind
	FromEffort  string `json:",omitzero"`
	ToEffort    string `json:",omitzero"`
	FromFast    *bool  `json:",omitzero"`
	ToFast      *bool  `json:",omitzero"`
	Handle      string `json:",omitzero"` // child start Operation ID (handle)
	Template    string `json:",omitzero"`
}

// VersionRewriteRecord builds the parent-Session activity record for a
// rewrite note.
func (n ModelVersionNote) VersionRewriteRecord() llm.ActivityRecord {
	return llm.ActivityRecord{
		Kind:      llm.ActivityModelVersionRewrite,
		StartedAt: time.Now().UTC(),
		Template:  n.Template,
		Provider:  n.Provider,
		Model:     n.ToModel,
		Effort:    n.ToEffort,
		Reason:    n.Text,
		VersionRewrite: &llm.ModelVersionRewrite{
			Source: n.Source, Handle: n.Handle, Provider: n.Provider,
			FromModel: n.FromModel, ToModel: n.ToModel,
			FromEffort: n.FromEffort, ToEffort: n.ToEffort,
			FromFast: n.FromFast, ToFast: n.ToFast,
			Template: n.Template, UsedModel: n.UsedModel(), LatestModel: n.LatestModel,
			// (rewrite: UsedModel is the model actually used, i.e. ToModel)
		},
	}
}

// VersionOldRecord builds the parent-Session activity record for an "old
// version kept" note.
func (n ModelVersionNote) VersionOldRecord() llm.ActivityRecord {
	return llm.ActivityRecord{
		Kind:      llm.ActivityModelVersionOld,
		StartedAt: time.Now().UTC(),
		Template:  n.Template,
		Provider:  n.Provider,
		Model:     n.UsedID,
		Reason:    n.Text,
		VersionOld: &llm.ModelVersionOld{
			Handle: n.Handle, Source: n.Source, Provider: n.Provider,
			UsedModel: n.UsedID, LatestModel: n.LatestModel, Template: n.Template,
		},
	}
}

// UsedModel is the model the child actually runs for this note.
func (n ModelVersionNote) UsedModel() string {
	if n.Kind == llm.ActivityModelVersionOld {
		return n.UsedID
	}
	return n.ToModel
}

// VersionNotesFromContext returns the accumulated notes a resolver recorded
// for this start, together with a recorder that appends one.
func VersionNotesFromContext(ctx context.Context) (*VersionNoteSink, bool) {
	s, ok := ctx.Value(versionNoteSinkKey{}).(*VersionNoteSink)
	return s, ok && s != nil
}

type versionNoteSinkKey struct{}

// VersionNoteSink collects the notes of one start. The resolver records into
// it; StartChildWithBrief copies the collected notes into the start Plan.
type VersionNoteSink struct {
	notes []ModelVersionNote
	seen  map[string]bool
}

func NewVersionNoteSink() *VersionNoteSink { return &VersionNoteSink{seen: map[string]bool{}} }

func WithVersionNoteSink(ctx context.Context, s *VersionNoteSink) context.Context {
	return context.WithValue(ctx, versionNoteSinkKey{}, s)
}

// Add appends n unless an identical note (kind, source, from/to, used/latest,
// handle) was already recorded for this start.
func (s *VersionNoteSink) Add(n ModelVersionNote) {
	key := strings.Join([]string{n.Kind, n.Source, n.Provider, n.FromModel, n.ToModel, n.UsedID, n.LatestModel, n.Handle, n.Template}, "\x00")
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	if s.seen[key] {
		return
	}
	s.seen[key] = true
	s.notes = append(s.notes, n)
}

func (s *VersionNoteSink) Notes() []ModelVersionNote {
	return append([]ModelVersionNote(nil), s.notes...)
}

// Approval is a child's request for its parent agent to decide (U17).
type Approval struct {
	ID    string
	Tool  string `json:",omitzero"`
	Scope string `json:",omitzero"`
	Allow bool   `json:",omitzero"`
}
type Sender func(context.Context, inbox.Input) (host.Receipt, error)

// ChildLink is what a child runtime gets from its live parent besides the
// recorded configuration: the channel back and the parent's current
// permission mode and context policy.
type ChildLink struct {
	Continuation      *inbox.Input
	Send              Sender
	Mode              permission.Mode
	ContextFile       *contextengine.ConfigFile
	ContextRole       string
	TreeRoot          session.ID
	MaxActiveChildren int
}
type ChildFactory func(context.Context, ChildConfig, ChildLink) (*host.Session, io.Closer, error)

func ChildID(parent session.ID, id operation.ID) session.ID {
	return identity.ChildID(parent, id)
}
func (p Plan) Validate() error {
	if p.Version != 1 || p.ParentID == "" || len(p.Text) > 32768 {
		return fmt.Errorf("invalid subagent plan")
	}
	if p.PlannedCount < 0 || (p.PlannedCount != 0 && p.Action != "purposes") {
		return fmt.Errorf("planned_count applies only to purpose discovery")
	}
	switch p.Action {
	case "start":
		if p.Brief.BudgetSteps < 0 {
			return fmt.Errorf("budget_steps must be nonnegative")
		}
		if err := p.Brief.MachineCheck.Validate(); err != nil {
			return err
		}
		if p.Template == "" || p.Configuration == nil || !filepath.IsAbs(p.Configuration.Workspace) || !p.Configuration.Runtime.IsValid() {
			return fmt.Errorf("invalid child configuration")
		}
		cfg := p.Configuration
		if cfg.PurposeMaxActive < 0 || cfg.PurposeMaxPerParent < 0 ||
			cfg.PurposeID == "" && (cfg.PurposeMaxActive != 0 || cfg.PurposeMaxPerParent != 0) {
			return fmt.Errorf("invalid child purpose limits")
		}
	case "continue":
		if p.Handle == "" || p.Rework == 0 || strings.TrimSpace(p.Text) == "" || p.Configuration != nil || p.Template != "" || p.RuntimeOverride != nil {
			return fmt.Errorf("continue requires an ended child and instructions, not a new configuration")
		}
	case "show":
		if p.Handle == "" {
			return fmt.Errorf("child operation handle is required")
		}
	case "list", "purposes", "providers":
	case "wait":
		if p.WaitSeconds < 0 {
			return fmt.Errorf("timeout_seconds must be nonnegative")
		}
	case "send", "cancel":
		if p.Handle == "" {
			return fmt.Errorf("child operation handle is required")
		}
	case "approve":
		if p.Handle == "" || p.Request == "" || len(p.Request) > 256 {
			return fmt.Errorf("child operation handle and request are required")
		}
	case "review":
		if p.Handle == "" || p.Review != "accept" && p.Review != "reject" {
			return fmt.Errorf("child handle and accept/reject assessment are required")
		}
	case "parent":
		if p.Text == "" {
			return fmt.Errorf("empty parent message")
		}
	case "finish":
		if p.Result == nil {
			return fmt.Errorf("Finish result is required")
		}
		return p.Result.Validate()
	default:
		return fmt.Errorf("unsupported subagent action")
	}
	return nil
}
func NewSpec(plan Plan) (operation.Spec, error) {
	if err := plan.Validate(); err != nil {
		return operation.Spec{}, err
	}
	data, err := json.Marshal(plan)
	if err != nil {
		return operation.Spec{}, err
	}
	return operation.NewRemoteJobSpec(operation.RemoteJobPlan{Type: PlanType, Version: PlanVersion, Data: data})
}
func DecodePlan(op operation.Operation) (Plan, error) {
	state, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return Plan{}, err
	}
	return decodePlan(op.ID, state.Plan)
}

func decodePlan(op operation.ID, plan operation.RemoteJobPlan) (Plan, error) {
	if plan.Type != PlanType || plan.Version != PlanVersion {
		return Plan{}, operation.ErrUnsupported
	}
	var p Plan
	if err := json.Unmarshal(plan.Data, &p, json.RejectUnknownMembers(true)); err != nil {
		return p, fmt.Errorf("invalid subagent plan encoding")
	}
	if err := p.Validate(); err != nil {
		return p, err
	}
	if p.Action == "start" || p.Action == "continue" {
		id := ChildID(p.ParentID, p.ChildHandle(op))
		if p.ChildID != "" && p.ChildID != id {
			return p, fmt.Errorf("child identity mismatch")
		}
		p.ChildID = id
	}
	return p, nil
}

// ChildHandle is stable even though each continuation owns its own receipt.
func (p Plan) ChildHandle(id operation.ID) operation.ID {
	if p.Action == "continue" {
		return p.Handle
	}
	return id
}

func DecodeHandle(op operation.Operation) (Handle, error) {
	s, err := operation.DecodeRemoteJobState(op)
	if err != nil {
		return Handle{}, err
	}
	var h Handle
	err = json.Unmarshal(s.Handle, &h, json.RejectUnknownMembers(true))
	id := op.ID
	if h.OperationID != id {
		if plan, e := decodePlan(op.ID, s.Plan); e == nil && plan.Action == "continue" && plan.ParentID == h.ParentID {
			id = plan.Handle
		}
	}
	if err != nil || h.Version != 1 || h.OperationID != id || h.ParentID == "" || h.ChildID != ChildID(h.ParentID, id) {
		return Handle{}, fmt.Errorf("invalid subagent handle")
	}
	if h.Finish != nil {
		err = h.Finish.Validate()
	}
	return h, err
}
func (c ChildConfig) Validate() error {
	if c.Version != 1 || c.ParentID == "" || c.ChildID != ChildID(c.ParentID, c.OperationID) || c.OperationID == "" || c.ReadyID != inbox.ID("ready:"+string(c.OperationID)) || !filepath.IsAbs(c.SessionDirectory) || !filepath.IsAbs(c.Workspace) || !c.Runtime.IsValid() || (c.Task == "" && c.Brief == nil) || len(c.Task) > 32768 {
		return fmt.Errorf("invalid child handshake configuration")
	}
	if c.MutationStateDirectory != "" && !filepath.IsAbs(c.MutationStateDirectory) {
		return fmt.Errorf("child mutation state directory must be absolute")
	}
	if c.ProjectInstructions != nil {
		if err := c.ProjectInstructions.Validate(); err != nil {
			return err
		}
	}
	// This implementation offers bounded built-in file/network executors, not an
	// arbitrary subprocess sandbox. No child can request ambient capabilities.
	canFinish := false
	for _, name := range c.Policy.Tools {
		if name == "Finish" {
			canFinish = true
		}
	}
	if !canFinish && !c.TextOnly {
		return fmt.Errorf("child policy must enable Finish")
	}
	if c.TextOnly || c.ProviderProcess {
		s := sessionstore.SelectionFromConfiguration(c.Runtime)
		if s == nil || s.Provider != "claude-code" || !c.ProviderProcess {
			return fmt.Errorf("invalid text-only child transport")
		}
		if c.TextOnly == sessionstore.ToolBridgeEnabledFromConfiguration(c.Runtime) {
			return fmt.Errorf("child transport capability disagrees with runtime")
		}
	}
	// Children are workers: they run commands within their policy (D1).
	return ValidateWorkers(c.Subagents)
}

// ValidateWorkers checks the templates a child may start: workers that start
// no children of their own. Legacy efforts are read through their max alias.
func ValidateWorkers(templates map[string]Template) error {
	for name, t := range templates {
		if name == "" || len(name) > 128 {
			return fmt.Errorf("invalid worker template name")
		}
		if len(t.Subagents) != 0 {
			return fmt.Errorf("worker template %q cannot start children", name)
		}
		s := sessionstore.SelectionFromConfiguration(t.Runtime)
		if s == nil {
			return fmt.Errorf("worker template %q has no readable runtime", name)
		}
	}
	return nil
}
func (l ChildLink) InitialInputs(c ChildConfig) []inbox.Input {
	inputs := []inbox.Input{c.InitialInput()}
	if l.Continuation != nil {
		inputs = append(inputs, *l.Continuation)
	}
	return inputs
}

func (c ChildConfig) InitialInput() inbox.Input {
	text := c.Task
	if c.Brief != nil {
		text = c.Brief.Render(c.Task)
	}
	data, _ := json.Marshal(inbox.PeerMessage{Version: 1, Sender: string(c.ParentID), Target: string(c.ChildID), Handle: string(c.OperationID), Kind: "message", Text: text})
	return inbox.Input{ID: inbox.ID(inbox.TaskInputPrefix + string(c.OperationID)), Kind: inbox.InputPeer, Payload: data}
}

func (p Plan) Title() string {
	if strings.TrimSpace(p.Brief.Title) != "" {
		return p.Brief.Title
	}
	return p.Text
}
