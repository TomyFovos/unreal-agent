package subagent_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	sub "github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/tool/bash"
	subtool "github.com/unreallabsai/unreal-agent/harness/tool/subagent"
)

// TestWorkerChildHelper is a worker child process: its model runs the task's
// lines as Bash commands, one per step, then finishes with their results.
func TestWorkerChildHelper(t *testing.T) {
	if os.Getenv("UNREAL_WORKER_HELPER") != "1" {
		return
	}
	err := sub.Serve(context.Background(), os.Stdin, os.Stdout, func(ctx context.Context, c sub.ChildConfig, link sub.ChildLink) (*host.Session, io.Closer, error) {
		commands := strings.Split(c.Task, "\n")
		var calls atomic.Int32
		model := adapter(func(ctx context.Context, r llm.Request, _ llm.RequestOptions) (llm.Response, error) {
			n := int(calls.Add(1))
			if n <= len(commands) {
				args, _ := json.Marshal(map[string]string{"command": commands[n-1]})
				return response("Bash", string(args)), nil
			}
			if n > len(commands)+1 {
				return llm.Response{}, nil
			}
			var results []string
			for _, item := range r.Input {
				if result, ok := item.Data.(llm.ToolResult); ok && item.Type == llm.ItemToolResult {
					for _, out := range result.Output {
						results = append(results, out.Value)
					}
				}
			}
			args, _ := json.Marshal(map[string]any{"status": "completed", "summary": "ran the task", "changedFiles": []string{}, "tests": results, "blockers": []string{}})
			return response("Finish", string(args)), nil
		})
		hostConfig := host.Config{Directory: c.SessionDirectory, Build: workerFactory(c, link.Send, model)}
		baseline := c.Policy
		if link.Mode != "" {
			maximum, err := permission.New(c.Policy)
			if err != nil {
				return nil, nil, err
			}
			defer func() { context.AfterFunc(ctx, func() { maximum.Close() }) }()
			hostConfig.PermissionMaximum, hostConfig.ApprovalTimeout = maximum, time.Hour
			if c.Baseline != nil {
				baseline = *c.Baseline
			}
		}
		policy, err := permission.New(baseline)
		if err != nil {
			return nil, nil, err
		}
		h, err := host.New(ctx, hostConfig)
		if err != nil {
			policy.Close()
			return nil, nil, err
		}
		data, _ := json.Marshal(c)
		child, err := h.Open(ctx, host.Options{ID: c.ChildID, Lifecycle: "child", Policy: policy, ProjectInstructions: c.ProjectInstructions, Configuration: data, Initial: []inbox.Input{c.InitialInput()}, PermissionMode: link.Mode})
		if err != nil {
			h.Close()
			policy.Close()
			return nil, nil, err
		}
		return child, closeFunc(func() error { h.Close(); return policy.Close() }), nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	os.Exit(0)
}

func workerFactory(c sub.ChildConfig, send sub.Sender, model llm.Adapter) host.Factory {
	return func(ctx context.Context, id session.ID) (host.Runtime, error) {
		owner, ok := host.SessionFromContext(ctx)
		if !ok {
			return host.Runtime{}, fmt.Errorf("owner missing")
		}
		manager, err := sub.NewManager(ctx, sub.Config{Owner: owner, Child: &c, SendParent: send})
		if err != nil {
			return host.Runtime{}, err
		}
		ext, err := subtool.Extensions(id, nil, true)
		if err != nil {
			return host.Runtime{}, err
		}
		operations := filepath.Join(c.SessionDirectory, "worker-ops", string(id))
		if err := os.MkdirAll(operations, 0700); err != nil {
			return host.Runtime{}, err
		}
		shell := bash.New(bash.Config{Shell: "/bin/sh", Directory: c.Workspace, BaseDirectory: operations})
		registry, err := tool.WithExtensions(tool.NewRegistry(tool.StaticTranslators{Bash: shell}, tool.BashName), ext)
		if err != nil {
			return host.Runtime{}, err
		}
		builder := contextbuilder.NewBuilder()
		for _, d := range registry.StaticDefinitions() {
			builder.AddTool(d.Tool)
		}
		return host.Runtime{Builder: builder, LLM: model, Tools: registry, Operations: operation.NewLocalOperationManager(ctx, manager), Close: manager.Close}, nil
	}
}

var approvalRequest = regexp.MustCompile(`asks for approval of request (\S+):`)

// workerParent starts one worker for task in mode. answer is how the parent's
// model answers approval requests: "allow", "deny", or "" for not at all.
func workerParent(t *testing.T, dir string, mode permission.Mode, task, answer string, remember ...string) (*host.Session, *permission.Controller, string, *atomic.Int32) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	policy := permission.Config{Tools: []string{"Bash", "Finish", "SendParent"}, FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted}
	baseline := permission.Config{Tools: []string{"Finish", "SendParent"}, ReadRoots: []string{dir}}
	templates := map[string]sub.Template{"worker": {Workspace: dir, Runtime: jsontext.Value(`{"provider":"fake"}`), Policy: policy, Baseline: &baseline}}
	var started atomic.Bool
	var asked atomic.Int32
	answered := map[string]bool{}
	model := adapter(func(ctx context.Context, r llm.Request, _ llm.RequestOptions) (llm.Response, error) {
		// A child's ready notice repeats the handle; it must not call the model.
		if n := len(r.Input); n > 0 {
			if msg, ok := r.Input[n-1].Data.(llm.Message); ok {
				if peer, err := modelPeer(msg.Text); err == nil && peer.Kind == "ready" {
					t.Error("a ready notice called the parent's model")
				}
			}
		}
		if started.CompareAndSwap(false, true) {
			args, _ := json.Marshal(map[string]string{"template": "worker", "task": task})
			return response("SubagentStart", string(args)), nil
		}
		for _, item := range r.Input {
			msg, ok := item.Data.(llm.Message)
			if !ok || item.Type != llm.ItemMessage {
				continue
			}
			peer, err := modelPeer(msg.Text)
			if err != nil {
				continue
			}
			m := approvalRequest.FindStringSubmatch(peer.Text)
			if m == nil || answered[m[1]] {
				continue
			}
			answered[m[1]] = true
			asked.Add(1)
			if answer == "" {
				continue
			}
			args, _ := json.Marshal(map[string]any{"handle": peer.Handle, "request": m[1], "allow": answer == "allow"})
			return response("SubagentApprove", string(args)), nil
		}
		return llm.Response{}, nil
	})
	h, err := host.New(t.Context(), host.Config{Directory: dir, PermissionMaximum: permission.Unrestricted(), Build: factory(sub.Config{Directory: dir, Binary: binary, Arguments: []string{"-test.run=^TestWorkerChildHelper$"}, Environment: append(os.Environ(), "UNREAL_WORKER_HELPER=1"), Templates: templates}, model)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	s, err := h.Create(t.Context(), host.Options{ID: "parent", Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.PermissionControl(s.Generation)
	if err != nil {
		t.Fatal(err)
	}
	key, release := c.AcquireControl()
	t.Cleanup(release)
	setParentMode(t, c, key, mode)
	for _, command := range remember {
		r := permission.Request{
			ID: "seed", Tool: "Bash", Privileged: true,
			RememberKey: permission.ShellRememberKey("/bin/sh", dir, command),
		}
		result := c.Request(permission.WithController(t.Context(), c), r)
		if err := c.DecideAndRemember(key, c.Snapshot().Revision, r.ID); err != nil {
			t.Fatal(err)
		}
		p := <-result
		p.Release()
		if p.Denial != nil {
			t.Fatal(p.Denial)
		}
	}
	payload, _ := json.Marshal("start a worker")
	if _, err = s.Submit(t.Context(), s.Generation, inbox.Input{ID: "task", Kind: inbox.InputExternal, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	return s, c, key, &asked
}

func setParentMode(t *testing.T, c *permission.Controller, key string, mode permission.Mode) {
	t.Helper()
	rev := c.Snapshot().Revision
	if err := c.SetMode(key, rev, mode); err != nil {
		t.Fatal(err)
	}
}

func TestParentModelFailureLeavesChildApprovalPending(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "approved-marker")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	policy := permission.Config{Tools: []string{"Bash", "Finish"}, FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted}
	baseline := permission.Config{Tools: []string{"Finish"}, ReadRoots: []string{dir}}
	templates := map[string]sub.Template{"worker": {Workspace: dir, Runtime: jsontext.Value(`{}`), Policy: policy, Baseline: &baseline}}
	firstStarted, fail, answer := make(chan struct{}), make(chan struct{}), make(chan struct{})
	asked := make(chan string, 1)
	var calls atomic.Int32
	model := adapter(func(ctx context.Context, r llm.Request, _ llm.RequestOptions) (llm.Response, error) {
		switch calls.Add(1) {
		case 1:
			close(firstStarted)
			select {
			case <-fail:
				return llm.Response{}, fmt.Errorf("parent model unavailable")
			case <-ctx.Done():
				return llm.Response{}, ctx.Err()
			}
		case 2:
			for _, item := range r.Input {
				if msg, ok := item.Data.(llm.Message); ok {
					peer, err := modelPeer(msg.Text)
					match := approvalRequest.FindStringSubmatch(peer.Text)
					if err != nil || match == nil {
						continue
					}
					asked <- match[1]
					select {
					case <-answer:
						args, _ := json.Marshal(map[string]any{"handle": peer.Handle, "request": match[1], "allow": true})
						return response("SubagentApprove", string(args)), nil
					case <-ctx.Done():
						return llm.Response{}, ctx.Err()
					}
				}
			}
		}
		return llm.Response{}, nil
	})
	cfg := sub.Config{Directory: dir, Binary: binary, Arguments: []string{"-test.run=^TestWorkerChildHelper$"}, Environment: append(os.Environ(), "UNREAL_WORKER_HELPER=1"), Templates: templates}
	h, err := host.New(t.Context(), host.Config{Directory: dir, PermissionMaximum: permission.Unrestricted(), Build: factory(cfg, model)})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	parent, err := h.Create(t.Context(), host.Options{ID: "parent", Policy: permission.Unrestricted(), PermissionMode: permission.Ask})
	if err != nil {
		t.Fatal(err)
	}
	submitFailureTestInput(t, parent, "task", "start the parent turn")
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	select {
	case <-firstStarted:
	case <-ctx.Done():
		t.Fatal("the parent call did not start", ctx.Err())
	}
	if _, err = sub.StartChild(ctx, parent, parent.Generation, "start", "worker", "printf ok > "+marker, templates, nil, nil); err != nil {
		t.Fatal(err)
	}
	child := waitReady(t, parent)
	pending := func() string {
		v, err := parent.Inspect(0, 256)
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range v.Operations {
			if op.ID == child.ID && op.Status == operation.StatusAwaiting {
				handle, _ := sub.DecodeHandle(op)
				if len(handle.Approvals) == 1 {
					return handle.Approvals[0].ID
				}
			}
		}
		return ""
	}
	awaitBoundary(t, func() bool { return pending() != "" })
	want := pending()
	close(fail)
	if v := awaitParentModelFailure(t, parent); !v.Running {
		t.Fatal("the failed turn ended the parent", v.Failure)
	}
	select {
	case id := <-asked:
		if id != want || pending() != want {
			t.Fatal("approval was removed or replaced after failure", id, pending(), want)
		}
	case <-ctx.Done():
		t.Fatal("pending approval did not wake parent", ctx.Err())
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the command ran before the parent answered", err)
	}
	close(answer)
	if result := awaitChild(t, parent, true); result.Status != operation.StatusCompleted {
		t.Fatal("worker did not finish after approval", result)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "ok" {
		t.Fatal("the approved command did not run", string(data), err)
	}
}

// The child follows the parent's mode, and in Ask its requests go to the
// parent's model, never to the human (D1, U17).
func TestWorkerChildFollowsParentModeAndAsksParent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   permission.Mode
		answer string
		ran    bool
		asked  int32
	}{
		{"full-access-runs-without-asking", permission.FullAccess, "", true, 0},
		{"ask-parent-allows", permission.Ask, "allow", true, 1},
		{"ask-parent-denies", permission.Ask, "deny", false, 1},
		{"read-only-denies", permission.ReadOnly, "", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "marker")
			s, c, _, asked := workerParent(t, dir, tc.mode, "printf ok > "+marker, tc.answer)
			result := awaitChild(t, s, true)
			if result.Status != operation.StatusCompleted {
				t.Fatal("worker did not finish", result)
			}
			if _, err := os.Stat(marker); (err == nil) != tc.ran {
				handle, _ := sub.DecodeHandle(result)
				t.Fatalf("command ran = %v, want %v; child reported %+v", err == nil, tc.ran, handle.Finish)
			}
			if got := asked.Load(); got != tc.asked {
				t.Fatalf("parent was asked %d times, want %d", got, tc.asked)
			}
			if pending := c.Snapshot().Pending; len(pending) != 0 {
				t.Fatal("a child request reached the human", pending)
			}
			handle, err := sub.DecodeHandle(result)
			if err != nil || handle.Finish == nil || len(handle.Approvals) != 0 {
				t.Fatal("finished child handle", handle, err)
			}
		})
	}
}

// A mode change reaches a running child: a request waiting under Ask ends,
// and the next command runs under Full Access. The child itself keeps running.
func TestWorkerChildFollowsModeChanges(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	s, c, key, asked := workerParent(t, dir, permission.Ask, "printf 1 > "+first+"\nprintf 2 > "+second, "")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if waiting(t, s) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child request did not reach the parent")
		}
		time.Sleep(20 * time.Millisecond)
	}
	setParentMode(t, c, key, permission.FullAccess)
	result := awaitChild(t, s, true)
	if result.Status != operation.StatusCompleted {
		t.Fatal("mode change ended the child", result)
	}
	if _, err := os.Stat(first); err == nil {
		t.Fatal("the request that waited under Ask ran")
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatal("the command after the switch to Full Access did not run", err)
	}
	if asked.Load() != 1 {
		t.Fatal("parent asked", asked.Load())
	}
}

// waiting is how many requests the running child shows its parent.
func waiting(t *testing.T, s *host.Session) int {
	t.Helper()
	v, err := s.Inspect(0, 256)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range v.Operations {
		if p, err := sub.DecodePlan(op); err == nil && p.Action == "start" {
			if h, err := sub.DecodeHandle(op); err == nil {
				return len(h.Approvals)
			}
		}
	}
	return 0
}

// A parent whose model call is in flight can answer a child's request
// itself, as Claude does with the subagent command during its turn; then no
// notice follows to start another turn after the answer.
func TestBusyParentAnswersWithoutANotice(t *testing.T) {
	dir := t.TempDir()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "marker")
	policy := permission.Config{Tools: []string{"Bash", "Finish", "SendParent"}, FilesystemUnrestricted: true, NetworkUnrestricted: true, ProcessMode: permission.ProcessUnrestricted}
	baseline := permission.Config{Tools: []string{"Finish", "SendParent"}, ReadRoots: []string{dir}}
	templates := map[string]sub.Template{"worker": {Workspace: dir, Runtime: jsontext.Value(`{"provider":"fake"}`), Policy: policy, Baseline: &baseline}}
	release := make(chan struct{})
	var calls atomic.Int32
	model := adapter(func(ctx context.Context, r llm.Request, _ llm.RequestOptions) (llm.Response, error) {
		for _, item := range r.Input {
			if msg, ok := item.Data.(llm.Message); ok && strings.Contains(msg.Text, "asks for approval") {
				t.Error("the parent got a notice for a request it had answered")
			}
		}
		if calls.Add(1) == 1 {
			select { // one long turn, like Claude waiting on the subagent command
			case <-release:
			case <-ctx.Done():
			}
		}
		return llm.Response{}, nil
	})
	h, err := host.New(t.Context(), host.Config{Directory: dir, PermissionMaximum: permission.Unrestricted(), Build: factory(sub.Config{Directory: dir, Binary: binary, Arguments: []string{"-test.run=^TestWorkerChildHelper$"}, Environment: append(os.Environ(), "UNREAL_WORKER_HELPER=1"), Templates: templates}, model)})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	s, err := h.Create(t.Context(), host.Options{ID: "parent", Policy: permission.Unrestricted()})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.PermissionControl(s.Generation)
	if err != nil {
		t.Fatal(err)
	}
	key, done := c.AcquireControl()
	defer done()
	setParentMode(t, c, key, permission.Ask)
	payload, _ := json.Marshal("delegate")
	if _, err = s.Submit(t.Context(), s.Generation, inbox.Input{ID: "task", Kind: inbox.InputExternal, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if busy, _ := s.ModelBusy(); busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the parent's model call did not start")
		}
	}
	if _, err = sub.StartChild(t.Context(), s, s.Generation, "start", "worker", "printf ok > "+marker, templates, nil, nil); err != nil {
		t.Fatal(err)
	}
	var start operation.Operation
	var handle sub.Handle
	for deadline := time.Now().Add(10 * time.Second); len(handle.Approvals) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the child's request did not reach the parent")
		}
		v, _ := s.Inspect(0, 256)
		for _, op := range v.Operations {
			if p, err := sub.DecodePlan(op); err == nil && p.Action == "start" {
				start = op
				handle, _ = sub.DecodeHandle(op)
			}
		}
	}
	if _, err = sub.ApproveChild(t.Context(), s, sub.ControlRequest{ParentID: s.ID, ParentGeneration: s.Generation, OperationID: start.ID, ChildID: handle.ChildID, InputID: "answer", Request: handle.Approvals[0].ID, Allow: true}); err != nil {
		t.Fatal(err)
	}
	result := awaitChild(t, s, true)
	close(release)
	if result.Status != operation.StatusCompleted {
		t.Fatal(result)
	}
	if _, err = os.Stat(marker); err != nil {
		t.Fatal("the answered command did not run", err)
	}
	time.Sleep(500 * time.Millisecond)
	v, _ := s.Inspect(0, 256)
	data, _ := json.Marshal(v.History.Items)
	if strings.Contains(string(data), "asks for approval") {
		t.Fatal("a notice reached the parent's history after its answer")
	}
	if n := calls.Load(); n > 2 { // the task turn and the child's ended notice
		t.Fatalf("the parent's model ran %d calls, want at most 2", n)
	}
}

// A real child channel checks an exact root grant before sending a request
// to its parent's model. The next different command still needs a decision.
func TestWorkerSessionGrant(t *testing.T) {
	t.Setenv("UNREAL_WORKER_HELPER", "1") // keep the execution environments identical
	dir := t.TempDir()
	marker := filepath.Join(dir, "approved")
	other := filepath.Join(dir, "other")
	command := "printf ok > " + marker
	s, c, _, asked := workerParent(t, dir, permission.Ask, command+"\nprintf no > "+other, "deny", command)
	if result := awaitChild(t, s, true); result.Status != operation.StatusCompleted {
		t.Fatal(result)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "ok" {
		t.Fatal("initial grant did not reach child", err)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) || asked.Load() != 1 || c.Snapshot().Remembered != 1 {
		t.Fatal("different request did not go through model", err, asked.Load())
	}
}
