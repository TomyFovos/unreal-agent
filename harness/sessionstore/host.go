package sessionstore

import (
	"encoding/json/jsontext"
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/projectinstructions"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"time"
)

// HostRecord is canonical configuration, completion of a persisted stop, or
// the project instructions a session was created with. It carries no
// credential values or runtime handles.
type HostRecord struct {
	Version             uint32
	Kind                string
	Configuration       jsontext.Value                `json:",omitzero"`
	Finish              *FinishRecord                 `json:",omitzero"`
	Inputs              []inbox.ID                    `json:",omitzero"`
	ProjectInstructions *projectinstructions.Snapshot `json:",omitzero"`
	Context             *ContextRecord                `json:",omitzero"`
	Selection           *RuntimeSelection             `json:",omitzero"`
	Activity            *llm.ActivityRecord           `json:",omitzero"`
	End                 *EndRecord                    `json:",omitzero"`
	ChildReview         *ChildReview                  `json:",omitzero"`
	Artifact            *ArtifactRecord               `json:",omitzero"`
	Approval            *permission.Approval          `json:",omitzero"`
	Reply               *Reply                        `json:",omitzero"`
}

const HostChildReview = "child_review"
const HostApproval = "approval"

// ChildReview is a parent's optional assessment. It never changes the child's
// outcome, permissions or scheduling. InputID makes transport retries idempotent.
// By is empty for the parent and "harness" for the check that accepted a
// child's work without waking the parent.
type ChildReview struct {
	InputID  inbox.ID
	Handle   string
	ChildID  string
	Decision string
	By       string `json:",omitzero"`
	Reason   string `json:",omitzero"`
}

// ReviewByHarness marks an assessment the harness recorded itself.
const ReviewByHarness = "harness"

const HostReply = "reply"

// ReplyClassAnswer is a reply-path answer to the user's question.
const ReplyClassAnswer = "answer"

// ReplyClassForward is a request the reply path passed to the working path.
const ReplyClassForward = "forward"

// ReplyClassStopMain stops only the coordinator's current work.
const ReplyClassStopMain = "stop:main"

// ReplyClassStopMainSub stops the coordinator and its children.
const ReplyClassStopMainSub = "stop:main+sub"

// Reply is one completed forked reply to a deferred user input. It is written
// only after the reply path produced an answer; a failed reply path writes
// nothing and the working path reads the input as usual. InputID ties the
// record to the user input it answered. Class is one of answer, forward,
// stop:main or stop:main+sub. Text is the answer shown to the user, without
// the classification tag line. FirstTextMS is the forked call's time to its
// first text, TotalMS its whole duration, and Usage whatever the provider
// reported (nil when it reported nothing).
type Reply struct {
	InputID     inbox.ID
	Class       string
	Text        string
	Model       string              `json:",omitzero"`
	Effort      llm.ReasoningEffort `json:",omitzero"`
	FirstTextMS int64               `json:",omitzero"`
	TotalMS     int64               `json:",omitzero"`
	Usage       *llm.Usage          `json:",omitzero"`
}

const HostEnded = "ended"

// EndRecord records loss of an executor without inventing a model Finish.
// EndedAt is the last canonical child timestamp, not the time of discovery.
type EndRecord struct {
	EndedBy string    `json:"ended_by"`
	EndedAt time.Time `json:"ended_at"`
}

const HostProjectInstructions = "project_instructions"

const ItemHostRecord ItemKind = "host_record"

func (r HostRecord) Validate() error {
	if r.Version != 1 {
		return fmt.Errorf("unsupported host record version %d", r.Version)
	}
	if r.ChildReview != nil && r.Kind != HostChildReview {
		return fmt.Errorf("unexpected child review")
	}
	if r.Artifact != nil && r.Kind != HostArtifact {
		return fmt.Errorf("unexpected artifact record")
	}
	if r.Kind != HostProjectInstructions && r.ProjectInstructions != nil {
		return fmt.Errorf("host record %q carries project instructions", r.Kind)
	}
	if r.Kind != HostRuntimeSelection && r.Kind != HostRuntimeApplied && r.Selection != nil {
		return fmt.Errorf("unexpected runtime selection")
	}
	switch r.Kind {
	case HostApproval:
		if r.Approval == nil || r.Approval.Request.ID == "" || r.Approval.Request.Tool == "" {
			return fmt.Errorf("invalid approval record")
		}
		return nil
	case HostArtifact:
		if r.Artifact == nil {
			return fmt.Errorf("missing artifact record")
		}
		return r.Artifact.Validate()
	case HostChildReview:
		v := r.ChildReview
		if v == nil || v.InputID == "" || v.Handle == "" || v.ChildID == "" || (v.Decision != "accept" && v.Decision != "reject") || (v.By != "" && v.By != ReviewByHarness) {
			return fmt.Errorf("invalid child review")
		}
		return nil
	case HostReply:
		v := r.Reply
		if v == nil || v.InputID == "" {
			return fmt.Errorf("invalid reply")
		}
		switch v.Class {
		case ReplyClassAnswer, ReplyClassForward, ReplyClassStopMain, ReplyClassStopMainSub:
		default:
			return fmt.Errorf("invalid reply class %q", v.Class)
		}
		return nil
	case HostEnded:
		if r.End == nil || r.End.EndedBy != "host_restart" || r.End.EndedAt.IsZero() {
			return fmt.Errorf("invalid executor end record")
		}
		return nil
	case HostActivity:
		return nil
	case HostContext:
		return nil
	case "model_conversation_epoch", "model_request_failure":
		// Retired Native records carry no current execution or scheduling policy.
		return nil
	case HostRuntimeSelection, HostRuntimeApplied:
		if r.Selection == nil || r.Selection.Revision == 0 || r.Selection.RequestID == "" || len(r.Configuration) != 0 || r.Finish != nil || len(r.Inputs) != 0 || r.ProjectInstructions != nil {
			return fmt.Errorf("invalid runtime selection record")
		}
		return r.Selection.Validate()
	case HostProjectInstructions:
		if r.ProjectInstructions == nil || len(r.Configuration) != 0 || len(r.Inputs) != 0 || r.Finish != nil {
			return fmt.Errorf("invalid project instructions record")
		}
		if err := r.ProjectInstructions.Validate(); err != nil {
			return err
		}
	case "finish":
		if r.Finish == nil || len(r.Configuration) != 0 || len(r.Inputs) != 0 {
			return fmt.Errorf("invalid finish record")
		}
		return r.Finish.Validate()
	case "configuration":
		if len(r.Configuration) == 0 || !r.Configuration.IsValid() || len(r.Inputs) != 0 || r.Finish != nil {
			return fmt.Errorf("invalid host configuration record")
		}
	case "stop_complete":
		if len(r.Inputs) == 0 || len(r.Configuration) != 0 || r.Finish != nil {
			return fmt.Errorf("invalid stop completion")
		}
		for _, id := range r.Inputs {
			if id == "" {
				return fmt.Errorf("empty stop input ID")
			}
		}
	default:
		return fmt.Errorf("unsupported host record kind %q", r.Kind)
	}
	return nil
}

const HostContext = "context"
const HostActivity = "activity"
const (
	ContextWindowStart           = "window_start"
	ContextWindowBoundary        = "window_boundary"
	ContextWindowFallback        = "window_fallback"
	ContextPolicyChanged         = "context_policy"
	ContextSelectionContinuation = "selection_continuation"
	ContextConversationBinding   = "provider_conversation_binding"
	WindowFitExcerpted           = "excerpted"
	WindowCauseMidTurn           = "mid_turn"
	WindowCauseSelectionChange   = "selection_change"
	WindowFallbackL2OverBudget   = "l2_over_budget"
)

// ContextRecord logs a model view change; original evidence is never replaced.
// Unit IDs are deterministic insertion identities reconstructed by canonical replay.
type ContextRecord struct {
	Window              *WindowBoundary           `json:",omitzero"`
	Policy              *ContextPolicies          `json:",omitzero"`
	Generation          *llm.GenerationStatistics `json:",omitzero"` // historical Unreal summary generation
	RecordRead          *RecordRead               `json:",omitzero"`
	Conversation        *llm.ConversationRecord   `json:",omitzero"`
	ConversationBinding *llm.ConversationBinding  `json:",omitzero"`
	Header              string                    `json:",omitzero"`
	Usage               *llm.Usage                `json:",omitzero"`
	Kind                string
	UnitID              string              `json:",omitzero"`
	Projections         []ContextProjection `json:",omitzero"`
	Retained            []string            `json:",omitzero"` // required units before the cut
	PrunedTokens        int64               `json:",omitzero"` // estimated net input tokens removed at this boundary
	From, Through       string              `json:",omitzero"`
	Items               []llm.Item          `json:",omitzero"`
	Text                string              `json:",omitzero"`
	Provider, Model     string              `json:",omitzero"`
}

// ContextPolicies is the effective sizing policy committed before a Session
// uses it. It contains no runtime identities, paths or credentials.
type ContextPolicies struct {
	Role    string `json:",omitzero"` // the child role whose effective routes are recorded
	Default WindowPolicy
	Routes  map[string]WindowPolicy `json:",omitempty"`
}

type WindowPolicy struct {
	ChildArtifactWindows                                          int `json:",omitzero"`
	WindowThresholdTokens, L2TargetTokens                         int64
	PostRebuildRatio                                              float64
	RecentEventCount, ToolOutputExcerptChars, CacheRewarmMinutes  int
	FallbackWindow, InputBudget, ResponseReserve, ProtocolReserve int64
}

func (p ContextPolicies) ForProvider(provider string) WindowPolicy {
	if policy, ok := p.Routes[provider]; ok {
		return policy
	}
	return p.Default
}

// WindowBoundary measures a committed rebuild. The projection is in Text,
// Through and Retained. The first request refers to this record in its Turn.
type WindowBoundary struct {
	ChildArtifactWindows   int      `json:",omitzero"` // recorded for deterministic child artifact retention on replay
	Causes                 []string `json:",omitzero"`
	BeforeTokens           int64
	AfterTokens            int64
	BeforeMeasurement      string
	Estimator              string
	ThresholdTokens        int64
	RebuildTargetTokens    int64  `json:",omitzero"`
	HeaderTokens           *int64 `json:",omitzero"` // separate system instructions and tool schemas
	MinimumExceedsTarget   bool   `json:",omitzero"` // the unexcerpted required projection exceeds the rebuild target
	L2Tokens               int64
	L2TargetTokens         int64
	RecentEvents           int
	RecentEventLimit       *int `json:",omitzero"`
	CacheRewarmMinutes     int  `json:",omitzero"`
	ToolOutputExcerptChars int
	SnapshotSequence       Sequence                    `json:",omitzero"`
	Pending                *contextstate.PendingCounts `json:",omitzero"`
	Tail                   *WindowTail                 `json:",omitzero"`
	Fallback               string                      `json:",omitzero"`
	InputBudgetTokens      int64                       `json:",omitzero"`
	Fit                    string                      `json:",omitzero"`
	FitExcerptChars        *int                        `json:",omitzero"`
	FitThrough             string                      `json:",omitzero"`
	FitPreserveInputs      bool                        `json:",omitzero"`
	RequiredInputTokens    int64                       `json:",omitzero"`
	RequiredTailTokens     int64                       `json:",omitzero"`
}

// WindowTail describes the new raw projection and indexes addressable evidence
// in the old one. The index contains locators only, never the evidence bodies.
type WindowTail struct {
	Tokens, Items int64
	Previous      *[]record.Locator `json:",omitzero"`
}

// RecordRead counts evidence returned by an explicit record command. After
// identifies the history prefix at call start, even if the read spans a rebuild.
type RecordRead struct {
	Action           string
	After            Sequence
	Bytes            *int64 `json:",omitzero"`
	PreviousTailHits *int64 `json:",omitzero"`
}

// ContextFacts is the metadata-only output of an analysis replay. Operation
// checkpoints are anchored after the preceding history item.
type ContextFacts struct {
	Through Sequence
	Rows    []ContextFactCounts
}

type ContextFactCounts struct {
	After   Sequence
	Events  map[contextstate.EventKind]int64 `json:",omitzero"`
	Pending *contextstate.PendingCounts      `json:",omitzero"`
}

func (r ContextRecord) IsBoundary() bool {
	return r.Kind == ContextWindowBoundary || r.Kind == "summary" || r.Conversation != nil && r.Conversation.Compacted
}

// ContextProjection lets one prune boundary replace multiple result bodies.
// The older UnitID/Items representation remains readable.
type ContextProjection struct {
	UnitID string
	Items  []llm.Item
}
