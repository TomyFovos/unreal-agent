package tui

import (
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func orchestrationFixture() (Snapshot, UIState) {
	s, u := idleSnapshot(), plainUI()
	s.ID, s.TurnID = "main", "turn-7"
	s.Selection = &sessionstore.RuntimeSelection{Version: 1, Provider: "claude-code", Model: "opus", Effort: "high", Revision: 7, Binding: "credential-binding-never-shown"}
	s.Entries = []Entry{{Role: "you", Text: "raw-prompt-never-shown"}, {Role: "agent", Text: "raw-response-never-shown"}}
	s.Progress = &host.Progress{Mode: "streaming", Text: "draft-never-shown"}
	u.Viewer = viewer.PanelSnapshot{ParentID: s.ID, Selected: s.ID, Rows: []viewer.Row{
		{ID: s.ID, Selection: s.Selection, Runtime: viewer.RuntimeRunning, Generation: "g", ObservedModel: "claude-opus-fixture"},
		{ID: "child-a", ParentID: s.ID, Depth: 1, ParentOperationID: "spawn-a", ParentOperationStatus: operation.StatusReady, Generation: "child-a-generation", Label: "inspect parser", Selection: &sessionstore.RuntimeSelection{Version: 1, Provider: "openai-codex", Model: "gpt-fixture", Effort: "medium", Revision: 2}, Operations: []viewer.OperationRow{
			{ID: "read-a", Tool: "read", Target: "stream.go", Status: operation.StatusCompleted, Sequence: 3},
			{ID: "test-a", Tool: "Bash", Target: "go test ./...", Status: operation.StatusReady, Sequence: 4},
		}},
		{ID: "child-b", ParentID: s.ID, Depth: 1, ParentOperationID: "spawn-b", ParentOperationStatus: operation.StatusCompleted, Label: "update tests", Finish: &viewer.Finish{Status: "completed", RecordedAt: time.Unix(3, 0), Summary: "private-finish-body-never-shown"}, Selection: &sessionstore.RuntimeSelection{Version: 1, Provider: "claude-code", Model: "sonnet", Effort: "high", Revision: 1}},
		{ID: "child-c", ParentID: s.ID, Depth: 1, ParentOperationID: "spawn-c", ParentOperationStatus: operation.StatusFailed, Label: "check failure", Selection: &sessionstore.RuntimeSelection{Version: 1, Provider: "openai-codex", Model: "gpt-other", Effort: "low"}},
	}}
	return s, u
}

func topologyNode(t *testing.T, o OrchestrationSnapshot, id string) OrchestrationNode {
	t.Helper()
	for _, n := range o.Nodes {
		if n.ID == id {
			return n
		}
	}
	t.Fatalf("missing topology node %s", id)
	return OrchestrationNode{}
}

func TestOrchestrationProjectionCrossProviderOwnershipAndIndependentRuntime(t *testing.T) {
	s, u := orchestrationFixture()
	beforeRows, err := json.Marshal(u.Viewer.Rows, json.Deterministic(true), jsonv1.FormatDurationAsNano(true))
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(s.Selection)
	o := BuildOrchestration(s, u.Viewer, u.Now, 128)
	parent, a, b, c := topologyNode(t, o, "agent:main"), topologyNode(t, o, "agent:child-a"), topologyNode(t, o, "agent:child-b"), topologyNode(t, o, "agent:child-c")
	if o.Session != "main" || o.Turn != "turn-7" || parent.Provider != "claude-code" || parent.RuntimeRevision != 7 || parent.ObservedModel != "claude-opus-fixture" || a.Provider != "openai-codex" || a.Model != "gpt-fixture" || a.Effort != "medium" || b.Provider != "claude-code" || b.Status != "done" || c.Status != "failed" {
		t.Fatal("incorrect independent runtime/status metadata", o.Nodes)
	}
	if a.ParentID != parent.ID || topologyNode(t, o, "agent:child-a/op:test-a").ParentID != a.ID {
		t.Fatal("operation/child ownership linkage lost")
	}
	data, err := json.Marshal(o, jsonv1.FormatDurationAsNano(true))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "never-shown") {
		t.Fatal("raw/secret content leaked into projection")
	}
	// Changing the parent does not mutate already-created children or observed
	// model identities. A stale parent observation must not cross the switch.
	s.Selection = &sessionstore.RuntimeSelection{Version: 1, Provider: "openai-codex", Model: "gpt-new", Effort: "medium", Revision: 8}
	o = BuildOrchestration(s, u.Viewer, u.Now, 128)
	if topologyNode(t, o, "agent:main").ObservedModel != "" || topologyNode(t, o, "agent:main").Provider != "openai-codex" || topologyNode(t, o, "agent:child-b").Model != "sonnet" || topologyNode(t, o, "agent:child-a").RuntimeRevision != 2 {
		t.Fatal("parent switch overwrote child or reused an old observation")
	}
	// The opposite direction also displays a running Claude child under Codex.
	other := u.Viewer
	other.Rows = append([]viewer.Row(nil), u.Viewer.Rows...)
	other.Rows[2].Finish = nil
	other.Rows[2].ParentOperationStatus = operation.StatusReady
	if child := topologyNode(t, BuildOrchestration(s, other, u.Now, 128), "agent:child-b"); child.Provider != "claude-code" || child.Status != "running" {
		t.Fatal("Codex parent / Claude child projection", child)
	}
	afterRows, err := json.Marshal(u.Viewer.Rows, json.Deterministic(true), jsonv1.FormatDurationAsNano(true))
	if err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(u.Viewer.Rows[0].Selection)
	if !slices.Equal(beforeRows, afterRows) || !slices.Equal(before, after) {
		t.Fatal("read-only projection mutated its source")
	}
}

func TestOrchestrationNestedChildrenCycleDefenseAndBound(t *testing.T) {
	s, u := orchestrationFixture()
	u.Viewer.Rows = append(u.Viewer.Rows, viewer.Row{ID: "child-a1", ParentID: "child-a", Depth: 2, ParentOperationStatus: operation.StatusAwaiting, Label: "nested task"})
	o := BuildOrchestration(s, u.Viewer, u.Now, 128)
	if topologyNode(t, o, "agent:child-a1").ParentID != "agent:child-a" {
		t.Fatal("nested lineage lost")
	}
	rows := cardTestRows(o, 90, Theme{Plain: true})
	var nested string
	for _, r := range rows {
		if strings.Contains(r.plain(), "nested task") {
			nested = r.plain()
		}
	}
	if !strings.HasPrefix(nested, "  ▌[B] nested task") {
		t.Fatal("nested card indentation absent", nested)
	}
	u.Viewer.Rows = append(u.Viewer.Rows, viewer.Row{ID: "cycle-x", ParentID: "cycle-y", Label: "cycle x"}, viewer.Row{ID: "cycle-y", ParentID: "cycle-x", Label: "cycle y"})
	o = BuildOrchestration(s, u.Viewer, u.Now, 128)
	text := ""
	for _, r := range cardTestRows(o, 90, Theme{}) {
		text += r.plain() + "\n"
	}
	if !strings.Contains(text, "不明") || strings.Count(text, "cycle x") != 1 || strings.Count(text, "cycle y") != 1 {
		t.Fatal("cycle did not fail safe", text)
	}
	for i := range 2000 {
		u.Viewer.Rows[0].Operations = append(u.Viewer.Rows[0].Operations, viewer.OperationRow{ID: operation.ID(fmt.Sprintf("op-%04d", i)), Tool: "read", Status: operation.StatusCompleted, Sequence: sessionstore.Sequence(i + 1)})
	}
	o = BuildOrchestration(s, u.Viewer, u.Now, 64)
	if len(o.Nodes) > 64 || o.Hidden == 0 || len(cardTestRows(o, 80, Theme{})) > 64*6+2 {
		t.Fatal("unbounded topology", len(o.Nodes), o.Hidden)
	}
	if topologyNode(t, o, "agent:child-a/op:test-a").Status != "running" {
		t.Fatal("old operations displaced the active path")
	}
	_ = topologyNode(t, o, "agent:main/op:op-1999")
}

func TestOrchestrationUnknownDisconnectedResyncAndFailure(t *testing.T) {
	s, u := orchestrationFixture()
	u.Viewer.Rows[1].Selection = nil
	u.Viewer.Rows[1].NeedsResync = true
	u.Viewer.Rows[1].Problem = "raw-internal-body-never-shown"
	o := BuildOrchestration(s, u.Viewer, u.Now, 128)
	a := topologyNode(t, o, "agent:child-a")
	if a.RuntimeKnown || a.Provider != "" || a.Status != "unknown" || a.Problem != "resync required" {
		t.Fatal("unknown metadata guessed", a)
	}
	s.Connected, s.Status = false, "resyncing"
	o = BuildOrchestration(s, u.Viewer, u.Now, 128)
	if topologyNode(t, o, "agent:main").Status != "unknown" || topologyNode(t, o, "agent:child-a/op:test-a").Status != "unknown" || topologyNode(t, o, "agent:child-b").Status != "unknown" {
		t.Fatal("disconnection fabricated activity or erased canonical Finish")
	}
	s.Connected, s.Failure = true, "provider-internal-secret-never-shown"
	s.Status = "failed"
	s.Entries = append(s.Entries, Entry{Role: "error", Code: "external_reauth_required", Text: "private-error-never-shown"})
	o = BuildOrchestration(s, u.Viewer, u.Now, 128)
	if topologyNode(t, o, "agent:main").Problem != "auth required" {
		t.Fatal("safe auth status absent")
	}
	u.View = ViewOrchestration
	f := RenderFrame(s, u, 80, 24)
	if !strings.Contains(frameText(f), "応答を取得できませんでした") || strings.Contains(frameText(f), "provider-internal-secret-never-shown") || strings.Contains(frameText(f), "private-error-never-shown") || strings.Contains(frameText(f), "raw-internal-body-never-shown") {
		t.Fatal("Orchestration displayed body/error detail", frameText(f))
	}
}

func TestOrchestrationClaudePermissionFailureAttentionAndComposer(t *testing.T) {
	for _, failure := range []string{
		`call model for turn "turn-id": Claude tool bridge: provider permission denied (decision_reason_type=asyncAgent; scope=unreal_tool_call)`,
		`call model for turn "turn-id": Claude Code: provider permission denied (decision_reason_type=unknown; scope=unknown)`,
		`call model for turn "turn-id": Claude tool bridge allowlist is inactive: organization requires managed permission rules (allowed=0/7)`,
	} {
		s, u := orchestrationFixture()
		s.Status, s.Failure = "failed", failure
		u.View = ViewOrchestration
		parent := topologyNode(t, BuildOrchestration(s, u.Viewer, u.Now, 128), "agent:main")
		if parent.Problem != "provider permission denied" {
			t.Fatal("lost closed provider failure", parent)
		}
		for _, size := range [][2]int{{44, 14}, {60, 20}, {80, 24}, {130, 30}} {
			for _, theme := range []Theme{{}, {NoColor: true}, {Plain: true}, {ASCII: true}} {
				u.Theme = theme
				frame := RenderFrame(s, u, size[0], size[1])
				text := frameText(frame)
				if len(frame.Lines) != size[1] || frame.CursorY != size[1]-2 || !strings.Contains(text, "操作が許可されませんでした") || strings.Contains(text, "turn-id") {
					t.Fatal("Orchestration leaked error details or displaced composer", size)
				}
			}
		}
	}
}

func TestOrchestrationOperationStatesSafeTargetsAndHighlight(t *testing.T) {
	s, u := orchestrationFixture()
	states := []operation.Status{operation.StatusAwaiting, operation.StatusReady, operation.StatusCompleted, operation.StatusFailed, operation.StatusCanceled, "invalid"}
	words := []string{"running", "running", "done", "failed", "canceled", "unknown"}
	for i, status := range states {
		s.Operations = []operation.Operation{{ID: "parent-op", ToolName: "edit", Status: status, State: []byte(`{"TerminalError":"private-error-never-shown","arguments":"raw-args-never-shown"}`)}}
		s.Entries = append(s.Entries, Entry{Calls: []Receipt{{Name: "edit", Target: "render.go", Operations: []operation.ID{"parent-op"}}}})
		o := BuildOrchestration(s, u.Viewer, u.Now, 128)
		n := topologyNode(t, o, "agent:main/op:parent-op")
		if n.Status != words[i] || n.SafeTarget != "render.go" || n.Active != (i < 2) {
			t.Fatal("incorrect tool state", n)
		}
		rows := cardTestRows(o, 90, Theme{})
		var text string
		for _, r := range rows {
			text += r.plain() + "\n"
			if strings.Contains(r.plain(), "parent-op") {
				t.Fatal("internal operation ID used as tool title")
			}
		}
		if strings.Contains(text, "never-shown") || strings.Contains(text, "queued") {
			t.Fatal("raw state or legacy status", text)
		}
	}
}

func TestOrchestrationResponsiveViewsRailComposerAndThemes(t *testing.T) {
	s, u := orchestrationFixture()
	u.Viewer.Rows[1].Label = "猫👩🏽‍💻é parser inspection"
	u.Input = "猫👩🏽‍💻é\nsecond composer line"
	u.Cursor = len(u.Input)
	for _, view := range []ViewMode{ViewChat, ViewOrchestration, ViewSplit} {
		for _, size := range [][2]int{{44, 14}, {60, 20}, {80, 24}, {119, 24}, {120, 24}, {159, 30}, {160, 40}, {220, 40}} {
			for _, theme := range []Theme{{}, {NoColor: true}, {Plain: true}, {Plain: true, ASCII: true}} {
				u.View, u.Theme = view, theme
				f := RenderFrame(s, u, size[0], size[1])
				exportFrameBounds(t, f, size[0], size[1])
				if f.View != view.effective(size[0]) || f.CursorY != size[1]-2 || len(f.Lines) != size[1] {
					t.Fatal("view/composer misplaced", f.View, size)
				}
				text := sgrRE.ReplaceAllString(frameText(f), "")
				if !utf8.ValidString(text) || strings.ContainsAny(text, "\x1b\r\a") {
					t.Fatal("invalid terminal text")
				}
				if f.View == ViewSplit {
					if f.Lines[1] != "" || f.OrchestrationY != 2 || f.ConversationY != 2 || strings.HasPrefix(sgrRE.ReplaceAllString(f.Lines[2], ""), "Chat") || !strings.Contains(sgrRE.ReplaceAllString(f.Lines[2], ""), "メイン") {
						t.Fatal("Split panes must start together without a Chat heading")
					}
					if strings.Contains(text, "child agents") || strings.Contains(text, "Chat") || !strings.Contains(text, "メイン") || !strings.Contains(text, "raw-response") {
						t.Fatal("Split duplicate rail or missing panes", text)
					}
					if strings.Count(text, "child-a") > 1 {
						t.Fatal("child duplicated in Split", text)
					}
				} else if f.View == ViewChat && strings.Contains(text, theme.chrome("◆ メイン")) {
					t.Fatal("Chat shows the Split work pane")
				}
				if f.View == ViewOrchestration && strings.Contains(text, "never-shown") {
					t.Fatal("conversation leaked into read-only topology", text)
				}
				if theme.Plain && sgrRE.MatchString(frameText(f)) {
					t.Fatal("plain emitted SGR")
				}
				if theme.NoColor {
					for _, match := range sgrRE.FindAllStringSubmatch(frameText(f), -1) {
						for _, code := range strings.Split(match[1], ";") {
							if code != "0" && code != "1" && code != "2" && code != "7" {
								t.Fatal("NO_COLOR color", code)
							}
						}
					}
				}
				if theme.ASCII && strings.ContainsAny(text, "├└│─▸✓✗⊘◌·↑↓›…") {
					t.Fatal("Unicode chrome in ASCII")
				}
			}
		}
	}
	if u.View != ViewSplit {
		t.Fatal("render resize mutated selected view")
	}
	for _, width := range []int{80, 120, 80, 160} {
		f := RenderFrame(s, u, width, 24)
		if f.View != ViewSplit.effective(width) || u.View != ViewSplit {
			t.Fatal("resize discarded Split preference")
		}
	}
}

func TestOrchestrationMetadataSecurityAndDeterminism(t *testing.T) {
	s, u := orchestrationFixture()
	s.Selection.Name = "access_token=synthetic-name-token"
	s.PendingSelection = &sessionstore.RuntimeSelection{Version: 1, Provider: "claude-code", Model: "opus", Name: "api_key=synthetic-pending-token"}
	u.Viewer.Rows[1].Label = "api_key=synthetic-token"
	u.Viewer.Rows[1].Operations[0].Target = "Authorization: Bearer synthetic-token"
	u.Viewer.Rows[2].Label = "safe task\x1b]52;c;terminal-control\a\u202e"
	u.Viewer.Rows[2].Failure = "credential-error-body-never-shown"
	u.Viewer.Rows[2].Activity = "agent private reasoning never-shown"
	u.Viewer.Rows[2].Finish.ChangedFiles = []string{"private-files-never-shown"}
	u.Viewer.Rows[2].Finish.Blockers = []string{"private-blockers-never-shown"}
	first := BuildOrchestration(s, u.Viewer, u.Now, 128)
	for range 5 {
		if !reflect.DeepEqual(first, BuildOrchestration(s, u.Viewer, u.Now, 128)) {
			t.Fatal("nondeterministic topology")
		}
	}
	data, err := json.Marshal(first, jsonv1.FormatDurationAsNano(true))
	if err != nil || strings.Contains(string(data), "synthetic-token") || strings.Contains(string(data), "never-shown") {
		t.Fatal("unsafe metadata projection", err)
	}
	u.View = ViewOrchestration
	frame := RenderFrame(s, u, 160, 40)
	if strings.Contains(frameText(frame), "synthetic-name-token") || strings.Contains(frameText(frame), "synthetic-pending-token") {
		t.Fatal("header/dock exposed protected runtime labels")
	}
	for _, r := range cardTestRows(first, 80, Theme{Plain: true}) {
		if strings.ContainsAny(r.plain(), "\x1b\a\u202e") || uniseg.StringWidth(r.plain()) > 80 {
			t.Fatal("unsafe terminal metadata")
		}
	}
}

func TestOrchestrationScrollReachesEveryCardAndSplitKeepsMain(t *testing.T) {
	s, u := orchestrationFixture()
	u.Viewer.Rows = u.Viewer.Rows[:1]
	for i := range 45 {
		u.Viewer.Rows = append(u.Viewer.Rows, viewer.Row{ID: session.ID(fmt.Sprint(i)), ParentID: s.ID, Label: fmt.Sprintf("task-%02d", i), ParentOperationStatus: operation.StatusReady})
	}
	u.View = ViewOrchestration
	seen := map[string]bool{}
	last := RenderFrame(s, u, 60, 20).OrchestrationMax
	for offset := 0; offset <= last; offset++ {
		u.OrchestrationScroll = offset
		f := RenderFrame(s, u, 60, 20)
		for i := range 45 {
			if strings.Contains(frameText(f), fmt.Sprintf("task-%02d", i)) {
				seen[fmt.Sprint(i)] = true
			}
		}
		if f.OrchestrationOffset > f.OrchestrationMax {
			t.Fatal("scroll outside viewport")
		}
	}
	if len(seen) != 45 {
		t.Fatal("unreachable cards", len(seen))
	}
	u.View = ViewSplit
	u.OrchestrationScroll = 0
	f := RenderFrame(s, u, 120, 24)
	if !strings.Contains(frameText(f), "task-00") || !strings.Contains(frameText(f), "メイン") || !strings.Contains(frameText(f), "↓") || f.OrchestrationMax <= 0 {
		t.Fatal("Split lost cards or overflow count", frameText(f))
	}
}

// Orchestration and Split show what each running child does now, so following
// a child needs no /child command.
func TestOrchestrationShowsWhatEachRunningChildDoes(t *testing.T) {
	s, u := orchestrationFixture()
	u.Viewer.Rows[1].Activity = "running the parser tests"
	u.Viewer.Rows[1].Operations = nil
	o := BuildOrchestration(s, u.Viewer, u.Now, 128)
	if a := topologyNode(t, o, "agent:child-a"); a.Activity != "running the parser tests" {
		t.Fatalf("child-a = %+v", a)
	}
	var lines []string
	for _, r := range cardTestRows(o, 100, Theme{Plain: true}) {
		lines = append(lines, r.plain())
	}
	if !strings.Contains(strings.Join(lines, "\n"), "running the parser tests") {
		t.Fatalf("rows = %q", lines)
	}
	u.Viewer.Rows[1].Activity = "api_key=synthetic-token"
	if a := topologyNode(t, BuildOrchestration(s, u.Viewer, u.Now, 128), "agent:child-a"); strings.Contains(a.Activity, "synthetic-token") {
		t.Fatal("activity exposed a secret")
	}
}

// Only running agents and operations are shown; ended ones are counted.
func TestOrchestrationShowsOnlyWhatRuns(t *testing.T) {
	s, u := orchestrationFixture()
	var text []string
	for _, r := range cardTestRows(BuildOrchestration(s, u.Viewer, u.Now, 128), 100, Theme{Plain: true}) {
		text = append(text, r.plain())
	}
	all := strings.Join(text, "\n")
	if !strings.Contains(all, "inspect parser") || !strings.Contains(all, "go test ./...") {
		t.Fatalf("running child or its running command missing:\n%s", all)
	}
	for _, gone := range []string{"update tests", "check failure", "stream.go", "child-a", "child-b", "child-c"} {
		if strings.Contains(all, gone) {
			t.Fatalf("ended %s is shown:\n%s", gone, all)
		}
	}
	if !strings.Contains(all, "終了 ✗✓") {
		t.Fatalf("ended items are not counted:\n%s", all)
	}
}

// Children's messages fold into the background line; the main agent's text
// stays in the chat in background turns, with or without a marker (12/05).
func TestBackgroundTurnsFoldInTheChat(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	s.Entries = []Entry{
		{Role: "you", Text: "認証のテストを実装統括に任せて"},
		{Role: "agent", Text: "設計を書いて実装統括に渡しました。"},
		{Role: "peer", PeerID: "child-lead", PeerKind: "ready", Text: "Child is ready"},
		{Role: "peer", PeerID: "child-lead", PeerKind: "message", Text: "質問: トークンの有効期限は?\n詳しくは…"},
		{Role: "agent", Text: "有効期限は1時間と回答しました。\n理由は設計書のとおり。"},
		{Role: "peer", PeerID: "child-lead", PeerKind: "ended", Text: "Child ended: completed"},
		{Role: "agent", Text: "【報告】認証のテストが完成しました。\n12件すべて成功。"},
	}
	text := frameText(RenderFrame(s, u, 120, 40))
	for _, want := range []string{"設計を書いて実装統括に渡しました。", "┄ 裏の作業  0ターン · ツール0回", "有効期限は1時間と回答しました。", "理由は設計書のとおり。", "【報告】認証のテストが完成しました。", "12件すべて成功。"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "裏の作業") != 1 {
		t.Fatalf("child messages should fold together across replies:\n%s", text)
	}
	for _, hidden := range []string{"Child is ready", "詳しくは…", "質問: トークンの有効期限は?", "Child ended: completed"} {
		if strings.Contains(text, hidden) {
			t.Fatalf("background detail %q shown:\n%s", hidden, text)
		}
	}
}

func cardTestRows(o OrchestrationSnapshot, width int, theme Theme) []line {
	var rows []line
	for i, card := range o.cards {
		rows = append(rows, workCardRows(card, width, theme, i%2 == 1)...)
	}
	if len(o.beads) > 0 {
		rows = append(rows, finishedBeads(o.beads, width, theme))
	}
	return rows
}

func TestHeaderSpacerAndSplitWheelBounds(t *testing.T) {
	s, u := orchestrationFixture()
	u.Theme = Theme{Depth: ColorTrue}
	u.cache = &bodyCache{}
	s.Version, u.Viewer.Version = 1, 1
	for _, v := range []ViewMode{ViewSplit, ViewChat, ViewOrchestration} {
		u.View = v
		for _, h := range []int{19, 20, 24, 40, 19} {
			f := cachedFrameOracle(t, s, u, 120, h)
			if f.CursorY != h-2 || len(f.Lines) != h {
				t.Fatalf("%s/%d cursor %d", v, h, f.CursorY)
			}
			if h >= 20 && f.Lines[1] != "" {
				t.Fatalf("%s/%d no spacer: %q", v, h, f.Lines[1])
			}
			if v != ViewSplit {
				continue
			}
			y := 1
			if h >= 20 {
				y++
			}
			x := f.ConversationWidth + 4
			if f.OrchestrationY != y || f.overSplitWork(x, y) || !f.overSplitWork(x, y+1) || !f.overSplitWork(x, y+f.OrchestrationHeight) || f.overSplitWork(x, y+f.OrchestrationHeight+1) || f.overSplitWork(x-1, y+1) {
				t.Fatalf("wrong work bounds at height %d: top %d rows %d", h, f.OrchestrationY, f.OrchestrationHeight)
			}
		}
	}
}

func TestHeaderContinuousBandAndSplitThreshold(t *testing.T) {
	s, u := idleSnapshot(), childUI(1)
	u.View = ViewSplit
	for _, theme := range []Theme{{Depth: ColorTrue}, {Depth: Color256}, {Depth: Color16}, {Depth: ColorTrue, ASCII: true}} {
		u.Theme = theme
		for _, w := range []int{119, 120, 121, 160} {
			row := header(s, u, makeLayout(w, 24))
			if row.width() != w-1 || !strings.HasPrefix(row.plain(), " ") || !strings.HasSuffix(row.plain(), " ") || strings.Contains(row.plain(), "裏で作業中") != (w < 120) {
				t.Fatalf("header at width %d: %q", w, row.plain())
			}
			for _, cell := range row {
				if cell.style.bg != headerBand {
					t.Fatalf("gap in header background at %q", cell.text)
				}
			}
		}
	}
}
