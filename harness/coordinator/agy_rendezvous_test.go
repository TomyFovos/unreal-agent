package coordinator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/agyagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
)

type agyCallSnapshot struct {
	request llm.Request
	ctx     context.Context
	done    bool
	err     error
}

type coordinatorAgyCall struct {
	request llm.Request
	ctx     context.Context
	done    bool
	err     error
}

type recordingAgyAdapter struct {
	client  *agyagent.Client
	release string
	ready   string
	hookLog string
	prompts string

	mu      sync.Mutex
	calls   []*coordinatorAgyCall
	changed chan struct{}
	waiting chan struct{}
	begun   chan struct{}
	once    sync.Once
	begin   sync.Once
}

func newRecordingAgyAdapter(t *testing.T, scenario string) *recordingAgyAdapter {
	t.Helper()
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	claim := filepath.Join(root, "launch")
	release := filepath.Join(root, "release")
	ready := filepath.Join(root, "ready")
	hookLog := filepath.Join(root, "hook")
	prompts := filepath.Join(root, "prompts")
	client, err := agyagent.NewClient(agyagent.Config{
		Binary:    binary,
		Directory: workspace,
		Subagents: clihost.SubagentCLI{
			Binary: binary,
			Socket: filepath.Join(root, "host.sock"),
		},
		Environ: func() []string {
			return append(os.Environ(),
				"UNREAL_FAKE_AGY="+scenario,
				"UNREAL_FAKE_AGY_CLAIM="+claim,
				"UNREAL_FAKE_AGY_RELEASE="+release,
				"UNREAL_FAKE_AGY_READY="+ready,
				"UNREAL_FAKE_AGY_HOOK="+hookLog,
				"UNREAL_FAKE_AGY_PROMPTS="+prompts,
			)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &recordingAgyAdapter{
		client:  client,
		release: release,
		ready:   ready,
		hookLog: hookLog,
		prompts: prompts,
		changed: make(chan struct{}, 1),
		waiting: make(chan struct{}),
		begun:   make(chan struct{}),
	}
}

func (a *recordingAgyAdapter) notify() {
	select {
	case a.changed <- struct{}{}:
	default:
	}
}

func (a *recordingAgyAdapter) Respond(ctx context.Context, request llm.Request, opt llm.RequestOptions) (llm.Response, error) {
	if opt.BeginTools != nil {
		begin := opt.BeginTools
		opt.BeginTools = func(beginCtx context.Context, waiting bool) error {
			err := begin(beginCtx, waiting)
			if !waiting && err == nil {
				a.begin.Do(func() { close(a.begun) })
			}
			if waiting && err == nil {
				a.once.Do(func() { close(a.waiting) })
			}
			return err
		}
	}
	call := &coordinatorAgyCall{request: request, ctx: ctx}
	a.mu.Lock()
	a.calls = append(a.calls, call)
	a.mu.Unlock()
	a.notify()
	response, err := a.client.Respond(ctx, request, opt)
	a.mu.Lock()
	call.done = true
	call.err = err
	a.mu.Unlock()
	a.notify()
	return response, err
}

func (a *recordingAgyAdapter) snapshot() []agyCallSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]agyCallSnapshot, len(a.calls))
	for i, call := range a.calls {
		out[i] = agyCallSnapshot{request: call.request, ctx: call.ctx, done: call.done, err: call.err}
	}
	return out
}

func (a *recordingAgyAdapter) waitFor(t *testing.T, what string, condition func([]agyCallSnapshot) bool) {
	t.Helper()
	timeout := time.NewTimer(15 * time.Second)
	defer timeout.Stop()
	for {
		if condition(a.snapshot()) {
			return
		}
		select {
		case <-a.changed:
		case <-timeout.C:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func newCoordinatorAgyRun(t *testing.T, adapter *recordingAgyAdapter) (*inbox.Inbox, *fakeStore, <-chan error) {
	t.Helper()
	store, registry := independentToolCalls(t, 0)
	inputs := newTestInbox(t)
	context, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	current := New(Dependencies{
		SessionID:      "session-1",
		Inbox:          inputs,
		Restored:       store.resume,
		Sessions:       store,
		ContextBuilder: contextbuilder.NewBuilder(),
		LLM:            adapter,
		Tools:          registry,
		Operations:     newFakeOperationManager(),
	})
	done := make(chan error, 1)
	go func() { done <- current.Run(context) }()
	return inputs, store, done
}

func coordinatorAgyStopped(t *testing.T, inputs *inbox.Inbox, done <-chan error) {
	t.Helper()
	submitTestInput(t, inputs, stopInput(t, "stop", inbox.StopWhenIdle))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("coordinator Run = %v, want nil", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("coordinator did not stop")
	}
}

func requestContainsText(request llm.Request, want string) bool {
	for _, item := range request.Input {
		if item.Type == llm.ItemMessage && strings.Contains(item.Data.(llm.Message).Text, want) {
			return true
		}
	}
	return false
}

func TestCoordinatorAgyDefersInputBeforeFirstReceipt(t *testing.T) {
	adapter := newRecordingAgyAdapter(t, "pre_receipt")
	inputs, _, done := newCoordinatorAgyRun(t, adapter)
	submitTestInput(t, inputs, externalEvent(t, 0, "task", "first task"))
	adapter.waitFor(t, "first model call", func(calls []agyCallSnapshot) bool { return len(calls) == 1 })
	select {
	case <-adapter.begun:
	case <-time.After(15 * time.Second):
		t.Fatal("agy never began the foreground turn")
	}
	submitTestInput(t, inputs, externalEvent(t, 1, "question", "second question"))
	time.Sleep(250 * time.Millisecond)
	calls := adapter.snapshot()
	if len(calls) != 1 {
		t.Fatalf("model calls = %d while the first turn runs, want 1", len(calls))
	}
	if err := calls[0].ctx.Err(); err != nil {
		t.Fatalf("input before the first receipt canceled the turn: %v", err)
	}
	if err := os.WriteFile(adapter.release, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter.waitFor(t, "second model response", func(calls []agyCallSnapshot) bool {
		return len(calls) == 2 && calls[1].done
	})
	coordinatorAgyStopped(t, inputs, done)
	calls = adapter.snapshot()
	if calls[0].err != nil {
		t.Fatalf("first model call err = %v", calls[0].err)
	}
	if calls[1].err != nil {
		t.Fatalf("second model call err = %v", calls[1].err)
	}
	if !requestContainsText(calls[1].request, "first answer") ||
		!requestContainsText(calls[1].request, "second question") {
		t.Fatalf("second turn did not carry the first answer and queued input: %+v", calls[1].request.Input)
	}
}

func TestCoordinatorAgyChildWaitYieldsToUserInput(t *testing.T) {
	adapter := newRecordingAgyAdapter(t, "wait")
	inputs, _, done := newCoordinatorAgyRun(t, adapter)
	submitTestInput(t, inputs, externalEvent(t, 0, "task", "delegate work"))
	select {
	case <-adapter.waiting:
	case <-time.After(15 * time.Second):
		t.Fatal("agy never reported the child wait")
	}
	submitTestInput(t, inputs, externalEvent(t, 1, "steering", "answer first"))
	time.Sleep(250 * time.Millisecond)
	calls := adapter.snapshot()
	if len(calls) != 1 {
		t.Fatalf("model calls = %d while the child wait runs, want 1", len(calls))
	}
	if calls[0].done {
		t.Fatalf("child wait model call finished before the wait settled: %+v", calls[0])
	}
	if err := calls[0].ctx.Err(); err != nil {
		t.Fatalf("chat during the child wait canceled the model call: %v", err)
	}
	if err := os.WriteFile(adapter.release, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter.waitFor(t, "follow-up model response", func(calls []agyCallSnapshot) bool {
		return len(calls) == 2 && calls[0].done && calls[1].done
	})
	coordinatorAgyStopped(t, inputs, done)
	calls = adapter.snapshot()
	if len(calls) != 2 {
		t.Fatalf("model calls = %d, want 2", len(calls))
	}
	if calls[0].err != nil {
		t.Fatalf("waiting turn err = %v, want nil without cancellation", calls[0].err)
	}
	if calls[1].err != nil {
		t.Fatalf("follow-up turn err = %v", calls[1].err)
	}
	if !requestContainsText(calls[1].request, "first answer") ||
		!requestContainsText(calls[1].request, "answer first") {
		t.Fatalf("follow-up turn did not carry the first answer and queued input: %+v", calls[1].request.Input)
	}
}
