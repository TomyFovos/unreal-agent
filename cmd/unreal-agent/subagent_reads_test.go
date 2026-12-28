//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestSubagentSendParentPollsOnlyItsOperation(t *testing.T) {
	socket := filepath.Join(privateCLIDirectory(t), "host.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var pending atomic.Pointer[operation.Operation]
	var reads atomic.Int32
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/version":
			w.Write([]byte(`{"Version":{"Generation":"generation"}}` + "\n"))
		case "/v1/extension":
			var q modelRequest
			if err := json.UnmarshalRead(r.Body, &q); err != nil || q.Action != "child.send-parent" || q.Generation != "generation" || q.ID != "child" || q.InputID == "" || q.Task != "question" {
				t.Errorf("unexpected send-parent command: %+v (%v)", q, err)
				return
			}
			spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "parent", ParentID: q.ID, Text: q.Task})
			if err != nil {
				t.Error(err)
				return
			}
			op := operation.Operation{ID: operation.ID(q.InputID), ToolName: "SendParent", Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength}
			state, err := operation.DecodeRemoteJobState(op)
			if err != nil {
				t.Error(err)
				return
			}
			state.Handle, _ = json.Marshal(subagent.ParentMessageReceipt{Answer: "answer"})
			step, err := operation.UpdateRemoteJob(op, state, operation.StatusCompleted)
			if err != nil {
				t.Error(err)
				return
			}
			pending.Store(step.Operation)
			w.Write([]byte(`{}`))
		case "/v1/operation":
			var q struct{ OperationID operation.ID }
			op := pending.Load()
			if err := json.UnmarshalRead(r.Body, &q); err != nil || op == nil || q.OperationID != op.ID {
				t.Errorf("unexpected poll: %+v (%v)", q, err)
				return
			}
			if reads.Add(1) == 1 {
				w.Write([]byte(`{"Error":"not_found"}` + "\n"))
				return
			}
			data, _ := json.Marshal(struct{ Operation *operation.Operation }{op})
			w.Write(append(data, '\n'))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.Error(w, "unexpected request", 500)
		}
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	client := gateway.NewClient(socket)
	defer client.Close()
	var output bytes.Buffer
	cli := subagentCLI{client: client, parent: "child", out: &output}
	if err := cli.sendParent(t.Context(), "question", false); err != nil || reads.Load() != 2 || output.String() != "answer\n" {
		t.Fatalf("got %q after %d Operation polls: %v", output.String(), reads.Load(), err)
	}
}

func TestSubagentStartReceiptPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		cli := subagentCLI{name: "unreal-agent", out: &out}
		start := time.Now()
		reads := 0
		err := cli.startReceipt(t.Context(), "lead", "child-start-001", func(_ context.Context, handle string) (childState, error) {
			if handle != "child-start-001" {
				t.Fatal(handle)
			}
			reads++
			if reads == 1 {
				return childState{}, errors.New("not yet visible")
			}
			return childState{Status: operation.StatusReady}, nil
		})
		if err != nil || time.Since(start) != 15*time.Second || reads < 2 || reads > 20 {
			t.Fatalf("after %s and %d reads: %v", time.Since(start), reads, err)
		}
		for _, want := range []string{"Accepted lead as child-start-001.", "Start pending", "Do not submit again", "unreal-agent subagent show child-start-001"} {
			if !strings.Contains(out.String(), want) || strings.Contains(out.String(), "Started") {
				t.Fatalf("unexpected pending receipt: %q", out.String())
			}
		}
	})
}

func TestSubagentStartReceiptOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		state         childState
		want, failure string
	}{
		{"started", childState{Status: operation.StatusAwaiting, Started: true}, "Started lead as child-start-001.", ""},
		{"queued", childState{Status: operation.StatusAwaiting, Queue: new(2)}, "Queued lead as child-start-001 (2 ahead).", ""},
		{"admitted", childState{Status: operation.StatusAwaiting, Started: true, Queue: new(2)}, "Started lead as child-start-001.", ""},
		{"failed", childState{Status: operation.StatusFailed, Message: "configuration_mismatch", Queue: new(2)}, "", "configuration_mismatch"},
		{"canceled", childState{Status: operation.StatusCanceled}, "", "canceled"},
		{"canceling", childState{Status: operation.StatusCanceling}, "", "canceling"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out bytes.Buffer
				cli := subagentCLI{name: "unreal-agent", out: &out}
				start := time.Now()
				err := cli.startReceipt(t.Context(), "lead", "child-start-001", func(context.Context, string) (childState, error) {
					if time.Since(start) < time.Second {
						return childState{Status: operation.StatusReady}, nil
					}
					return tc.state, nil
				})
				if time.Since(start) >= 15*time.Second || strings.Contains(out.String(), "pending") {
					t.Fatalf("late receipt: %s %v", out.String(), err)
				}
				if tc.failure != "" {
					if err == nil || !strings.Contains(err.Error(), tc.failure) || !strings.Contains(err.Error(), "child-start-001") {
						t.Fatalf("failure missing: %s %v", out.String(), err)
					}
				} else if err != nil || !strings.Contains(out.String(), tc.want) {
					t.Fatalf("unexpected receipt: %s %v", out.String(), err)
				}
			})
		})
	}
}

func TestSubagentStartReceiptReadFailureAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		cli := subagentCLI{name: "unreal-agent", out: &out}
		lost := errors.New("Host unavailable")
		err := cli.startReceipt(t.Context(), "lead", "child-start-001", func(context.Context, string) (childState, error) {
			return childState{}, lost
		})
		if !errors.Is(err, lost) || !strings.Contains(err.Error(), "child-start-001") || out.Len() != 0 {
			t.Fatalf("lookup error hidden: %s %v", out.String(), err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err = cli.startReceipt(ctx, "lead", "child-start-001", func(context.Context, string) (childState, error) {
			cancel()
			return childState{Status: operation.StatusReady}, nil
		})
		if !errors.Is(err, context.Canceled) || out.Len() != 0 {
			t.Fatalf("cancel hidden: %s %v", out.String(), err)
		}
	})
}

func TestSubagentStartReceiptDeadlineDuringRead(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		ready, parentTimeout bool
	}{
		{"ready before final poll", true, false},
		{"no checkpoint", false, false},
		{"caller deadline", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out bytes.Buffer
				cli := subagentCLI{name: "unreal-agent", out: &out}
				ctx := t.Context()
				if tc.parentTimeout {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Second)
					defer cancel()
				}
				first := true
				err := cli.startReceipt(ctx, "lead", "child-start-001", func(poll context.Context, _ string) (childState, error) {
					if first && tc.ready {
						first = false
						return childState{Status: operation.StatusReady}, nil
					}
					<-poll.Done()
					return childState{}, poll.Err()
				})
				if tc.ready && !tc.parentTimeout {
					if err != nil || !strings.Contains(out.String(), "Start pending") {
						t.Fatalf("lost accepted start: %q %v", out.String(), err)
					}
				} else if !errors.Is(err, context.DeadlineExceeded) || out.Len() != 0 {
					t.Fatalf("deadline hidden: %q %v", out.String(), err)
				}
			})
		})
	}
}
