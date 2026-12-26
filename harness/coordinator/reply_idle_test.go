package coordinator

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
)

// A pending answer doesn't wake the working model. It is still live work
// when that model finishes first, including while draining for a stop.
func TestReplyInFlightKeepsCoordinatorBusy(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode inbox.ControlMode
	}{
		{"idle", ""},
		{"drain", inbox.StopWhenIdle},
		{"hard_stop", inbox.StopHard},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				run := newStopTestRun(t, 0)
				var idle bool
				run.current.dependencies.SetIdle = func(value bool) bool {
					idle = value
					return true
				}
				release := make(chan struct{})
				enableReplyPath(run, func(ctx context.Context, _ llm.ReplyRequest) (llm.ReplyResult, error) {
					select {
					case <-release:
						return llm.ReplyResult{Text: "[answer]\nYes."}, nil
					case <-ctx.Done():
						return llm.ReplyResult{}, ctx.Err()
					}
				})
				run.start(t)
				run.input(t, externalEvent(t, 0, "work", "long work"))
				run.input(t, externalEvent(t, 1, "question", "Is it running?"))
				if run.current.replyRunningID != "question" {
					t.Fatal("reply did not start")
				}
				if tc.mode != "" {
					run.input(t, stopInput(t, "stop", tc.mode))
				}
				if tc.mode == inbox.StopHard {
					run.assertStopped(t)
					if len(replyRecords(run)) != 0 {
						t.Fatal("hard stop saved a pending reply")
					}
					return
				}
				run.respond(t, 0, textResponse("work finished"))
				run.assertRunning(t)
				if idle {
					t.Fatal("reported idle before the answer arrived")
				}

				close(release)
				synctest.Wait()
				synctest.Sleep(2 * slurpIdleTimeout)
				synctest.Wait()
				if tc.mode == "" {
					if !idle {
						t.Fatal("did not become idle after saving the answer")
					}
					run.input(t, stopInput(t, "end", inbox.StopWhenIdle))
				}
				run.assertStopped(t)
				if replies := replyRecords(run); len(replies) != 1 || replies[0].InputID != "question" || replies[0].Text != "Yes." {
					t.Fatalf("saved replies = %+v", replies)
				}
				if len(run.calls) != 1 {
					t.Fatalf("working calls = %d, want 1", len(run.calls))
				}
			})
		})
	}
}

func TestReplyStatusCountsOnlyUndeliveredChildEndNotices(t *testing.T) {
	c := &coordinator{deferredContext: []deferredInput{
		{peer: inbox.PeerMessage{Kind: "ended", Text: "private report"}},
		{peer: inbox.PeerMessage{Kind: "progress"}},
		{peer: inbox.PeerMessage{Kind: "ended", AutoAccepted: true}},
		{},
	}}
	if status := c.replyStatusText(); !strings.Contains(status, "終了通知: 1 件") || strings.Contains(status, "private report") {
		t.Fatal(status)
	}
	c.deferredContext = nil
	if status := c.replyStatusText(); strings.Contains(status, "終了通知") {
		t.Fatal(status)
	}
}

func TestHardStopDiscardsLateReplyWhileWaitingForOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 1)
		// Simulate a client that returns a successful answer after cancellation.
		release := make(chan struct{})
		var replyCtx context.Context
		adapter := enableReplyPath(run, func(ctx context.Context, _ llm.ReplyRequest) (llm.ReplyResult, error) {
			replyCtx = ctx
			<-release
			return llm.ReplyResult{Text: "[answer]\nLate answer."}, nil
		})
		run.start(t)
		run.input(t, externalEvent(t, 1, "work", "check progress"))
		run.input(t, externalEvent(t, 2, "question", "Is it running?"))
		run.input(t, stopInput(t, "stop", inbox.StopHard))
		if replyCtx == nil || replyCtx.Err() != context.Canceled {
			t.Error("hard stop did not cancel the reply alongside the working call")
		}
		if len(run.operations.cancels) != 1 {
			t.Error("reply blocked operation cancellation")
		}
		close(release)
		synctest.Wait()
		synctest.Sleep(2 * slurpIdleTimeout)
		synctest.Wait()
		run.assertRunning(t)
		run.input(t, externalEvent(t, 3, "late", "Still there?"))
		run.update(t, 0, operation.StatusCanceled)
		run.assertStopped(t)
		if got := replyRecords(run); len(got) != 0 {
			t.Fatalf("saved a late reply after hard stop: %+v", got)
		}
		if n := len(adapter.replyRequestsSnapshot()); n != 1 {
			t.Fatalf("reply calls = %d, want one", n)
		}
	})
}
