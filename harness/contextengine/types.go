// Package contextengine indexes canonical history in recording order.
package contextengine

import (
	"errors"
	"fmt"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

const Version = 1

type Class string

const (
	Pin  Class = "PIN"
	Keep Class = "KEEP"
	Omit Class = "OMIT_FROM_REQUEST"
)

type Kind string

const (
	UserMessage  Kind = "user_message"
	ModelMessage Kind = "model_message"
	ToolRequest  Kind = "tool_request"
	ToolResult   Kind = "tool_result"
	ChildResult  Kind = "child_result"
	ErrorUnit    Kind = "error"
)

// HistoryRef identifies original evidence, not a provider continuation handle.
type HistoryRef struct {
	SourceType  string
	Sequence    sessionstore.Sequence
	TurnID      string    `json:",omitzero"`
	OperationID string    `json:",omitzero"`
	ChildID     string    `json:",omitzero"`
	RecordedAt  time.Time `json:",omitzero"`
	OutputIndex int       `json:",omitzero"`
}

type Unit struct {
	ID       string
	Kind     Kind
	Class    Class
	Source   HistoryRef
	Origin   string
	Group    string
	Item     llm.Item `json:"-"` // allowlisted public data only; never persisted
	Required bool
}

// Runtime omits credentials, endpoint, account identity and runtime bindings.
type Runtime struct {
	Provider, Model, Effort string
	Revision                uint64
	ContextWindow           int64 `json:",omitzero"`
	Tools                   bool
}

type OperationState struct {
	ID, Type, Tool, Status  string
	ChildID                 string `json:",omitzero"`
	Provider, Model, Effort string `json:",omitzero"`
	Outcome                 string `json:",omitzero"`
}

type Constraints struct {
	ToolPolicy, Filesystem, Network, Process string
	AllowedTools                             []string `json:",omitzero"`
}

type State struct {
	Runtime                  Runtime
	Constraints              Constraints
	Operations               []OperationState
	ProjectInstructionsBound bool
	ThroughSequence          sessionstore.Sequence
	ActiveOperations         int
}

// Budget and all Config window/reserve/size fields are in input tokens.
type Budget struct {
	Window, ResponseReserve, SchemaReserve, ProtocolReserve, Input int64
	WindowSource                                                   string // catalog or conservative-fallback
}

// Diagnostics contains no unit bodies, arguments, search terms or private IDs.
type Diagnostics struct {
	Version                                                int
	Provider, Model, Effort                                string
	RuntimeRevision                                        uint64
	ThroughSequence                                        sessionstore.Sequence
	CanonicalUnits, Recent, Omitted, Excluded              int
	EstimatedInputTokens                                   int64
	RequestBytes                                           int64
	InputTokens, MeasuredInputTokens, EstimatedDeltaTokens int64
	Estimator, HeaderFingerprint                           string
	Budget                                                 Budget
	Utilization                                            float64
	Measurement, Cache                                     string
}

type Selected struct {
	Unit   Unit
	Reason string // history or pruned
}

// Package is a request-local value. Copies own their slices and public payloads.
// Request construction does not change the indexed source units.
type Package struct {
	Version         int
	Runtime         Runtime
	Instructions    llm.Item `json:"-"`
	Selected        []Selected
	IncludedUnitIDs []string
	EstimatedTokens int64
	Budget          Budget
}

type Error struct{ Code string }

func (e *Error) Error() string { return "context: " + e.Code }
func IsBudgetError(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == "required_context_exceeds_budget"
}

// Config controls the three-layer window. Retired sizing fields remain
// decodable for existing configurations.
type Config struct {
	Version                                                       int                    `json:",omitzero"`
	Mode                                                          string                 `json:",omitzero"`
	FallbackWindow, InputBudget, ResponseReserve, ProtocolReserve int64                  `json:",omitzero"`
	RecentReserve                                                 int64                  `json:",omitzero"`
	RetrievalReserve                                              int64                  `json:",omitzero"`
	RetrievalLimit, CheckpointThreshold                           int                    `json:",omitzero"`
	LargeToolTokens                                               int64                  `json:",omitzero"`
	ToolResultKeepTokens, ToolResultMinPruneTokens                int64                  `json:",omitzero"`
	WindowThresholdTokens, L2TargetTokens                         int64                  `json:",omitzero"`
	PostRebuildRatio                                              float64                `json:",omitzero"`
	RecentEventCount, ToolOutputExcerptChars, CacheRewarmMinutes  int                    `json:",omitzero"`
	ChildArtifactWindows                                          int                    `json:",omitzero"`
	Roles                                                         map[string]RouteConfig `json:",omitempty"`
	Routes                                                        map[string]RouteConfig `json:",omitempty"`
}

// RouteConfig overrides the enclosing policy. Roles can in turn override the
// provider's policy. Nil fields inherit the enclosing value.
type RouteConfig struct {
	FallbackWindow, InputBudget, ResponseReserve, ProtocolReserve *int64                 `json:",omitzero"`
	WindowThresholdTokens, L2TargetTokens                         *int64                 `json:",omitzero"`
	PostRebuildRatio                                              *float64               `json:",omitzero"`
	RecentEventCount, ToolOutputExcerptChars, CacheRewarmMinutes  *int                   `json:",omitzero"`
	ChildArtifactWindows                                          *int                   `json:",omitzero"`
	Roles                                                         map[string]RouteConfig `json:",omitempty"`
}

const WindowThreeLayer = "three-layer"

const DefaultWindowThresholdTokens int64 = 200_000

// ChildRoleThresholdTokens and ChildRoleRebuildRatio are the provider-neutral
// default for a child Session's role (lead, worker, collector): a rebuild
// right after it happens keeps about 50,000 reported tokens, and the next one
// starts after another 170,000 reported tokens, so its reported input before
// a rebuild is about 220,000. A provider or provider role setting overrides
// them. The main Session has no role and keeps the common policy.
const (
	ChildRoleThresholdTokens int64   = 170_000
	ChildRoleRebuildRatio    float64 = 50_000.0 / 170_000.0
)

var childRoles = []string{"lead", "worker", "collector"}

func childRoleConfig() RouteConfig {
	return RouteConfig{
		WindowThresholdTokens: new(ChildRoleThresholdTokens),
		PostRebuildRatio:      new(ChildRoleRebuildRatio),
	}
}

func (c Config) Resolve() (Config, error) {
	if c.Version == 0 {
		c.Version = Version
	}
	if c.Mode == "" {
		c.Mode = "bounded"
	}
	if c.Version != Version || c.Mode != "bounded" && c.Mode != "legacy" {
		return c, &Error{"unsupported_strategy"}
	}
	if c.WindowThresholdTokens == 0 {
		c.WindowThresholdTokens = DefaultWindowThresholdTokens
	}
	if c.PostRebuildRatio == 0 {
		c.PostRebuildRatio = 0.5
	}
	if c.L2TargetTokens == 0 {
		c.L2TargetTokens = 5000
	}
	if c.FallbackWindow < 0 || c.InputBudget < 0 || c.ResponseReserve < 0 || c.ProtocolReserve < 0 || c.RecentReserve < 0 || c.RetrievalReserve < 0 || c.RetrievalLimit < 0 || c.CheckpointThreshold < 0 || c.LargeToolTokens < 0 || c.ToolResultKeepTokens < 0 || c.ToolResultMinPruneTokens < 0 {
		return c, &Error{"invalid_configuration"}
	}
	// Like Codex, a request may fill the model's context window: the input
	// budget is the window less the reserves unless configured lower. An
	// unknown window (Codex through Docker Sandboxes lists none) falls back to
	// the smallest current window, 272k tokens. Estimates never reinterpret a
	// catalog token window as bytes.
	if c.FallbackWindow == 0 {
		c.FallbackWindow = 272000
	}
	if c.InputBudget == 0 {
		c.InputBudget = 16 << 20
	}
	if c.ResponseReserve == 0 {
		c.ResponseReserve = 4096
	}
	if c.ProtocolReserve == 0 {
		c.ProtocolReserve = 1024
	}
	if err := c.validatePolicy(); err != nil {
		return c, err
	}
	for role, overrides := range c.Roles {
		if role == "" || overrides.Roles != nil {
			return c, fmt.Errorf("Roles[%q]: expected a named role with policy fields", role)
		}
	}
	// The provider-neutral child role defaults are checked like the common
	// policy. A provider may still lower W below the default; its own entry and
	// its own role entries carry the checks for that provider.
	for _, role := range childRoles {
		if err := c.ForRole("", role).validatePolicy(); err != nil {
			return c, fmt.Errorf("Roles[%q]: %w", role, err)
		}
	}
	for provider, route := range c.Routes {
		if err := c.ForProvider(provider).validatePolicy(); err != nil {
			return c, fmt.Errorf("Routes[%q]: %w", provider, err)
		}
		for role, overrides := range route.Roles {
			if role == "" || overrides.Roles != nil {
				return c, fmt.Errorf("Routes[%q].Roles[%q]: expected a named role with policy fields", provider, role)
			}
			if err := c.ForRole(provider, role).validatePolicy(); err != nil {
				return c, fmt.Errorf("Routes[%q].Roles[%q]: %w", provider, role, err)
			}
		}
	}
	return c, nil
}

func (c Config) budget(r Runtime, schemas int64) (Budget, error) {
	b := Budget{Window: r.ContextWindow, WindowSource: "catalog", ResponseReserve: c.ResponseReserve, ProtocolReserve: c.ProtocolReserve, SchemaReserve: schemas}
	if b.Window <= 0 {
		b.Window, b.WindowSource = c.FallbackWindow, "conservative-fallback"
	}
	b.Input = min(c.InputBudget, b.Window-b.ResponseReserve-b.ProtocolReserve-b.SchemaReserve)
	if b.Input <= 0 {
		return b, &Error{"no_input_budget"}
	}
	return b, nil
}

func ReferenceText(u Unit) string {
	return fmt.Sprintf("[Canonical %s retained; history sequence %d, source unit %s. Body not included; do not infer its contents.]", u.Kind, u.Source.Sequence, u.ID)
}

// BudgetFor uses existing window/reserve defaults, including legacy configuration.
func (c Config) BudgetFor(r Runtime, schemas int64) (Budget, error) { return c.budget(r, schemas) }
