// Package viewer projects canonical Host history for a UI. It never schedules
// work, acquires session writer locks, or writes a Store.
package viewer

import (
	"context"
	"errors"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/projectinstructions"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

var (
	ErrResync      = errors.New("viewer requires a fresh canonical snapshot")
	ErrStale       = errors.New("viewer received an obsolete generation or revision")
	ErrInvalidPage = errors.New("viewer received a noncontiguous history page")
	ErrUnavailable = errors.New("viewer control is unavailable")
)

// Reader methods are read-only: observing an unopened child must never resume it.
type Reader interface {
	Inspect(context.Context, session.ID, sessionstore.Sequence, int) (host.View, error)
	Subscribe(context.Context, session.ID, sessionstore.Sequence, int, int) (host.Subscription, error)
}

// OperationReader supplies latest values for known IDs omitted from a page.
// A missing canonical ID returns an error matching fs.ErrNotExist.
type OperationReader interface {
	Operation(context.Context, session.ID, operation.ID) (operation.Operation, error)
}

type topologyInspector interface {
	InspectTopology(context.Context, session.ID, sessionstore.Sequence, int) (host.View, error)
}

// ObservationReader supplies one compact initial projection while preserving
// the requested recent transcript. Explicit History calls still use Inspect.
type ObservationReader interface {
	Observe(context.Context, session.ID, int) (host.View, error)
}

// PagedObservationReader supplies a fixed canonical prefix, with complete
// recent items and page-scoped Operations. Subscribe or Inspect at the final
// cursor catches anything committed during the read.
type PagedObservationReader interface {
	ObservePages(context.Context, session.ID, int, func(host.View) error) error
}

// VersionReader avoids retransmitting an unchanged, fully observed stopped
// Session while preserving periodic detection of a new Host generation.
type VersionReader interface {
	Version(context.Context, session.ID) (host.ObservationVersion, error)
}

// DecodeChild validates a supported canonical plan, never guesses from tool names.
// LaunchState is derived from a committed start or continuation checkpoint.
type LaunchState string

const (
	Launching LaunchState = "starting"
	Queued    LaunchState = "queued"
)

type Child struct {
	// The delegation's actual, frozen role and concurrency policy, not
	// inferred from its model or from the number of observed siblings.
	PurposeID             string      `json:",omitzero"`
	Layer                 string      `json:",omitzero"`
	PurposeMaxActive      int         `json:",omitzero"`
	PurposeMaxPerParent   int         `json:",omitzero"`
	ParentApprovalPending bool        `json:",omitzero"`
	Launch                LaunchState `json:",omitzero"`
	handle                operation.ID
	rework                uint64
	ID                    session.ID
	Label                 string
	Selection             *sessionstore.RuntimeSelection
}
type ChildDecoder func(session.ID, operation.Operation) (Child, bool, error)

// Finish is the child's explicit canonical result, never an inferred outcome.
// OperationID is the child Finish operation, not the parent SubagentStart ID.
type Finish struct {
	OperationID  operation.ID
	Status       string
	Summary      string
	ChangedFiles []string
	Tests        []string
	Blockers     []string
	RecordedAt   time.Time
}
type FinishDecoder func(host.HistoryItem) (*Finish, error)
type Options struct {
	RecentLimit  int // bounded transcript cache; default 128, maximum 4096
	DecodeChild  ChildDecoder
	DecodeFinish FinishDecoder
}
type Liveness string

const (
	RuntimeUnknown Liveness = "unknown"
	RuntimeRunning Liveness = "running"
	RuntimeStopped Liveness = "stopped"
)

// Input includes cached/cache-write input; Output includes reasoning tokens.
type Usage struct {
	Known           bool
	Partial         bool
	Input           int64
	CachedInput     int64
	CacheWriteInput int64
	Output          int64
	Reasoning       int64
	Unknown         []llm.UsageField `json:",omitzero"`
	Responses       int
}

// CallContext is the final call within a response. A provider may charge
// several calls together, so LastUsage.Input can be considerably larger.
type CallContext struct {
	Input  int64
	Known  bool
	Window int64
}

type Duration struct {
	Known bool
	Value time.Duration
}
type OperationRow struct {
	ID       operation.ID
	Tool     string
	Target   string // whitelisted public display argument; never raw tool state
	Type     operation.Type
	Status   operation.Status
	Elapsed  Duration
	Sequence sessionstore.Sequence // last observed canonical status, if known
}
type Row struct {
	// The delegation's actual, frozen role and concurrency policy, not
	// inferred from its model or from the number of observed siblings.
	PurposeID             string                         `json:",omitzero"`
	Layer                 string                         `json:",omitzero"`
	PurposeMaxActive      int                            `json:",omitzero"`
	PurposeMaxPerParent   int                            `json:",omitzero"`
	ParentApprovalPending bool                           `json:",omitzero"`
	Selection             *sessionstore.RuntimeSelection `json:",omitzero"`
	ObservedModel         string                         `json:",omitzero"`
	ProjectInstructions   *projectinstructions.Metadata
	ManagedPolicyMode     string `json:",omitzero"`
	ID                    session.ID
	ParentID              session.ID
	ParentRuntime         Liveness
	ParentOperationID     operation.ID
	ParentOperationStatus operation.Status
	// ParentOperationID is the stable handle. Only the current attempt owns
	// elapsed time and launch state after an explicit continuation.
	ParentAttemptID operation.ID `json:",omitzero"`
	ObservedRework  uint64       `json:",omitzero"`
	Launch          LaunchState  `json:",omitzero"`
	Label           string
	Depth           int
	Runtime         Liveness
	Generation      string
	Finish          *Finish
	End             *sessionstore.EndRecord `json:",omitzero"`
	Failure         string
	Activity        string
	ActivityIsModel bool            `json:",omitzero"`
	ModelPhase      host.ModelPhase `json:",omitzero"`
	UsageWaitUntil  time.Time       `json:",omitzero"`
	CreatedAt       time.Time
	RecentActivity  []time.Time // canonical item timestamps within the last ten minutes
	LastActivityAt  time.Time   // latest canonical activity, independent of the transcript cache
	Usage           Usage
	// Elapsed is wall time since canonical creation, not CPU or active time.
	Elapsed     Duration
	Operations  []OperationRow
	Cursor      sessionstore.Sequence
	More        bool
	NeedsResync bool
	Problem     string
	LastUsage   Usage
	LastContext CallContext `json:",omitzero"`
	// OutputTPS is the latest measured speed, using provider or Host timing.
	OutputTPS      float64 `json:",omitzero"`
	OutputTPSKnown bool    `json:",omitzero"`
	// OldModel is true when the parent Session's canonical history records
	// that this child started on a superseded model version kept under the
	// "all" setting (Job 4, section 5). It is derived only from those records,
	// never from a catalog read at render time. The card shows " 旧" for it.
	OldModel bool `json:",omitzero"`
}
type Detail struct {
	Row         Row
	Recent      []host.HistoryItem
	RecentAfter sessionstore.Sequence // use Reader.Inspect for older pages
}

// Retry a transport failure with the same caller-owned InputID.
type ControlRequest struct {
	ParentID         session.ID
	ParentGeneration string
	OperationID      operation.ID
	ChildID          session.ID
	InputID          inbox.ID
	Text             string
	Request          string `json:",omitzero"`
	Allow            bool   `json:",omitzero"`
	Review           string `json:",omitzero"`
}
type Controls interface {
	SteerChild(context.Context, ControlRequest) (host.Receipt, error)
	CancelChild(context.Context, ControlRequest) (host.Receipt, error)
	ResumeChild(context.Context, ControlRequest) error
}
