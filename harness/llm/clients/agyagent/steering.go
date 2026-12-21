package agyagent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

// The environment Unreal Agent gives agy for this turn's PreInvocation hook.
// agy passes its own environment to hook commands.
const (
	HookBinaryEnv     = "UNREAL_AGENT_AGY_HOOK"
	SteeringSocketEnv = "UNREAL_AGENT_AGY_STEERING"
)

// steeringServer accepts the PreInvocation hook's short-lived connections for
// one agy process. The hook sends one JSON line with agy's conversation id and
// reads one JSON line of framed user messages to inject.
type steeringServer struct {
	dir        string
	path       string
	listener   net.Listener
	acceptDone chan struct{}
	wg         sync.WaitGroup

	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	closed  bool
	handler func(string) steeringAnswer
}

// steeringAnswer is a hook answer: messages to inject, or terminate the turn.
type steeringAnswer struct {
	Messages  []string
	Terminate bool
	// afterWrite is called after the answer is written to the hook, so a
	// window stop's session/cancel follows the terminate answer.
	afterWrite func()
}

func newSteeringServer() (*steeringServer, error) {
	dir, err := os.MkdirTemp("", "ua-agy-")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "s")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	s := &steeringServer{
		dir:        dir,
		path:       path,
		listener:   listener,
		acceptDone: make(chan struct{}),
		conns:      map[net.Conn]struct{}{},
	}
	go s.acceptLoop()
	return s, nil
}

func (s *steeringServer) setHandler(handler func(string) steeringAnswer) {
	s.mu.Lock()
	s.handler = handler
	s.mu.Unlock()
}

func (s *steeringServer) acceptLoop() {
	defer close(s.acceptDone)
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.conns[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			defer s.dropConn(conn)
			s.serveConn(conn)
		}()
	}
}

func (s *steeringServer) dropConn(conn net.Conn) {
	s.mu.Lock()
	delete(s.conns, conn)
	s.mu.Unlock()
	_ = conn.Close()
}

func (s *steeringServer) serveConn(conn net.Conn) {
	line, _ := bufio.NewReader(conn).ReadBytes('\n')
	var request struct {
		ConversationID string `json:"conversationId"`
	}
	answer := steeringAnswer{}
	if len(bytes.TrimSpace(line)) > 0 && json.Unmarshal(bytes.TrimSpace(line), &request) == nil {
		s.mu.Lock()
		handler := s.handler
		s.mu.Unlock()
		if handler != nil {
			answer = handler(request.ConversationID)
		}
	}
	messages := answer.Messages
	if messages == nil {
		messages = []string{}
	}
	data, err := json.Marshal(struct {
		Messages  []string `json:"messages"`
		Terminate bool     `json:"terminate"`
	}{Messages: messages, Terminate: answer.Terminate})
	if err != nil {
		return
	}
	_, _ = conn.Write(append(data, '\n'))
	if answer.afterWrite != nil {
		answer.afterWrite()
	}
}

func (s *steeringServer) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	for conn := range s.conns {
		_ = conn.Close()
	}
	s.mu.Unlock()
	_ = s.listener.Close()
	<-s.acceptDone
	s.wg.Wait()
	_ = os.RemoveAll(s.dir)
}

// handleSteeringHook answers one PreInvocation hook request. Only this turn's
// session may consume queued input; inherited-environment child sessions get
// no messages. Steering runs on the notification queue so it never overlaps a
// tool receipt or child-wait rendezvous.
func (t *turn) handleSteeringHook(conversationID string) steeringAnswer {
	if !t.steeringAllowed(conversationID) {
		return steeringAnswer{}
	}
	reply := make(chan steeringAnswer, 1)
	if !t.conn.tasks.push(func() { reply <- t.steerOrdered(conversationID) }) {
		return steeringAnswer{}
	}
	select {
	case answer := <-reply:
		return answer
	case <-t.ctx.Done():
		return steeringAnswer{}
	}
}

func (t *turn) steeringAllowed(conversationID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.opt.Steering != nil && t.sessionID != "" && conversationID == t.sessionID && !t.ending && t.ctx.Err() == nil
}

func (t *turn) steerOrdered(conversationID string) steeringAnswer {
	if !t.steeringAllowed(conversationID) {
		return steeringAnswer{}
	}
	if t.isWindowStopped() {
		return steeringAnswer{Terminate: true}
	}
	var inputs []llm.BatchInput
	// AfterToolBatch belongs to the end of the whole tool batch: agy can invoke
	// the hook while a tool call it already announced is still running. Until
	// every announced tool call has its terminal update recorded, queued input
	// goes through plain Steering and the hook is not terminated, so the
	// rotation happens at the first hook after the running tools are recorded.
	if t.opt.AfterToolBatch != nil && !t.toolsRunning() {
		continuation, err := t.opt.AfterToolBatch(t.ctx, t.latestContextUsed())
		if err != nil {
			t.failSteering(err)
			return steeringAnswer{}
		}
		if continuation.RotateWindow {
			t.stopWindow()
			// agy ends session/prompt only when session/cancel follows the terminate answer.
			return steeringAnswer{Terminate: true, afterWrite: t.sendCancel}
		}
		inputs = continuation.Inputs
	} else {
		var err error
		inputs, err = t.opt.Steering(t.ctx)
		if err != nil {
			t.failSteering(err)
			return steeringAnswer{}
		}
	}
	messages := make([]string, 0, len(inputs))
	for _, input := range inputs {
		if input.Peer {
			messages = append(messages, input.Text)
			continue
		}
		messages = append(messages, fmt.Sprintf("The user wrote while you were working: %q. Answer the user first, then continue if still appropriate.", input.Text))
	}
	return steeringAnswer{Messages: messages}
}

// toolsRunning reports whether agy announced a tool call whose terminal
// update has not been handled yet.
func (t *turn) toolsRunning() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.running) > 0
}

func (t *turn) failSteering(err error) {
	if t.ctx.Err() != nil {
		return
	}
	if errors.Is(err, context.Canceled) {
		t.fail(err)
		return
	}
	t.fail(&Error{Code: "turn_failed", Message: "Antigravity CLI steering: " + err.Error()})
}
