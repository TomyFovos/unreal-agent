package copilotagent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/tool/observed"
)

const idle = eventIdle

var idling = map[string]any{"mode": "interactive"}

func TestRespondStreamsTextAndReportsUsage(t *testing.T) {
	t.Parallel()
	second := usage("mai-code-2-flash", 10748, 9728, 39, 25, 1354, 10939000)
	second["quotaSnapshots"] = map[string]any{
		"chat":                 map[string]any{"isUnlimitedEntitlement": true, "remainingPercentage": 100, "resetDate": "2027-01-01T00:00:00Z"},
		"premium_interactions": map[string]any{"isUnlimitedEntitlement": false, "remainingPercentage": 75, "resetDate": "2027-01-01T00:00:00Z"},
	}
	f := newFakeTurn(t, []map[string]any{
		step(eventMCPServersLoaded, map[string]any{"servers": []any{map[string]any{"name": "github-mcp-server", "status": "disabled", "source": "builtin"}}}),
		step(eventUsage, usage("mai-code-2-flash", 10683, 0, 40, 0, 2999, 54415000)),
		step(eventMessage, map[string]any{"messageId": "m1", "content": "", "toolRequests": []any{map[string]any{"toolCallId": "c1", "name": "view", "arguments": map[string]any{"path": "a.txt"}}}}),
		step(eventToolStart, map[string]any{"toolCallId": "c1", "toolName": "view", "arguments": map[string]any{"path": "a.txt"}}),
		step(eventToolComplete, map[string]any{"toolCallId": "c1", "success": true, "result": map[string]any{"content": "text"}}),
		step(eventMessageDelta, map[string]any{"messageId": "m2", "deltaContent": "Hel"}),
		step(eventMessageDelta, map[string]any{"messageId": "m2", "deltaContent": "lo."}),
		step(eventUsage, second),
		step(eventMessage, map[string]any{"messageId": "m2", "content": "Hello.", "phase": "final_answer", "parentToolCallId": nil}),
		step(idle, idling),
	})
	var r recorder
	var deltas []llm.Progress
	opt := r.options(identity())
	opt.Progress = func(p llm.Progress) { deltas = append(deltas, p) }
	response, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("Say hello.")}}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if want := []llm.Progress{{Attempt: 1, Delta: "Hel"}, {Attempt: 1, Delta: "lo."}}; !reflect.DeepEqual(deltas, want) {
		t.Fatalf("progress = %+v, want %+v", deltas, want)
	}
	want := []llm.Item{{ProviderID: "copilot/m2/1", Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Hello."}}}
	if !slices.EqualFunc(response.Output, want, func(a, b llm.Item) bool { return a.ProviderID == b.ProviderID && a.Type == b.Type && a.Data == b.Data }) {
		t.Fatalf("output = %+v", response.Output)
	}
	if response.ID == "" || response.Model != "mai-code-2-flash" || response.Stop != llm.StopComplete || response.FirstRequestUsage != nil {
		t.Fatalf("response = %+v", response)
	}
	// The call before the tool went with the tool's record, so the final
	// response carries the second call alone.
	u := response.Usage
	if u.InputTokens != 10748 || u.CachedInputTokens != 9728 || u.CacheWriteInputTokens != 0 || u.OutputTokens != 39 || u.ReasoningTokens != 25 || len(u.Unknown) != 0 {
		t.Fatalf("usage = %+v", u)
	}
	if u.Charge == nil || u.Charge.Charged == nil || *u.Charge.Charged != 10939000/1e9 || u.Charge.Currency != "AI credits" || u.Charge.List != nil {
		t.Fatalf("charge = %+v", u.Charge)
	}
	g := response.Generation
	if g == nil || g.Source != "provider_api" || g.DurationMicros != 1354000 || g.ContextTokens != 10748 || !g.ContextKnown || g.Model != "mai-code-2-flash" ||
		g.Tokens != (llm.TokenCounts{Input: 10748, Output: 39, InputKnown: true, OutputKnown: true}) || !g.Valid() {
		t.Fatalf("generation = %+v", g)
	}
	recorded := f.host.recordedTurns()
	if len(recorded) != 1 || len(recorded[0].receipts) != 1 {
		t.Fatalf("records = %+v", recorded)
	}
	first := recorded[0]
	if first.response.Usage.InputTokens != 10683 || first.response.Usage.OutputTokens != 40 || first.response.FirstRequestUsage != nil ||
		first.response.Generation == nil || first.response.Generation.DurationMicros != 2999000 {
		t.Fatalf("the record's usage = %+v (%+v)", first.response.Usage, first.response.Generation)
	}
	if got := first.receipts[0]; got.text != "text" || got.failed || got.status != "" || got.arguments.Tool != "view" || got.callID != "c1" {
		t.Fatalf("receipt = %+v", got)
	}
	if want := []llm.ConversationRecord{{Provider: ProviderID, InputTokens: 10748, InputKnown: true}}; !slices.Equal(r.conversations, want) {
		t.Fatalf("conversation = %+v", r.conversations)
	}
	var subscription, total []llm.ActivityRecord
	for _, a := range r.activities {
		switch a.Kind {
		case llm.ActivitySubscriptionUsage:
			subscription = append(subscription, a)
		case "provider_usage":
			total = append(total, a)
		}
	}
	if len(subscription) != 1 || len(total) != 1 {
		t.Fatalf("activities = %+v", r.activities)
	}
	a := subscription[0]
	reset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if a.Provider != ProviderID || a.ID != "turn-1" || a.Model != "mai-code-2-flash" || a.Effort != "high" || len(a.Subscription) != 1 ||
		a.Subscription[0].Window != "monthly" || a.Subscription[0].Status != "" ||
		a.Subscription[0].UsedPercent == nil || *a.Subscription[0].UsedPercent != 25 || !a.Subscription[0].ResetsAt.Equal(reset) {
		t.Fatalf("subscription activity = %+v", a)
	}
	if sum := total[0]; sum.Usage == nil || sum.Usage.InputTokens != 21431 || sum.Usage.OutputTokens != 79 || sum.Model != "mai-code-2-flash" || sum.ID != "turn-1" || sum.Provider != ProviderID {
		t.Fatalf("provider usage = %+v", sum)
	}
	if got := methodsOf(f.files.calls(t)); !slices.Equal(got, []string{"connect", methodSessionCreate, methodSessionSend, methodShutdown, "eof"}) {
		t.Fatalf("the CLI saw %q", got)
	}
}

// A turn whose allowance cannot be read (no account.getQuota answer, a shape
// Unreal does not know) still finishes and records the month as unknown: no
// new limit, stop or retry comes from an unreadable allowance.
func TestRespondRecordsAnUnreadableAllowanceAsUnknown(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		usage map[string]any
	}{
		{name: "no quota snapshots", usage: usage("mai-code-2-flash", 1200, 0, 3, 0, 50, 10)},
		{name: "a shape Unreal does not know", usage: func() map[string]any {
			u := usage("mai-code-2-flash", 1200, 0, 3, 0, 50, 10)
			u["quotaSnapshots"] = map[string]any{"premium_interactions": map[string]any{"remainingPercentage": nil, "resetDate": "not a date"}}
			return u
		}()},
		{name: "only chat and completions", usage: func() map[string]any {
			u := usage("mai-code-2-flash", 1200, 0, 3, 0, 50, 10)
			u["quotaSnapshots"] = map[string]any{"chat": map[string]any{"isUnlimitedEntitlement": true, "remainingPercentage": 100}}
			return u
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTurn(t, []map[string]any{
				step(eventUsage, tc.usage),
				step(eventMessage, map[string]any{"messageId": "m1", "content": "Done."}),
				step(idle, idling),
			})
			var r recorder
			response, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, r.options(identity()))
			if err != nil {
				t.Fatalf("an unreadable allowance stopped the turn: %v", err)
			}
			if len(response.Output) != 1 || response.Output[0].Data.(llm.Message).Text != "Done." || response.Stop != llm.StopComplete {
				t.Fatalf("output = %+v", response.Output)
			}
			var subscription []llm.ActivityRecord
			for _, a := range r.activities {
				if a.Kind == llm.ActivitySubscriptionUsage {
					subscription = append(subscription, a)
				}
			}
			if len(subscription) != 1 || len(subscription[0].Subscription) != 1 {
				t.Fatalf("subscription activities = %+v", subscription)
			}
			window := subscription[0].Subscription[0]
			if window.Window != "monthly" || window.Status != llm.SubscriptionUnknown || window.UsedPercent != nil || !window.ResetsAt.IsZero() {
				t.Fatalf("the unreadable month = %+v", window)
			}
		})
	}
}

// A turn that ends before any model call reported usage (a 429 on its first
// call, a connection that failed, an abort) measured nothing about the
// allowance, so it records no month window at all: the footer keeps the last
// reading instead of replacing it with 不明 (U21, U32).
func TestRespondWithoutUsageKeepsTheMonth(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		steps []map[string]any
	}{
		{name: "a 429 before the first call", steps: []map[string]any{
			step(eventError, map[string]any{"errorType": "rate_limit", "statusCode": 429, "message": "Too many requests"}),
			step(idle, idling),
		}},
		{name: "the CLI aborted the turn", steps: []map[string]any{
			step(idle, map[string]any{"aborted": true, "mode": "interactive"}),
		}},
		{name: "the CLI exited", steps: []map[string]any{{"exit": true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTurn(t, tc.steps)
			var r recorder
			if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, r.options(identity())); err == nil {
				t.Fatal("the turn finished without a model call")
			}
			for _, a := range r.activities {
				if a.Kind == llm.ActivitySubscriptionUsage {
					t.Fatalf("a turn with no usage recorded the month: %+v", a.Subscription)
				}
			}
			if len(r.conversations) != 0 {
				t.Fatalf("a turn with no usage recorded a conversation size: %+v", r.conversations)
			}
		})
	}
}

// The month the footer shows is the merge of the turns' records, so a turn
// that measured 37% and a later turn that measured nothing leave 37% in place:
// the footer's own window composition is pinned in cmd/internal/tui
// (U21, U32).
func TestRespondWithoutUsageLeavesTheLastMonthInPlace(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventUsage, func() map[string]any {
			u := usage("mai-code-2-flash", 1200, 0, 3, 0, 50, 10)
			u["quotaSnapshots"] = map[string]any{"premium_interactions": map[string]any{
				"remainingPercentage": 37.0, "resetDate": "2027-01-01T00:00:00Z"}}
			return u
		}()),
		step(eventMessage, map[string]any{"messageId": "m1", "content": "Done."}),
		step(idle, idling),
	})
	var r recorder
	first, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, r.options(identity()))
	if err != nil {
		t.Fatal(err)
	}
	f.setSteps(t, []map[string]any{
		step(eventError, map[string]any{"errorType": "rate_limit", "statusCode": 429, "message": "Too many requests"}),
		step(idle, idling),
	})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: append(append([]llm.Item{user("ask")}, first.Output...), user("again"))}, r.options(identity())); err == nil {
		t.Fatal("the second turn finished without a model call")
	}
	observed := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	var latest llm.SubscriptionObservations
	for i, a := range r.activities {
		latest.Observe(a, observed.Add(time.Duration(i)*time.Second))
	}
	var month *llm.SubscriptionObservation
	for i := range latest {
		if latest[i].Provider == ProviderID && latest[i].Window == "monthly" {
			month = &latest[i]
		}
	}
	if month == nil || month.UsedPercent == nil || 100-*month.UsedPercent != 37 || month.Status != "" {
		t.Fatalf("the failed turn replaced the month: %+v", month)
	}
	if !month.ResetsAt.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("the month's reset = %v", month.ResetsAt)
	}
}

func TestRespondSendsTheSessionFields(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{step(eventMessage, map[string]any{"messageId": "m1", "content": "One."}), step(idle, idling)})
	first, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("first")}}, identity())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.respond(t, llm.Request{Model: selected, Input: append(append([]llm.Item{user("first")}, first.Output...), user("second"))}, identity()); err != nil {
		t.Fatal(err)
	}
	calls := f.files.calls(t)
	opened := append(callsTo(calls, methodSessionCreate), callsTo(calls, methodSessionResume)...)
	if len(opened) != 2 {
		t.Fatalf("the CLI saw %q", methodsOf(calls))
	}
	exact := map[string]string{
		"sessionId":             `"` + sessionUUID("", "session-1") + `"`,
		"clientName":            `"unreal-agent"`,
		"model":                 `"mai-code-2-flash"`,
		"reasoningEffort":       `"high"`,
		"workingDirectory":      `"` + f.config.Directory + `"`,
		"requestPermission":     `true`,
		"includedBuiltinAgents": `[]`,
		"excludedTools":         `["task","list_agents","read_agent","write_agent","run_dynamic_workflow","dynamic_workflows_manage","mcp:*"]`,
		"streaming":             `true`,
		"disabledMcpServers":    `["github-mcp-server","WorkIQ","browser-use","github-copilot-browser","computer-use","githubiq"]`,
		"infiniteSessions":      `{"enabled":false,"backgroundCompactionThreshold":1,"bufferExhaustionThreshold":1}`,
		"hooks":                 `true`,
	}
	// Every field is one Unreal decided to send: nothing else (no
	// allowedModels, skipCustomInstructions, enableSkills, auto-mode, tier,
	// enableConfigDiscovery, requestUserInput or BYOK field) reaches the CLI.
	wantFields := append(slices.Sorted(maps.Keys(exact)), "systemMessage")
	slices.Sort(wantFields)
	for _, call := range opened {
		var fields map[string]jsontext.Value
		if err := json.Unmarshal(call.params, &fields); err != nil {
			t.Fatal(err)
		}
		if got := slices.Sorted(maps.Keys(fields)); !slices.Equal(got, wantFields) {
			t.Fatalf("%s fields = %q\nwant %q", call.method, got, wantFields)
		}
		for name, want := range exact {
			if got := string(fields[name]); got != want {
				t.Errorf("%s %s = %s, want %s", call.method, name, got, want)
			}
		}
		var system systemMessage
		if err := json.Unmarshal(fields["systemMessage"], &system); err != nil {
			t.Fatal(err)
		}
		if system.Mode != "append" || !strings.HasPrefix(system.Content, "You are running inside Unreal Agent.") ||
			!strings.Contains(system.Content, "(now: set by the operator)") || !strings.Contains(system.Content, "【要確認】") ||
			strings.Contains(system.Content, "AskUserQuestion") || strings.Contains(system.Content, windowNote) {
			t.Errorf("%s systemMessage = %+v", call.method, system)
		}
	}
	if opened[0].method != methodSessionCreate || opened[1].method != methodSessionResume {
		t.Fatalf("opened with %s then %s", opened[0].method, opened[1].method)
	}
}

func TestRespondResumesTheConversationInAnotherProcess(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{step(eventMessage, map[string]any{"messageId": "m1", "content": "First answer."}), step(idle, idling)})
	first, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("first ask")}}, identity())
	if err != nil {
		t.Fatal(err)
	}
	f.setSteps(t, []map[string]any{step(eventMessage, map[string]any{"messageId": "m9", "content": "Second answer."}), step(idle, idling)})
	input := append(append([]llm.Item{user("first ask")}, first.Output...), user("second ask"))
	second, err := f.respond(t, llm.Request{Model: selected, Input: input}, identity())
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Output) != 1 || second.Output[0].Data.(llm.Message).Text != "Second answer." || second.Output[0].ProviderID != "copilot/m9/1" {
		t.Fatalf("output = %+v", second.Output)
	}
	calls := f.files.calls(t)
	want := []string{"connect", methodSessionCreate, methodSessionSend, methodShutdown, "eof", "connect", methodSessionResume, methodSessionSend, methodShutdown, "eof"}
	if got := methodsOf(calls); !slices.Equal(got, want) {
		t.Fatalf("the CLI saw %q, want %q", got, want)
	}
	sends := callsTo(calls, methodSessionSend)
	if got := sentPrompt(t, sends[0]); got != "first ask" {
		t.Errorf("first prompt = %q", got)
	}
	// The resumed conversation already holds the first turn.
	if got := sentPrompt(t, sends[1]); got != "second ask" {
		t.Errorf("resumed prompt = %q", got)
	}
}

func TestRespondCreatesTheConversationTheCLIDoesNotHave(t *testing.T) {
	t.Parallel()
	input := []llm.Item{
		user("first ask"),
		{ProviderID: itemPrefix + "old/1", Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "Earlier answer."}},
		user("next ask"),
	}
	f := newFakeTurn(t, []map[string]any{step(eventMessage, map[string]any{"messageId": "m1", "content": "Answer."}), step(idle, idling)})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: input}, identity()); err != nil {
		t.Fatal(err)
	}
	calls := f.files.calls(t)
	if got, want := methodsOf(calls), []string{"connect", methodSessionResume, methodSessionCreate, methodSessionSend, methodShutdown, "eof"}; !slices.Equal(got, want) {
		t.Fatalf("the CLI saw %q, want %q", got, want)
	}
	want := "Conversation in Unreal Agent that you have not seen yet (it already happened; use it as context):\n\n[user] first ask\n\n[assistant] Earlier answer.\n\nNew message:\nnext ask"
	if got := sentPrompt(t, callsTo(calls, methodSessionSend)[0]); got != want {
		t.Fatalf("prompt = %q, want the whole conversation %q", got, want)
	}

	// Any other resume failure is the turn's.
	broken := newFakeTurn(t, nil, fakeResumeErrorEnv+"=Request session.resume failed with message: disk full")
	_, err := broken.respond(t, llm.Request{Model: selected, Input: input}, identity())
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "session_unavailable" || !strings.Contains(failure.Message, "disk full") {
		t.Fatalf("err = %v", err)
	}
	if got := methodsOf(broken.files.calls(t)); slices.Contains(got, methodSessionCreate) || slices.Contains(got, methodSessionSend) {
		t.Fatalf("the CLI saw %q", got)
	}
}

func TestRespondStartsANewConversationAtAWindowBoundary(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventUsage, usage("mai-code-2-flash", 900, 100, 10, 0, 500, 1000000)),
		step(eventUsage, usage("mai-code-2-flash", 950, 800, 12, 0, 400, 1000000)),
		step(eventMessage, map[string]any{"messageId": "m1", "content": "Window reply."}),
		step(idle, idling),
	})
	base := sessionUUID("", "session-1")
	input := []llm.Item{user("copied state"), {Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "earlier"}}, user("new ask")}
	var r recorder
	opt := r.options(identity())
	opt.ConversationBindings = map[string]llm.ConversationBinding{ProviderID: {Provider: ProviderID, Boundary: "w1", ID: sessionUUID("", base+"\x00w1")}}
	response, err := f.respond(t, llm.Request{Model: selected, Input: input, Window: &llm.ConversationWindow{Boundary: "w2", DeliveredItems: 2}}, opt)
	if err != nil {
		t.Fatal(err)
	}
	binding := llm.ConversationBinding{Provider: ProviderID, Boundary: "w2", ID: sessionUUID("", base+"\x00w2")}
	if !slices.Equal(r.bindings, []llm.ConversationBinding{binding}) {
		t.Fatalf("bindings = %+v, want %+v", r.bindings, binding)
	}
	calls := f.files.calls(t)
	created := callsTo(calls, methodSessionCreate)
	if len(created) != 1 || len(callsTo(calls, methodSessionResume)) != 0 {
		t.Fatalf("the CLI saw %q", methodsOf(calls))
	}
	var options sessionOptions
	if err := json.Unmarshal(created[0].params, &options); err != nil {
		t.Fatal(err)
	}
	if options.SessionID != binding.ID || !strings.Contains(options.SystemMessage.Content, "\n\n"+windowNote+"\n\n") {
		t.Fatalf("create = %+v", options)
	}
	if got, want := sentPrompt(t, callsTo(calls, methodSessionSend)[0]), "copied state\n\n[assistant] earlier\n\nnew ask"; got != want {
		t.Fatalf("prompt = %q, want the whole window %q", got, want)
	}
	if first := response.FirstRequestUsage; first == nil || first.InputTokens != 900 || first.CachedInputTokens != 100 || first.OutputTokens != 10 {
		t.Fatalf("first request usage = %+v", first)
	}
	if response.Usage.InputTokens != 1850 {
		t.Fatalf("usage = %+v", response.Usage)
	}

	// The same boundary resumes its conversation with what it has not seen.
	f.setSteps(t, []map[string]any{step(eventMessage, map[string]any{"messageId": "m2", "content": "Follow-up reply."}), step(idle, idling)})
	opt.ConversationBindings = map[string]llm.ConversationBinding{ProviderID: binding}
	next := append(append(slices.Clone(input), response.Output...), user("follow-up"))
	if _, err := f.respond(t, llm.Request{Model: selected, Input: next, Window: &llm.ConversationWindow{Boundary: "w2", DeliveredItems: 4}}, opt); err != nil {
		t.Fatal(err)
	}
	calls = f.files.calls(t)
	resumed := callsTo(calls, methodSessionResume)
	if len(resumed) != 1 || len(r.bindings) != 1 {
		t.Fatalf("the CLI saw %q; bindings %+v", methodsOf(calls), r.bindings)
	}
	if err := json.Unmarshal(resumed[0].params, &options); err != nil || options.SessionID != binding.ID {
		t.Fatalf("resume = %+v (%v)", options, err)
	}
	if got := sentPrompt(t, callsTo(calls, methodSessionSend)[1]); got != "follow-up" {
		t.Fatalf("resumed prompt = %q", got)
	}
}

func TestRespondTurnsOffInstructionsAboveTheWorkingDirectory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		git   string // where .git is, relative to the root; "" for none
		file  bool   // .git is a file, as in a worktree
		dir   string // the working directory, relative to the root
		above bool
	}{
		{name: "below the root", git: ".", dir: "mid/sub", above: true},
		{name: "below a worktree root", git: ".", file: true, dir: "mid", above: true},
		{name: "at the root", git: ".", dir: ".", above: false},
		{name: "a nested repository's root", git: "mid", dir: "mid", above: false},
		{name: "not in git", dir: "mid/sub", above: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dir := filepath.Join(root, tc.dir)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.git != "" {
				git := filepath.Join(root, tc.git, ".git")
				var err error
				if tc.file {
					err = os.WriteFile(git, []byte("gitdir: /elsewhere\n"), 0o600)
				} else {
					err = os.Mkdir(git, 0o700)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.git == "mid" {
				// A repository above the nested one does not matter.
				if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			f := newFakeTurn(t, []map[string]any{step(idle, idling)})
			f.config.Directory = dir
			if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, identity()); err != nil {
				t.Fatal(err)
			}
			calls := f.files.calls(t)
			want := []string{"connect", methodSessionCreate, methodSessionSend, methodShutdown, "eof"}
			if tc.above {
				want = []string{"connect", methodSessionCreate, methodInstructions, methodOptionsUpdate, methodSessionSend, methodShutdown, "eof"}
			}
			if got := methodsOf(calls); !slices.Equal(got, want) {
				t.Fatalf("the CLI saw %q, want %q", got, want)
			}
			if !tc.above {
				return
			}
			update := string(callsTo(calls, methodOptionsUpdate)[0].params)
			wantUpdate := `{"sessionId":"` + sessionUUID("", "session-1") + `","instructions":{"disabledSources":["model-agents-md","model-claude-md","inherited-mid-agents-md"]}}`
			if update != wantUpdate {
				t.Fatalf("update = %s, want %s", update, wantUpdate)
			}
		})
	}
}

func TestRespondAnswersPermissionRequests(t *testing.T) {
	t.Parallel()
	permissionRequested := func(id, call, command string) map[string]any {
		return step(eventPermissionRequested, map[string]any{"requestId": id, "permissionRequest": map[string]any{
			"kind": "shell", "toolCallId": call, "fullCommandText": command, "intention": "Run it", "possiblePaths": []string{"ok.txt"}}})
	}
	f := newFakeTurn(t, []map[string]any{
		permissionRequested("r1", "c1", "echo ok > ok.txt"),
		await(methodPermissionAnswer),
		step(eventToolComplete, map[string]any{"toolCallId": "c1", "success": true}),
		permissionRequested("r2", "c2", "rm -rf build"),
		await(methodPermissionAnswer),
		step(eventToolComplete, map[string]any{"toolCallId": "c2", "success": false, "error": map[string]any{"code": "denied", "message": "rejected"}}),
		step(eventMessage, map[string]any{"messageId": "m1", "content": "Done."}),
		step(idle, idling),
	})
	var mu sync.Mutex
	var asked []permissionRequest
	f.decide = func(ctx context.Context, request permissionRequestedData) (bool, string) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, request.PermissionRequest)
		return request.PermissionRequest.FullCommandText == "echo ok > ok.txt", "Not this one."
	}
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, identity()); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 2 || asked[0].Kind != "shell" || asked[0].ToolCallID != "c1" || asked[0].Intention != "Run it" || !slices.Equal(asked[0].PossiblePaths, []string{"ok.txt"}) || asked[1].FullCommandText != "rm -rf build" {
		t.Fatalf("asked = %+v", asked)
	}
	session := sessionUUID("", "session-1")
	answers := callsTo(f.files.calls(t), methodPermissionAnswer)
	want := []string{
		`{"sessionId":"` + session + `","requestId":"r1","result":{"kind":"approve-once"}}`,
		`{"sessionId":"` + session + `","requestId":"r2","result":{"kind":"reject","feedback":"Not this one."}}`,
	}
	if len(answers) != 2 || string(answers[0].params) != want[0] || string(answers[1].params) != want[1] {
		t.Fatalf("answers = %q, want %q", paramsOf(answers), want)
	}
}

// Without a controller the request is answered by Unreal's fixed policy: this
// context has no explicit one, which is unrestricted, so the write is
// approved once. approval_test.go covers a policy that denies it.
func TestRespondAnswersWithoutAControllerByThePolicy(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventPermissionRequested, map[string]any{"requestId": "r1", "permissionRequest": map[string]any{"kind": "write", "toolCallId": "c1", "fileName": "/w/a.txt"}}),
		await(methodPermissionAnswer),
		step(idle, idling),
	})
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, identity()); err != nil {
		t.Fatal(err)
	}
	answers := callsTo(f.files.calls(t), methodPermissionAnswer)
	want := `{"sessionId":"` + sessionUUID("", "session-1") + `","requestId":"r1","result":{"kind":"approve-once"}}`
	if len(answers) != 1 || string(answers[0].params) != want {
		t.Fatalf("answers = %q, want %s", paramsOf(answers), want)
	}
}

func TestTurnKeepsTheToolCalls(t *testing.T) {
	t.Parallel()
	tr := newTurn(t.Context(), llm.RequestOptions{}, selected, "s", nil, nil, nil)
	defer tr.stop()
	event := func(eventType string, data any) sessionEvent {
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		return sessionEvent{Type: eventType, Data: raw}
	}
	tr.handle(event(eventToolStart, map[string]any{"toolCallId": "c1", "toolName": "bash", "arguments": map[string]any{"command": "ls"}}))
	tr.handle(event(eventToolStart, map[string]any{"toolCallId": "c2", "toolName": "edit", "arguments": map[string]any{"path": "a"}}))
	tr.handle(event(eventToolComplete, map[string]any{"toolCallId": "c1", "success": true, "result": map[string]any{"content": "a.txt"}}))
	tr.handle(event(eventToolComplete, map[string]any{"toolCallId": "c2", "success": false, "error": map[string]any{"code": "denied", "message": "The user rejected this tool call."}}))
	if !slices.Equal(tr.toolOrder, []string{"c1", "c2"}) {
		t.Fatalf("order = %q", tr.toolOrder)
	}
	if got, want := *tr.tools["c1"], (toolActivity{id: "c1", name: "bash", arguments: `{"command":"ls"}`, started: true, done: true, success: true, result: "a.txt"}); got != want {
		t.Fatalf("c1 = %+v, want %+v", got, want)
	}
	if got, want := *tr.tools["c2"], (toolActivity{id: "c2", name: "edit", arguments: `{"path":"a"}`, started: true, done: true, errorCode: "denied", errorMessage: "The user rejected this tool call."}); got != want {
		t.Fatalf("c2 = %+v, want %+v", got, want)
	}
}

func TestRespondAbortsWhenTheRequestEnds(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventMessageDelta, map[string]any{"messageId": "m1", "deltaContent": "Work"}),
		await(methodSessionAbort),
		step(idle, map[string]any{"aborted": true, "mode": "interactive"}),
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	opt := identity()
	opt.Tools = f.host.rendezvous
	opt.Progress = func(llm.Progress) { cancel() }
	f.abortWait = time.Minute // the aborted idle, not this bound, ends the wait
	started := time.Now()
	_, err := f.Respond(ctx, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, opt)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if elapsed := time.Since(started); elapsed > 30*time.Second {
		t.Fatalf("Respond took %v", elapsed)
	}
	want := []string{"connect", methodSessionCreate, methodSessionSend, methodSessionAbort, methodShutdown, "eof"}
	if got := methodsOf(f.files.calls(t)); !slices.Equal(got, want) {
		t.Fatalf("the CLI saw %q, want %q", got, want)
	}
}

func TestRespondNoticesMCPServersThatStayOn(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{
		step(eventMCPServersLoaded, map[string]any{"servers": []any{
			map[string]any{"name": "github-mcp-server", "status": "disabled", "source": "builtin"},
			map[string]any{"name": "github", "status": "connected"},
		}}),
		step(eventMCPServerStatus, map[string]any{"serverName": "github", "status": "connected"}),
		step(eventMCPServerStatus, map[string]any{"serverName": "extra", "status": "pending"}),
		step(eventMCPServerStatus, map[string]any{"serverName": "WorkIQ", "status": "disabled"}),
		step(idle, idling),
	})
	var r recorder
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, r.options(identity())); err != nil {
		t.Fatal(err)
	}
	notices := r.notices()
	if len(notices) != 2 {
		t.Fatalf("notices = %+v", notices)
	}
	for i, server := range []string{"github が止まっていません（connected）", "extra が止まっていません（pending）"} {
		n := notices[i]
		if n.Provider != ProviderID || n.ID != "turn-1" || n.Model != selected.ID || !strings.Contains(n.Reason, "MCP サーバー "+server) {
			t.Errorf("notice %d = %+v", i, n)
		}
	}
}

func TestRespondNoticesCallsOnAnotherModel(t *testing.T) {
	t.Parallel()
	auto := usage("gpt-auto", 100, 0, 1, 0, 10, 1)
	auto["isAuto"] = true
	f := newFakeTurn(t, []map[string]any{
		step(eventUsage, usage("mai-code-2-flash", 100, 0, 1, 0, 10, 1)),
		step(eventUsage, usage("copilot/mai-code-2-flash", 100, 0, 1, 0, 10, 1)),
		step(eventUsage, usage("gpt-other", 100, 0, 1, 0, 10, 1)),
		step(eventUsage, usage("gpt-other", 100, 0, 1, 0, 10, 1)),
		step(eventUsage, auto),
		step(eventModelChange, map[string]any{"source": "sdk", "previousModel": "a", "newModel": "mai-code-2-flash"}),
		step(eventModelChange, map[string]any{"source": "automatic", "previousModel": "mai-code-2-flash", "newModel": "gpt-fallback", "cause": "rate_limit_auto_switch"}),
		step(idle, idling),
	})
	var r recorder
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, r.options(identity())); err != nil {
		t.Fatal(err)
	}
	var reasons []string
	for _, n := range r.notices() {
		reasons = append(reasons, n.Reason)
	}
	want := []string{
		"Copilot CLI が選んだモデル mai-code-2-flash ではなく gpt-other を呼びました",
		"Copilot CLI が auto でモデル gpt-auto を呼びました（選んだモデル: mai-code-2-flash）",
		"Copilot CLI がモデルを mai-code-2-flash から gpt-fallback に替えました（source: automatic、cause: rate_limit_auto_switch）",
	}
	if !slices.Equal(reasons, want) {
		t.Fatalf("notices = %q\nwant %q", reasons, want)
	}
}

func TestRespondNoticesTheCLIsOwnSummaryOrTruncationOncePerTurn(t *testing.T) {
	t.Parallel()
	const attempt = "attempt-1"
	const summary = "SUMMARY TEXT THE CLI WROTE"
	started := step("session.compaction_start", map[string]any{"compactionAttemptId": attempt, "currentTokens": 12777, "tokenLimit": 12000, "trigger": "threshold", "execution": "turn_blocking"})
	completed := map[string]any{"success": true, "outcome": "applied", "compactionAttemptId": attempt, "preCompactionMessagesLength": 9, "messagesRemoved": 5,
		"summaryContent": summary, "tokenLimit": 12000, "execution": "turn_blocking", "preCompactionTokens": 12780, "postCompactionTokens": 14289}
	truncated := map[string]any{"tokenLimit": 12000, "preTruncationTokensInMessages": 12777, "postTruncationTokensInMessages": 11217,
		"tokensRemovedDuringTruncation": 1560, "messagesRemovedDuringTruncation": 4, "performedBy": "BasicTruncator"}
	afterSummary := maps.Clone(truncated)
	afterSummary["compactionAttemptId"] = attempt
	const note = "Unreal の窓と CLI の中の会話がずれています。"
	for _, tc := range []struct {
		name   string
		events []map[string]any
		want   []string
	}{
		{name: "a summary and the truncation after it", events: []map[string]any{started, step(eventCompactionComplete, completed), step(eventTruncation, afterSummary)},
			want: []string{"Copilot CLI が会話を自分で要約しました（12,780 トークン、上限 12,000）。" + note}},
		{name: "a truncation alone", events: []map[string]any{step(eventTruncation, truncated), step(eventTruncation, truncated)},
			want: []string{"Copilot CLI が古いメッセージを 4 件落としました（上限 12,000 トークン）。" + note}},
		{name: "a summary that did not apply", events: []map[string]any{
			step("session.compaction_start", map[string]any{"compactionAttemptId": attempt, "execution": "background"}),
			step("session.compaction_summarized", map[string]any{"compactionAttemptId": attempt, "success": true, "execution": "background", "applyPending": true, "outcome": "succeeded"}),
			step(eventCompactionComplete, map[string]any{"success": false, "compactionAttemptId": attempt, "execution": "background"}),
		}},
		{name: "without numbers", events: []map[string]any{step(eventCompactionComplete, map[string]any{"success": true})},
			want: []string{"Copilot CLI が会話を自分で要約しました。" + note}},
		{name: "a truncation without numbers", events: []map[string]any{step(eventTruncation, map[string]any{})},
			want: []string{"Copilot CLI が古いメッセージを落としました。" + note}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			steps := append(slices.Clone(tc.events), step(eventMessage, map[string]any{"messageId": "m1", "content": "Done."}), step(idle, idling))
			f := newFakeTurn(t, steps)
			var r recorder
			response, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, r.options(identity()))
			if err != nil {
				t.Fatal(err)
			}
			if len(response.Output) != 1 || response.Output[0].Data.(llm.Message).Text != "Done." {
				t.Fatalf("output = %+v", response.Output)
			}
			var reasons []string
			for _, n := range r.notices() {
				if n.Provider != ProviderID || n.ID != "turn-1" || n.Model != selected.ID {
					t.Errorf("notice = %+v", n)
				}
				reasons = append(reasons, n.Reason)
			}
			if !slices.Equal(reasons, tc.want) {
				t.Fatalf("notices = %q\nwant %q", reasons, tc.want)
			}
			for _, a := range r.activities {
				if strings.Contains(a.Reason, summary) {
					t.Fatalf("the summary reached a record: %+v", a)
				}
			}
		})
	}
}

func TestThousands(t *testing.T) {
	t.Parallel()
	for n, want := range map[int64]string{1: "1", 999: "999", 1000: "1,000", 12780: "12,780", 123456: "123,456", 1234567: "1,234,567"} {
		if got := thousands(n); got != want {
			t.Errorf("thousands(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestRespondSwitchesAResumedConversationBackToTheSelectedModel(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{step(idle, idling)}, fakeResumeModelEnv+"=gpt-other")
	if err := os.WriteFile(filepath.Join(f.store, sessionUUID("", "session-1")), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	input := []llm.Item{user("first"), {ProviderID: itemPrefix + "m/1", Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: "One."}}, user("second")}
	var r recorder
	if _, err := f.respond(t, llm.Request{Model: selected, Input: input}, r.options(identity())); err != nil {
		t.Fatal(err)
	}
	calls := f.files.calls(t)
	if got, want := methodsOf(calls), []string{"connect", methodSessionResume, methodModelSwitchTo, methodSessionSend, methodShutdown, "eof"}; !slices.Equal(got, want) {
		t.Fatalf("the CLI saw %q, want %q", got, want)
	}
	want := `{"sessionId":"` + sessionUUID("", "session-1") + `","modelId":"mai-code-2-flash","reasoningEffort":"high"}`
	if got := string(callsTo(calls, methodModelSwitchTo)[0].params); got != want {
		t.Fatalf("switchTo = %s, want %s", got, want)
	}
	if len(r.notices()) != 0 {
		t.Fatalf("notices = %+v", r.notices())
	}
}

func TestRespondMapsSessionErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		data    map[string]any
		code    string
		message string
	}{
		{name: "context limit", data: map[string]any{"errorType": "context_limit", "message": "The conversation is too long."},
			code: "context_length_exceeded", message: "The conversation is too long."},
		{name: "a model's context length", data: map[string]any{"errorType": "query", "statusCode": 400, "providerErrorType": "invalid_request_error", "providerErrorCode": "context_length_exceeded", "message": "400 This model's maximum context length is 12000 tokens."},
			code: "context_length_exceeded", message: "400 This model's maximum context length is 12000 tokens."},
		{name: "authentication", data: map[string]any{"errorType": "authentication", "message": "Not authorized."},
			code: "external_reauth_required", message: "Not authorized: run `copilot login`, then /model refresh"},
		{name: "rate limit", data: map[string]any{"errorType": "rate_limit", "statusCode": 429, "providerErrorCode": "rate_limit_exceeded", "message": "Failed to get response from the AI model; retried 5 times"},
			code: "turn_failed", message: "rate_limit: Failed to get response from the AI model; retried 5 times"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTurn(t, []map[string]any{
				step(eventUsage, usage("mai-code-2-flash", 1200, 0, 3, 0, 50, 10)),
				step(eventError, tc.data),
				step("session.usage_checkpoint", map[string]any{}),
				step(idle, idling),
			})
			var r recorder
			_, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, r.options(identity()))
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != tc.code || failure.Message != tc.message {
				t.Fatalf("err = %#v, want %s: %s", err, tc.code, tc.message)
			}
			if got := failure.ContextOverflow(); got != (tc.code == "context_length_exceeded") {
				t.Fatalf("ContextOverflow = %v", got)
			}
			var reauth *credential.Error
			if got := errors.As(err, &reauth); got != (tc.code == "external_reauth_required") {
				t.Fatalf("credential error = %v", got)
			}
			// The turn read to session.idle and still recorded its context.
			if !slices.Equal(r.conversations, []llm.ConversationRecord{{Provider: ProviderID, InputTokens: 1200, InputKnown: true}}) {
				t.Fatalf("conversation = %+v", r.conversations)
			}
		})
	}
}

func TestRespondFailsATurnTheCLIAbortedOnItsOwn(t *testing.T) {
	t.Parallel()
	aborted := step(idle, map[string]any{"aborted": true, "mode": "interactive"})
	f := newFakeTurn(t, []map[string]any{aborted})
	_, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, identity())
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "turn_failed" || failure.Message != "the Copilot CLI aborted the turn" {
		t.Fatalf("err = %v", err)
	}
	// A session.error before the aborted idle says why.
	f.setSteps(t, []map[string]any{step(eventError, map[string]any{"errorType": "rate_limit", "message": "Too many requests"}), aborted})
	_, err = f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, identity())
	if !errors.As(err, &failure) || failure.Code != "turn_failed" || failure.Message != "rate_limit: Too many requests" {
		t.Fatalf("err = %v", err)
	}
}

func TestRespondReportsACLIThatExitsDuringTheTurn(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{step(eventMessageDelta, map[string]any{"messageId": "m1", "deltaContent": "Wor"}), {"exit": true}})
	_, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, identity())
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "subprocess_failure" {
		t.Fatalf("err = %v", err)
	}
}

func TestRespondFailsToStartAnOldOrMissingCLI(t *testing.T) {
	t.Parallel()
	l, _ := fakeLaunch(t, "old_protocol")
	c, err := NewClient(Config{Binary: l.binary, Directory: l.dir, Environ: func() []string { return l.env }, Results: observed.NewResults()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Respond(t.Context(), llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, withTools(identity()))
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "protocol_mismatch" || !strings.Contains(failure.Message, "copilot update") {
		t.Fatalf("err = %v", err)
	}

	missing, err := NewClient(Config{Binary: filepath.Join(t.TempDir(), "copilot"), Directory: l.dir, Results: observed.NewResults()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = missing.Respond(t.Context(), llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, withTools(identity()))
	if !errors.As(err, &failure) || failure.Code != "cli_missing" {
		t.Fatalf("err = %v", err)
	}
	for _, config := range []Config{{Binary: "copilot", Directory: l.dir, Results: observed.NewResults()}, {Binary: l.binary, Directory: "work", Results: observed.NewResults()}} {
		if _, err := NewClient(config); err == nil {
			t.Fatalf("NewClient(%+v) accepted a relative path", config)
		}
	}
}

func TestStepStatsReportOnlyWhatEveryCallReported(t *testing.T) {
	t.Parallel()
	decode := func(data map[string]any) usageData {
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		var u usageData
		if err := decodeJSON(raw, &u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	full := usage("m", 100, 10, 5, 2, 1000, 2e9)
	var s stepStats
	s.add(decode(full))
	partial := maps.Clone(full)
	delete(partial, "duration")
	delete(partial, "reasoningTokens")
	delete(partial, "copilotUsage")
	s.add(decode(partial))
	u, g := s.report("m")
	if g != nil {
		t.Fatalf("a call without its duration still got a rate: %+v", g)
	}
	if u.Charge != nil || !slices.Equal(u.Unknown, []llm.UsageField{llm.UsageReasoning}) || u.InputTokens != 200 || u.OutputTokens != 10 {
		t.Fatalf("usage = %+v", u)
	}
	var none stepStats
	if u, g := none.report("m"); g != nil || !slices.Equal(u.Unknown, unknownUsage().Unknown) {
		t.Fatalf("no calls: %+v %+v", u, g)
	}
}

// withTools is identity() with a rendezvous that answers no call, for a test
// whose CLI never reaches a tool.
func withTools(opt llm.RequestOptions) llm.RequestOptions {
	opt.Tools = func(context.Context, llm.Response) ([]llm.ToolOutcome, error) { return nil, nil }
	return opt
}

// The synthetic auto model and its Fusion alias are never sent to the CLI: no
// process starts, and neither session.create nor session.resume is called
// (U21). A concrete model from the CLI's list goes through.
func TestRespondRefusesAnEmptyAutoOrFusionModel(t *testing.T) {
	t.Parallel()
	f := newFakeTurn(t, []map[string]any{step(eventMessage, map[string]any{"messageId": "m1", "content": "One."}), step(idle, idling)})
	var failure *Error
	for _, id := range []string{"", "   ", "auto", "AUTO", "Auto", "fusion", "Fusion", "FUSION"} {
		request := llm.Request{Model: selected, Input: []llm.Item{user("ask")}}
		request.Model.ID = id
		if _, err := f.respond(t, request, identity()); !errors.As(err, &failure) || failure.Code != "invalid_model" {
			t.Fatalf("model %q = %v", id, err)
		}
	}
	if calls := f.files.calls(t); len(calls) != 0 {
		t.Fatalf("a refused model reached the CLI: %q", methodsOf(calls))
	}
	if _, err := f.respond(t, llm.Request{Model: selected, Input: []llm.Item{user("ask")}}, identity()); err != nil {
		t.Fatalf("a concrete model was refused: %v", err)
	}
	calls := f.files.calls(t)
	want := []string{"connect", methodSessionCreate, methodSessionSend, methodShutdown, "eof"}
	if got := methodsOf(calls); !slices.Equal(got, want) {
		t.Fatalf("the CLI saw %q, want %q", got, want)
	}
}
