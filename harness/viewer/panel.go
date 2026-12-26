package viewer

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"io/fs"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/rivo/uniseg"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

type panelRequest struct {
	action   string
	child    session.ID
	id, text string
}

// Panel supplies render/command/update hooks without owning the frontend's
// terminal or editor. Close joins all read subscriptions; it never stops a Host.
type Panel struct {
	snapshotVersion      uint64
	snapshotModelVersion uint64
	snapshotSelected     session.ID
	snapshotProblem      string
	snapshotRetry        bool
	snapshotPageVersion  uint64
	transcriptSlots      atomic.Int64
	subscriptionUsage    llm.SubscriptionObservations
	client               *Client
	parent               session.ID
	ctx                  context.Context
	cancel               context.CancelFunc
	workers              sync.WaitGroup
	updates              chan struct{}
	topologyWake         chan struct{}
	hintWake             chan struct{}
	childHints           map[session.ID]bool
	mu                   sync.Mutex
	transcript           *host.HistoryPage
	transcriptID         session.ID
	transcriptAfter      sessionstore.Sequence
	transcriptVersion    uint64
	retry                *panelRequest
	problem              string
	topologyVisible      bool
	topologyCursor       int
	childMu              sync.Mutex // serializes the scope and child display refresh
	childScope           *panelChildScope
	legacyChildren       bool
	observedChildren     map[session.ID]bool
}

// NewPanel watches the parent and refreshes children while there are targets.
// Visible topology observes a bounded batch of verified descendants.
// Every child refresh is inspection only; it never opens/resumes or sends input.
func NewPanel(ctx context.Context, parent session.ID, client *Client) *Panel {
	ctx, cancel := context.WithCancel(ctx)
	p := &Panel{client: client, parent: parent, ctx: ctx, cancel: cancel, updates: make(chan struct{}, 1), topologyWake: make(chan struct{}, 1), hintWake: make(chan struct{}, 1)}
	p.workers.Go(func() {
		for ctx.Err() == nil {
			_ = client.Watch(ctx, parent, func(n Notice) {
				p.setProblem(n.Err)
				p.hintChildren(n.ChangedChildren)
				p.notify()
				p.wakeTopology()
			})
			if !pause(ctx, time.Second) {
				return
			}
		}
	})
	p.workers.Go(p.watchChildren)
	p.workers.Go(p.watchSubscription)
	return p
}

// SetTopologyVisible is a frontend observation preference, never a Host control.
// Unselected child polls are capped and round-robin; Chat retains its old scope.
func (p *Panel) SetTopologyVisible(visible bool) {
	p.mu.Lock()
	changed := p.topologyVisible != visible
	p.topologyVisible = visible
	p.mu.Unlock()
	if changed {
		p.wakeTopology()
	}
}

func (p *Panel) wakeTopology() {
	select {
	case p.topologyWake <- struct{}{}:
	default:
	}
}

func (p *Panel) watchChildren() {
	defer func() {
		p.childMu.Lock()
		defer p.childMu.Unlock()
		p.closeChildScope()
	}()
	var next, urgent <-chan time.Time
	var remaining int
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-p.hintWake:
			if next != nil && urgent == nil && remaining > 0 {
				urgent = time.After(childDebounce)
			}
			continue
		case <-urgent:
			urgent = nil
			if next != nil && remaining > 0 {
				_, read := p.refreshBatch(remaining)
				remaining -= max(1, read)
			}
			continue
		case <-p.topologyWake:
			if next != nil {
				continue // Keep the active read rate bounded during a burst of events.
			}
		case <-next:
			next = nil
		}
		urgent = nil
		if p.refreshChildren() {
			remaining = childPriority
			next = time.After(time.Second)
		}
	}
}

func (p *Panel) refreshTargets() []session.ID {
	targets, _ := p.childTargets(time.Now())
	return targets
}

func (p *Panel) childTargets(now time.Time) (targets, wanted []session.ID) {
	return p.planChildren(now, 0)
}

// PrepareAnalysis explicitly observes all direct children, including archived
// ones. Passive topology lists use parent Operations; loading old transcripts
// belongs to the user's analysis/history request, not every UI refresh.
func (p *Panel) PrepareAnalysis(ctx context.Context) error {
	if err := p.client.Refresh(ctx, p.parent); err != nil && !errors.Is(err, ErrWatching) {
		return err
	}
	for _, row := range p.client.Model.Rows(time.Now()) {
		if row.ParentID != p.parent {
			continue
		}
		if err := p.client.Refresh(ctx, row.ID); err != nil && !errors.Is(err, ErrWatching) && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	p.notify()
	return nil
}

func (p *Panel) refreshChildren() bool {
	more, _ := p.refreshBatch(0)
	return more
}

func (p *Panel) refreshBatch(limit int) (bool, int) {
	p.childMu.Lock()
	defer p.childMu.Unlock()
	targets, wanted := p.planChildren(time.Now(), limit)
	if r, ok := p.client.Reader.(visibleChildReader); ok && !p.legacyChildren {
		return p.refreshVisibleChildren(targets, wanted, r), len(targets)
	}
	return p.refreshLegacyChildren(targets), len(targets)
}

func (p *Panel) refreshLegacyChildren(targets []session.ID) bool {
	p.mu.Lock()
	topology := p.topologyVisible
	p.mu.Unlock()
	for _, id := range targets {
		if p.ctx.Err() != nil {
			return false
		}
		version := p.client.Model.Version()
		err := p.client.refresh(p.ctx, id, topology)
		if !errors.Is(err, ErrWatching) {
			if id == p.client.Model.Selected() {
				p.setProblem(err)
			}
			if err != nil || p.client.Model.Version() != version {
				p.notify()
			}
		}
	}
	return len(targets) > 0
}
func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
func (p *Panel) Close()                   { p.cancel(); p.workers.Wait() }
func (p *Panel) Updates() <-chan struct{} { return p.updates }
func (p *Panel) notify() {
	select {
	case p.updates <- struct{}{}:
	default:
	}
}
func (p *Panel) setProblem(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.problem = ""
	if err != nil {
		p.problem = SafeText(err.Error())
	}
}
func (p *Panel) Render(width, height int) string {
	rows := p.client.Model.Rows(time.Now())
	selected := p.client.Model.Selected()
	if len(rows) == 0 {
		return clipLine("Children: loading canonical parent state", max(1, width))
	}
	var b strings.Builder
	b.WriteString("Children: /child ID /child-history /child-cancel /child-resume\n")
	count := max(1, min(6, height/4))
	start := 0
	for i, r := range rows {
		if r.ID == selected && i >= count {
			start = i - count + 1
			break
		}
	}
	end := min(len(rows), start+count)
	b.WriteString(RenderRows(rows[start:end], selected))
	if d, ok := p.client.Model.Detail(selected, time.Now()); ok && selected != p.parent {
		if m := d.Row.ProjectInstructions; m != nil {
			fmt.Fprintf(&b, "Project instructions: %s %s bytes=%d digest=%s\n", SafeText(string(m.SourceKind)), SafeText(m.SourcePath), m.ByteLength, SafeText(m.Digest))
		}
		if d.Row.Finish != nil {
			fmt.Fprintf(&b, "Finish: %s: %s\n", d.Row.Finish.Status, SafeText(d.Row.Finish.Summary))
		}
		if d.Row.Activity != "" {
			fmt.Fprintf(&b, "Activity: %s\n", SafeText(d.Row.Activity))
		}
		for _, op := range d.Row.Operations {
			fmt.Fprintf(&b, "  operation %s [%s] %s\n", SafeText(string(op.ID)), SafeText(op.Tool), op.Status)
			if b.Len() > 8192 {
				break
			}
		}
	}
	p.mu.Lock()
	if p.transcript != nil && p.transcriptID == selected {
		fmt.Fprintf(&b, "History next=%d more=%t (/child-next)\n", p.transcript.NextAfter, p.transcript.More)
		for _, item := range p.transcript.Items {
			fmt.Fprintf(&b, "%d %s\n", item.Sequence, describe(item))
		}
	}
	if p.problem != "" {
		fmt.Fprintf(&b, "Observation: %s\n", p.problem)
	}
	p.mu.Unlock()
	// Keep the panel bounded even when an external summary or line is huge.
	lines := strings.Split(b.String(), "\n")
	limit := max(1, min(24, height/2))
	if len(lines) > limit {
		lines = lines[:limit]
	}
	for i, line := range lines {
		lines[i] = clipLine(line, max(1, width))
	}
	return strings.Join(lines, "\n")
}

// clipLine measures terminal columns and never splits a grapheme cluster.
func clipLine(line string, width int) string {
	graphemes := uniseg.NewGraphemes(line)
	columns, end := 0, 0
	for graphemes.Next() {
		columns += graphemes.Width()
		if columns > width {
			break
		}
		_, end = graphemes.Positions()
	}
	return line[:end]
}
func describe(item host.HistoryItem) string {
	text := string(item.Kind)
	switch d := item.Data.(type) {
	case inbox.Input:
		if d.Kind == inbox.InputExternal {
			var value string
			if json.Unmarshal(d.Payload, &value) == nil {
				text = "human: " + value
			}
		} else if d.Kind == inbox.InputPeer {
			if peer, err := d.DecodePeerMessage(); err == nil {
				text = "peer " + peer.Sender + " [" + peer.Kind + "]: " + peer.Text
			}
		} else {
			text = "input: " + string(d.Kind)
		}
	case sessionstore.ModelResponse:
		var parts []string
		for _, out := range d.Response.Output {
			if msg, ok := out.Data.(llm.Message); ok {
				parts = append(parts, string(msg.Role)+": "+msg.Text)
			}
			if call, ok := out.Data.(llm.ToolCall); ok {
				parts = append(parts, "tool: "+call.Name+" "+call.Arguments)
			}
		}
		text = strings.Join(parts, " | ")
	case sessionstore.ToolCallStatus:
		text = "tool status: " + d.CallID
	case sessionstore.HostRecord:
		text = "host: " + d.Kind
		if d.Finish != nil {
			text = "Finish: " + d.Finish.Result.Status + ": " + d.Finish.Result.Summary
		}
	}
	return SafeText(short(text))
}
func (p *Panel) Command(ctx context.Context, line string) (string, bool) {
	parts := strings.Fields(line)
	if len(parts) == 0 {
		return "", false
	}
	switch parts[0] {
	case "/children":
		if len(parts) != 1 {
			return "usage: /children または /children start TEMPLATE -- TASK", true
		}
		p.notify()
		return "子の状態は /view orchestration で確認できます。履歴の選択は /child ID。", true
	case "/child":
		if len(parts) != 2 {
			return "usage: /child ID", true
		}
		id := session.ID(parts[1])
		if err := p.client.Model.Select(id); err != nil {
			return err.Error(), true
		}
		p.mu.Lock()
		p.setTranscriptLocked(nil, "", 0)
		p.mu.Unlock()
		if _, scoped := p.client.Reader.(visibleChildReader); scoped {
			p.refreshChildren()
		} else if id != p.parent {
			err := p.client.Refresh(ctx, id)
			if !errors.Is(err, ErrWatching) {
				p.setProblem(err)
			}
		}
		p.notify()
		p.wakeTopology()
		return "Selected " + SafeText(string(id)), true
	case "/child-history", "/child-next":
		if parts[0] == "/child-next" && len(parts) != 1 {
			return "usage: /child-next", true
		}
		p.mu.Lock()
		id, version := p.client.Model.Selected(), p.transcriptVersion
		after := sessionstore.Sequence(0)
		if parts[0] == "/child-next" && p.transcript != nil && p.transcriptID == id {
			after = p.transcript.NextAfter
		}
		p.mu.Unlock()
		limit := 12
		if parts[0] == "/child-history" {
			if len(parts) > 3 {
				return "usage: /child-history [after] [limit]", true
			}
			if len(parts) > 1 {
				n, e := strconv.ParseUint(parts[1], 10, 64)
				if e != nil {
					return "invalid history cursor", true
				}
				after = sessionstore.Sequence(n)
			}
			if len(parts) > 2 {
				n, e := strconv.Atoi(parts[2])
				if e != nil || n < 1 || n > 256 {
					return "history limit must be 1..256", true
				}
				limit = n
			}
		}
		page, err := p.client.History(ctx, id, after, limit)
		if err != nil {
			return err.Error(), true
		}
		p.mu.Lock()
		if p.transcriptVersion == version && p.client.Model.Selected() == id {
			p.setTranscriptLocked(&page, id, after)
		}
		p.mu.Unlock()
		p.notify()
		return fmt.Sprintf("History next=%d more=%t", page.NextAfter, page.More), true
	// Instructions reach a child only through its parent agent; people
	// observe children and may cancel or resume them, but not steer them.
	case "/child-cancel", "/child-resume":
		if parts[0] == "/child-resume" && len(parts) != 1 {
			return "usage: /child-resume （先に /child ID で選択）", true
		}
		text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), parts[0]))
		request := panelRequest{action: parts[0], child: p.client.Model.Selected(), id: uuid.New().String(), text: text}
		return p.execute(ctx, request), true
	case "/child-retry":
		if len(parts) != 1 {
			return "usage: /child-retry", true
		}
		p.mu.Lock()
		request := p.retry
		p.mu.Unlock()
		if request == nil {
			return "再確認を待っている子の依頼はありません。", true
		}
		return p.execute(ctx, *request), true
	default:
		return "", false
	}
}

// SubmissionUncertain distinguishes an absent acknowledgement from an
// explicit refusal. A transport failure may follow a committed write.
func SubmissionUncertain(err error) bool {
	return err != nil && !errors.Is(err, host.ErrConflict) && !errors.Is(err, host.ErrStopped) &&
		!errors.Is(err, host.ErrStaleGeneration) && !errors.Is(err, fs.ErrNotExist) &&
		!errors.Is(err, ErrUnavailable) && !errors.Is(err, ErrStale)
}

func (p *Panel) execute(ctx context.Context, r panelRequest) string {
	var err error
	switch r.action {
	case "/child-cancel":
		_, err = p.client.Cancel(ctx, r.child, r.id, r.text)
	case "/child-resume":
		err = p.client.Resume(ctx, r.child, r.id)
	}
	uncertain := SubmissionUncertain(err)
	p.mu.Lock()
	if uncertain {
		p.retry = &r
	} else {
		p.retry = nil
	}
	p.mu.Unlock()
	p.notify()
	target := SafeText(string(r.child))
	op := "停止"
	if r.action == "/child-resume" {
		if err == nil {
			return "子 " + target + " の管理状態を確認しました。"
		}
		if uncertain {
			return "子 " + target + " の管理状態を確認できません。/child-retry で再確認"
		}
		return "子 " + target + " の管理状態を確認できません。/view orchestration で状態を確認してください。"
	}
	if uncertain {
		return "子への依頼結果が不明です。" + target + " の" + op + "受付を確認できません。/child-retry で再確認"
	}
	if err != nil {
		return "子への依頼を受け付けられません。" + target + " の" + op + "対象を /view orchestration で確認してください。"
	}

	return target + " に停止を依頼しました。状態は /view orchestration で確認できます。"
}
