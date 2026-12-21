package contextstate

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/record"
)

func TestRenderRecentEventsFromRequestOrBoundary(t *testing.T) {
	request := record.Input("events", 10, record.UserMessage)
	state := State{
		Requests: Entries[Request]{Current: map[string]Request{
			"request": {Origin: HumanInput, Status: RequestActive, Locator: request},
			"parked":  {Origin: HumanInput, Status: RequestParked, Locator: record.Input("events", 30, record.UserMessage)},
		}},
		RecentEvents: []RecentEvent{
			{Kind: "old", After: 9},
			{Kind: "active input", Locator: request},
			{Kind: "before the boundary", After: 18},
			{Kind: "checkpoint after boundary", After: 20}, // Legacy operation timestamps can be absent.
			{Kind: "newer item", Locator: record.Item("events", 25)},
		},
	}
	check := func(got State, want ...string) {
		t.Helper()
		var kinds []string
		for _, event := range got.RecentEvents {
			kinds = append(kinds, event.Kind)
		}
		if !slices.Equal(kinds, want) {
			t.Fatalf("recent events = %v, want %v", kinds, want)
		}
	}
	check(state.Render(0), "active input", "before the boundary", "checkpoint after boundary", "newer item")
	check(state.Render(5), "old", "active input", "before the boundary", "checkpoint after boundary", "newer item")
	state.Metrics.LastBoundary = &Boundary{Locator: record.Item("events", 20)}
	check(state.Render(0), "checkpoint after boundary", "newer item")
	check(state.Render(1), "newer item")
	state.Requests.Current, state.Metrics.LastBoundary = nil, nil
	check(state.Render(0))
}

func TestRenderCurrentArtifactsQuestionsAndWaits(t *testing.T) {
	const child = "worker"
	at := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	var p Projection
	apply := func(seq int, kind EventKind, v any) {
		t.Helper()
		if err := p.Apply(fixtureEvent(t, seq, kind, v)); err != nil {
			t.Fatal(err)
		}
	}
	write := func(seq int, path, writer string) {
		apply(seq, ArtifactChanged, Artifact{Path: path, LastWriter: writer, After: uint64(seq), TS: at})
	}
	marker := func(seq int, id string) {
		loc := record.Address{Session: "events", Kind: record.AssistantMessage, Sequence: uint64(seq), Line: 1}.Locator()
		apply(seq, QuestionChanged, Question{ID: id, Marker: true, FirstLine: "【要確認】 fixture", Status: QuestionOpen, Locator: loc})
	}
	apply(1, SessionChanged, Session{ID: "events"})
	apply(2, ChildChanged, ChildUpdate{Child: Child{Handle: child, State: ChildRunning}})
	write(3, "old-self", "self")
	write(4, "shared-child-path", child)
	marker(5, "preceded-input")
	apply(6, BoundaryObserved, Boundary{Locator: record.Item("events", 6), TS: at})
	write(7, "shared-child-path", "past-worker")
	write(8, "new-self", "self")
	write(9, "new-self", "past-worker")
	write(10, "retired", "past-worker")
	write(11, "retired", "past-worker")
	marker(12, "answered")
	apply(13, RequestChanged, Request{ID: "human", Origin: HumanInput, Locator: record.Item("events", 13)})
	apply(14, QuestionChanged, Question{ID: "answered", Status: QuestionAnswered, Answer: record.Input("events", 13, record.UserMessage)})
	apply(15, QuestionChanged, Question{ID: "note", Status: QuestionOpen, FirstLine: "A private note"})
	marker(16, "open")
	apply(17, ApprovalChanged, Approval{ID: "child-approval", Handle: child, Request: "allow tool"})
	apply(18, ApprovalChanged, Approval{ID: "parent-approval", Request: "initial request"})
	apply(19, ApprovalChanged, Approval{ID: "parent-approval", Request: "replacement request"})
	apply(20, WaitChanged, WaitUpdate{Wait: Wait{ID: "external", Kind: WaitExternal, Text: "old wait"}})
	apply(21, WaitChanged, WaitUpdate{Wait: Wait{ID: "external", Kind: WaitExternal, Text: "current wait"}})
	apply(22, WaitChanged, WaitUpdate{Wait: Wait{ID: "child-external", Kind: WaitExternal, Handle: child}})
	apply(23, IssueChanged, Issue{ID: "open-issue", Status: IssueOpen})
	apply(24, IssueChanged, Issue{ID: "closed-issue", Status: IssueClosed})
	before := p.State.Render(0)
	paths := before.Artifacts.Current
	if len(paths) != 2 || paths["shared-child-path"].LastWriter != "past-worker" || paths["new-self"].LastWriter != "past-worker" ||
		before.Artifacts.Processed.Count != 2 || before.Artifacts.Processed.Locator != "rec:events/context/artifacts" {
		t.Fatalf("S10 omitted shared paths or included a historical path: %+v", before.Artifacts)
	}

	apply(25, ChildChanged, ChildUpdate{Child: Child{Handle: child, State: ChildFinished}, CancelRecorded: true})
	apply(26, ApprovalChanged, Approval{ID: "late-approval", Handle: child, Request: "late"})
	apply(27, WaitChanged, WaitUpdate{Wait: Wait{ID: "late-wait", Kind: WaitExternal, Handle: child}})
	apply(28, WaitChanged, WaitUpdate{Wait: Wait{ID: "external", Kind: WaitExternal}, Resolved: true})
	state := p.State.Render(0)
	if len(state.Artifacts.Current) != 1 || state.Artifacts.Current["new-self"].Path == "" || state.Artifacts.Processed.Count != 3 {
		t.Fatalf("settled child still owns a path: %+v", state.Artifacts)
	}
	if len(state.QuestionsToUser.Current) != 1 || state.QuestionsToUser.Current["open"].ID == "" ||
		state.QuestionsToUser.Processed.Count != 3 || state.QuestionsToUser.Processed.Locator == "" {
		t.Fatalf("closed, superseded, and unmarked questions leaked into S9: %+v", state.QuestionsToUser)
	}
	if len(state.Approvals.Current) != 1 || state.Approvals.Current["parent-approval"].Request != "replacement request" ||
		state.Approvals.Processed.Count != 3 {
		t.Fatalf("only the latest open approval should survive: %+v", state.Approvals)
	}
	if len(state.Waiting.Current) != 2 || state.Waiting.Current["user_answer:open"].ID == "" ||
		state.Waiting.Current["approval:parent-approval"].ID == "" || state.Waiting.Processed.Count != 9 {
		t.Fatalf("only open waits should survive: %+v", state.Waiting)
	}
	if len(state.Issues.Current) != 1 || state.Issues.Current["open-issue"].ID == "" || state.Issues.Processed.Count != 1 {
		t.Fatalf("open/closed issues: %+v", state.Issues)
	}
	if len(p.State.QuestionsToUser.Current) != 3 || len(state.Waiting.Processed.Sources) != 0 {
		t.Fatal("render mutated the replay state or copied historical sources into L2")
	}
}

func TestRenderLargeSessionWithUnreviewedChildren(t *testing.T) {
	const children = 1_200
	var p Projection
	seq := 0
	apply := func(kind EventKind, value any) {
		t.Helper()
		seq++
		if err := p.Apply(fixtureEvent(t, seq, kind, value)); err != nil {
			t.Fatal(err)
		}
	}
	setChild := func(handle string, status ChildStatus) {
		report := record.Address{Session: "child-" + handle, Kind: record.ChildReport, Sequence: 1, Handle: handle}.Locator()
		apply(ChildChanged, ChildUpdate{Child: Child{
			Handle: handle, Template: "worker", Model: "fixture", State: status, EndedAfter: uint64(seq + 1),
			EndedBy: EndedByFinish, Title: "Historical report with a long brief", Purpose: strings.Repeat("work ", 128),
			LastEvent: record.Item("events", uint64(seq+1)), Report: report,
		}})
		apply(ArtifactChanged, Artifact{Path: "path-" + handle, LastWriter: handle})
	}
	apply(SessionChanged, Session{ID: "events"})
	for i := range children {
		handle := fmt.Sprintf("finished-%d", i)
		setChild(handle, ChildFinished)
		apply(ChildReportSeen, handle)
		apply(RecentObserved, RecentEvent{Kind: "child reported", After: uint64(seq + 1), FirstLine: strings.Repeat("historical ", 128)})
	}
	setChild("not-delivered", ChildFinished)
	apply(RequestChanged, Request{
		ID: "latest", Origin: HumanInput, Status: RequestActive, Locator: record.Input("events", uint64(seq+1), record.UserMessage), Text: "active task",
	})
	setChild("pending-review", ChildFinished)
	apply(ChildReportSeen, "pending-review")
	setChild("ended-after-response", ChildFinished)
	setChild("running", ChildRunning)
	s := p.State.Render(0)
	for _, handle := range []string{"not-delivered", "pending-review", "ended-after-response", "running"} {
		if s.Children.Current[handle].Handle != handle || s.Artifacts.Current["path-"+handle].Path == "" {
			t.Fatalf("child %q or its artifact was omitted", handle)
		}
	}
	if len(s.Children.Current) != 4 || len(s.Artifacts.Current) != 4 ||
		s.Children.Processed.Count != children || s.Artifacts.Processed.Count != children ||
		!slices.Equal(s.Children.ByEnding, []ChildCount{{"worker", "fixture", EndedByFinish, children}}) ||
		s.Children.Processed.Locator != "rec:events/context/children" {
		t.Fatalf("processed children or paths were not grouped: %+v", s.Children.Processed)
	}
	if data := stateBytes(t, s); len(data) >= 12_000 || len(s.RecentEvents) != 0 {
		t.Fatalf("bounded current state contains %d bytes and %d recent events", len(data), len(s.RecentEvents))
	}

	window := p.State.RenderWindow(0)
	if len(window.Children.Current) != children+4 || len(window.RecentEvents) != 0 ||
		window.Children.Processed.Count != s.Children.Processed.Count || !slices.Equal(window.Children.ByEnding, s.Children.ByEnding) ||
		window.Artifacts.Processed.Count != s.Artifacts.Processed.Count || len(window.Artifacts.Current) != len(s.Artifacts.Current) {
		t.Fatal("window should add report rows without changing terminal counts, current artifacts or recent events")
	}
	for i := range children {
		handle := fmt.Sprintf("finished-%d", i)
		child := p.State.Children.Current[handle]
		got := window.Children.Current[handle]
		if got.Title != child.Title || got.Report != child.Report || got.LastEvent != child.LastEvent || got.Accept != AcceptPending ||
			got.Purpose != "" || len(got.Sources) != 0 || child.Purpose == "" || !child.ReportSeen || window.Artifacts.Current["path-"+handle].Path != "" {
			t.Fatalf("historical child should be a compact pending review without current artifacts: %+v", got)
		}
	}
}

func TestReopenSeparatesMachineCheckAndAcceptance(t *testing.T) {
	var p Projection
	apply := func(i int, v ChildUpdate) {
		t.Helper()
		if err := p.Apply(fixtureEvent(t, i, ChildChanged, v)); err != nil {
			t.Fatal(err)
		}
	}
	fact := Assignment{PurposeID: "review", WorkID: "work-1", Check: "passed"}
	apply(1, ChildUpdate{Child: Child{Handle: "x", Assignment: fact, State: ChildFinished, Report: record.Item("t", 1)}})
	apply(2, ChildUpdate{Child: Child{Handle: "x", State: ChildFinished, Accept: AcceptAccepted, ReviewedBy: "harness"}})
	apply(3, ChildUpdate{Child: Child{Handle: "x", State: ChildFinished, Accept: AcceptRejected}})
	got := p.State.RenderWindow(2).Children.Current["x"]
	if got.Accept != AcceptRejected || got.ReviewedBy != "" || got.Assignment != fact || got.Report == "" {
		t.Fatalf("wrong attribution %+v", got)
	}
	apply(4, ChildUpdate{Reopened: true, Child: Child{Handle: "x", State: ChildRunning, Assignment: Assignment{PurposeID: "review", WorkID: "work-1", Attempt: "x2"}}})
	next := p.State.RenderWindow(2).Children.Current["x"]
	if next.Accept != AcceptPending || next.Check != "" || next.Report != "" || next.Attempt != "x2" {
		t.Fatalf("inherited stale acceptance %+v", next)
	}
}

func TestRenderWindowCompactsPermissionRoutedEvents(t *testing.T) {
	at := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	state := State{
		Requests: Entries[Request]{Current: map[string]Request{
			"active": {Origin: HumanInput, Status: RequestActive, Locator: record.Input("events", 1, record.UserMessage)},
		}},
		RecentEvents: []RecentEvent{{Kind: "user_message", FirstLine: "do the work", After: 2, TS: at, Locator: record.Item("events", 2)}},
	}
	for i := range 50 {
		state.RecentEvents = append(state.RecentEvents, RecentEvent{
			Kind: "permission_routed", FirstLine: "Bash", Handle: "child-1", RuleID: "A1",
			After: uint64(3 + i), TS: at.Add(time.Duration(i) * time.Second), Locator: record.Item("events", uint64(3+i)),
		})
	}
	state.RecentEvents = append(state.RecentEvents,
		RecentEvent{Kind: "permission_routed", FirstLine: "Grep", Handle: "child-1", RuleID: "A1", After: 60, TS: at, Locator: record.Item("events", 60)},
		RecentEvent{Kind: "permission_routed", FirstLine: "Bash", Handle: "child-1", RuleID: "A2", After: 61, TS: at, Locator: record.Item("events", 61)},
		RecentEvent{Kind: "child_ready", FirstLine: "ready", After: 62, TS: at, Locator: record.Item("events", 62)},
	)
	kinds := func(events []RecentEvent) []string {
		result := make([]string, len(events))
		for i, ev := range events {
			result[i] = fmt.Sprintf("%s:%s:%s:%s:%s", ev.Kind, ev.FirstLine, ev.Handle, ev.RuleID, ev.Locator)
		}
		return result
	}
	compacted := []string{
		"user_message:do the work:::rec:events/2",
		"permission_routed:Bash:child-1:A1:rec:events/52",
		"permission_routed:Grep:child-1:A1:rec:events/60",
		"permission_routed:Bash:child-1:A2:rec:events/61",
		"child_ready:ready:::rec:events/62",
	}
	for _, tc := range []struct {
		name string
		got  State
		want []string
	}{
		{name: "window limit", got: state.RenderWindow(20), want: compacted},
		{name: "short suffix", got: state.RenderWindow(3), want: compacted[2:]},
		{name: "skip fifty duplicates", got: state.RenderWindow(5), want: compacted},
		{name: "window since active request", got: state.RenderWindow(0), want: compacted},
		{name: "show since active request", got: state.Render(0), want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := range tc.got.RecentEvents {
				if tc.got.RecentEvents[i].After != 0 {
					t.Fatal("rendered event kept its replay sequence")
				}
			}
			if tc.want == nil {
				if len(tc.got.RecentEvents) != len(state.RecentEvents) {
					t.Fatalf("StateShow compacted events: kept %d, want %d", len(tc.got.RecentEvents), len(state.RecentEvents))
				}
				return
			}
			if got := kinds(tc.got.RecentEvents); !slices.Equal(got, tc.want) {
				t.Fatalf("events = %v, want %v", got, tc.want)
			}
		})
	}
	if got := kinds(state.Render(20).RecentEvents); !slices.Equal(got, kinds(state.RecentEvents[len(state.RecentEvents)-20:])) {
		t.Fatalf("StateShow limit changed: %v", got)
	}
}

func TestChildSessionKeepsSelfArtifactsAcrossBoundary(t *testing.T) {
	at := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	run := func(parent string) Projection {
		t.Helper()
		var p Projection
		apply := func(seq int, kind EventKind, v any) {
			t.Helper()
			if err := p.Apply(fixtureEvent(t, seq, kind, v)); err != nil {
				t.Fatal(err)
			}
		}
		apply(1, SessionChanged, Session{ID: "events", Parent: parent})
		apply(2, ArtifactChanged, Artifact{Path: "self.md", LastWriter: "self", After: 2, TS: at, Locator: record.Item("events", 2)})
		apply(3, BoundaryObserved, Boundary{Locator: record.Item("events", 3), TS: at.Add(time.Second)})
		if got := len(p.State.RenderWindow(0).Artifacts.Current); (got != 0) != (parent != "") {
			t.Fatalf("first window after summary: parent=%q, count=%d", parent, got)
		}
		apply(4, WindowRebuilt, Boundary{Locator: record.Item("events", 4), TS: at.Add(2 * time.Second)})
		// Later fields from another Session update still keep Parent.
		apply(5, SessionChanged, Session{ID: "events", Model: "fixture"})
		return p
	}

	child := run("parent")
	if child.State.Session.Parent != "parent" || child.State.Session.ID != "events" || child.State.Session.Model != "fixture" {
		t.Fatalf("SessionChanged lost parent or existing fields: %+v", child.State.Session)
	}
	if child.State.Artifacts.Current["self.md"].Path != "self.md" || child.State.Artifacts.Processed.Count != 0 {
		t.Fatalf("child self artifact settled across boundary: %+v", child.State.Artifacts)
	}
	if shown := child.State.Render(0); shown.Session.Parent != "parent" || shown.Artifacts.Current["self.md"].Path != "self.md" || shown.Artifacts.Processed.Count != 0 {
		t.Fatalf("StateShow lost current child self artifact: %+v", shown.Artifacts)
	}
	if next := child.State.RenderWindow(0); next.Session.Parent != "parent" || len(next.Artifacts.Current) != 0 || next.Artifacts.Processed.Count != 1 || next.Artifacts.Processed.Locator != "rec:events/context/artifacts" {
		t.Fatalf("second window did not move old path to L3: %+v", next.Artifacts)
	}

	interactive := run("")
	if interactive.State.Session.Parent != "" || len(interactive.State.Artifacts.Current) != 0 || interactive.State.Artifacts.Processed.Count != 1 {
		t.Fatalf("interactive self artifact was not settled: %+v", interactive.State.Artifacts)
	}
	if rendered := interactive.State.Render(0); len(rendered.Artifacts.Current) != 0 || rendered.Artifacts.Processed.Count != 1 {
		t.Fatalf("interactive render kept settled self artifact: %+v", rendered.Artifacts)
	}
}

func TestChildArtifactRetentionByCompletedWindow(t *testing.T) {
	for _, limit := range []int{0, 1, 2} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			p := reduceEvents(t, []Event{
				fixtureEvent(t, 1, SessionChanged, Session{ID: "events", Parent: "parent"}),
				fixtureEvent(t, 2, ArtifactChanged, Artifact{Path: "source", LastWriter: "self", After: 2, Locator: record.Item("events", 2)}),
			})
			for i := 1; i <= max(1, limit)+1; i++ {
				want := i <= max(1, limit)
				// Previewing, including retries for a tighter budget, must not consume a carry.
				before := string(stateBytes(t, p.State))
				for range 2 {
					shown := p.State.RenderWindowWithRetention(20, limit)
					if _, ok := shown.Artifacts.Current["source"]; ok != want {
						t.Fatalf("window %d: %+v", i, shown.Artifacts)
					}
					if shown.Artifacts.Current["source"].SelfWriteRebuilds != 0 || shown.Metrics.LastBoundary != nil && shown.Metrics.LastBoundary.ChildArtifactWindows != 0 {
						t.Fatalf("replay fields leaked: %s", stateBytes(t, shown))
					}
				}
				if before != string(stateBytes(t, p.State)) {
					t.Fatal("preview mutated replay state")
				}
				e := fixtureEvent(t, i+2, WindowRebuilt, Boundary{Locator: record.Item("events", uint64(i+2)), ChildArtifactWindows: limit})
				for range 2 {
					next, err := Reduce(p, e)
					if err != nil {
						t.Fatal(err)
					}
					p = next
				}
				if _, ok := p.State.Artifacts.Current["source"]; ok != want {
					t.Fatalf("replay after %d: %+v", i, p.State.Artifacts)
				}
				if want && p.State.Artifacts.Current["source"].SelfWriteRebuilds != i {
					t.Fatal("wrong carry count after replay")
				}
			}
			if _, ok := p.State.Artifacts.Processed.Sources[record.Item("events", 2)]; !ok || p.State.Artifacts.Processed.Count != 1 {
				t.Fatalf("lost original evidence: %+v", p.State.Artifacts)
			}
		})
	}
}

func TestChildArtifactRewriteCaptureAndCoWriter(t *testing.T) {
	var p Projection
	seq := 0
	apply := func(k EventKind, v any) {
		t.Helper()
		seq++
		if err := p.Apply(fixtureEvent(t, seq, k, v)); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, writer string) {
		apply(ArtifactChanged, Artifact{Path: path, LastWriter: writer, After: uint64(seq + 1), Locator: record.Item("events", uint64(seq+1))})
	}
	check := func(s State, want ...string) {
		t.Helper()
		if len(s.Artifacts.Current) != len(want) || int(s.Artifacts.Processed.Count) != 3-len(want) {
			t.Fatalf("want %v current, got %+v", want, s.Artifacts)
		}
		for _, path := range want {
			if _, ok := s.Artifacts.Current[path]; !ok {
				t.Fatalf("missing %s", path)
			}
		}
	}
	apply(SessionChanged, Session{ID: "events", Parent: "parent"})
	apply(ChildChanged, ChildUpdate{Child: Child{Handle: "worker", State: ChildRunning}})
	write("shared", "worker")
	for _, path := range []string{"rewritten", "captured", "shared"} {
		write(path, "self")
	}
	apply(WindowRebuilt, Boundary{})
	write("rewritten", "self")
	write("captured", "") // evidence capture alone is not a fresh write
	apply(BoundaryObserved, Boundary{})
	check(p.State.RenderWindow(0), "rewritten", "shared")
	apply(WindowRebuilt, Boundary{})
	check(p.State, "rewritten", "shared")
	// A fresh write can revive a settled path. Increasing the limit cannot
	// resurrect expired self ownership of an active co-writer's path.
	write("captured", "self")
	check(p.State.RenderWindowWithRetention(0, 2), "rewritten", "captured", "shared")
	apply(WindowRebuilt, Boundary{ChildArtifactWindows: 2})
	check(p.State, "rewritten", "captured", "shared")
	apply(ChildChanged, ChildUpdate{Child: Child{Handle: "worker", State: ChildFinished, Accept: AcceptAccepted}})
	check(p.State, "rewritten", "captured")
	check(p.State.RenderWindowWithRetention(0, 1))
	apply(WindowRebuilt, Boundary{ChildArtifactWindows: 1})
	check(p.State)
}
