package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

func claudeCall(id, tool, field, value string) llm.ToolCall {
	var input string
	if field == "command" {
		input = fmt.Sprintf(`{"command":%q}`, value)
	} else {
		input = fmt.Sprintf(`{"file_path":%q}`, value)
	}
	return llm.ToolCall{CallID: id, Name: "claude_code", Arguments: fmt.Sprintf(`{"tool":%q,"input":%s}`, tool, input)}
}

func toolDetailsItems(calls ...llm.ToolCall) []host.HistoryItem {
	output := make([]llm.Item, 0, len(calls))
	for _, call := range calls {
		output = append(output, llm.Item{Type: llm.ItemToolCall, Data: call})
	}
	items := []host.HistoryItem{{
		Sequence: 1,
		Kind:     sessionstore.ItemModelResponse,
		Data:     sessionstore.ModelResponse{TurnID: "turn", Response: llm.Response{Output: output}},
	}}
	for i, call := range calls {
		op := operation.Operation{ID: operation.ID("op-" + call.CallID), ToolName: call.Name, Status: operation.StatusCompleted}
		items = append(items, host.HistoryItem{
			Sequence: sessionstore.Sequence(i + 2),
			Kind:     sessionstore.ItemToolCallStatus,
			Data:     sessionstore.ToolCallStatus{CallID: call.CallID, Operations: []operation.Operation{op}},
		})
	}
	return items
}

func completedCallsSnapshot(t *testing.T, calls ...llm.ToolCall) Snapshot {
	t.Helper()
	m := NewModel("s")
	if err := m.apply(host.View{Generation: "g", Running: true, History: host.HistoryPage{Items: toolDetailsItems(calls...)}}); err != nil {
		t.Fatal(err)
	}
	return m.Snapshot()
}

func cachedChatText(s Snapshot, u UIState, l layout) string {
	var rows []string
	for _, row := range u.cache.conversationRows(s, u, l) {
		rows = append(rows, l.row(row).plain())
	}
	return strings.Join(rows, "\n")
}

func TestDecoderCtrlOToolDetails(t *testing.T) {
	d := &Decoder{}
	keys := d.Feed([]byte{0x0f})
	if len(keys) != 1 || keys[0].Name != "tooldetails" || keys[0].Text != "" {
		t.Fatalf("Ctrl+O decoded as %+v", keys)
	}
	keys = d.Feed([]byte("a\x0fb"))
	if len(keys) != 3 || keys[0].Text != "a" || keys[1].Name != "tooldetails" || keys[2].Text != "b" {
		t.Fatalf("Ctrl+O between text decoded as %+v", keys)
	}
}

func TestToolDetailsRendersOneLinePerCall(t *testing.T) {
	s := completedCallsSnapshot(t,
		claudeCall("a", "Bash", "command", "echo one"),
		claudeCall("b", "Bash", "command", "echo two"),
		claudeCall("c", "Bash", "command", "echo three"),
	)
	u, l := plainUI(), makeLayout(120, 30)
	summary := toolChips(s.Entries[0], s, u, l)
	if len(summary) != 1 {
		t.Fatalf("summary rows = %d", len(summary))
	}
	summaryText := summary[0].text.plain()
	if !strings.Contains(summaryText, "Bash ×3") || strings.Contains(summaryText, "echo one") {
		t.Fatalf("default view not collapsed: %q", summaryText)
	}

	u.ToolDetails = true
	detailed := toolChips(s.Entries[0], s, u, l)
	if len(detailed) != 3 {
		t.Fatalf("detailed rows = %d, want one per call", len(detailed))
	}
	for i, want := range []string{"echo one", "echo two", "echo three"} {
		text := detailed[i].text.plain()
		if !strings.Contains(text, "✓ Bash "+want) || strings.Contains(text, "×3") {
			t.Fatalf("detailed row %d = %q", i, text)
		}
	}

	u.ToolDetails = false
	back := toolChips(s.Entries[0], s, u, l)
	if len(back) != 1 || !strings.Contains(back[0].text.plain(), "Bash ×3") {
		t.Fatalf("toggle back to summary: %+v", back)
	}
}

func TestToolDetailsUsesFullWidthAndClips(t *testing.T) {
	command := "go test ./harness/llm/clients/claudeagent -run TestSomethingVeryLong -count=1"
	s := completedCallsSnapshot(t, claudeCall("a", "Bash", "command", command))
	u, l := plainUI(), makeLayout(120, 30)
	summary := toolChips(s.Entries[0], s, u, l)
	if len(summary) != 1 || summary[0].text.width() > 40 {
		t.Fatalf("summary chip width = %d", summary[0].text.width())
	}
	u.ToolDetails = true
	detailed := toolChips(s.Entries[0], s, u, l)
	if len(detailed) != 1 {
		t.Fatalf("detailed rows = %d", len(detailed))
	}
	text := detailed[0].text.plain()
	if detailed[0].text.width() <= 40 || detailed[0].text.width() > l.text || !strings.Contains(text, command) {
		t.Fatalf("detailed width = %d text width = %d: %q", detailed[0].text.width(), l.text, text)
	}
	narrow := makeLayout(60, 30)
	clipped := toolChips(s.Entries[0], s, u, narrow)
	if len(clipped) != 1 || clipped[0].text.width() > narrow.text {
		t.Fatalf("clipped width = %d text width = %d", clipped[0].text.width(), narrow.text)
	}
}

func TestToolDetailsFailureReasonAndSubagentStart(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.ToolDetails = true
	e := Entry{Calls: []Receipt{
		{Name: "claude_code", Target: "Bash go test", Status: operation.StatusFailed, Reason: "boom\nprivate second line"},
		{Name: "SubagentStart", Target: "a very long subagent task title that normally would be cut at the chip limit", Status: operation.StatusCompleted},
		{Name: "claude_code", Target: "Read /path/x.go", Status: operation.StatusCompleted},
	}}
	rows := toolChips(e, s, u, makeLayout(120, 30))
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want chip + reason + two chips", len(rows))
	}
	if !strings.Contains(rows[0].text.plain(), "✗ Bash go test 失敗") {
		t.Fatalf("failed chip = %q", rows[0].text.plain())
	}
	if rows[1].text.plain() != "boom" {
		t.Fatalf("reason line = %q", rows[1].text.plain())
	}
	if rows[2].text.width() > 40 || !strings.Contains(rows[2].text.plain(), "SubagentStart") {
		t.Fatalf("SubagentStart chip changed at width %d: %q", rows[2].text.width(), rows[2].text.plain())
	}
	if !strings.Contains(rows[3].text.plain(), "Read /path/x.go") {
		t.Fatalf("second call chip = %q", rows[3].text.plain())
	}
}

func TestToolDetailsCollapseByInnerTool(t *testing.T) {
	calls := []llm.ToolCall{
		claudeCall("a", "Bash", "command", "echo one"),
		claudeCall("b", "Bash", "command", "echo two"),
		claudeCall("c", "Bash", "command", "echo three"),
		claudeCall("d", "Read", "file_path", "/path/a.go"),
		claudeCall("e", "Read", "file_path", "/path/b.go"),
	}
	s := completedCallsSnapshot(t, calls...)
	u, l := plainUI(), makeLayout(120, 30)
	summary := toolChips(s.Entries[0], s, u, l)
	text := ""
	for _, row := range summary {
		text += row.text.plain() + "\n"
	}
	if !strings.Contains(text, "Bash ×3") || !strings.Contains(text, "Read /path/a.go") || strings.Contains(text, "claude_code") {
		t.Fatalf("summary did not split inner tools: %q", text)
	}
	u.ToolDetails = true
	detailed := toolChips(s.Entries[0], s, u, l)
	if len(detailed) != 5 {
		t.Fatalf("detailed rows = %d", len(detailed))
	}
}

func TestToolDetailsCacheInvalidatesExistingEntries(t *testing.T) {
	e := Entry{Role: "agent", Sequence: 5, TurnID: "turn", Calls: []Receipt{
		{CallID: "a", Name: "claude_code", Target: "Bash echo one", Status: operation.StatusCompleted},
		{CallID: "b", Name: "claude_code", Target: "Bash echo two", Status: operation.StatusCompleted},
		{CallID: "c", Name: "claude_code", Target: "Bash echo three", Status: operation.StatusCompleted},
	}}
	s, u := idleSnapshot(), plainUI()
	s.Entries = []Entry{e}
	u.cache = &bodyCache{}
	l := makeLayout(120, 30)
	before := cachedChatText(s, u, l)
	if !strings.Contains(before, "裏の作業  1ターン · ツール3回") || strings.Contains(before, "echo one") {
		t.Fatalf("initial cached view: %q", before)
	}
	u.ToolDetails = true
	after := cachedChatText(s, u, l)
	if strings.Contains(after, "×3") || strings.Contains(after, "裏の作業") || !strings.Contains(after, "echo one") || !strings.Contains(after, "echo two") || !strings.Contains(after, "echo three") {
		t.Fatalf("cache did not redraw after toggle: %q", after)
	}
	u.Transcript = &transcriptPage{Entries: s.Entries}
	u.ToolDetails = false
	transcriptSummary := cachedChatText(s, u, l)
	if !strings.Contains(transcriptSummary, "裏の作業  1ターン · ツール3回") || strings.Contains(transcriptSummary, "echo one") {
		t.Fatalf("transcript summary: %q", transcriptSummary)
	}
	u.ToolDetails = true
	transcriptDetailed := cachedChatText(s, u, l)
	if strings.Contains(transcriptDetailed, "×3") || !strings.Contains(transcriptDetailed, "echo one") {
		t.Fatalf("transcript cache did not redraw after toggle: %q", transcriptDetailed)
	}

	cu := plainUI()
	cu.cache = &bodyCache{}
	cu.ToolDetails = false
	if _, _ = cu.cache.chipRows(e, s, cu, l); len(cu.cache.chips) != 1 {
		t.Fatalf("chip cache entries = %d", len(cu.cache.chips))
	}
	cu.ToolDetails = true
	if _, _ = cu.cache.chipRows(e, s, cu, l); len(cu.cache.chips) != 2 {
		t.Fatalf("chip cache key ignored the tool view: %d", len(cu.cache.chips))
	}
}

func TestToolDetailsToggleInRun(t *testing.T) {
	f := newFake()
	f.view.History.Items = toolDetailsItems(
		claudeCall("call-0", "Bash", "command", "echo one"),
		claudeCall("call-1", "Bash", "command", "echo two"),
		claudeCall("call-2", "Bash", "command", "echo three"),
	)
	keys, out, done := make(chan Key, 16), &screenObserver{}, make(chan error, 1)
	go func() {
		done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true}, Size: func() (int, int) { return 120, 30 }})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "裏の作業  1ターン · ツール3回") })
	if strings.Contains(out.text(), "echo one") {
		t.Fatalf("default view must be summary: %s", out.text())
	}
	keys <- Key{Name: "tooldetails"}
	waitFor(t, func() bool {
		text := out.text()
		return !strings.Contains(text, "×3") && !strings.Contains(text, "裏の作業") && strings.Contains(text, "echo one") && strings.Contains(text, "echo two") && strings.Contains(text, "echo three")
	})
	keys <- Key{Name: "tooldetails"}
	waitFor(t, func() bool {
		return strings.Contains(out.text(), "裏の作業  1ターン · ツール3回") && !strings.Contains(out.text(), "echo one")
	})
}

func TestHelpListsCtrlOToolDetails(t *testing.T) {
	help := strings.Join(helpSheet(Theme{}, false).Lines, "\n")
	if !strings.Contains(help, "Ctrl+O   ツールの詳細を表示・非表示") {
		t.Fatalf("help sheet missing Ctrl+O entry: %s", help)
	}
}

func TestToolDetailsGroupedCache(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.cache = &bodyCache{}
	l := makeLayout(120, 30)
	var entries []Entry
	for n := 1; n <= 4; n++ {
		entries = appendEntries(entries, Entry{Role: "agent", Sequence: sessionstore.Sequence(n), TurnID: "turn",
			Calls: []Receipt{{CallID: fmt.Sprint(n), Name: "antigravity_cli", Target: fmt.Sprintf("run_command echo %d", n), Status: operation.StatusCompleted}}})
	}
	if len(entries) != 1 {
		t.Fatalf("expected grouped calls, got %d entries", len(entries))
	}
	s.Entries = entries
	s.Version++
	for _, details := range []bool{false, true, false, true} {
		u.ToolDetails = details
		text := cachedChatText(s, u, l)
		if details {
			if strings.Count(text, "run_command echo") != 4 || strings.Contains(text, "裏の作業") {
				t.Fatalf("group lost details: %s", text)
			}
		} else if !strings.Contains(text, "ツール4回") || strings.Contains(text, "run_command echo") {
			t.Fatalf("group lost summary: %s", text)
		}
	}
	// A shorter projection of the same record can still be cached, in either mode.
	for _, count := range []int{3, 4} {
		entry := entries[0]
		entry.Calls = entry.Calls[:count]
		for _, details := range []bool{false, true} {
			u.ToolDetails = details
			rows, _ := u.cache.chipRows(entry, s, u, l)
			if details && len(rows) != count || !details && (len(rows) != 1 || !strings.Contains(rows[0].text.plain(), fmt.Sprintf("run_command ×%d", count))) {
				t.Fatalf("calls=%d details=%t rows=%v", count, details, rows)
			}
		}
	}
	if got := len(u.cache.chips); got != 4 {
		t.Fatalf("want independent keys for count and detail mode, got %d", got)
	}
}

func TestToolDetailsScrollbackKeepsReadingPosition(t *testing.T) {
	f := newFake()
	var calls []llm.ToolCall
	for i := range 18 {
		calls = append(calls, claudeCall(fmt.Sprint(i), "Bash", "command", fmt.Sprintf("echo before-%02d", i)))
	}
	var lines []string
	for i := range 50 {
		lines = append(lines, fmt.Sprintf("line-%02d", i))
	}
	f.view.History.Items = []host.HistoryItem{
		toolGroupResponse(1, "first", "", calls...),
		toolGroupResponse(2, "second", strings.Join(lines, "\n"), calls...),
		toolGroupResponse(3, "third", "LATEST"),
	}
	keys, out, done := make(chan Key, 16), &screenObserver{}, make(chan error, 1)
	go func() {
		done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true}, Size: func() (int, int) { return 100, 24 }})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "LATEST") })
	keys <- Key{Name: "pageup"}
	top := func() string { return strings.Split(out.text(), "\n")[2] }
	waitFor(t, func() bool { return strings.Contains(top(), "line-") && !strings.Contains(out.text(), "LATEST") })
	before, first := top(), out.text()
	keys <- Key{Name: "tooldetails"}
	waitFor(t, func() bool { return out.text() != first })
	if got := top(); got != before {
		t.Fatalf("expanding tools moved top row from %q to %q", before, got)
	}
	keys <- Key{Name: "tooldetails"}
	waitFor(t, func() bool { return out.text() == first })
}

func TestToolDetailsScrollbackMapsFoldedRows(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.cache = &bodyCache{}
	s.Entries = []Entry{
		{Role: "agent", Sequence: 1, Text: "Earlier answer"},
		{Role: "agent", Sequence: 2, Calls: []Receipt{{Name: "Read", Target: "a.go"}, {Name: "Read", Target: "b.go"}}},
		{Role: "agent", Sequence: 3, Text: strings.Repeat("Later answer\n", 40)},
	}
	f := RenderFrame(s, u, 100, 24)
	c := &u.cache.conversation
	summary := -1
	for i, row := range c.rows {
		if row.historyBoundary == 2 {
			summary = i
			break
		}
	}
	if summary < 0 {
		t.Fatal("missing folded row")
	}
	a := topScrollAnchor(c, f.ScrollMax-summary, f.ConversationHeight, true)
	u.ToolDetails = true
	f = RenderFrame(s, u, 100, 24)
	scroll, ok := a.position(c, f, false)
	if !ok || !strings.Contains(c.rows[f.ScrollMax-scroll].content.plain(), "a.go") {
		t.Fatalf("expanded view lost first call: scroll=%d", scroll)
	}
	a = topScrollAnchor(c, scroll-1, f.ConversationHeight, true)
	u.ToolDetails = false
	f = RenderFrame(s, u, 100, 24)
	if scroll, ok := a.position(c, f, false); !ok || f.ScrollMax-scroll != summary {
		t.Fatalf("folding lost summary: scroll=%d", scroll)
	}
}
