package localfile

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/record"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent/reporting"
)

// Context events derived from canonical facts commit with their source. Both
// the live write head and replay run these transitions, so a crash cannot
// leave a committed source without its L2 update.
type contextFacts struct {
	contextFactInputs
	Reports reporting.Index `json:",omitzero"`
}

type contextFactInputs struct {
	Parent          session.ID
	ParentHandle    string
	Replies         map[operation.ID][]record.Locator  `json:",omitempty"`
	Cancels         map[operation.ID]childCancellation `json:",omitempty"`
	DeferredReports map[operation.ID]record.Locator    `json:",omitempty"`
	PendingReports  map[operation.ID]reportOffer       `json:",omitempty"`
	OfferedReports  map[operation.ID]record.Locator    `json:",omitempty"`
	ReportTurn      session.TurnID                     `json:",omitempty"`
}

type reportOffer struct {
	Source record.Locator
	Peer   bool
}

type childReportObserver interface {
	ObserveItem(sessionstore.Item) []operation.ID
	ObserveOperation(operation.Operation) []operation.ID
	ObservePeer(inbox.PeerMessage) []operation.ID
}

// The same observer derives facts for the live L2 reducer and analysis. Only
// the latter uses the compact set of fields that influence later observations.
type contextObserver struct {
	head     *sessionHead
	analysis *analysisProjection
	facts    *contextFactInputs
	reports  childReportObserver
	session  session.ID
	after    sessionstore.Sequence
	at       time.Time
	source   record.Locator
	err      error
	metrics  *sessionstore.ContextFacts
	// The live head drops terminal State; replay already has the canonical value.
	readOperation func(operation.ID) (operation.Operation, error)
}

func (head *sessionHead) contextObserver(at time.Time) contextObserver {
	return contextObserver{head: head, facts: &head.ContextFacts.contextFactInputs, reports: &head.ContextFacts.Reports,
		session: head.Snapshot.Session.ID, after: head.itemSequence, at: at}
}

func (o *contextObserver) add(kind contextstate.EventKind, key string, value any, sources ...record.Locator) {
	if o.err != nil {
		return
	}
	id := fmt.Sprintf("fact:%s:%s:%s", o.source, kind, key)
	if o.analysis != nil {
		if !o.analysis.seen(id) {
			o.count(kind)
			o.analysis.apply(id, value)
		}
		return
	}
	ev, err := contextstate.NewEvent(id, kind, value, sources...)
	if err == nil {
		ev.Record = o.source
		err = o.head.ContextProjection.Apply(ev)
	}
	o.err = err
}

func (o *contextObserver) count(kind contextstate.EventKind) {
	if o.metrics == nil {
		return
	}
	row := contextFactRow(o.metrics, o.after)
	if row.Events == nil {
		row.Events = make(map[contextstate.EventKind]int64)
	}
	row.Events[kind]++
}

func (o *contextObserver) state() *contextstate.State { return &o.head.ContextProjection.State }
func (o *contextObserver) id() string                 { return string(o.session) }

func (o *contextObserver) waitOpen(key string) bool {
	if o.analysis != nil {
		_, open := o.analysis.waiting[key]
		return open
	}
	_, open := o.state().Waiting.Current[key]
	return open
}

func (o *contextObserver) recent(kind, text, handle, rule string, sources ...record.Locator) {
	o.add(contextstate.RecentObserved, kind+":"+handle+":"+rule, contextstate.RecentEvent{
		TS: o.at, Kind: kind, FirstLine: firstContextLine(text), Locator: o.source, Handle: handle, RuleID: rule,
		After: uint64(o.after),
	}, sources...)
}

func (o *contextObserver) wait(kind contextstate.WaitKind, id, handle, text string, retryAt time.Time, resolved bool) {
	if resolved && !o.waitOpen(string(kind)+":"+id) {
		return
	}
	o.add(contextstate.WaitChanged, string(kind)+":"+id, contextstate.WaitUpdate{
		Wait: contextstate.Wait{ID: id, Kind: kind, TS: o.at, Handle: handle, Text: text, RetryAt: retryAt}, Resolved: resolved,
	})
}

func (o *contextObserver) artifact(path, writer string, source record.Locator) {
	if path != "" {
		o.add(contextstate.ArtifactChanged, path, contextstate.Artifact{
			Path: path, LastWriter: writer, TS: o.at, Locator: source, After: uint64(o.after),
		}, source)
	}
}

func firstContextLine(text string) string {
	line, _, newline := strings.Cut(text, "\n")
	if newline {
		return strings.TrimSuffix(line, "\r")
	}
	return line
}

func (head *sessionHead) observeItem(r itemRecord) error {
	o := head.contextObserver(r.Item.RecordedAt)
	o.observeItem(r)
	return o.err
}

func (o *contextObserver) observeItem(r itemRecord) {
	item := r.Item
	o.source = record.Item(o.id(), uint64(item.Sequence))
	switch v := item.Data.(type) {
	case inbox.Input:
		o.input(item.Sequence, v)
	case session.Turn:
		o.offerChildReports(v)
		o.wait(contextstate.WaitParentFailure, "parent", "", "", time.Time{}, true)
	case sessionstore.ModelResponse:
		o.acknowledgeChildReports(v)
		o.questions(item.Sequence, v)
		if failure := v.Response.Failure; failure != nil && o.hasLiveChildOperation() {
			o.wait(contextstate.WaitParentFailure, "parent", "", failure.Code, time.Time{}, false)
		}
	case sessionstore.HostRecord:
		if o.metrics != nil && v.Context != nil && v.Context.IsBoundary() {
			contextFactRow(o.metrics, item.Sequence).Pending = new(o.analysis.pending())
		}
		o.hostRecord(item.Sequence, v)
	case sessionstore.ToolCallStatus:
		v.Operations = r.Operations
		item.Data = v
		delivered := o.reports.ObserveItem(item)
		for i, id := range delivered {
			for _, op := range r.Operations {
				if op.ID == id {
					job, _ := operation.DecodeRemoteJobState(op)
					if plan, ok := decodeChildPlan(job); ok && plan.Action == "continue" {
						delivered[i] = operation.ID(plan.Handle)
					}
					break
				}
			}
		}
		o.queueChildReports(delivered, false, false)
		for _, op := range r.Operations {
			o.operationIntent(op)
		}
	}
}

func contextFactRow(metrics *sessionstore.ContextFacts, after sessionstore.Sequence) *sessionstore.ContextFactCounts {
	if n := len(metrics.Rows); n > 0 && metrics.Rows[n-1].After == after {
		return &metrics.Rows[n-1]
	}
	metrics.Rows = append(metrics.Rows, sessionstore.ContextFactCounts{After: after})
	return &metrics.Rows[len(metrics.Rows)-1]
}

func (o *contextObserver) input(seq sessionstore.Sequence, v inbox.Input) {
	switch v.Kind {
	case inbox.InputExternal:
		var text string
		if json.Unmarshal(v.Payload, &text) != nil {
			return
		}
		o.source = record.Input(o.id(), uint64(seq), record.UserMessage)
		o.add(contextstate.RequestChanged, string(v.ID), contextstate.Request{
			ID: string(v.ID), TS: o.at, Origin: contextstate.HumanInput, Locator: o.source, Text: text,
		})
		o.recent("user_message", "", "", "U1")
	case inbox.InputPeer:
		p, err := v.DecodePeerMessage()
		if err == nil && p.Target == o.id() {
			o.source = record.Input(o.id(), uint64(seq), record.PeerMessage)
			o.childInput(v, p)
		}
	case inbox.InputControl:
		msg, err := v.DecodeControlMessage()
		if err != nil {
			return
		}
		switch msg.Mode {
		case inbox.DispatchOperation:
			if op, err := sessionstore.DecodeOperationIntent(v); err == nil {
				o.operationIntent(op)
			}
		case inbox.CancelOperation:
			cancel := msg.Parameters.(inbox.CancelRequest)
			o.cancelChild(operation.ID(cancel.OperationID), cancel.By)
		case inbox.CancelChildren, inbox.StopHard:
			by := "user"
			if o.facts.Parent != "" {
				by = "coordinator"
			}
			o.cancelChildren(by)
		}
	}
}

func (o *contextObserver) questions(seq sessionstore.Sequence, v sessionstore.ModelResponse) {
	for part, item := range v.Response.Output {
		m, ok := item.Data.(llm.Message)
		if !ok || m.Role != llm.RoleAssistant {
			continue
		}
		var lineNumber int64
		for line := range strings.SplitSeq(m.Text, "\n") {
			lineNumber++
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, contextstate.QuestionMarker) {
				continue
			}
			loc := record.Address{Session: o.id(), Sequence: uint64(seq), Kind: record.AssistantMessage, Part: part, Line: lineNumber}.Locator()
			o.add(contextstate.QuestionChanged, string(loc), contextstate.Question{
				ID: string(loc), TS: o.at, FirstLine: line, Status: contextstate.QuestionOpen, Locator: loc, Marker: true,
			})
		}
	}
}

func (o *contextObserver) hostRecord(seq sessionstore.Sequence, r sessionstore.HostRecord) {
	switch r.Kind {
	case "configuration":
		var lineage struct {
			ParentID, ChildID session.ID
			OperationID       operation.ID
		}
		if json.Unmarshal(r.Configuration, &lineage) == nil && string(lineage.ChildID) == o.id() {
			o.facts.Parent = lineage.ParentID
			o.facts.ParentHandle = string(lineage.OperationID)
			if o.analysis == nil && lineage.ParentID != "" {
				o.add(contextstate.SessionChanged, "parent", contextstate.Session{Parent: string(lineage.ParentID)})
			}
		}
	case sessionstore.HostActivity:
		if a := r.Activity; a != nil {
			switch a.Kind {
			case "child_start":
				o.childStarted(a)
			case "usage_limit_wait":
				o.wait(contextstate.WaitUsageLimit, "model", "", "", a.RetryAt, a.RetryAt.IsZero())
			case llm.ActivityModelFailure:
				o.wait(contextstate.WaitParentFailure, "parent", "", a.Reason, time.Time{}, false)
			}
		}
	case sessionstore.HostApproval:
		if a := r.Approval; a != nil {
			o.approval(a.Request.ID, "", a.Request.Tool, a.Request.Scope, a.Decision)
		}
	case sessionstore.HostChildReview:
		o.reviewChild(*r.ChildReview)
	case sessionstore.HostArtifact:
		if r.Artifact != nil {
			o.artifact(r.Artifact.Path, "", r.Artifact.Locator(o.session, seq))
		}
	case "finish":
		loc := o.source
		if handle := o.facts.ParentHandle; handle != "" {
			loc = record.Address{Session: o.id(), Sequence: uint64(seq), Kind: record.ChildReport, Handle: handle, Section: "changed-files"}.Locator()
		}
		for _, path := range r.Finish.Result.ChangedFiles {
			o.artifact(path, "self", loc)
		}
	case sessionstore.HostContext:
		if r.Context == nil {
			break
		}
		switch r.Context.Kind {
		case "deferred_inputs":
			o.projectDeferredReports()
		case "summary":
			o.add(contextstate.BoundaryObserved, "", contextstate.Boundary{TS: o.at, Locator: o.source})
		case sessionstore.ContextWindowBoundary:
			if window := r.Context.Window; window != nil {
				tokens := uint64(max(0, window.AfterTokens))
				o.add(contextstate.WindowRebuilt, "", contextstate.Boundary{TS: o.at, Locator: o.source, WindowTokens: &tokens, ChildArtifactWindows: window.ChildArtifactWindows})
			}
		}
	}
}

func (o *contextObserver) approval(id, handle, tool, scope, decision string) {
	request := tool
	if scope != "" {
		request += " " + scope
	}
	o.add(contextstate.ApprovalChanged, id, contextstate.Approval{ID: id, Handle: handle, Request: request, Decision: decision, TS: o.at, Locator: o.source})
}
