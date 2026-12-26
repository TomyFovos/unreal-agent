package coordinator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/tool/bash"
)

func startApprovalRun(t *testing.T, batch, pending bool) (*stopTestRun, *permission.Controller, <-chan permission.Permit) {
	t.Helper()
	run := newStopTestRun(t, 1)
	if batch {
		messagesRequireBatch(run)
	}
	run.current.dependencies.ApprovalGrace = time.Second
	spec, err := operation.NewValueSpec([]byte("42"))
	if err != nil {
		t.Fatal(err)
	}
	run.current.dependencies.Tools = tool.NewRegistry(tool.StaticTranslators{ViewImage: operationStatusTranslator{}, Bash: &submittingTranslator{specs: []operation.Spec{spec}}}, tool.ViewImageName, tool.BashName, tool.WithdrawApprovalName)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	controller := permission.NewController(ctx, nil, permission.Unrestricted(), 0)
	t.Cleanup(controller.Close)
	if err := controller.Follow(permission.Ask); err != nil {
		t.Fatal(err)
	}
	ctx = permission.WithController(permission.WithPolicy(ctx, permission.Unrestricted()), controller)
	var result <-chan permission.Permit
	if pending {
		result = controller.Request(ctx, permission.Request{ID: "operation-0", Tool: "Bash", Privileged: true})
	}
	go func() { run.done <- run.run(ctx) }()
	synctest.Wait()
	synctest.Sleep(2 * slurpIdleTimeout)
	synctest.Wait()
	run.store.resume.Operations[0].Permission = &permission.Decision{Mode: permission.Ask, State: "pending"}
	run.update(t, 0, operation.StatusAwaiting)
	return run, controller, result
}

func TestApprovalWaitContinuesOnceAndPreservesOwner(t *testing.T) {
	for _, batch := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			run, c, result := startApprovalRun(t, batch, true)
			synctest.Sleep(time.Second / 2)
			synctest.Wait()
			// Advancing the synthetic clock is not a synchronization edge.
			adapter := run.current.dependencies.LLM
			if wrapped, ok := adapter.(messagesBatchAdapter); ok {
				adapter = wrapped.Adapter
			}
			if len(adapter.(*fakeAdapter).requestSnapshot()) != 0 {
				t.Fatal("premature continuation")
			}
			synctest.Sleep(time.Second)
			synctest.Wait()
			run.assertRunning(t)
			if len(run.calls) != 1 || !c.Awaiting("operation-0") {
				t.Fatalf("calls=%d prompt=%+v", len(run.calls), c.Snapshot())
			}
			r := messagesResult(t, run.calls[0].request, "call-0")
			if !strings.Contains(r.Output[0].Value, "awaiting human approval") || batch && r.State != llm.ToolResultPending {
				t.Fatalf("false terminal: %+v", r)
			}
			run.respond(t, 0, textResponse("independent work done"))
			synctest.Sleep(time.Minute)
			synctest.Wait()
			if len(run.calls) != 1 || len(run.operations.adds) != 1 {
				t.Fatal("polled the model or resubmitted work")
			}
			select {
			case <-result:
				t.Fatal("auto decision")
			default:
			}
			key, release := c.AcquireControl()
			defer release()
			if err := c.Decide(key, c.Snapshot().Revision, "operation-0", false); err != nil {
				t.Fatal(err)
			}
			permit := <-result
			if permit.Denial == nil {
				t.Fatal("denial ignored")
			}
			run.store.resume.Operations[0].Permission = &permit.Decision
			run.update(t, 0, operation.StatusFailed)
			if len(run.calls) != 2 || !strings.Contains(requestDump(t, run.calls[1].request), "Approval follow-up") {
				t.Fatalf("missing outcome; calls=%d", len(run.calls))
			}
			run.respond(t, 1, textResponse("done"))
			run.update(t, 0, operation.StatusCompleted)
			if len(run.calls) != 2 || len(run.current.approvals.background) != 0 {
				t.Fatal("outcome delivered twice")
			}
			run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
			run.assertStopped(t)
		})
	}
}

func TestApprovalWaitWithdrawsOnlyUnansweredOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run, c, result := startApprovalRun(t, true, true)
		synctest.Sleep(2 * time.Second)
		synctest.Wait()
		other := c.Request(t.Context(), permission.Request{ID: "unrelated", Tool: "Bash", Privileged: true})
		withdraw := func(index int, id string) {
			run.respond(t, index, llm.Response{Output: []llm.Item{{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "withdraw-" + id, Name: "WithdrawApproval", Arguments: "{\"operation_id\":\"" + id + "\"}"}}}})
		}
		withdraw(0, "unrelated")
		if !c.Awaiting("unrelated") || !c.Awaiting("operation-0") {
			t.Fatal("withdrawn outside owning task")
		}
		withdraw(1, "operation-0")
		if c.Awaiting("operation-0") || !c.Awaiting("unrelated") {
			t.Fatal("wrong pending operation withdrawn", c.Snapshot())
		}
		permit := <-result
		if permit.Denial == nil || permit.Decision.State != "canceled" {
			t.Fatal(permit)
		}
		c.Withdraw("unrelated")
		<-other
		run.store.resume.Operations[0].Permission = &permit.Decision
		run.update(t, 0, operation.StatusCanceled)
		if len(run.calls) != 3 {
			t.Fatalf("overlapping model calls: %d", len(run.calls))
		}
		run.respond(t, 2, textResponse("moved on"))
		if len(run.calls) != 3 {
			t.Fatal("duplicate wakeup for successful withdrawal")
		}
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}

func TestTransientOrAnsweredApprovalNeverWakesModel(t *testing.T) {
	for _, pending := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			run, c, result := startApprovalRun(t, true, pending)
			if pending {
				key, release := c.AcquireControl()
				defer release()
				if err := c.Decide(key, c.Snapshot().Revision, "operation-0", true); err != nil {
					t.Fatal(err)
				}
				permit := <-result
				defer permit.Release()
				if c.Withdraw("operation-0") {
					t.Fatal("withdrew authorized operation")
				}
			}
			synctest.Sleep(2 * time.Second)
			synctest.Wait()
			if len(run.calls) != 0 {
				t.Fatal("started background work without a live approval")
			}
			run.update(t, 0, operation.StatusFailed)
			run.respond(t, 0, textResponse("done"))
			run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
			run.assertStopped(t)
		})
	}
}

// A real executor, with only the provider scripted. A second, safe command
// finishes while the first one is held. Permission still owns execution.
func TestApprovalWaitRealShellAndIndependentWork(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	c := permission.NewController(ctx, nil, permission.Unrestricted(), 0)
	if err := c.Follow(permission.Ask); err != nil {
		t.Fatal(err)
	}
	key, release := c.AcquireControl()
	ctx = permission.WithController(permission.WithPolicy(ctx, permission.Unrestricted()), c)
	m := operation.NewLocalOperationManager(ctx)
	defer func() { release(); cancel(); c.Close(); <-m.Done() }()
	run := newStopTestRun(t, 0)
	deps := &run.current.dependencies
	deps.ApprovalGrace = 20 * time.Millisecond
	deps.Operations = m
	deps.Tools = tool.NewRegistry(tool.StaticTranslators{Bash: bash.New(bash.Config{Shell: "/bin/sh", Directory: root, BaseDirectory: t.TempDir()})}, tool.BashName, tool.WithdrawApprovalName)
	requests := make(chan llm.Request)
	replies := make(chan llm.Response)
	deps.LLM = messagesBatchAdapter{&fakeAdapter{respond: func(ctx context.Context, r llm.Request) (llm.Response, error) {
		select {
		case requests <- r:
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
		select {
		case reply := <-replies:
			return reply, nil
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
	}}}
	go func() { run.done <- run.run(ctx) }()
	next := func() llm.Request {
		t.Helper()
		select {
		case r := <-requests:
			return r
		case err := <-run.done:
			t.Fatalf("loop ended: %v", err)
		case <-ctx.Done():
			t.Fatalf("model did not resume: %+v", c.Snapshot())
		}
		return llm.Request{}
	}
	respond := func(r llm.Response) {
		t.Helper()
		select {
		case replies <- r:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	command := func(id, cmd string) llm.Response {
		return llm.Response{Output: []llm.Item{{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: id, Name: tool.BashName, Arguments: "{\"command\":\"" + cmd + "\"}"}}}}
	}
	submitTestInput(t, run.inputs, externalEvent(t, 0, "task", "synthetic"))
	next()
	respond(command("edit", "printf x >> marker; printf synthetic-output"))
	first := next()
	if r := messagesResult(t, first, "edit"); r.State != llm.ToolResultPending {
		t.Fatalf("unexpected execution %+v", r)
	}
	respond(command("safe", "pwd"))
	second := next()
	if r := messagesResult(t, second, "safe"); r.State != llm.ToolResultSucceeded || !strings.Contains(r.Output[0].Value, root) {
		t.Fatalf("independent work failed %+v", r)
	}
	if _, err := os.Stat(filepath.Join(root, "marker")); !os.IsNotExist(err) {
		t.Fatalf("early side effect: %v", err)
	}
	s := c.Snapshot()
	if len(s.Pending) != 1 || !s.Pending[0].CanRemember {
		t.Fatalf("pending %+v", s)
	}
	if err := c.DecideAndRemember(key, s.Revision, s.Pending[0].ID); err != nil {
		t.Fatal(err)
	}
	respond(textResponse("waiting"))
	final := next()
	msg := requestDump(t, final)
	if !strings.Contains(msg, "Exit code 0") || !strings.Contains(msg, "record show") {
		t.Fatal("missing evidence", msg)
	}
	respond(command("repeat", "printf x >> marker; printf synthetic-output"))
	if r := messagesResult(t, next(), "repeat"); r.State != llm.ToolResultSucceeded {
		t.Fatalf("remembered call %+v", r)
	}
	if b, err := os.ReadFile(filepath.Join(root, "marker")); err != nil || string(b) != "xx" {
		t.Fatalf("write count %q, %v", b, err)
	}
	respond(textResponse("done"))
	submitTestInput(t, run.inputs, stopInput(t, "end", inbox.StopWhenIdle))
	select {
	case err := <-run.done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestApprovalWaitResetsAtFork(t *testing.T) {
	run := newStopTestRun(t, 0)
	a := &run.current.approvals
	a.track("old", tool.BashName)
	a.track("complete", tool.BashName)
	a.observe(operation.Operation{ID: "complete", Status: operation.StatusCanceled})
	_, err := run.current.addItemToLocalState(sessionstore.Item{Kind: sessionstore.ItemFork, Data: sessionstore.Fork{}})
	if err != nil || len(a.done) != 0 || len(a.background) != 0 {
		t.Fatal("fork inherited approval state", err)
	}
}

func TestApprovalWaitRespectsIndependentToolBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run, c, result := startApprovalRun(t, true, true)
		synctest.Sleep(2 * time.Second)
		synctest.Wait()
		run.respond(t, 0, llm.Response{Output: []llm.Item{{Type: llm.ItemToolCall, Data: llm.ToolCall{CallID: "independent", Name: tool.BashName, Arguments: "{}"}}}})
		if len(run.operations.adds) != 2 {
			t.Fatal("second task unavailable")
		}
		if !c.Withdraw("operation-0") {
			t.Fatal("missing pending approval")
		}
		permit := <-result
		run.store.resume.Operations[0].Permission = &permit.Decision
		run.update(t, 0, operation.StatusCanceled)
		if len(run.calls) != 1 || len(run.current.approvals.done) != 1 {
			t.Fatal("approval split a tool batch")
		}
		other := run.operations.adds[1]
		other.Status = operation.StatusCompleted
		run.operations.updates <- other
		synctest.Wait()
		synctest.Sleep(2 * slurpIdleTimeout)
		synctest.Wait()
		if len(run.calls) != 2 {
			t.Fatalf("independent work blocked, calls=%d", len(run.calls))
		}
		gotResult, gotNotice := false, false
		for _, item := range run.calls[1].request.Input {
			switch v := item.Data.(type) {
			case llm.ToolResult:
				if v.CallID == "independent" {
					gotResult = true
				}
			case llm.Message:
				if strings.Contains(v.Text, "Approval follow-up") {
					if !gotResult {
						t.Fatal("approval outcome before tool result")
					}
					gotNotice = true
				}
			}
		}
		if !gotNotice {
			t.Fatal("lost approval outcome")
		}
		run.respond(t, 1, textResponse("done"))
		run.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
		run.assertStopped(t)
	})
}

func TestApprovalWaitResumeDoesNotRepeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := newStopTestRun(t, 1)
		store := persistTestRun(t, run)
		item := sessionstore.ToolCallStatus{TurnID: "turn-1", CallID: "call-0", Status: tool.CallStatus{
			AwaitingApproval: "operation-0", AcceptedResult: run.current.approvalResult(t.Context(), "call-0", "operation-0"),
		}}
		if err := store.AppendToolCallStatus(t.Context(), "session-1", item); err != nil {
			t.Fatal(err)
		}
		for i := range 2 {
			resumed := newStopTestRun(t, 0)
			restoreTestRun(t, resumed, store)
			messagesRequireBatch(resumed)
			resumed.start(t)
			resumed.assertRunning(t)
			if len(resumed.operations.adds) != 0 {
				t.Fatal("replayed abandoned command")
			}
			if i == 0 {
				if len(resumed.calls) != 1 || !strings.Contains(requestDump(t, resumed.calls[0].request), "Approval follow-up") {
					t.Fatal("missing terminal notice")
				}
				resumed.respond(t, 0, textResponse("checked"))
			} else if len(resumed.calls) != 0 {
				t.Fatal("repeated outcome on second restart")
			}
			resumed.input(t, stopInput(t, "stop", inbox.StopWhenIdle))
			resumed.assertStopped(t)
		}
	})
}
