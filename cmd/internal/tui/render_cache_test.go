package tui

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func cachedFrameOracle(t *testing.T, s Snapshot, u UIState, width, height int) Frame {
	t.Helper()
	got := RenderFrame(s, u, width, height)
	u.cache, u.index = nil, nil
	want := RenderFrame(s, u, width, height)
	if !reflect.DeepEqual(got, want) {
		for i := range min(len(got.Lines), len(want.Lines)) {
			if got.Lines[i] != want.Lines[i] {
				t.Errorf("row %d: cached %q; fresh %q", i, got.Lines[i], want.Lines[i])
			}
		}
		t.Fatalf("cached frame differs from fresh rendering (cursor %d,%d / %d,%d)", got.CursorX, got.CursorY, want.CursorX, want.CursorY)
	}
	return got
}

func TestRenderCacheInvalidationMatchesFreshFrames(t *testing.T) {
	t.Parallel()
	s, u := orchestrationFixture()
	s.Version, u.Viewer.Version = 1, 1
	s.Progress = nil
	u.Theme = Theme{Hyperlinks: true}
	s.Entries = []Entry{{Role: "you", Text: "inspect"}, {Role: "agent", Text: markdownRenderSample1, Calls: []Receipt{{Name: "Bash", Target: "go test ./...", Operations: []operation.ID{"test"}, Status: operation.StatusReady, StartedAt: u.Now.Add(-time.Second)}}}}
	s.Operations = []operation.Operation{{ID: "test", ToolName: "Bash", Status: operation.StatusReady}}
	u.cache = &bodyCache{}
	u.View = ViewSplit
	u.Viewer.Rows[1].Runtime = viewer.RuntimeRunning
	u.Viewer.Rows[1].Elapsed = viewer.Duration{Known: true, Value: time.Second}
	width, height := 160, 48
	cachedFrameOracle(t, s, u, width, height)
	steps := []struct {
		name   string
		change func()
	}{
		{"typing", func() { u.Input = "hello 日本語"; u.Cursor = len(u.Input) }},
		{"cursor", func() { u.Cursor = 1 }},
		{"entry update", func() { s.Entries[1].Text = markdownRenderSample2 + "\n\n[docs](https://example.com)"; s.Version++ }},
		{"operation update", func() { s.Operations[0].Status = operation.StatusCompleted; s.Version++ }},
		{"child finish", func() {
			u.Viewer.Rows[1].Finish = &viewer.Finish{Status: "completed", RecordedAt: u.Now}
			u.Viewer.Version++
		}},
		{"width", func() { width = 100 }},
		{"NO_COLOR", func() { u.Theme.NoColor = true }},
		{"plain", func() { u.Theme.Plain = true }},
		{"restore color", func() { u.Theme.NoColor, u.Theme.Plain = false, false }},
		{"ascii", func() { u.Theme.ASCII = true }},
		{"time and spinner", func() { s.WaitingForModel = true; s.LatestAt = u.Now; s.Version++; u.Now = u.Now.Add(3 * time.Second) }},
		{"spinner without data update", func() { u.Now = u.Now.Add(120 * time.Millisecond) }},
		{"elapsed without data update", func() { u.Now = u.Now.Add(2 * time.Second) }},
		{"approval enters", func() {
			s.Permissions = permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 1, Pending: []permission.Pending{{ID: "approval", Tool: "Bash", Scope: "go test ./..."}}}
			s.Version++
		}},
		{"approval picker", func() { u.Picker = operationPermissionConfirmation(s, s.Permissions.Pending[0]) }},
		{"approval leaves", func() { s.Permissions.Pending = nil; s.Permissions.Revision++; s.Version++; u.Picker = nil }},
		{"progress", func() {
			s.Progress = &host.Progress{Mode: "streaming", Text: "## New draft\n\n| **Key** | Value |\n|---|---|\n| Go | `fmt` |\n\n```go\nreturn 1\n"}
			s.Version++
		}},
		{"disconnect", func() { s.Connected = false; s.OfflineSince = u.Now; s.Version++ }},
		{"reconnect", func() { s.Connected = true; s.Version++ }},
		{"command menu", func() { u.Input = "/view"; u.Cursor = len(u.Input) }},
		{"plain input", func() { u.Input = "normal"; u.Cursor = len(u.Input) }},
		{"chat dock", func() { u.View = ViewChat }},
		{"chat dock repeated", func() { u.Now = u.Now.Add(time.Second) }},
		{"split", func() { u.View = ViewSplit; width = 160 }},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			step.change()
			cachedFrameOracle(t, s, u, width, height)
			u.Input += "x"
			u.Cursor = len(u.Input)
			cachedFrameOracle(t, s, u, width, height)
		})
	}
}

func TestRenderCacheRetainsBodiesAndProtectsUpdatedLabels(t *testing.T) {
	t.Parallel()
	s, u := orchestrationFixture()
	s.Version, u.Viewer.Version = 1, 1
	u.cache = &bodyCache{}
	u.View = ViewSplit
	s.Progress = nil
	s.Entries = []Entry{{Role: "agent", Text: "retained markdown"}}
	cachedFrameOracle(t, s, u, 160, 48)
	if len(u.cache.entries) != 1 {
		t.Fatal("canonical body was not cached")
	}
	u.Now = u.Now.Add(time.Second)
	cachedFrameOracle(t, s, u, 160, 48)
	if len(u.cache.entries) != 1 {
		t.Fatal("clock tick discarded unchanged body formatting")
	}
	u.Viewer.Rows[1].Label = "api_key=synthetic-sensitive-value"
	u.Viewer.Version++
	f := cachedFrameOracle(t, s, u, 160, 48)
	text := strings.Join(f.Lines, "\n")
	if strings.Contains(text, "synthetic-sensitive-value") || !strings.Contains(text, "[protected]") {
		t.Fatal("updated label bypassed the secret guard")
	}
}

func TestMarkdownCacheRetainsAnalysisOnlyAcrossLayoutChanges(t *testing.T) {
	t.Parallel()
	s, u := idleSnapshot(), UIState{View: ViewChat, Now: time.Unix(100, 0), cache: &bodyCache{}}
	s.Version, u.Viewer.Version = 1, 1
	s.Entries = []Entry{{Role: "agent", Text: markdownRenderSample1}}
	c := u.cache
	key := bodyKey{role: "agent", text: markdownRenderSample1}
	cachedFrameOracle(t, s, u, 160, 48)
	first := c.entries[key]
	if len(first.markdown.blocks) == 0 || len(first.rows) == 0 {
		t.Fatal("canonical Markdown analysis or layout was not cached")
	}
	previous := &first.rows[0]
	for _, view := range []struct {
		width int
		theme Theme
	}{
		{79, Theme{}},
		{79, Theme{NoColor: true}},
		{79, Theme{Plain: true}},
		{79, Theme{ASCII: true}},
		{160, Theme{}},
	} {
		u.Theme = view.theme
		cachedFrameOracle(t, s, u, view.width, 48)
		entry := c.entries[key]
		if len(entry.markdown.blocks) == 0 || &entry.markdown.blocks[0] != &first.markdown.blocks[0] {
			t.Fatalf("analysis not reused at width %d with theme %+v", view.width, view.theme)
		}
		if len(entry.rows) == 0 || &entry.rows[0] == previous || &entry.rows[0] == &first.rows[0] {
			t.Fatalf("stale layout used at width %d with theme %+v", view.width, view.theme)
		}
		previous = &entry.rows[0]
	}
	s.Entries[0].Text = markdownRenderSample2
	s.Version++
	cachedFrameOracle(t, s, u, 160, 48)
	if _, ok := c.entries[key]; ok || len(c.entries) != 1 {
		t.Fatal("analysis/layout of a dropped entry retained")
	}
}

func TestConversationEntryRangesTrackTimedChipWrap(t *testing.T) {
	t.Parallel()
	s, u := idleSnapshot(), UIState{Now: time.Unix(100, 0), cache: &bodyCache{}}
	s.Version, u.Viewer.Version = 1, 1
	s.Entries = []Entry{
		{Sequence: 1, Role: "agent", Text: "**first**", Calls: []Receipt{
			{Name: "SubagentStart", Status: operation.StatusReady, StartedAt: u.Now.Add(-9 * time.Second)},
			{Name: "SubagentStart", Status: operation.StatusCompleted},
		}},
		{Sequence: 1, Role: "agent", Text: "**second**"},
	}
	s.Progress = &host.Progress{Mode: "streaming", Text: "**draft**"}
	l := layout{text: 38} // two child-dispatch chips fit at 9s, not at 10s
	c := u.cache
	c.conversationRows(s, u, l)
	before := []scrollEntryRange{
		{id: scrollEntryID{sequence: 1, ordinal: 2}, start: 0, end: 2},
		{id: scrollEntryID{sequence: 1, ordinal: 1}, start: 3, end: 4},
		{id: scrollEntryID{ordinal: -1}, start: 5, end: 6},
	}
	if got := c.conversation.entryRanges; !reflect.DeepEqual(got, before) {
		t.Fatalf("before elapsed-width change: got %+v, want %+v", got, before)
	}
	u.Now = u.Now.Add(time.Second) // 9s -> 10s forces the second chip onto its own row.
	got := c.conversationRows(s, u, l)
	var fresh conversationCache
	u.cache, u.collect = nil, &fresh
	want := conversation(s, u, l)
	if len(want) != 7 || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(c.conversation.entryRanges, fresh.entryRanges) {
		t.Fatalf("after elapsed-width change: got %d rows / %+v, want %d rows / %+v", len(got), c.conversation.entryRanges, len(want), fresh.entryRanges)
	}
}

func TestWorkCardCacheClockUsesActiveRowsAndKeepsBeads(t *testing.T) {
	t.Parallel()
	const width, height = 160, 48
	// Overflow both the card viewport and the bead row; the large benchmark
	// keeps its original stress data. Two operations cover ready and completed.
	const active, completed = height + 1, width + 1
	s, u := renderSession(2, active, completed, 2)
	cachedFrameOracle(t, s, u, width, height)
	index := u.cache.work
	if len(index.rows) != active+1 || len(index.beads) != completed {
		t.Fatal("clock index includes completed children", len(index.rows), len(index.beads))
	}
	for _, delta := range []time.Duration{time.Second, 6 * time.Minute, 11 * time.Minute} {
		u.Now = u.Now.Add(delta)
		cachedFrameOracle(t, s, u, width, height)
		if u.cache.work != index {
			t.Fatal("clock rebuilt static child ordering/beads")
		}
	}
}

func TestProjectionVersionIncludesLocalPermissionAndConnectionUpdates(t *testing.T) {
	t.Parallel()
	m := NewModel("s")
	initial := m.Version()
	m.status("connected", true)
	if m.Version() <= initial {
		t.Fatal("connection change did not invalidate frames")
	}
	m.mu.Lock()
	m.state.Generation = "g"
	m.mu.Unlock()
	before := m.Version()
	m.setPermissions("g", permission.ModeSnapshot{Revision: 1, Pending: []permission.Pending{{ID: "p"}}})
	if m.Snapshot().Version <= before {
		t.Fatal("permission change did not invalidate frames")
	}
}

type stoppedVersionReader struct {
	*fakeClient
	checks int
	cancel context.CancelFunc
}

func (r *stoppedVersionReader) Version(context.Context, session.ID) (host.ObservationVersion, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checks++
	if r.checks == 2 {
		r.view.Generation = "resumed"
		r.view.Revision = 2
		r.view.History.Items = append(r.view.History.Items, host.HistoryItem{Sequence: 2, Kind: sessionstore.ItemInput, Data: inbox.Input{ID: "resumed-input", Kind: inbox.InputExternal, Payload: []byte(`"resumed message"`)}})
		r.view.History.NextAfter = 2
	}
	if r.checks == 3 {
		r.cancel()
	}
	return host.ObservationVersion{Generation: r.view.Generation, Revision: r.view.Revision}, nil
}

func TestStoppedTUIWatchUsesVersionAndObservesResume(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := newFake()
	f.view.Running = false
	f.view.History = host.HistoryPage{Items: []host.HistoryItem{{Sequence: 1, Kind: sessionstore.ItemInput, Data: inbox.Input{ID: "initial", Kind: inbox.InputExternal, Payload: []byte(`"initial message"`)}}}, NextAfter: 1}
	close(f.events)
	r := &stoppedVersionReader{fakeClient: f, cancel: cancel}
	m := NewModel("s")
	if err := Watch(ctx, r, m, func() {}); err != context.Canceled {
		t.Fatal(err)
	}
	s := m.Snapshot()
	if r.subscribes != 2 || s.Generation != "resumed" || s.After != 2 || len(s.Entries) != 2 {
		t.Fatal("unchanged poll copied snapshot or resume was missed", r.subscribes, s.Generation, s.After)
	}
}

func TestOffscreenCardRowsAreNotRetainedAcrossScrollOrView(t *testing.T) {
	t.Parallel()
	const width, height = 160, 32
	s, u := renderSession(8, 80, 3, 0)
	u.View = ViewOrchestration
	first := cachedFrameOracle(t, s, u, width, height)
	shown := map[session.ID]bool{}
	for _, h := range first.hits {
		if !h.fold && h.id != s.ID {
			shown[h.id] = true
		}
	}
	for id := range u.cache.cardRows {
		if !shown[id] {
			t.Fatalf("offscreen card retained %s", id)
		}
	}
	if first.OrchestrationMax <= 0 || len(u.cache.cardRows) == 0 || len(u.cache.cardRows) != len(shown) {
		t.Fatalf("card cache includes offscreen rows: %d for %d rows", len(u.cache.cardRows), first.OrchestrationHeight)
	}
	firstIDs := make(map[session.ID]bool)
	for id := range u.cache.cardRows {
		firstIDs[id] = true
	}
	u.OrchestrationScroll = first.OrchestrationMax
	cachedFrameOracle(t, s, u, width, height)
	for id := range u.cache.cardRows {
		if firstIDs[id] {
			t.Fatalf("first viewport's laid-out rows retained at the bottom: %s", id)
		}
	}
	u.View = ViewChat
	chat := cachedFrameOracle(t, s, u, width, height)
	if chat.ConversationRows == 0 || u.cache.work != nil || u.cache.cardRows != nil {
		t.Fatal("Chat retains the hidden work pane's projection or rows")
	}
	u.View = ViewOrchestration
	cachedFrameOracle(t, s, u, width, height)
	if u.cache.conversation.valid || u.cache.conversation.rows != nil || u.cache.entries != nil {
		t.Fatal("Orchestration retains the hidden conversation row and body backing")
	}
}

func TestRendererReleasesRowsBeyondShorterFrame(t *testing.T) {
	t.Parallel()
	var r Renderer
	r.Draw(Frame{Width: 80, Height: 24, Lines: []string{"one", "two", "old row"}})
	if got := r.Draw(Frame{Width: 80, Height: 24, Lines: []string{"one"}}); !strings.Contains(got, "\x1b[3;1H\x1b[K") {
		t.Fatalf("old terminal row was not erased: %q", got)
	}
	if r.previous[:cap(r.previous)][2] != "" {
		t.Fatal("shorter cached frame still references old painted rows")
	}
}

func TestConversationViewerRefreshKeepsRowsAndUpdatesBadges(t *testing.T) {
	s, u := orchestrationFixture()
	s.Version, u.Viewer.Version, u.View, u.cache = 1, 1, ViewChat, &bodyCache{}
	s.Entries = []Entry{
		{Role: "you", Text: "確認\n\n次の行"},
		{Role: "agent", Calls: []Receipt{{Name: "SubagentStart", Operations: []operation.ID{"spawn-a"}, Status: operation.StatusCompleted}}},
		{Role: "peer", PeerID: "child-a", PeerKind: "progress"},
		{Role: "agent", Text: "結果"},
	}
	all := u.Viewer.Rows
	u.Viewer.Rows = all[:1]
	draw := func() string {
		u.Viewer.Version++
		return frameText(cachedFrameOracle(t, s, u, 96, 36))
	}
	if text := draw(); strings.Contains(text, "報告 [A]") {
		t.Fatal("unexpected badge", text)
	}
	u.Viewer.Rows = all
	if text := draw(); !strings.Contains(text, "報告 [A]") || !strings.Contains(text, "inspect parser") {
		t.Fatal("missing newly attached child", text)
	}
	frame := u.cache.frame
	u.Viewer.Rows[1].OutputTPS = 123
	u.Viewer.Selected = "child-a"
	draw()
	u.Viewer.Rows[1].Label = "review parser"
	u.Viewer.Rows[1].Finish = &viewer.Finish{Status: "failed"}
	if text := draw(); !strings.Contains(text, "review parser") || strings.Contains(text, "inspect parser") {
		t.Fatal("stale completed dispatch", text)
	}
	if u.cache.frame != frame {
		t.Fatal("viewer-only changes rebuilt the whole conversation")
	}
	u.Viewer.Rows[1].CreatedAt = u.Now
	if text := draw(); !strings.Contains(text, "報告 [C]") {
		t.Fatal("stale report badge", text)
	}
	u.Viewer.Rows = all[:1]
	if text := draw(); strings.Contains(text, "報告 [C]") || strings.Contains(text, "review parser") {
		t.Fatal("stale child after removal", text)
	}
}

func TestConversationViewerChipResizePreservesEntryRanges(t *testing.T) {
	s, u := orchestrationFixture()
	s.Version, u.Viewer.Version, u.View, u.cache = 1, 1, ViewChat, &bodyCache{}
	chips := []Receipt{
		{Name: "SubagentStart", Operations: []operation.ID{"spawn-a"}, Status: operation.StatusCompleted},
		{Name: "SubagentStart", Operations: []operation.ID{"spawn-b"}, Status: operation.StatusCompleted},
	}
	s.Entries = []Entry{
		{Role: "agent", Sequence: 1, Text: "first", Calls: chips},
		{Role: "agent", Sequence: 2, Text: "second", Calls: chips},
		{Role: "you", Sequence: 3, Text: "last"},
	}
	var initial int
	for i, n := range []int{1, 60, 1} {
		u.Viewer.Rows[1].Label = strings.Repeat("x", n)
		u.Viewer.Rows[2].Label = strings.Repeat("y", n)
		u.Viewer.Version++
		got := cachedFrameOracle(t, s, u, 44, 18)
		fresh := u
		fresh.cache = &bodyCache{}
		RenderFrame(s, fresh, 44, 18)
		if !reflect.DeepEqual(u.cache.conversation.entryRanges, fresh.cache.conversation.entryRanges) {
			t.Fatal("cached scroll anchors differ from fresh ones", u.cache.conversation.entryRanges)
		}
		if i == 0 {
			initial = got.ConversationRows
		}
		if i == 1 && got.ConversationRows != initial+2 || i == 2 && got.ConversationRows != initial {
			t.Fatalf("unexpected wrapping pass %d: %d, initial %d", i, got.ConversationRows, initial)
		}
	}
}

func TestConversationChipTracksApprovalWithoutOperationChange(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	s.Version, u.Viewer.Version, u.View, u.cache = 1, 1, ViewChat, &bodyCache{}
	s.Entries = []Entry{{Role: "agent", Calls: []Receipt{{Name: "SubagentStart", Operations: []operation.ID{"pending"}, Status: operation.StatusAwaiting}}}}
	cachedFrameOracle(t, s, u, 90, 20)
	s.Version++
	s.Permissions = permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Pending: []permission.Pending{{ID: "pending"}}}
	if text := frameText(cachedFrameOracle(t, s, u, 90, 20)); !strings.Contains(text, "承認待ち") {
		t.Fatal("stale operation state", text)
	}
}
