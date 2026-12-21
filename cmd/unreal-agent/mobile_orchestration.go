//go:build linux || darwin

package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/secretguard"
)

const (
	// mobileOrchestrationLimit is the node bound 5.3 passes to the TUI.
	mobileOrchestrationLimit = 512
	// mobileOrchestrationMainID is the main agent id of 5.2.
	mobileOrchestrationMainID = "main"
	// mobileOrchestrationMainLabel is the fixed main label of 5.2.
	mobileOrchestrationMainLabel = "メイン"
	// mobileOrchestrationChildLabel stands in for an empty child request line.
	mobileOrchestrationChildLabel = "子エージェント"
	// mobileOrchestrationInputPrefix marks received input in a child activity.
	mobileOrchestrationInputPrefix = "受信: "
	// mobileOrchestrationTargetLimit is the 160-character operation target.
	mobileOrchestrationTargetLimit = 160
	// mobileOrchestrationFinishedLimit keeps the newest ten finished operations.
	mobileOrchestrationFinishedLimit = 10
	// mobileOrchestrationSpawnTool is the operation that becomes a child card.
	mobileOrchestrationSpawnTool = "SubagentStart"
	// mobileOrchestrationDefaultName stands in when an operation has no name.
	mobileOrchestrationDefaultName = "operation"
)

// mobileOrchestrationUpdate is one 5.2 round. The stream layer keeps the sent
// state and decides what changed; this file only assembles the whole round.
type mobileOrchestrationUpdate struct {
	Agents []mobileOrchestrationAgent `json:"agents"`
	Order  []string                   `json:"order"`
	Loaded bool                       `json:"loaded"`
	Hidden int                        `json:"hidden"`
}

// mobileOrchestrationAgent is one 5.2 agent. id, depth and status are always
// present; every other field is omitted when empty.
type mobileOrchestrationAgent struct {
	ParentID       string                         `json:"parentId,omitzero"`
	ID             string                         `json:"id"`
	Depth          int                            `json:"depth"`
	Label          string                         `json:"label,omitzero"`
	Status         string                         `json:"status"`
	Model          *mobileModelData               `json:"model,omitzero"`
	StartedAt      string                         `json:"startedAt,omitzero"`
	EndedAt        string                         `json:"endedAt,omitzero"`
	LastActivityAt string                         `json:"lastActivityAt,omitzero"`
	Activity       string                         `json:"activity,omitzero"`
	Operations     []mobileOrchestrationOperation `json:"operations,omitzero"`
	Finish         *mobileOrchestrationFinish     `json:"finish,omitzero"`
	Stats          *mobileOrchestrationStats      `json:"stats,omitzero"`
	UsageWaitUntil string                         `json:"usageWaitUntil,omitzero"`
	OldModel       bool                           `json:"oldModel,omitzero"`
}

// mobileOrchestrationOperation is one 5.2 operation. Status keeps Host's word.
type mobileOrchestrationOperation struct {
	Name   string `json:"name"`
	Target string `json:"target"`
	Status string `json:"status"`
}

// mobileOrchestrationFinish is the child finish report of 5.2. Its four fields
// are always present; the lists are empty arrays, never null.
type mobileOrchestrationFinish struct {
	Summary      string   `json:"summary"`
	ChangedFiles []string `json:"changedFiles"`
	Tests        []string `json:"tests"`
	Blockers     []string `json:"blockers"`
}

// mobileBuildOrchestration assembles one 5.2 round from already projected
// display values. It performs no communication and reads no canonical history.
func mobileBuildOrchestration(s tui.Snapshot, panel viewer.PanelSnapshot, now time.Time) mobileOrchestrationUpdate {
	return mobileBuildOrchestrationDisplaying(s, panel, now, mobileDisplay{})
}

func mobileBuildOrchestrationDisplaying(s tui.Snapshot, panel viewer.PanelSnapshot, now time.Time, display mobileDisplay) mobileOrchestrationUpdate {
	built := mobileOrchestrationSnapshot(s, panel, now)
	parent, children := mobileOrchestrationNodes(built)
	mainRow, loaded := mobileOrchestrationMainRow(s, panel)
	agents := make([]mobileOrchestrationAgent, 0, len(children)+1)
	agents = append(agents, mobileOrchestrationMain(s, parent, mainRow, children, display))
	byID := make(map[session.ID]mobileOrchestrationAgent, len(children))
	rows := make([]viewer.Row, 0, len(children))
	for _, row := range panel.Rows {
		if row.ID == s.ID || row.ParentID == "" {
			continue
		}
		node, ok := children[row.ID]
		if !ok {
			continue
		}
		agent := mobileOrchestrationChild(row, node, display)
		// The root's wire ID is always "main", even for a named session.
		agent.ParentID = mobilePartText(string(row.ParentID))
		if row.ParentID == s.ID {
			agent.ParentID = mobileOrchestrationMainID
		}
		agents = append(agents, agent)
		byID[row.ID] = agent
		rows = append(rows, row)
	}
	return mobileOrchestrationUpdate{
		Agents: agents,
		Order:  mobileOrchestrationOrder(rows, byID),
		Loaded: loaded,
		Hidden: built.Hidden,
	}
}

// mobileOrchestrationSnapshot is 5.3's first step: build with empty operation
// copies so only agent nodes exist and Hidden counts hidden child rows alone.
// The copies feed this call only; later steps use the original s and panel.
func mobileOrchestrationSnapshot(s tui.Snapshot, panel viewer.PanelSnapshot, now time.Time) tui.OrchestrationSnapshot {
	bare := s
	bare.Operations = nil
	barePanel := panel
	barePanel.Rows = append([]viewer.Row(nil), panel.Rows...)
	for i := range barePanel.Rows {
		barePanel.Rows[i].Operations = nil
	}
	return tui.BuildOrchestration(bare, barePanel, now, mobileOrchestrationLimit)
}

// mobileOrchestrationNodes keeps the parent_agent and child_agent nodes only.
func mobileOrchestrationNodes(built tui.OrchestrationSnapshot) (tui.OrchestrationNode, map[session.ID]tui.OrchestrationNode) {
	var parent tui.OrchestrationNode
	children := make(map[session.ID]tui.OrchestrationNode, len(built.Nodes))
	for _, node := range built.Nodes {
		if node.Kind != "parent_agent" && node.Kind != "child_agent" {
			continue
		}
		id, ok := strings.CutPrefix(node.ID, "agent:")
		if !ok {
			continue
		}
		if node.Kind == "parent_agent" {
			parent = node
			continue
		}
		children[session.ID(id)] = node
	}
	return parent, children
}

// mobileOrchestrationMainRow is this session's row, and whether panel has it.
func mobileOrchestrationMainRow(s tui.Snapshot, panel viewer.PanelSnapshot) (viewer.Row, bool) {
	var row viewer.Row
	loaded := false
	for _, candidate := range panel.Rows {
		if candidate.ID == s.ID {
			row, loaded = candidate, true
		}
	}
	return row, loaded
}

// mobileOrchestrationMain is 5.3's second step.
func mobileOrchestrationMain(s tui.Snapshot, node tui.OrchestrationNode, row viewer.Row, children map[session.ID]tui.OrchestrationNode, display mobileDisplay) mobileOrchestrationAgent {
	status := node.Status
	if status == "running" && !s.MainBusy() {
		status = "waiting"
	}
	agent := mobileOrchestrationAgent{
		ID:     mobileOrchestrationMainID,
		Label:  mobileOrchestrationMainLabel,
		Status: mobilePartText(status),
		Model:  mobileOrchestrationModelFor(node, row, display),
	}
	mobileOrchestrationRowState(&agent, row)
	if !row.CreatedAt.IsZero() {
		agent.StartedAt = mobilePartTime(row.CreatedAt)
	}
	ops := mobileParentOperations(s, row)
	if status == "running" || status == "waiting" {
		agent.Activity = mobileOrchestrationMainActivity(node, ops, children)
	}
	agent.Operations = mobileOrchestrationMainOperations(ops)
	return agent
}

// mobileParentOperations combines the parent row's operations with the newer
// Host snapshot exactly as BuildOrchestration does (orchestration.go:286-303).
func mobileParentOperations(s tui.Snapshot, row viewer.Row) []viewer.OperationRow {
	ops := make([]viewer.OperationRow, 0, len(row.Operations)+len(s.Operations))
	index := make(map[operation.ID]int, len(row.Operations)+len(s.Operations))
	for _, op := range row.Operations {
		if _, ok := index[op.ID]; ok {
			continue
		}
		index[op.ID] = len(ops)
		ops = append(ops, op)
	}
	for _, op := range s.Operations {
		p := viewer.OperationRow{ID: op.ID, Tool: op.ToolName, Type: op.Type, Status: op.Status}
		if at, ok := index[op.ID]; ok {
			p = ops[at]
			p.ID, p.Tool, p.Type, p.Status = op.ID, op.ToolName, op.Type, op.Status
			ops[at] = p
			continue
		}
		index[op.ID] = len(ops)
		ops = append(ops, p)
	}
	for _, entry := range s.Entries {
		for _, receipt := range entry.Calls {
			for _, id := range receipt.Operations {
				if at, ok := index[id]; ok && ops[at].Target == "" {
					sequence := receipt.Source
					if sequence == 0 {
						sequence = entry.Sequence
					}
					ops[at].Target, ops[at].Sequence = receipt.Target, sequence
				}
			}
		}
	}
	return ops
}

// mobileOrchestrationChild is 5.3's third step.
func mobileOrchestrationChild(row viewer.Row, node tui.OrchestrationNode, display mobileDisplay) mobileOrchestrationAgent {
	status := node.Status
	if status == "stopped" {
		status = "ended"
	}
	agent := mobileOrchestrationAgent{
		ID:     mobilePartText(string(row.ID)),
		Depth:  row.Depth,
		Label:  mobilePartText(node.TaskLabel),
		Status: mobilePartText(status),
		Model:  mobileOrchestrationModelFor(node, row, display),
	}
	mobileOrchestrationRowState(&agent, row)
	if agent.Label == "" {
		agent.Label = mobileOrchestrationChildLabel
	}
	if !row.CreatedAt.IsZero() {
		agent.StartedAt = mobilePartTime(row.CreatedAt)
	}
	if row.Finish != nil {
		if !row.Finish.RecordedAt.IsZero() {
			agent.EndedAt = mobilePartTime(row.Finish.RecordedAt)
		}
		agent.Finish = mobileOrchestrationFinishOf(row.Finish)
	}
	if !row.LastActivityAt.IsZero() {
		agent.LastActivityAt = mobilePartTime(row.LastActivityAt)
	}
	if status == "running" || status == "canceling" {
		agent.Activity = mobileOrchestrationChildActivity(node, row.Operations)
	}
	if status == "running" || status == "canceling" || status == "unknown" {
		agent.Operations = mobileOrchestrationChildOperations(row.Operations)
	}
	return agent
}

// mobileOrchestrationModel is 5.2's model shape, omitted when nothing is known.
func mobileOrchestrationModel(node tui.OrchestrationNode) *mobileModelData {
	model := mobileModelData{
		Provider: mobilePartText(node.Provider),
		Model:    mobilePartText(node.Model),
		Name:     mobilePartText(node.ModelName),
		Effort:   mobilePartText(node.Effort),
	}
	if model == (mobileModelData{}) {
		return nil
	}
	return &model
}

func mobileOrchestrationRowState(agent *mobileOrchestrationAgent, row viewer.Row) {
	agent.Stats = mobileOrchestrationStatsFor(row)
	if !row.UsageWaitUntil.IsZero() {
		agent.UsageWaitUntil = mobilePartTime(row.UsageWaitUntil)
	}
	if row.OldModel {
		agent.OldModel = true
	}
}

func mobileOrchestrationModelFor(node tui.OrchestrationNode, row viewer.Row, display mobileDisplay) *mobileModelData {
	model := mobileOrchestrationModel(node)
	if model == nil {
		return nil
	}
	modelID, provider := node.Model, node.Provider
	if row.Selection != nil {
		modelID, provider = row.Selection.Model, row.Selection.Provider
	}
	if name := display.ModelNames[modelID]; name != "" {
		model.DisplayName = mobilePartText(name)
	}
	if mark := display.RouteMarks[provider]; mark != "" {
		model.RouteMark = mobilePartText(mark)
	}
	return model
}

// mobileOrchestrationMainActivity is 5.3's fourth step for the main agent.
func mobileOrchestrationMainActivity(node tui.OrchestrationNode, ops []viewer.OperationRow, children map[session.ID]tui.OrchestrationNode) string {
	if activity := mobileOrchestrationCurrentOperation(ops); activity != "" {
		return activity
	}
	if node.Active {
		return "考え中"
	}
	working := 0
	for _, child := range children {
		if child.Status == "running" || child.Status == "canceling" {
			working++
		}
	}
	if working > 0 {
		return fmt.Sprintf("子 %d件 作業中", working)
	}
	return ""
}

// mobileOrchestrationChildActivity is 5.3's fourth step for a child.
func mobileOrchestrationChildActivity(node tui.OrchestrationNode, ops []viewer.OperationRow) string {
	if activity := mobileOrchestrationCurrentOperation(ops); activity != "" {
		return activity
	}
	activity := strings.TrimPrefix(node.Activity, "tool: ")
	if strings.HasPrefix(activity, "input: ") {
		activity = mobileOrchestrationInputPrefix + strings.TrimPrefix(activity, "input: ")
	}
	return mobilePartText(activity)
}

// mobileOrchestrationCurrentOperation is 5.3's fourth step rule one: the
// unfinished operation with the greatest Sequence, spawn operations excluded.
func mobileOrchestrationCurrentOperation(ops []viewer.OperationRow) string {
	var latest *viewer.OperationRow
	for i := range ops {
		op := &ops[i]
		if op.Tool == mobileOrchestrationSpawnTool || mobileTerminalStatus(op.Status) {
			continue
		}
		if latest == nil || op.Sequence > latest.Sequence {
			latest = op
		}
	}
	if latest == nil {
		return ""
	}
	name, target := mobileOrchestrationOperationName(latest.Tool, latest.Type, latest.Target)
	return mobilePartText(strings.TrimSpace(name + " " + mobileOrchestrationSafeTarget(target)))
}

// mobileOrchestrationMainOperations is 5.3's fifth step for the main agent: all
// combined operations, newest Sequence first, row order kept for equal values.
func mobileOrchestrationMainOperations(ops []viewer.OperationRow) []mobileOrchestrationOperation {
	sorted := append([]viewer.OperationRow(nil), ops...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Sequence > sorted[j].Sequence })
	return mobileOrchestrationOperationList(sorted)
}

// mobileOrchestrationChildOperations is 5.3's fifth step for a child: every
// unfinished operation, then the newest ten finished ones.
func mobileOrchestrationChildOperations(ops []viewer.OperationRow) []mobileOrchestrationOperation {
	var unfinished, finished []viewer.OperationRow
	for _, op := range ops {
		if op.Tool == mobileOrchestrationSpawnTool {
			continue
		}
		if mobileTerminalStatus(op.Status) {
			finished = append(finished, op)
			continue
		}
		unfinished = append(unfinished, op)
	}
	sort.SliceStable(unfinished, func(i, j int) bool { return unfinished[i].Sequence > unfinished[j].Sequence })
	sort.SliceStable(finished, func(i, j int) bool { return finished[i].Sequence > finished[j].Sequence })
	finished = finished[:min(len(finished), mobileOrchestrationFinishedLimit)]
	return mobileOrchestrationOperationList(append(unfinished, finished...))
}

// mobileOrchestrationOperationList renders operations in the order it receives.
func mobileOrchestrationOperationList(ops []viewer.OperationRow) []mobileOrchestrationOperation {
	if len(ops) == 0 {
		return nil
	}
	out := make([]mobileOrchestrationOperation, 0, len(ops))
	for _, op := range ops {
		name, target := mobileOrchestrationOperationName(op.Tool, op.Type, op.Target)
		out = append(out, mobileOrchestrationOperation{
			Name:   mobilePartText(name),
			Target: mobilePartText(mobileOrchestrationTarget(mobileOrchestrationSafeTarget(target))),
			Status: mobilePartText(string(op.Status)),
		})
	}
	return out
}

// mobileOrchestrationOperationName is 5.3's fifth step name rule, including
// the same official CLI wrapper names as the terminal.
func mobileOrchestrationOperationName(tool string, kind operation.Type, target string) (string, string) {
	name := tool
	if name == "" {
		name = string(kind)
	}
	if name == "" {
		name = mobileOrchestrationDefaultName
	}
	// Protect the whole target before extracting a wrapper's tool name.
	target = mobileOrchestrationSafeTarget(target)
	name = tui.SafeText(name)
	if target == "[protected]" {
		return name, target
	}
	return tui.DisplayTool(name, tui.SafeText(target))
}

// mobileOrchestrationSafeTarget hides a secret-looking target the way PC's
// topologyText does: the original value and the value with SafeText applied and
// whitespace folded are both checked. Other targets come back unchanged.
func mobileOrchestrationSafeTarget(target string) string {
	if secretguard.Sensitive(target) {
		return "[protected]"
	}
	if secretguard.Sensitive(strings.Join(strings.Fields(tui.SafeText(target)), " ")) {
		return "[protected]"
	}
	return target
}

// mobileOrchestrationTarget cuts a target to 160 characters and marks the cut.
func mobileOrchestrationTarget(target string) string {
	if utf8.RuneCountInString(target) <= mobileOrchestrationTargetLimit {
		return target
	}
	return string([]rune(target)[:mobileOrchestrationTargetLimit]) + "…"
}

// mobileOrchestrationFinishOf is 5.2's finish shape for one child report.
func mobileOrchestrationFinishOf(finish *viewer.Finish) *mobileOrchestrationFinish {
	return &mobileOrchestrationFinish{
		Summary:      mobileOrchestrationFinishText(finish.Summary),
		ChangedFiles: mobileOrchestrationFinishTexts(finish.ChangedFiles),
		Tests:        mobileOrchestrationFinishTexts(finish.Tests),
		Blockers:     mobileOrchestrationFinishTexts(finish.Blockers),
	}
}

func mobileOrchestrationFinishText(text string) string {
	return mobilePartText(secretguard.RedactSensitive(tui.SafeText(text)))
}

func mobileOrchestrationFinishTexts(texts []string) []string {
	out := make([]string, 0, len(texts))
	for _, text := range texts {
		out = append(out, mobileOrchestrationFinishText(text))
	}
	return out
}

// The mobile protocol carries depth and order, but no parent ID. Keep each
// subtree contiguous. Among siblings retain active row order followed by the
// most recently finished agents, with undated finishes last.
func mobileOrchestrationOrder(rows []viewer.Row, agents map[session.ID]mobileOrchestrationAgent) []string {
	children := make(map[session.ID][]viewer.Row)
	for _, row := range rows {
		if _, ok := agents[row.ID]; !ok {
			continue
		}
		parent := row.ParentID
		if _, ok := agents[parent]; !ok {
			parent = ""
		}
		children[parent] = append(children[parent], row)
	}
	active := func(row viewer.Row) bool {
		status := agents[row.ID].Status
		return status == "running" || status == "canceling"
	}
	order := []string{mobileOrchestrationMainID}
	seen := make(map[session.ID]bool, len(rows))
	var visit func(session.ID)
	visit = func(id session.ID) {
		if seen[id] {
			return
		}
		seen[id] = true
		if id != "" {
			order = append(order, agents[id].ID)
		}
		siblings := children[id]
		sort.SliceStable(siblings, func(i, j int) bool {
			a, b := siblings[i], siblings[j]
			if active(a) || active(b) {
				return active(a) && !active(b)
			}
			return mobileOrchestrationEnded(a).After(mobileOrchestrationEnded(b))
		})
		for _, row := range siblings {
			visit(row.ID)
		}
	}
	visit("")
	// A partial or cyclic host snapshot must still emit each known row once.
	for _, row := range rows {
		if _, ok := agents[row.ID]; ok {
			visit(row.ID)
		}
	}
	return order
}

func mobileOrchestrationEnded(row viewer.Row) time.Time {
	if row.Finish == nil {
		return time.Time{}
	}
	return row.Finish.RecordedAt
}
