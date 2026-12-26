package coordinator

import (
	"context"
	"encoding/json/v2"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// The shapes the working path reads for an input the reply path handled, kept
// next to the tests so a wording change fails loudly.
func answeredHandoff(question, answer string) string {
	return "人の入力（答える道が答え済み。もう一度答えないこと）\n質問: " + question + "\n答え: " + answer
}

func forwardHandoff(text string) string {
	return "人の指示（答える道が受け取りを返事済み。内容に従って作業すること。受け取りの返事は繰り返さない）\n" + text
}

// settle lets the fork's goroutine and the coordinator finish what the last
// input started before the test looks at state.
func settle() {
	synctest.Wait()
	synctest.Sleep(2 * slurpIdleTimeout)
	synctest.Wait()
}

// countIn counts one exact string in a marshalled request, so a hand-off told
// twice fails the test instead of passing quietly. The request is JSON, so the
// text is compared in the spelling JSON gives it.
func countIn(t *testing.T, dump, text string) int {
	t.Helper()
	encoded, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	escaped := strings.TrimSuffix(strings.TrimPrefix(string(encoded), `"`), `"`)
	return strings.Count(dump, escaped)
}

func lastRequestDump(t *testing.T, run *stopTestRun) string {
	t.Helper()
	requests := run.current.dependencies.LLM.(*fakeAdapter).requestSnapshot()
	if len(requests) == 0 {
		t.Fatal("the working path made no request")
	}
	return requestDump(t, requests[len(requests)-1])
}

// One answered input reaches the working path as a question and its answer,
// once, and starts no turn of its own: the working path wakes only for the
// next input the person sends, and that turn reads the pair.
func TestReplyAnswerHandedOverWithoutWakingTheWorkingPath(t *testing.T) {
	for _, delivery := range []string{"generating", "tool_batch", "child_wait"} {
		t.Run(delivery, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pending := 0
				first := inbox.ID("work")
				if delivery == "tool_batch" {
					first = "task"
				}
				if delivery == "child_wait" {
					pending = 1
				}
				run := newStopTestRun(t, pending)
				release := make(chan struct{})
				adapter := enableReplyPath(run, func(_ context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
					if !strings.Contains(req.Prompt, "how far?") {
						return llm.ReplyResult{}, errors.New("no second fork in this test")
					}
					<-release
					return llm.ReplyResult{Text: "[answer]\n半分です"}, nil
				})
				run.start(t)
				run.input(t, externalEvent(t, 0, first, "long work"))
				var opt llm.RequestOptions
				if delivery == "tool_batch" {
					opt = adapter.requestOptionsSnapshot()[0]
					if err := opt.BeginTools(run.calls[0].ctx, false); err != nil {
						t.Fatal(err)
					}
				}
				run.input(t, externalEvent(t, 1, "question", "how far?"))
				if got := len(adapter.replyRequestsSnapshot()); got != 1 {
					t.Fatalf("reply calls = %d, want 1", got)
				}
				if delivery == "tool_batch" {
					// The boundary that arrives while the fork answers carries
					// nothing: the input is being answered elsewhere.
					held, err := opt.Steering(run.calls[0].ctx)
					if err != nil || len(held) != 0 {
						t.Fatalf("boundary during the fork delivered %+v, err %v; want nothing", held, err)
					}
				}
				close(release)
				settle()
				records := replyRecords(run)
				if len(records) != 1 || records[0].InputID != "question" || records[0].Class != sessionstore.ReplyClassAnswer {
					t.Fatalf("reply records = %+v, want exactly one answer for question", records)
				}
				if run.current.replyRunningID != "" {
					t.Fatal("reply still marked running after its record")
				}
				if delivery == "tool_batch" {
					// The next boundary carries the pair, and no later one
					// repeats it.
					delivered, err := opt.Steering(run.calls[0].ctx)
					if err != nil || len(delivered) != 1 || delivered[0].Text != safeSteeringText(answeredHandoff("how far?", "半分です")) {
						t.Fatalf("later boundary delivered %+v, err %v", delivered, err)
					}
					if again, err := opt.Steering(run.calls[0].ctx); err != nil || len(again) != 0 {
						t.Fatalf("answered input repeated at a further boundary: %+v, err %v", again, err)
					}
					run.respond(t, 0, textResponse("answered"))
					if got := run.modelCallCount(); got != 1 {
						t.Fatalf("model calls = %d, want the answer to start no turn of its own", got)
					}
					return
				}
				run.respond(t, 0, textResponse("done"))
				if got := run.modelCallCount(); got != 1 {
					t.Fatalf("model calls = %d, want the answer to start no turn of its own", got)
				}
				// A later instruction cannot be forked here, so it reaches the
				// working path as an ordinary input and gives it a reason to
				// read the queued pair.
				run.input(t, externalEvent(t, 2, "next", "next task"))
				settle()
				if got := run.modelCallCount(); got != 2 {
					t.Fatalf("model calls = %d, want the next input to wake the working path", got)
				}
				dump := lastRequestDump(t, run)
				if got := countIn(t, dump, answeredHandoff("how far?", "半分です")); got != 1 {
					t.Fatalf("answered pair appears %d times, want once: %s", got, dump)
				}
				if got := countIn(t, dump, "next task"); got != 1 {
					t.Fatalf("the next input appears %d times, want once: %s", got, dump)
				}
				run.respond(t, 1, textResponse("working"))
			})
		})
	}
}

// A forwarded request reaches the working path once, in the form that tells it
// to act without repeating the receipt, and wakes it by itself.
func TestReplyForwardHandedOverOnceAndWakesTheWorkingPath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		enableReplyPath(run, func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
			return llm.ReplyResult{Text: "[forward]\n受け取りました。作業の道に渡します。方針を変えます。"}, nil
		})
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		run.input(t, externalEvent(t, 1, "change", "方針を変えて"))
		settle()
		if records := replyRecords(run); len(records) != 1 || records[0].Class != sessionstore.ReplyClassForward {
			t.Fatalf("reply records = %+v, want one forward", records)
		}
		// The forward is the working path's to act on, so the turn it makes
		// after the running call returns is its own.
		run.respond(t, 0, textResponse("done"))
		if got := run.modelCallCount(); got != 2 {
			t.Fatalf("model calls = %d, want the forward to wake the working path", got)
		}
		dump := lastRequestDump(t, run)
		if got := countIn(t, dump, forwardHandoff("方針を変えて")); got != 1 {
			t.Fatalf("forwarded instruction appears %d times, want once: %s", got, dump)
		}
		if got := countIn(t, dump, "もう一度答えないこと"); got != 0 {
			t.Fatalf("a forward was handed over as an answer: %s", dump)
		}
		run.respond(t, 1, textResponse("changed"))
	})
}

// A reply path that fails writes nothing, so its input reaches the working
// path as the ordinary input it was, once — also when the failure lands after
// the working call already returned.
func TestReplyFailureHandsOverTheOrdinaryInputOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		release := make(chan struct{})
		enableReplyPath(run, func(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
			if !strings.Contains(req.Prompt, "how far?") {
				return llm.ReplyResult{}, errors.New("no second fork in this test")
			}
			<-release
			return llm.ReplyResult{}, errors.New("fork exploded")
		})
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		run.input(t, externalEvent(t, 1, "question", "how far?"))
		run.respond(t, 0, textResponse("done"))
		if got := run.modelCallCount(); got != 1 {
			t.Fatalf("model calls = %d while the fork runs, want none for the held input", got)
		}
		close(release)
		settle()
		if records := replyRecords(run); len(records) != 0 {
			t.Fatalf("reply records = %+v, want none after a failed fork", records)
		}
		if run.current.replyRunningID != "" {
			t.Fatal("failed reply still marked running, so its input could never be handed over")
		}
		if got := run.modelCallCount(); got != 2 {
			t.Fatalf("model calls = %d, want the unanswered input to wake the working path", got)
		}
		dump := lastRequestDump(t, run)
		if got := countIn(t, dump, "how far?"); got != 1 {
			t.Fatalf("the input appears %d times, want once: %s", got, dump)
		}
		if got := countIn(t, dump, "答える道"); got != 0 {
			t.Fatalf("a failed reply still claimed a hand-off: %s", dump)
		}
		run.respond(t, 1, textResponse("done again"))
	})
}

// A forked reply that never returns is cut off at ReplyTimeout: it writes no
// record, and the held input reaches the working path as an ordinary input.
func TestReplyTimeoutReleasesTheHeldInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		run.current.dependencies.ReplyTimeout = time.Minute
		enableReplyPath(run, func(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
			<-ctx.Done()
			return llm.ReplyResult{}, ctx.Err()
		})
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		run.input(t, externalEvent(t, 1, "question", "how far?"))
		run.respond(t, 0, textResponse("done"))
		if got := run.modelCallCount(); got != 1 {
			t.Fatalf("model calls = %d while the fork runs, want none for the held input", got)
		}
		time.Sleep(2 * time.Minute)
		settle()
		if records := replyRecords(run); len(records) != 0 {
			t.Fatalf("reply records = %+v, want none after a timed-out fork", records)
		}
		if run.current.replyRunningID != "" {
			t.Fatal("timed-out reply still marked running, so its input could never be handed over")
		}
		if got := run.modelCallCount(); got != 2 {
			t.Fatalf("model calls = %d, want the unanswered input to wake the working path", got)
		}
		if got := countIn(t, lastRequestDump(t, run), "how far?"); got != 1 {
			t.Fatalf("the input appears %d times, want once", got)
		}
		run.respond(t, 1, textResponse("done again"))
	})
}

// During a running model call the reply prompt's elapsed time counts from the
// call's start: a Claude Code call spans its tools, so no earlier call may
// have ended yet.
func TestReplyStatusCountsTheRunningCallFromItsStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		release := make(chan struct{})
		adapter := enableReplyPath(run, func(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
			<-release
			return llm.ReplyResult{Text: "[answer]\nworking"}, nil
		})
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		time.Sleep(40 * time.Second)
		run.input(t, externalEvent(t, 1, "question", "how far?"))
		settle()
		requests := adapter.replyRequestsSnapshot()
		if len(requests) != 1 {
			t.Fatalf("reply calls = %d, want 1", len(requests))
		}
		if !strings.Contains(requests[0].Prompt, "経過 40 秒") {
			t.Fatalf("reply prompt does not count the running call from its start: %s", requests[0].Prompt)
		}
		close(release)
		settle()
		run.respond(t, 0, textResponse("done"))
	})
}

// ReplyPath off keeps the earlier behaviour exactly: no fork, no record and
// the input reaches the working path as it always did.
func TestReplyHandoffOffKeepsTheOrdinaryInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := run.current.dependencies.LLM.(*fakeAdapter)
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		run.input(t, externalEvent(t, 1, "question", "how far?"))
		settle()
		if got := adapter.replyRequestsSnapshot(); len(got) != 0 {
			t.Fatalf("reply calls = %d, want 0 with ReplyPath off", len(got))
		}
		if records := replyRecords(run); len(records) != 0 {
			t.Fatalf("reply records = %+v, want none with ReplyPath off", records)
		}
		run.respond(t, 0, textResponse("done"))
		if got := run.modelCallCount(); got != 2 {
			t.Fatalf("model calls = %d, want the input to wake the working path as before", got)
		}
		dump := lastRequestDump(t, run)
		if got := countIn(t, dump, "how far?"); got != 1 {
			t.Fatalf("the input appears %d times, want once: %s", got, dump)
		}
		if got := countIn(t, dump, "答える道"); got != 0 {
			t.Fatalf("ReplyPath off changed the hand-off text: %s", dump)
		}
		run.respond(t, 1, textResponse("done again"))
	})
}

// While the fork runs, a working path that goes idle starts no turn for that
// input. When the fork ends the class decides: an answer stays quiet, a
// forward wakes the working path.
func TestReplyForkOutlivesTheWorkingCallFollowsTheClass(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer string
		wakes  bool
	}{
		{"answer", "[answer]\n半分です", false},
		{"forward", "[forward]\n受け取りました。作業の道に渡します。方針を変えます。", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				run := newStopTestRun(t, 0)
				release := make(chan struct{})
				enableReplyPath(run, func(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
					if !strings.Contains(req.Prompt, "how far?") {
						return llm.ReplyResult{}, errors.New("no second fork in this test")
					}
					<-release
					return llm.ReplyResult{Text: tc.answer}, nil
				})
				run.start(t)
				run.input(t, externalEvent(t, 0, "work", "long work"))
				run.input(t, externalEvent(t, 1, "question", "how far?"))
				// The working call returns while the fork is still answering:
				// the working path is idle, and must not wake for that input.
				run.respond(t, 0, textResponse("done"))
				if got := run.modelCallCount(); got != 1 {
					t.Fatalf("model calls = %d while the fork runs, want the held input to start no turn", got)
				}
				close(release)
				settle()
				if records := replyRecords(run); len(records) != 1 || records[0].InputID != "question" {
					t.Fatalf("reply records = %+v, want one for question", records)
				}
				want := 1
				if tc.wakes {
					want = 2
				}
				if got := run.modelCallCount(); got != want {
					t.Fatalf("model calls = %d after the fork ended, want %d for class %s", got, want, tc.name)
				}
				if !tc.wakes {
					return
				}
				dump := lastRequestDump(t, run)
				if got := countIn(t, dump, forwardHandoff("how far?")); got != 1 {
					t.Fatalf("forwarded input appears %d times, want once: %s", got, dump)
				}
				run.respond(t, 1, textResponse("working"))
			})
		})
	}
}

// A second input arriving while the fork holds the queue must not make the
// working path start a turn: that turn would count the held input delivered
// without reading it. It reads both once, after the fork ends.
func TestReplySecondInputDoesNotMakeTheHeldInputRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		release := make(chan struct{})
		enableReplyPath(run, func(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
			if !strings.Contains(req.Prompt, "how far?") {
				return llm.ReplyResult{}, errors.New("no second fork in this test")
			}
			<-release
			return llm.ReplyResult{Text: "[answer]\n半分です"}, nil
		})
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		run.input(t, externalEvent(t, 1, "question", "how far?"))
		run.input(t, externalEvent(t, 2, "second", "and this too"))
		run.respond(t, 0, textResponse("done"))
		if got := run.modelCallCount(); got != 1 {
			t.Fatalf("model calls = %d while the fork holds the queue, want none for it", got)
		}
		close(release)
		settle()
		if records := replyRecords(run); len(records) != 1 || records[0].InputID != "question" {
			t.Fatalf("reply records = %+v, want one for question", records)
		}
		// The second input is an ordinary one, so it wakes the working path,
		// which reads the answered question and the second input together.
		if got := run.modelCallCount(); got != 2 {
			t.Fatalf("model calls = %d after the fork, want the second input to wake the working path", got)
		}
		dump := lastRequestDump(t, run)
		if got := countIn(t, dump, answeredHandoff("how far?", "半分です")); got != 1 {
			t.Fatalf("answered pair appears %d times, want once: %s", got, dump)
		}
		if got := countIn(t, dump, "and this too"); got != 1 {
			t.Fatalf("the second input appears %d times, want once: %s", got, dump)
		}
		run.respond(t, 1, textResponse("working"))
	})
}

// A restart rebuilds the answered table from the reply record and hands the
// input over once, the same way the live run did.
func TestReplyAnsweredInputSurvivesRestartWithoutDoubleHandover(t *testing.T) {
	store := emptyFakeStore()
	store.onAppendInput = func(input inbox.Input) {
		store.items = append(store.items, storedItem(sessionstore.Sequence(len(store.items)+1), sessionstore.ItemInput, input))
	}
	current := newTestCoordinator(store, newTestInbox(t), newFakeOperationManager(), contextbuilder.NewBuilder(), tool.NewRegistry(tool.StaticTranslators{}))
	current.dependencies.ReplyPath = true
	commit := func(kind sessionstore.ItemKind, data any) {
		t.Helper()
		if kind == sessionstore.ItemInput {
			if err := current.handleInboxInput(t.Context(), data.(inbox.Input)); err != nil {
				t.Fatal(err)
			}
			return
		}
		item, err := current.addItemToLocalState(sessionstore.Item{Kind: kind, Data: data})
		if err == nil {
			err = current.storeItemInSessionStore(t.Context(), item)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	commit(sessionstore.ItemInput, externalEvent(t, 0, "work", "long work"))
	commit(sessionstore.ItemTurn, session.Turn{ID: "origin", Type: session.TurnRegular})
	// The person's question arrives while the working call runs: it is
	// deferred, and the fork answers it.
	current.cancelModel = func() {}
	commit(sessionstore.ItemInput, externalEvent(t, 1, "question", "how far?"))
	reply := sessionstore.Reply{InputID: "question", Class: sessionstore.ReplyClassAnswer, Text: "半分です"}
	record := sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostReply, Reply: &reply}
	if err := current.persistReply(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	// The fake store keeps host records out of the replay list, so the record
	// is appended there as a real store would write it.
	store.items = append(store.items, storedItem(sessionstore.Sequence(len(store.items)+1), sessionstore.ItemHostRecord, record))
	if len(current.deferredContext) != 1 {
		t.Fatalf("deferred inputs = %d, want the answered question still queued", len(current.deferredContext))
	}
	replayed := newTestCoordinator(store, newTestInbox(t), newFakeOperationManager(), contextbuilder.NewBuilder(), tool.NewRegistry(tool.StaticTranslators{}))
	replayed.dependencies.ReplyPath = true
	if err := replayed.restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(current.answeredReplies, replayed.answeredReplies) {
		t.Fatalf("replayed answers = %+v, want %+v", current.answeredReplies, replayed.answeredReplies)
	}
	if len(replayed.deferredContext) != 1 {
		t.Fatalf("replayed deferred inputs = %d, want the question still queued", len(replayed.deferredContext))
	}
	if _, _, err := replayed.projectDeferredContext(false); err != nil {
		t.Fatal(err)
	}
	if len(replayed.deferredContext) != 0 {
		t.Fatalf("queued inputs after the hand-over = %d, want none", len(replayed.deferredContext))
	}
	built, err := replayed.dependencies.ContextBuilder.Build()
	if err != nil {
		t.Fatal(err)
	}
	dump := requestDump(t, built.Request)
	if got := countIn(t, dump, answeredHandoff("how far?", "半分です")); got != 1 {
		t.Fatalf("replayed hand-off appears %d times, want once: %s", got, dump)
	}
	// A further boundary must not hand the input over a second time.
	if _, _, err := replayed.projectDeferredContext(false); err != nil {
		t.Fatal(err)
	}
	built, err = replayed.dependencies.ContextBuilder.Build()
	if err != nil {
		t.Fatal(err)
	}
	if got := countIn(t, requestDump(t, built.Request), answeredHandoff("how far?", "半分です")); got != 1 {
		t.Fatalf("the second boundary repeated the hand-off (%d): %s", got, requestDump(t, built.Request))
	}
}

// A reply path that dies before writing a record leaves the input unanswered,
// so a replay hands it over as the ordinary input it was.
func TestUnansweredReplyReplaysAsTheOrdinaryInput(t *testing.T) {
	store := emptyFakeStore()
	store.onAppendInput = func(input inbox.Input) {
		store.items = append(store.items, storedItem(sessionstore.Sequence(len(store.items)+1), sessionstore.ItemInput, input))
	}
	current := newTestCoordinator(store, newTestInbox(t), newFakeOperationManager(), contextbuilder.NewBuilder(), tool.NewRegistry(tool.StaticTranslators{}))
	current.dependencies.ReplyPath = true
	commit := func(kind sessionstore.ItemKind, data any) {
		t.Helper()
		if kind == sessionstore.ItemInput {
			if err := current.handleInboxInput(t.Context(), data.(inbox.Input)); err != nil {
				t.Fatal(err)
			}
			return
		}
		item, err := current.addItemToLocalState(sessionstore.Item{Kind: kind, Data: data})
		if err == nil {
			err = current.storeItemInSessionStore(t.Context(), item)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	commit(sessionstore.ItemInput, externalEvent(t, 0, "work", "long work"))
	commit(sessionstore.ItemTurn, session.Turn{ID: "origin", Type: session.TurnRegular})
	current.cancelModel = func() {}
	commit(sessionstore.ItemInput, externalEvent(t, 1, "question", "how far?"))
	replayed := newTestCoordinator(store, newTestInbox(t), newFakeOperationManager(), contextbuilder.NewBuilder(), tool.NewRegistry(tool.StaticTranslators{}))
	replayed.dependencies.ReplyPath = true
	if err := replayed.restore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(replayed.answeredReplies) != 0 {
		t.Fatalf("replayed answers = %+v, want none without a record", replayed.answeredReplies)
	}
	if got := replayed.wakingInputs(); got != 2 {
		t.Fatalf("waking inputs = %d, want both pending inputs, so the unanswered one still wakes the working path", got)
	}
	if _, _, err := replayed.projectDeferredContext(false); err != nil {
		t.Fatal(err)
	}
	built, err := replayed.dependencies.ContextBuilder.Build()
	if err != nil {
		t.Fatal(err)
	}
	dump := requestDump(t, built.Request)
	if got := countIn(t, dump, "how far?"); got != 1 {
		t.Fatalf("the ordinary input appears %d times, want once: %s", got, dump)
	}
	if got := countIn(t, dump, "答える道"); got != 0 {
		t.Fatalf("an unanswered input was handed over as a reply: %s", dump)
	}
}

// A stop the reply path accepted reaches the working path as a stop
// instruction, and only once: the interrupt already did the stopping.
func TestReplyStopHandedOverAsAStopInstruction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		enableReplyPath(run, func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
			return llm.ReplyResult{Text: "[stop:main]\n止めます。"}, nil
		})
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		run.input(t, externalEvent(t, 1, "stop-it", "止めて"))
		settle()
		if records := replyRecords(run); len(records) != 1 || records[0].Class != sessionstore.ReplyClassStopMain {
			t.Fatalf("reply records = %+v, want one stop:main", records)
		}
		if run.calls[0].ctx.Err() == nil {
			t.Fatal("stop:main did not interrupt the working call")
		}
		// The next instruction is what the working path wakes for; it reads
		// the stop once, in the form that says the receipt was already sent.
		run.input(t, externalEvent(t, 2, "next", "next task"))
		settle()
		dump := lastRequestDump(t, run)
		want := "人の停止の指示（答える道が受け付け済み）\n止めて"
		if got := countIn(t, dump, want); got != 1 {
			t.Fatalf("stop instruction appears %d times, want once: %s", got, dump)
		}
		if got := countIn(t, dump, "next task"); got != 1 {
			t.Fatalf("the next input appears %d times, want once: %s", got, dump)
		}
		run.respond(t, 1, textResponse("working"))
	})
}

// The reply path's stop submits InterruptAgent from the coordinator goroutine
// through the Inbox. That submission must not wait on the coordinator's own
// read: the control is processed and the model call is interrupted.
func TestReplyStopDoesNotBlockOnTheInboxRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		enableReplyPath(run, func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
			return llm.ReplyResult{Text: "[stop:main]\n止めます。"}, nil
		})
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		run.input(t, externalEvent(t, 1, "stop-it", "止めて"))
		settle()
		if records := replyRecords(run); len(records) != 1 || records[0].Class != sessionstore.ReplyClassStopMain {
			t.Fatalf("reply records = %+v, want one stop:main", records)
		}
		// InterruptAgent ran through handleInboxInput: the working call's
		// context is closed and the Session waits for the person's next input.
		if run.calls[0].ctx.Err() == nil {
			t.Fatal("stop:main was submitted but never processed: the Inbox submission waited on its own reader")
		}
		if !run.current.held() {
			t.Fatal("InterruptAgent did not leave the Session held for the next input")
		}
		run.assertRunning(t)
	})
}

func TestExplicitQuestionAnswerBypassesReplyFork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 0)
		adapter := enableReplyPath(run, func(context.Context, llm.ReplyRequest) (llm.ReplyResult, error) {
			return llm.ReplyResult{}, errors.ErrUnsupported
		})
		run.start(t)
		run.input(t, externalEvent(t, 0, "work", "long work"))
		const text = "Use the second target."
		answer := externalEvent(t, 1, "answer", text)
		answer.AnswerTo = "rec:session-1/2/message/0?line=1"
		run.input(t, answer)
		settle()
		if len(adapter.replyRequestsSnapshot()) != 0 {
			t.Fatal("user's answer was forked as a new question")
		}
		run.respond(t, 0, textResponse("work completed"))
		if run.modelCallCount() != 2 || countIn(t, lastRequestDump(t, run), text) != 1 {
			t.Fatal("working path did not receive the explicit answer exactly once")
		}
		run.respond(t, 1, textResponse("acknowledged"))
	})
}
