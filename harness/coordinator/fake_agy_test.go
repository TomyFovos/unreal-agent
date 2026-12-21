package coordinator

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestMain doubles as a scripted stand-in for agy for coordinator-level
// rendezvous tests: a test points agyagent's Config.Binary at this test binary
// and names the scenario in the environment.
func TestMain(m *testing.M) {
	if scenario := os.Getenv("UNREAL_FAKE_AGY"); scenario != "" {
		os.Exit(fakeCoordinatorAgyMain(scenario))
	}
	os.Exit(m.Run())
}

type coordinatorFakeAgy struct {
	scenario string
	launch   int
	session  string
	in       *bufio.Reader
	out      *bufio.Writer
	mu       sync.Mutex
}

func fakeCoordinatorAgyMain(scenario string) int {
	f := &coordinatorFakeAgy{
		scenario: scenario,
		launch:   fakeCoordinatorClaim(os.Getenv("UNREAL_FAKE_AGY_CLAIM")),
		session:  "sess-1",
		in:       bufio.NewReader(os.Stdin),
		out:      bufio.NewWriter(os.Stdout),
	}
	for {
		line, err := f.in.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 && f.handle(trimmed) {
			return 0
		}
		if err != nil {
			return 0
		}
	}
}

func fakeCoordinatorClaim(base string) int {
	if base == "" {
		return 1
	}
	for n := 1; ; n++ {
		file, err := os.OpenFile(base+"."+strconv.Itoa(n), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return n
		}
		_ = file.Close()
		return n
	}
}

func (f *coordinatorFakeAgy) emit(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _ = f.out.Write(append(data, '\n'))
	_ = f.out.Flush()
}

func (f *coordinatorFakeAgy) result(id jsontext.Value, result any) {
	raw, err := json.Marshal(result)
	if err != nil {
		raw = []byte("null")
	}
	f.emit(map[string]any{"jsonrpc": "2.0", "id": id, "result": jsontext.Value(raw)})
}

func (f *coordinatorFakeAgy) handle(line []byte) bool {
	var msg struct {
		ID     jsontext.Value `json:"id"`
		Method string         `json:"method"`
		Params jsontext.Value `json:"params"`
	}
	if json.Unmarshal(line, &msg) != nil {
		return false
	}
	switch msg.Method {
	case "initialize":
		f.result(msg.ID, map[string]any{
			"protocolVersion":   1,
			"agentCapabilities": map[string]any{"loadSession": false},
			"agentInfo":         map[string]any{"name": "fake-agy", "version": "1"},
		})
	case "session/new":
		f.session = "sess-1"
		f.result(msg.ID, f.sessionResult())
	case "session/resume":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		if p.SessionID != "" {
			f.session = p.SessionID
		}
		f.result(msg.ID, f.sessionResult())
	case "session/set_model":
		f.result(msg.ID, map[string]any{})
	case "session/set_mode":
		f.result(msg.ID, map[string]any{})
	case "session/prompt":
		var p struct {
			Prompt []struct {
				Text string `json:"text"`
			} `json:"prompt"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		var parts []string
		for _, block := range p.Prompt {
			parts = append(parts, block.Text)
		}
		if base := os.Getenv("UNREAL_FAKE_AGY_PROMPTS"); base != "" {
			_ = os.WriteFile(base+"."+strconv.Itoa(f.launch), []byte(strings.Join(parts, "\n")), 0o600)
		}
		f.prompt(msg.ID)
	case "session/cancel":
		if f.scenario == "wait" && f.launch == 1 {
			return true
		}
	}
	return false
}

func (f *coordinatorFakeAgy) sessionResult() map[string]any {
	return map[string]any{
		"sessionId": f.session,
		"models": map[string]any{
			"currentModelId":  "gemini-current",
			"availableModels": []any{},
		},
		"modes": map[string]any{
			"currentModeId":  "default",
			"availableModes": []any{},
		},
	}
}

func (f *coordinatorFakeAgy) prompt(id jsontext.Value) {
	if f.launch > 1 {
		f.chunk("second answer")
		f.promptDone(id, "end_turn")
		return
	}
	switch f.scenario {
	case "hook_steer":
		if f.launch > 1 {
			f.chunk("second answer")
			f.promptDone(id, "end_turn")
			return
		}
		first := f.callHook(f.session)
		f.recordHook("first", first)
		if path := os.Getenv("UNREAL_FAKE_AGY_READY"); path != "" {
			_ = os.WriteFile(path, []byte("ready"), 0o600)
		}
		release := os.Getenv("UNREAL_FAKE_AGY_RELEASE")
		for {
			if _, err := os.Stat(release); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		second := f.callHook(f.session)
		f.recordHook("second", second)
		if len(second) > 0 {
			f.update(map[string]any{
				"sessionUpdate": "user_message_chunk",
				"content":       map[string]any{"type": "text", "text": second[0]},
			})
			f.chunk("steered answer")
		} else {
			f.chunk("no steer")
		}
		f.promptDone(id, "end_turn")
	case "pre_receipt":
		go func(id jsontext.Value) {
			release := os.Getenv("UNREAL_FAKE_AGY_RELEASE")
			for {
				if _, err := os.Stat(release); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			f.chunk("first answer")
			f.promptDone(id, "end_turn")
		}(id)
	case "wait":
		f.update(map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": "tc-wait", "name": "run_command",
			"kind":     "execute",
			"rawInput": map[string]any{"CommandLine": "unreal-agent subagent wait child-1"},
			"status":   "in_progress",
		})
		if path := os.Getenv("UNREAL_FAKE_AGY_READY"); path != "" {
			_ = os.WriteFile(path, []byte("ready"), 0o600)
		}
		if release := os.Getenv("UNREAL_FAKE_AGY_RELEASE"); release != "" {
			go func(id jsontext.Value) {
				for {
					if _, err := os.Stat(release); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				f.chunk("first answer")
				f.promptDone(id, "end_turn")
			}(id)
		}
	default:
		f.chunk("ok")
		f.promptDone(id, "end_turn")
	}
}

func (f *coordinatorFakeAgy) callHook(conversationID string) []string {
	socket := os.Getenv("UNREAL_AGENT_AGY_STEERING")
	if socket == "" {
		return nil
	}
	conn, err := net.Dial("unix", socket)
	if err != nil {
		return nil
	}
	defer conn.Close()
	query, err := json.Marshal(map[string]string{"conversationId": conversationID})
	if err != nil {
		return nil
	}
	if _, err := conn.Write(append(query, '\n')); err != nil {
		return nil
	}
	line, _ := bufio.NewReader(conn).ReadBytes('\n')
	var reply struct {
		Messages []string `json:"messages"`
	}
	if json.Unmarshal(bytes.TrimSpace(line), &reply) != nil {
		return nil
	}
	return reply.Messages
}

func (f *coordinatorFakeAgy) recordHook(tag string, messages []string) {
	base := os.Getenv("UNREAL_FAKE_AGY_HOOK")
	if base == "" {
		return
	}
	if messages == nil {
		messages = []string{}
	}
	data, err := json.Marshal(map[string]any{"tag": tag, "messages": messages})
	if err != nil {
		return
	}
	file, err := os.OpenFile(base+"."+strconv.Itoa(f.launch), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	_, _ = file.Write(append(data, '\n'))
}

func (f *coordinatorFakeAgy) update(u map[string]any) {
	f.emit(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params":  map[string]any{"sessionId": f.session, "update": u},
	})
}

func (f *coordinatorFakeAgy) chunk(text string) {
	f.update(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": text},
	})
}

func (f *coordinatorFakeAgy) promptDone(id jsontext.Value, stop string) {
	f.result(id, map[string]any{"stopReason": stop})
}
