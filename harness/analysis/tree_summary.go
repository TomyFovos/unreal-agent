package analysis

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// summaryVersion identifies both the layout of an archived child's analysis
// summary and the derivation of every value in it. Change it whenever a
// stored value would be derived differently from the same record, or a type
// that the projection or the summary uses changes. TestNodeSummaryVersion
// records a fingerprint of those types and a digest of a fixed tree's
// summaries for each version, and fails until both are updated together.
const summaryVersion = 9

// frozenNode is the report input of a finished child, decoded from the
// summary beside its archived record instead of replayed from that record.
// A frozen TreeNode has no Accumulator: every report reads a node through the
// TreeNode methods below.
type frozenNode struct {
	id                 session.ID
	usage              viewer.Usage
	active             *sessionstore.RuntimeSelection
	observedModel      string
	operations         int
	partial            bool
	lastActivity       time.Time
	errors             []Event
	providerOK         []time.Time
	subscription       llm.SubscriptionObservations
	routing            routingCounts
	metrics            *sessionMetrics
	tools              []ToolSample
	usageSamples       []UsageSample // without a role
	context            ContextSignal // without prunes
	calls              []modelCall
	missingInvocations int
	windowStrategy     string
	startStrategies    map[string]string
	contextKey         contextKey
	contextResults     [2]contextSessionResult // indexed by observed
}

// modelCall is one context request as modelCallUsage counts it.
type modelCall struct {
	key   ModelKey
	read  *int64
	known bool
	input *int64
}

// contextKey is the tree's runtime selection and role for a child: the only
// report inputs of a child's context projection from outside its own record.
type contextKey struct {
	fallback ModelKey
	role     string
}

// derives reports whether the tree derives, for this frozen child observed
// as o under a parent with the given metrics, the selection and role that its
// kept context projection used.
func (n *TreeNode) derives(o NodeObservation, parent *sessionMetrics) bool {
	c := *n
	c.Observe(o)
	m := c.sessionMetric(c.metrics(), parent)
	return m.ModelKey == n.frozen.contextKey.fallback && m.Layer == n.frozen.contextKey.role
}

func boolIndex(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (n *TreeNode) sessionID() session.ID {
	if f := n.frozen; f != nil {
		return f.id
	}
	return n.acc.id
}

func (n *TreeNode) metrics() *sessionMetrics {
	if f := n.frozen; f != nil {
		return f.metrics
	}
	return n.acc.metrics
}

func (n *TreeNode) usage() viewer.Usage {
	if f := n.frozen; f != nil {
		return f.usage
	}
	return n.acc.usage
}

func (n *TreeNode) activeSelection() *sessionstore.RuntimeSelection {
	if f := n.frozen; f != nil {
		return f.active
	}
	return n.acc.active
}

func (n *TreeNode) observedModel() string {
	if f := n.frozen; f != nil {
		return f.observedModel
	}
	return n.acc.observedModel()
}

func (n *TreeNode) operationCount() int {
	if f := n.frozen; f != nil {
		return f.operations
	}
	return len(n.acc.operations)
}

func (n *TreeNode) routing() routingCounts {
	if f := n.frozen; f != nil {
		return f.routing
	}
	return n.acc.routing()
}

func (n *TreeNode) subscriptionUsage() llm.SubscriptionObservations {
	if f := n.frozen; f != nil {
		return f.subscription
	}
	return n.acc.subscriptionUsage
}

func (n *TreeNode) failures() []Event {
	if f := n.frozen; f != nil {
		return f.errors
	}
	return n.acc.errors
}

func (n *TreeNode) providerSuccesses() []time.Time {
	if f := n.frozen; f != nil {
		return f.providerOK
	}
	return n.acc.providerOK
}

func (n *TreeNode) lastActivity() time.Time {
	if f := n.frozen; f != nil {
		return f.lastActivity
	}
	return n.acc.lastActivity
}

func (n *TreeNode) addModelCalls(m *modelCallUsage, observed bool) {
	f := n.frozen
	if f == nil {
		m.add(n.acc, observed)
		return
	}
	if !observed || f.partial {
		m.missingCall()
	}
	for _, c := range f.calls {
		m.request(c.known, c.input)
	}
	for range f.missingInvocations {
		m.missingCall()
	}
}

// startStrategy is the context strategy at which this node started the child
// with handle, or "" if its record has no such start.
func (n *TreeNode) startStrategy(handle string) string {
	if f := n.frozen; f != nil {
		return f.startStrategies[handle]
	}
	return n.acc.context.startStrategy(handle)
}

func (n *TreeNode) windowStrategy() string {
	if f := n.frozen; f != nil {
		return f.windowStrategy
	}
	return n.acc.context.windowStrategy()
}

func (m *contextReplay) startStrategy(handle string) string {
	start, ok := m.childStarts[handle]
	if !ok {
		return ""
	}
	return m.position(start).dimensions().Strategy
}

// windowStrategy is the strategy of the windows in which this session ran
// turns, or "mixed".
func (m *contextReplay) windowStrategy() string {
	strategy := ""
	for _, w := range m.windows {
		if !w.hasTurn {
			continue
		}
		if strategy == "" && w.key.Strategy != "" {
			strategy = w.key.Strategy
		} else if w.key.Strategy != strategy {
			strategy = "mixed"
		}
	}
	return strategy
}

func withRole(samples []UsageSample, role string) []UsageSample {
	out := slices.Clone(samples)
	for i := range out {
		out[i].Role = role
	}
	return out
}

// nodeSummary is the JSON form of a frozen child and of the tree reader's
// state for it. It holds report inputs only: no transcript, tool arguments or
// task text.
type nodeSummary struct {
	Version int
	Session session.ID
	End     localfile.ArchivedAnalysisEnd
	Facts   sessionstore.ContextFacts

	// Tree reader state: the proved edge and this node's own child starts.
	Parent        session.ID
	Start         operation.ID
	Starts        []childEdgeSummary
	StartsPartial bool
	ValidLineage  bool
	After         sessionstore.Sequence

	Usage              viewer.Usage
	Active             *plainSelection
	ObservedModel      string
	Operations         int
	Partial            bool
	LastActivity       time.Time
	Errors             []eventSummary
	ProviderOK         []time.Time
	Subscription       llm.SubscriptionObservations
	Routing            routingCounts
	Metrics            metricsSummary
	Tools              []ToolSample
	UsagePositions     []UsagePosition
	UsageSamples       []UsageSample
	Context            ContextSignal
	Calls              []modelCallSummary
	MissingInvocations int
	WindowStrategy     string
	StartStrategies    map[string]string
	ContextFallback    ModelKey
	ContextRole        string
	ContextResults     [2]contextResultSummary
}

type childEdgeSummary struct {
	ID                     session.ID
	Handle                 operation.ID
	Status                 operation.Status
	Template, Layer, Title string
	Selection              *plainSelection
}

type eventSummary struct {
	At                   time.Time
	Kind, Name, Question string
}

type modelCallSummary struct {
	Key   ModelKey
	Read  *int64
	Known bool
	Input *int64
}

type metricsSummary struct {
	Work                   WorkLinks `json:",omitzero"`
	Roles                  roleSummary
	ID                     session.ID
	Created                time.Time
	Parent                 session.ID
	Template, Layer        string
	Selection              *plainSelection
	Requests               []requestSummary
	Starts                 map[string]childStartSummary
	Reviews                map[string]reviewSummary
	Times                  map[operation.ID]timingSummary
	Finish                 string
	Ended                  time.Time
	EndSource              string
	Wait                   Metric
	WaitStart, WaitRetryAt time.Time
}

type requestSummary struct {
	Position  UsagePosition
	Request   RequestMetric
	Turn      session.TurnID
	ToolBatch bool
}

type childStartSummary struct {
	Layer, Provider, Model, Effort string
	StartedAt, RecordedAt          time.Time
}

type reviewSummary struct {
	Decision                  string
	Rejections, Continuations int
}

type timingSummary struct{ Start, End time.Time }

type contextResultSummary struct {
	View         ContextSession
	Groups       []contextGroupSummary
	Strategy     []contextGroupSummary
	Policy       *contextPolicySummary
	Routes       []string
	GroupRows    []ContextGroup
	QuestionRows []ContextGroup
}

type contextGroupSummary struct {
	Key    ContextDimensions
	Counts contextCounts
}

type contextPolicySummary struct {
	Sequence sessionstore.Sequence
	At       time.Time
	Provider string
	Policy   *sessionstore.ContextPolicies
}

// plainSelection stores a selection as it was projected. The decoder of
// sessionstore.RuntimeSelection normalizes its effort; a summary must not.
type plainSelection sessionstore.RuntimeSelection

func storeSelection(s *sessionstore.RuntimeSelection) *plainSelection {
	return (*plainSelection)(publicSelection(s))
}

// The options keep nil and empty values apart, so that a decoded summary
// projects exactly what the replayed record projected. A member that this
// version does not store means another layout: the summary is rebuilt.
var summaryOptions = json.JoinOptions(json.Deterministic(true), json.FormatNilSliceAsNull(true), json.FormatNilMapAsNull(true),
	json.RejectUnknownMembers(true))

func encodeNodeSummary(s nodeSummary) ([]byte, error) {
	return json.Marshal(s, summaryOptions)
}

func decodeNodeSummary(data []byte, id session.ID) (nodeSummary, error) {
	var s nodeSummary
	if err := json.Unmarshal(data, &s, summaryOptions); err != nil {
		return nodeSummary{}, err
	}
	if s.Version != summaryVersion || s.Session != id || s.Metrics.ID != id || len(s.UsagePositions) != len(s.UsageSamples) {
		return nodeSummary{}, fmt.Errorf("analysis summary of %q has version %d for %q", id, s.Version, s.Session)
	}
	return s, nil
}

// summarize records a live child that its tree has projected through the end
// of its archived record. It reports false until a report has projected the
// node's context with the tree's selection and role.
func (n *storedTreeNode) summarize(id session.ID, end localfile.ArchivedAnalysisEnd) (nodeSummary, bool) {
	p := n.projection
	a, key := p.acc, p.memo.projectKey
	if a == nil || !a.childOnly || !p.observed || !p.memo.projectOK || !key.observed || a.id != id {
		return nodeSummary{}, false
	}
	s := nodeSummary{Version: summaryVersion, Session: id, End: end, Parent: n.parent, Start: n.start,
		StartsPartial: n.starts.Partial(), ValidLineage: n.starts.ValidLineage(), After: p.after,
		Usage: a.usage, Active: storeSelection(a.active), ObservedModel: a.observedModel(), Operations: len(a.operations),
		Partial: a.partial, LastActivity: a.lastActivity, ProviderOK: a.providerOK, Subscription: a.subscriptionUsage,
		Routing: a.routing(), Metrics: summarizeMetrics(a.metrics), Tools: p.toolSamples(), UsageSamples: a.usageSamples(""),
		Context: a.context.dashboard(0), WindowStrategy: a.context.windowStrategy(), ContextFallback: key.fallback, ContextRole: key.role}
	for _, sample := range s.UsageSamples {
		s.UsagePositions = append(s.UsagePositions, sample.Position)
	}
	if facts := n.cursor.ContextFacts(); facts != nil {
		s.Facts = sessionstore.ContextFacts{Through: facts.Through, Rows: slices.Clone(facts.Rows)}
	}
	for _, child := range n.starts.Ordered() {
		s.Starts = append(s.Starts, childEdgeSummary{ID: child.ID, Handle: child.Handle, Status: child.Status,
			Template: child.Template, Layer: child.Layer, Title: child.Title, Selection: storeSelection(child.Selection)})
	}
	for _, e := range a.errors {
		s.Errors = append(s.Errors, eventSummary(e))
	}
	for _, request := range a.context.requests {
		s.Calls = append(s.Calls, modelCallSummary{Known: request.countKnown, Input: request.usage.Input, Read: request.usage.Read, Key: request.key.ModelKey})
	}
	for _, turn := range a.context.invocations {
		if turn.latest == nil && turn.single == nil {
			s.MissingInvocations++
		}
	}
	for handle := range a.context.childStarts {
		if s.StartStrategies == nil {
			s.StartStrategies = make(map[string]string)
		}
		s.StartStrategies[handle] = a.context.startStrategy(handle)
	}
	s.ContextResults[boolIndex(false)] = summarizeContext(p.projectContext(false, key.fallback, key.role))
	s.ContextResults[boolIndex(true)] = summarizeContext(p.memo.project)
	return s, true
}

func summarizeMetrics(m *sessionMetrics) metricsSummary {
	s := metricsSummary{ID: m.id, Work: m.work.WorkLinks, Roles: m.roles.roleSummary, Created: m.created, Parent: m.parent, Template: m.template, Layer: m.layer,
		Selection: storeSelection(m.selection), Finish: m.finish, Ended: m.ended, EndSource: m.endSource,
		Wait: m.wait, WaitStart: m.waitStart, WaitRetryAt: m.waitRetryAt}
	for _, r := range m.requests {
		s.Requests = append(s.Requests, requestSummary{Request: r, Position: r.Position, Turn: r.turn, ToolBatch: r.toolBatch})
	}
	s.Starts = make(map[string]childStartSummary, len(m.starts))
	for handle, start := range m.starts {
		s.Starts[handle] = childStartSummary{start.layer, start.provider, start.model, start.effort, start.startedAt, start.recordedAt}
	}
	s.Reviews = make(map[string]reviewSummary, len(m.reviews))
	for handle, review := range m.reviews {
		s.Reviews[handle] = reviewSummary{review.decision, review.rejections, review.continuations}
	}
	s.Times = make(map[operation.ID]timingSummary, len(m.times))
	for id, times := range m.times {
		s.Times[id] = timingSummary{times.start, times.end}
	}
	return s
}

func summarizeContext(r contextSessionResult) contextResultSummary {
	s := contextResultSummary{View: r.view, Groups: summarizeGroups(r.groups), Strategy: summarizeGroups(r.strategy),
		Routes: r.routes, GroupRows: r.groupRows, QuestionRows: r.questionRows}
	if p := r.policy; p != nil {
		s.Policy = &contextPolicySummary{Sequence: p.sequence, At: p.at, Provider: p.provider, Policy: p.policy}
	}
	return s
}

func summarizeGroups(g contextGroups) []contextGroupSummary {
	if g == nil {
		return nil
	}
	out := make([]contextGroupSummary, 0, len(g))
	for _, key := range slices.SortedFunc(maps.Keys(g), compareGroupKeys) {
		out = append(out, contextGroupSummary{Key: key, Counts: g[key]})
	}
	return out
}

func compareGroupKeys(a, b ContextDimensions) int {
	return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Model, b.Model), cmp.Compare(a.Effort, b.Effort),
		cmp.Compare(a.Strategy, b.Strategy), cmp.Compare(a.Fast, b.Fast))
}

// frozenTreeNode rebuilds the report input of a child from its summary.
func frozenTreeNode(s nodeSummary) *TreeNode {
	f := &frozenNode{id: s.Session, usage: s.Usage, active: (*sessionstore.RuntimeSelection)(s.Active), observedModel: s.ObservedModel, operations: s.Operations,
		partial: s.Partial, lastActivity: s.LastActivity, providerOK: s.ProviderOK, subscription: s.Subscription,
		routing: s.Routing, metrics: thawMetrics(s.Metrics), tools: s.Tools, usageSamples: s.UsageSamples, context: s.Context,
		missingInvocations: s.MissingInvocations, windowStrategy: s.WindowStrategy, startStrategies: s.StartStrategies,
		contextKey: contextKey{s.ContextFallback, s.ContextRole}}
	for i, pos := range s.UsagePositions {
		if i < len(f.usageSamples) {
			f.usageSamples[i].Position = pos
		}
	}
	for _, e := range s.Errors {
		f.errors = append(f.errors, Event(e))
	}
	for _, c := range s.Calls {
		f.calls = append(f.calls, modelCall{known: c.Known, input: c.Input, read: c.Read, key: c.Key})
	}
	for i, r := range s.ContextResults {
		f.contextResults[i] = thawContext(r)
	}
	return &TreeNode{frozen: f, after: s.After}
}

func thawMetrics(s metricsSummary) *sessionMetrics {
	m := &sessionMetrics{id: s.ID, work: workLog{WorkLinks: s.Work}, roles: roleHistory{roleSummary: s.Roles}, created: s.Created, parent: s.Parent, template: s.Template, layer: s.Layer,
		selection: (*sessionstore.RuntimeSelection)(s.Selection), finish: s.Finish, ended: s.Ended, endSource: s.EndSource, wait: s.Wait,
		waitStart: s.WaitStart, waitRetryAt: s.WaitRetryAt, skipWaitSpans: true}
	for _, r := range s.Requests {
		request := r.Request
		request.Position = r.Position
		request.turn, request.toolBatch = r.Turn, r.ToolBatch
		m.requests = append(m.requests, request)
	}
	m.starts = make(map[string]childStart, len(s.Starts))
	for handle, start := range s.Starts {
		m.starts[handle] = childStart{start.Layer, start.Provider, start.Model, start.Effort, start.StartedAt, start.RecordedAt}
	}
	m.reviews = make(map[string]reviewEvidence, len(s.Reviews))
	for handle, review := range s.Reviews {
		m.reviews[handle] = reviewEvidence{review.Decision, review.Rejections, review.Continuations}
	}
	m.times = make(map[operation.ID]operationTiming, len(s.Times))
	for id, times := range s.Times {
		m.times[id] = operationTiming{times.Start, times.End}
	}
	return m
}

func thawContext(s contextResultSummary) contextSessionResult {
	r := contextSessionResult{view: s.View, groups: thawGroups(s.Groups), strategy: thawGroups(s.Strategy),
		routes: s.Routes, groupRows: s.GroupRows, questionRows: s.QuestionRows, reported: true}
	if p := s.Policy; p != nil {
		r.policy = &contextPolicyEvent{sequence: p.Sequence, at: p.At, provider: p.Provider, policy: p.Policy}
	}
	return r
}

func thawGroups(groups []contextGroupSummary) contextGroups {
	if groups == nil {
		return nil
	}
	out := make(contextGroups, len(groups))
	for _, g := range groups {
		out[g.Key] = g.Counts
	}
	return out
}

func thawStarts(starts []childEdgeSummary) []subagent.ChildStart {
	out := make([]subagent.ChildStart, 0, len(starts))
	for _, c := range starts {
		out = append(out, subagent.ChildStart{ID: c.ID, Handle: c.Handle, Status: c.Status, Template: c.Template,
			Layer: c.Layer, Title: c.Title, Selection: (*sessionstore.RuntimeSelection)(c.Selection)})
	}
	return out
}
