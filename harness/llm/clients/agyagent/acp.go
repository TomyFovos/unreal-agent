package agyagent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// maxLine bounds one ACP JSON-RPC line from agy's stdout.
const maxLine = 64 << 20

// shutdownWait bounds how long agy may take to exit after its stdin closes.
const shutdownWait = 5 * time.Second

// rpcResponseError is a JSON-RPC error agy returned for one of our requests.
type rpcResponseError struct {
	Code    int
	Message string
}

func (e *rpcResponseError) Error() string {
	return fmt.Sprintf("agy JSON-RPC error %d: %s", e.Code, e.Message)
}

type rpcReply struct {
	result jsontext.Value
	err    error
}

// acpConn is one agy ACP process speaking line-delimited JSON-RPC 2.0.
//
// Goroutines: one reads stdout, one reaps the process, and one runs queued
// notifications. Every agent -> client request gets its own goroutine, because
// a human approval decision can take minutes; the reader never waits on one.
// Writes to stdin are serialized by writeMu, and our request ids are our own
// counter while agy's id bytes are echoed back untouched.
type acpConn struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	stderr  *tail
	writeMu sync.Mutex
	closed  bool

	mu      sync.Mutex
	nextID  int
	pending map[string]chan rpcReply
	endErr  error
	done    chan struct{}
	endOnce sync.Once

	tasks       *taskQueue
	readerDone  chan struct{}
	waitDone    chan struct{}
	handlerDone chan struct{}

	reqMu       sync.Mutex
	reqCond     *sync.Cond
	reqActive   int
	reqDraining bool

	onUpdate     func(sessionUpdateParams)
	onPermission func(context.Context, permissionParams) permissionResult
}

// startACP starts agy with the fixed ACP argv and isolated process group.
// Nothing is running yet if it fails; a start failure is cli_missing.
func startACP(config Config, env []string, stderr *tail) (*acpConn, error) {
	args := []string{"--settings", agentSettings, agentCommand, stdioFlag, telemetryFlag}
	// isolate() installs cmd.Cancel and WaitDelay, which Go only accepts on a
	// command built with CommandContext. The background context keeps teardown
	// (cancel, close-stdin, kill-group) under acpConn's own control.
	cmd := exec.CommandContext(context.Background(), config.Binary, args...)
	cmd.Dir = config.Directory
	cmd.Env = env
	isolate(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, &Error{Code: "subprocess_failed", Message: err.Error()}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, &Error{Code: "subprocess_failed", Message: err.Error()}
	}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, &Error{Code: "cli_missing", Message: err.Error()}
	}
	c := &acpConn{
		cmd:         cmd,
		stdin:       stdin,
		stdout:      stdout,
		stderr:      stderr,
		pending:     map[string]chan rpcReply{},
		done:        make(chan struct{}),
		tasks:       newTaskQueue(),
		readerDone:  make(chan struct{}),
		waitDone:    make(chan struct{}),
		handlerDone: make(chan struct{}),
	}
	c.reqCond = sync.NewCond(&c.reqMu)
	return c, nil
}

// serve starts the reader, the process waiter and the notification handler.
// Handlers must be set before serve, so no goroutine races with assignment.
func (c *acpConn) serve(ctx context.Context, onUpdate func(sessionUpdateParams), onPermission func(context.Context, permissionParams) permissionResult) {
	c.onUpdate = onUpdate
	c.onPermission = onPermission
	go c.readLoop(ctx)
	go c.waitLoop()
	go func() {
		defer close(c.handlerDone)
		c.tasks.run()
	}()
}

func (c *acpConn) readLoop(ctx context.Context) {
	defer close(c.readerDone)
	r := bufio.NewReaderSize(c.stdout, 64<<10)
	for {
		line, err := readLine(r)
		if len(line) > 0 && !c.handleLine(ctx, line) {
			return
		}
		if err != nil {
			var protocol *Error
			if errors.As(err, &protocol) && protocol.Code == "protocol_failed" {
				c.finish(protocol)
			}
			return
		}
	}
}

func (c *acpConn) handleLine(ctx context.Context, line []byte) bool {
	var msg rpcMessage
	if line[0] != '{' || json.Unmarshal(line, &msg) != nil {
		c.finish(&Error{Code: "protocol_failed", Message: lastLine(string(line))})
		return false
	}
	if msg.Method != "" {
		switch {
		case len(msg.ID) > 0:
			c.startRequest(ctx, msg)
		case msg.Method == methodSessionUpdate:
			var params sessionUpdateParams
			if json.Unmarshal(msg.Params, &params) == nil {
				c.tasks.push(func() { c.onUpdate(params) })
			}
		}
		return true
	}
	key := string(msg.ID)
	c.mu.Lock()
	ch := c.pending[key]
	delete(c.pending, key)
	c.mu.Unlock()
	if ch == nil {
		return true
	}
	reply := rpcReply{result: msg.Result}
	if msg.Error != nil {
		reply = rpcReply{err: &rpcResponseError{Code: msg.Error.Code, Message: msg.Error.Message}}
	}
	select {
	case ch <- reply:
	default:
	}
	return true
}

// waitLoop reaps the process after the reader is done with stdout, then fails
// anything still waiting when the process ended without answering.
func (c *acpConn) waitLoop() {
	defer close(c.waitDone)
	<-c.readerDone
	_ = c.cmd.Wait()
	code := -1
	if c.cmd.ProcessState != nil {
		code = c.cmd.ProcessState.ExitCode()
	}
	c.finish(&Error{Code: "subprocess_failed", Message: fmt.Sprintf("agy exited with status %d: %s", code, lastLine(c.stderr.String()))})
}

func (c *acpConn) finish(err error) {
	c.endOnce.Do(func() {
		c.mu.Lock()
		c.endErr = err
		c.mu.Unlock()
		close(c.done)
	})
}

func (c *acpConn) endError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.endErr != nil {
		return c.endErr
	}
	return &Error{Code: "subprocess_failed", Message: "agy ended its stream"}
}

// startRequest runs an agent -> client request off the reader. A request that
// arrives while the connection is draining is answered cancelled directly.
func (c *acpConn) startRequest(ctx context.Context, msg rpcMessage) {
	c.reqMu.Lock()
	if c.reqDraining {
		c.reqMu.Unlock()
		c.answerCancelled(msg)
		return
	}
	c.reqActive++
	c.reqMu.Unlock()
	go func() {
		defer func() {
			c.reqMu.Lock()
			c.reqActive--
			if c.reqActive == 0 {
				c.reqCond.Broadcast()
			}
			c.reqMu.Unlock()
		}()
		c.handleAgentRequest(ctx, msg)
	}()
}

func (c *acpConn) handleAgentRequest(ctx context.Context, msg rpcMessage) {
	switch msg.Method {
	case methodRequestPermission:
		var params permissionParams
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			c.replyError(msg.ID, -32602, "invalid params")
			return
		}
		c.reply(msg.ID, c.onPermission(ctx, params))
	default:
		c.replyError(msg.ID, -32601, "method not found")
	}
}

func (c *acpConn) answerCancelled(msg rpcMessage) {
	if msg.Method == methodRequestPermission {
		c.reply(msg.ID, permissionResult{Outcome: permissionOutcome{Outcome: "cancelled"}})
		return
	}
	c.replyError(msg.ID, -32601, "method not found")
}

// drainRequests stops accepting new agent requests and waits for the ones
// already dispatched to answer. The caller cancels their context first.
func (c *acpConn) drainRequests() {
	c.reqMu.Lock()
	c.reqDraining = true
	for c.reqActive > 0 {
		c.reqCond.Wait()
	}
	c.reqMu.Unlock()
}

func (c *acpConn) call(ctx context.Context, method string, params any, result any) error {
	raw, err := encodeParams(params)
	if err != nil {
		return &Error{Code: "protocol_failed", Message: err.Error()}
	}
	c.mu.Lock()
	c.nextID++
	key := strconv.Itoa(c.nextID)
	ch := make(chan rpcReply, 1)
	c.pending[key] = ch
	c.mu.Unlock()
	msg := rpcMessage{JSONRPC: "2.0", ID: jsontext.Value(key), Method: method, Params: raw}
	if err := c.write(msg); err != nil {
		c.forget(key)
		select {
		case <-c.done:
			return c.endError()
		default:
			return &Error{Code: "subprocess_failed", Message: err.Error()}
		}
	}
	select {
	case reply := <-ch:
		if reply.err != nil {
			return reply.err
		}
		if result != nil && len(reply.result) > 0 && string(reply.result) != "null" {
			if err := json.Unmarshal(reply.result, result); err != nil {
				return &Error{Code: "protocol_failed", Message: "decode " + method + " result: " + err.Error()}
			}
		}
		return nil
	case <-c.done:
		c.forget(key)
		return c.endError()
	case <-ctx.Done():
		c.forget(key)
		return ctx.Err()
	}
}

func (c *acpConn) forget(key string) {
	c.mu.Lock()
	delete(c.pending, key)
	c.mu.Unlock()
}

// sync waits until every notification read before the call has been handled.
func (c *acpConn) sync(ctx context.Context) {
	done := make(chan struct{})
	if !c.tasks.push(func() { close(done) }) {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	case <-c.done:
	}
}

func (c *acpConn) notify(method string, params any) error {
	raw, err := encodeParams(params)
	if err != nil {
		return err
	}
	return c.write(rpcMessage{JSONRPC: "2.0", Method: method, Params: raw})
}

func (c *acpConn) reply(id jsontext.Value, result any) {
	raw, err := json.Marshal(result)
	if err != nil {
		raw = []byte("null")
	}
	_ = c.write(rpcMessage{JSONRPC: "2.0", ID: id.Clone(), Result: jsontext.Value(raw)})
}

func (c *acpConn) replyError(id jsontext.Value, code int, message string) {
	_ = c.write(rpcMessage{JSONRPC: "2.0", ID: id.Clone(), Error: &rpcError{Code: code, Message: message}})
}

func (c *acpConn) write(msg rpcMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return io.ErrClosedPipe
	}
	_, err = c.stdin.Write(data)
	return err
}

func (c *acpConn) closeStdin() {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	_ = c.stdin.Close()
}

// shutdown ends the process and joins every goroutine: close stdin, wait at
// most 5 s for agy to exit, otherwise kill its process group, then reap.
func (c *acpConn) shutdown() {
	c.drainRequests()
	c.closeStdin()
	timer := time.NewTimer(shutdownWait)
	defer timer.Stop()
	select {
	case <-c.waitDone:
	case <-timer.C:
		killGroup(c.cmd)
		<-c.waitDone
	}
	<-c.readerDone
	c.tasks.close()
	<-c.handlerDone
}

func encodeParams(v any) (jsontext.Value, error) {
	if v == nil {
		return nil, nil
	}
	if raw, ok := v.(jsontext.Value); ok {
		return raw, nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return jsontext.Value(data), nil
}

func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(line)+len(chunk) > maxLine {
			return nil, &Error{Code: "protocol_failed", Message: "an agy stream line is too long"}
		}
		line = append(line, chunk...)
		if err == bufio.ErrBufferFull {
			continue
		}
		return bytes.TrimSpace(line), err
	}
}

// taskQueue is an unbounded FIFO of closures run by one goroutine, so pushing
// a notification never blocks the reader on opt.Tools or opt.Progress.
type taskQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []func()
	closed bool
}

func newTaskQueue() *taskQueue {
	q := &taskQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *taskQueue) push(fn func()) bool {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false
	}
	q.items = append(q.items, fn)
	q.mu.Unlock()
	q.cond.Signal()
	return true
}

func (q *taskQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.cond.Broadcast()
}

func (q *taskQueue) run() {
	for {
		q.mu.Lock()
		for len(q.items) == 0 && !q.closed {
			q.cond.Wait()
		}
		if len(q.items) == 0 && q.closed {
			q.mu.Unlock()
			return
		}
		fn := q.items[0]
		q.items = q.items[1:]
		q.mu.Unlock()
		fn()
	}
}
