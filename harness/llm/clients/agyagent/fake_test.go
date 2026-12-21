package agyagent

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
)

// TestMain doubles as a scripted stand-in for agy: a test points Config.Binary
// at this test binary and names the scenario in the environment. Each launch
// records its argv, working directory, pid and every message it received, so a
// retry or a cancellation stays visible.
func TestMain(m *testing.M) {
	if scenario := os.Getenv("AGYAGENT_FAKE"); scenario != "" {
		os.Exit(fakeAgentMain(scenario))
	}
	os.Exit(m.Run())
}

type launchRecord struct {
	Args     []string `json:"args"`
	Dir      string   `json:"dir"`
	Socket   string   `json:"socket,omitempty"`
	Session  string   `json:"session,omitempty"`
	Hook     string   `json:"hook,omitempty"`
	Steering string   `json:"steering,omitempty"`
}

type fakeAgent struct {
	scenario string
	launch   int
	journal  *os.File
	in       *bufio.Reader
	out      *bufio.Writer
	session  string
	exitCode int
}

func fakeAgentMain(scenario string) int {
	if scenario == "sleeper" {
		if path := os.Getenv("AGYAGENT_SLEEP_PID"); path != "" {
			_ = os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		time.Sleep(time.Hour)
		return 0
	}
	args := os.Args[1:]
	// The usage probe is the same fake binary, but it is not an agy launch:
	// answer it before claiming a launch record or opening a journal.
	if len(args) > 0 && args[0] == "usage" {
		return fakeUsageProbe(args)
	}
	dir, _ := os.Getwd()
	launch := fakeClaim(os.Getenv("AGYAGENT_ARGS"))
	if base := os.Getenv("AGYAGENT_ARGS"); base != "" && launch > 0 {
		data, _ := json.Marshal(launchRecord{
			Args:     args,
			Dir:      dir,
			Socket:   os.Getenv(clihost.SocketEnv),
			Session:  os.Getenv(clihost.SessionEnv),
			Hook:     os.Getenv(HookBinaryEnv),
			Steering: os.Getenv(SteeringSocketEnv),
		})
		_ = os.WriteFile(base+"."+strconv.Itoa(launch), data, 0o600)
	}
	if base := os.Getenv("AGYAGENT_PID"); base != "" && launch > 0 {
		_ = os.WriteFile(base+"."+strconv.Itoa(launch), []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	var journal *os.File
	if base := os.Getenv("AGYAGENT_JOURNAL"); base != "" && launch > 0 {
		journal, _ = os.OpenFile(base+"."+strconv.Itoa(launch), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	}
	f := &fakeAgent{
		scenario: scenario,
		launch:   launch,
		journal:  journal,
		in:       bufio.NewReader(os.Stdin),
		out:      bufio.NewWriter(os.Stdout),
		session:  envOr("AGYAGENT_SESSION", "sess-1"),
	}
	defer func() {
		if f.journal != nil {
			_ = f.journal.Close()
		}
	}()
	for {
		line, err := f.in.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			f.record(trimmed)
			if f.handle(trimmed) {
				return f.exitCode
			}
		}
		if err != nil {
			if scenario == "block" {
				time.Sleep(time.Hour)
			}
			return 0
		}
	}
}

func fakeClaim(base string) int {
	if base == "" {
		return 0
	}
	for n := 1; ; n++ {
		file, err := os.OpenFile(base+"."+strconv.Itoa(n), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return 0
		}
		_ = file.Close()
		return n
	}
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func (f *fakeAgent) record(line []byte) {
	if f.journal == nil {
		return
	}
	_, _ = f.journal.Write(append(append([]byte(nil), line...), '\n'))
}

func (f *fakeAgent) emit(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	_, _ = f.out.Write(append(data, '\n'))
	_ = f.out.Flush()
}

func (f *fakeAgent) result(id jsontext.Value, result any) {
	raw, err := json.Marshal(result)
	if err != nil {
		raw = []byte("null")
	}
	f.emit(map[string]any{"jsonrpc": "2.0", "id": id, "result": jsontext.Value(raw)})
}

func (f *fakeAgent) failRPC(id jsontext.Value, code int, message string) {
	f.emit(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

// handle acts on one incoming message; true stops the fake process.
func (f *fakeAgent) handle(line []byte) bool {
	var msg struct {
		ID     jsontext.Value `json:"id"`
		Method string         `json:"method"`
		Params jsontext.Value `json:"params"`
	}
	if json.Unmarshal(line, &msg) != nil {
		return false
	}
	switch msg.Method {
	case "":
		// Response to a request the fake sent; already journaled.
		return false
	case methodInitialize:
		if f.scenario == "malformed" {
			_, _ = f.out.WriteString("{\"broken\":\n")
			_ = f.out.Flush()
			return true
		}
		f.result(msg.ID, map[string]any{
			"protocolVersion":   1,
			"agentCapabilities": map[string]any{"loadSession": false},
			"agentInfo":         map[string]any{"name": "fake-agy", "version": "1"},
		})
	case methodSessionNew:
		switch f.scenario {
		case "auth":
			f.failRPC(msg.ID, -32000, "authentication required. Run agy to log in.")
			return false
		case "auth_message":
			f.failRPC(msg.ID, -32603, "Please sign in to the Antigravity CLI")
			return false
		}
		f.session = envOr("AGYAGENT_SESSION", "sess-1")
		f.result(msg.ID, f.sessionResult())
	case methodSessionResume:
		var p resumeSessionParams
		_ = json.Unmarshal(msg.Params, &p)
		switch f.scenario {
		case "rejected":
			if f.launch == 1 {
				f.failRPC(msg.ID, -32603, "Failed to read session "+p.SessionID+"; retry, or load it with session/load")
				return false
			}
		case "rejected_notfound":
			if f.launch == 1 {
				f.failRPC(msg.ID, -32002, "Session not found: "+p.SessionID)
				return false
			}
		case "rejected_internal":
			if f.launch == 1 {
				f.failRPC(msg.ID, -32603, "internal error")
				return false
			}
		case "auth_resume":
			f.failRPC(msg.ID, -32000, "authentication required. Run agy to log in.")
			return false
		}
		f.session = p.SessionID
		f.result(msg.ID, f.sessionResult())
	case methodSetModel:
		var p setModelParams
		_ = json.Unmarshal(msg.Params, &p)
		if f.scenario == "invalid_model" || strings.HasPrefix(p.ModelID, "bad-") {
			f.failRPC(msg.ID, -32602, "Unknown model ID: "+p.ModelID)
			return false
		}
		f.result(msg.ID, map[string]any{})
	case methodSetMode:
		f.result(msg.ID, map[string]any{})
	case methodPrompt:
		return f.prompt(msg.ID)
	}
	return false
}

func (f *fakeAgent) sessionResult() map[string]any {
	available := []any{}
	if raw := os.Getenv("AGYAGENT_AVAILABLE_MODELS"); raw != "" {
		for _, id := range strings.Split(raw, ",") {
			if id = strings.TrimSpace(id); id != "" {
				available = append(available, map[string]any{"modelId": id, "name": id})
			}
		}
	}
	return map[string]any{
		"sessionId": f.session,
		"models": map[string]any{
			"currentModelId":  envOr("AGYAGENT_MODEL", "gemini-current"),
			"availableModels": available,
		},
		"modes": map[string]any{
			"currentModeId":  envOr("AGYAGENT_MODE", "default"),
			"availableModes": []any{},
		},
	}
}

func (f *fakeAgent) prompt(id jsontext.Value) bool {
	switch f.scenario {
	case "text":
		f.chunk("Hel")
		f.chunk("lo")
		f.promptDone(id, "end_turn")
	case "stop":
		f.chunk("partial")
		f.promptDone(id, envOr("AGYAGENT_STOP", "end_turn"))
	case "tools":
		f.chunk("Before ")
		f.update(map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": "tc1", "name": "run_command",
			"kind": "execute", "rawInput": map[string]any{"CommandLine": "echo hi"}, "status": "in_progress",
		})
		f.update(map[string]any{
			"sessionUpdate": "tool_call_update", "toolCallId": "tc1", "status": "completed", "rawOutput": "hi\n",
		})
		f.chunk("After ")
		f.update(map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": "tc2", "name": "write_file",
			"kind": "edit", "rawInput": map[string]any{"Path": "/tmp/example.txt"}, "status": "in_progress",
		})
		f.update(map[string]any{
			"sessionUpdate": "tool_call_update", "toolCallId": "tc2", "status": "failed",
			"content": []any{
				map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "boom"}},
				map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "more"}},
			},
		})
		// Non-terminal updates never become records; a call's progress line
		// appears once on its first pending/in-progress update.
		f.update(map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": "tc3", "name": "run_command",
			"rawInput": map[string]any{"CommandLine": "sleep 1"}, "status": "pending",
		})
		f.update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "tc3", "status": "in_progress"})
		f.update(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "thinking"}})
		f.update(map[string]any{"sessionUpdate": "plan", "entries": []any{}})
		f.chunk("End")
		f.promptDone(id, "end_turn")
	case "tools_object":
		// Shapes the real agy 1.5.30 sends: rawOutput is an object for
		// run_command ({exit_code, output}) and write_file ({}), and a write's
		// text lives only in its diff content block.
		f.chunk("Doing ")
		f.update(map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": "call_cmd", "name": "run_command",
			"kind": "execute", "title": "echo acp", "status": "in_progress",
			"rawInput": map[string]any{"CommandLine": "echo acp"},
		})
		f.update(map[string]any{
			"sessionUpdate": "tool_call_update", "toolCallId": "call_cmd",
			"name": "run_command", "kind": "execute", "title": "echo acp", "status": "completed",
			"rawOutput": map[string]any{"exit_code": 0, "output": "Command exited with code 0.\n\nCommand output:\nacp\n"},
			"content":   []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "Command exited with code 0.\n\nCommand output:\nacp\n"}}},
		})
		f.update(map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": "call_write", "name": "write_file",
			"kind": "edit", "title": "File out.txt", "status": "in_progress",
			"rawInput": map[string]any{"Path": "/tmp/out.txt", "Content": "written\n", "Overwrite": true},
		})
		f.update(map[string]any{
			"sessionUpdate": "tool_call_update", "toolCallId": "call_write",
			"name": "write_file", "kind": "edit", "title": "File out.txt", "status": "completed",
			"rawOutput": map[string]any{},
			"content":   []any{map[string]any{"type": "diff", "path": "/tmp/out.txt", "newText": "written\n"}},
		})
		f.chunk("Done")
		f.promptDone(id, "end_turn")
	case "permission":
		f.askPermission()
		f.chunk("done")
		f.promptDone(id, "end_turn")
	case "cancel_perm":
		f.askPermission()
	case "hold":
		// Keep the turn open until the client cancels or closes the stream.
	case "wait":
		f.chunk("Start ")
		f.update(map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": "tc-plain", "name": "run_command",
			"kind": "execute", "rawInput": map[string]any{"CommandLine": "echo hi"}, "status": "in_progress",
		})
		f.update(map[string]any{
			"sessionUpdate": "tool_call_update", "toolCallId": "tc-plain", "status": "completed", "rawOutput": "hi\n",
		})
		f.chunk("Waiting ")
		f.update(map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": "tc-wait", "name": "run_command",
			"kind": "execute", "rawInput": map[string]any{"CommandLine": "unreal-agent subagent wait child-1"}, "status": "in_progress",
		})
		f.update(map[string]any{
			"sessionUpdate": "tool_call_update", "toolCallId": "tc-wait", "status": "completed", "rawOutput": "child done\n",
		})
		f.chunk("End")
		f.promptDone(id, "end_turn")
	case "block":
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), "AGYAGENT_FAKE=sleeper", "AGYAGENT_SLEEP_PID="+os.Getenv("AGYAGENT_CHILD"))
		_ = child.Start()
		if path := os.Getenv("AGYAGENT_CHILD"); path != "" && child.Process != nil {
			_ = os.WriteFile(path, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
	case "exit":
		fmt.Fprintln(os.Stderr, "Warning: transport noise")
		fmt.Fprintln(os.Stderr, "fake agy: prompt exploded")
		f.exitCode = 2
		return true
	case "steering":
		conversation := envOr("AGYAGENT_HOOK_CONV", f.session)
		first := f.callHook(conversation)
		f.recordHook("first", first)
		f.update(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "thinking"}})
		second := f.callHook(conversation)
		f.recordHook("second", second)
		for _, message := range second.Messages {
			f.update(map[string]any{
				"sessionUpdate": "user_message_chunk",
				"content":       map[string]any{"type": "text", "text": message},
			})
		}
		f.chunk("after hook")
		f.promptDone(id, "end_turn")
	case "window_steering":
		conversation := envOr("AGYAGENT_HOOK_CONV", f.session)
		before := f.callHook(conversation)
		f.recordHook("before", before)
		f.update(map[string]any{"sessionUpdate": "usage_update", "used": 9975, "size": 1048576})
		// usage_update travels on ACP stdout while the hook arrives over the
		// steering socket, so the two channels can order either way. Waiting
		// for one agent request keeps the hook behind the update: the client
		// queues the update before it reads this request, and the hook handler
		// queues behind it on the same ordered notification queue. Real agy
		// has a tool run in between.
		f.askPermission()
		after := f.callHook(conversation)
		f.recordHook("after", after)
		for _, message := range after.Messages {
			f.update(map[string]any{
				"sessionUpdate": "user_message_chunk",
				"content":       map[string]any{"type": "text", "text": message},
			})
		}
		f.chunk("after window hook")
		f.promptDone(id, "end_turn")
	case "rotate":
		conversation := envOr("AGYAGENT_HOOK_CONV", f.session)
		first := f.callHook(conversation)
		f.recordHook("first", first)
		second := f.callHook(conversation)
		f.recordHook("second", second)
		f.chunk("discarded")
		if first.Terminate || second.Terminate {
			f.waitCancel()
			f.promptDone(id, envOr("AGYAGENT_STOP", "cancelled"))
		} else {
			f.promptDone(id, "end_turn")
		}
	case "rotate_running_tool":
		conversation := envOr("AGYAGENT_HOOK_CONV", f.session)
		f.update(map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": "tc-run", "name": "run_command",
			"kind": "execute", "rawInput": map[string]any{"CommandLine": "sleep 20"}, "status": "in_progress",
		})
		// tool_call travels on ACP stdout while the hook arrives over the
		// steering socket. Waiting for one agent request keeps the hook
		// behind the announcement: the client queues the tool_call before it
		// reads this request, and the hook handler queues behind it on the
		// same ordered notification queue.
		f.askPermission()
		first := f.callHook(conversation)
		f.recordHook("first", first)
		if first.Terminate {
			// A terminate answer ends the prompt without a terminal tool update.
			f.waitCancel()
			f.promptDone(id, envOr("AGYAGENT_STOP", "cancelled"))
			return false
		}
		f.update(map[string]any{
			"sessionUpdate": "tool_call_update", "toolCallId": "tc-run", "status": "completed",
			"rawOutput": "Command exited with code 0.\n",
		})
		// Same round trip so the hook is behind the terminal update.
		f.askPermission()
		second := f.callHook(conversation)
		f.recordHook("second", second)
		for _, message := range second.Messages {
			f.update(map[string]any{
				"sessionUpdate": "user_message_chunk",
				"content":       map[string]any{"type": "text", "text": message},
			})
		}
		f.chunk("discarded")
		if second.Terminate {
			f.waitCancel()
			f.promptDone(id, envOr("AGYAGENT_STOP", "cancelled"))
		} else {
			f.promptDone(id, "end_turn")
		}
	case "rotate_error":
		conversation := envOr("AGYAGENT_HOOK_CONV", f.session)
		first := f.callHook(conversation)
		f.recordHook("first", first)
		if first.Terminate {
			f.waitCancel()
			f.failRPC(id, -32603, "prompt failed after window stop")
			return false
		}
		f.chunk("hook did not terminate")
		f.promptDone(id, "end_turn")
	case "usage":
		f.update(map[string]any{"sessionUpdate": "usage_update", "used": 1200, "size": 1048576})
		f.update(map[string]any{"sessionUpdate": "usage_update", "used": 9975, "size": 1048576, "_meta": map[string]any{"antigravity": map[string]any{"turnUsage": map[string]any{"inputTokens": 10}}}})
		f.chunk("done")
		f.promptDone(id, "end_turn")
	default:
		f.chunk("ok")
		f.promptDone(id, "end_turn")
	}
	return false
}

func (f *fakeAgent) update(u map[string]any) {
	f.emit(map[string]any{
		"jsonrpc": "2.0",
		"method":  methodSessionUpdate,
		"params":  map[string]any{"sessionId": f.session, "update": u},
	})
}

func (f *fakeAgent) chunk(text string) {
	f.update(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": text},
	})
}

func (f *fakeAgent) promptDone(id jsontext.Value, stop string) {
	result := map[string]any{"stopReason": stop}
	if os.Getenv("AGYAGENT_NOUSAGE") == "" {
		result["usage"] = map[string]any{
			"inputTokens": 100, "cachedReadTokens": 30, "outputTokens": 20, "thoughtTokens": 7, "totalTokens": 150,
		}
	}
	f.result(id, result)
}

type fakeHookReply struct {
	Messages  []string `json:"messages"`
	Terminate bool     `json:"terminate"`
}

func (f *fakeAgent) callHook(conversationID string) fakeHookReply {
	socket := os.Getenv(SteeringSocketEnv)
	if socket == "" {
		return fakeHookReply{}
	}
	conn, err := net.Dial("unix", socket)
	if err != nil {
		return fakeHookReply{}
	}
	defer conn.Close()
	query, err := json.Marshal(map[string]string{"conversationId": conversationID})
	if err != nil {
		return fakeHookReply{}
	}
	if _, err := conn.Write(append(query, '\n')); err != nil {
		return fakeHookReply{}
	}
	line, _ := bufio.NewReader(conn).ReadBytes('\n')
	var reply fakeHookReply
	if json.Unmarshal(bytes.TrimSpace(line), &reply) != nil {
		return fakeHookReply{}
	}
	return reply
}

// waitCancel reads incoming messages until session/cancel, journaling each
// line; real agy does not answer session/prompt after a terminate hook
// until it receives session/cancel. Returns on read error/EOF too.
func (f *fakeAgent) waitCancel() {
	for {
		line, err := f.in.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			f.record(trimmed)
			var msg struct {
				Method string `json:"method"`
			}
			if json.Unmarshal(trimmed, &msg) == nil && msg.Method == methodCancel {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (f *fakeAgent) recordHook(tag string, reply fakeHookReply) {
	base := os.Getenv("AGYAGENT_HOOK_LOG")
	if base == "" {
		return
	}
	messages := reply.Messages
	if messages == nil {
		messages = []string{}
	}
	data, err := json.Marshal(map[string]any{"tag": tag, "messages": messages, "terminate": reply.Terminate})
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

// askPermission sends a session/request_permission request and reads until its
// response arrives, journaling every line in between (including session/cancel).
func (f *fakeAgent) askPermission() {
	options := os.Getenv("AGYAGENT_OPTIONS")
	if options == "" {
		options = `[{"optionId":"allow-once","name":"Allow once","kind":"allow_once"},` +
			`{"optionId":"allow-always","name":"Allow always","kind":"allow_always"},` +
			`{"optionId":"reject-once","name":"Reject","kind":"reject_once"},` +
			`{"optionId":"reject-always","name":"Reject always","kind":"reject_always"}]`
	}
	rawInput := os.Getenv("AGYAGENT_TOOL_INPUT")
	if rawInput == "" {
		rawInput = `{"CommandLine":"rm -rf build"}`
	}
	params := map[string]any{
		"sessionId": f.session,
		"options":   jsontext.Value(options),
		"toolCall": map[string]any{
			"toolCallId": envOr("AGYAGENT_TOOL_ID", "tc-perm"),
			"name":       envOr("AGYAGENT_TOOL_NAME", "run_command"),
			"kind":       envOr("AGYAGENT_TOOL_KIND", "execute"),
			"title":      envOr("AGYAGENT_TOOL_NAME", "run_command"),
			"rawInput":   jsontext.Value(rawInput),
			"locations":  []any{},
		},
	}
	raw, _ := json.Marshal(params)
	f.emit(map[string]any{"jsonrpc": "2.0", "id": "perm-1", "method": methodRequestPermission, "params": jsontext.Value(raw)})
	for {
		line, err := f.in.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			f.record(trimmed)
			var msg struct {
				ID     jsontext.Value `json:"id"`
				Method string         `json:"method"`
			}
			if json.Unmarshal(trimmed, &msg) == nil && msg.Method == "" && string(msg.ID) == `"perm-1"` {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// agyUsageSample is the real `agy usage --json` output from agy 1.5.30.
const agyUsageSample = `{"conversation_id":"","status":"SUCCESS","response":"Gemini Models\tWeekly Limit Remaining\t77%\t2026-12-21T14:17:12Z\nGemini Models\tFive Hour Limit Remaining\t99%\t2026-12-19T14:34:35Z\nClaude and GPT models\tWeekly Limit Remaining\t100%\t\nClaude and GPT models\tFive Hour Limit Remaining\t100%\t\n","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"description":"Within each group, models share a weekly limit and a 5-hour limit. ...","groups":[{"name":"Gemini Models","description":"Models within this group: Gemini Neon, Gemini Carbon, Gemini Helium, Gemini Hydrogen, Orchestrator (Neon), Orchestrator (Carbon)","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","description":"You have used some of your weekly limit, it will fully refresh in 2 days, 4 hours.","window":"weekly","remaining_fraction":0.773492157459259,"reset_time":"2026-12-21T14:17:12Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","description":"You have used some of your 5-hour limit, it will fully refresh in 4 hours, 47 minutes.","window":"5h","remaining_fraction":0.9947342872619629,"reset_time":"2026-12-19T14:34:35Z"}]},{"name":"Claude and GPT models","description":"Models within this group: Claude Opus 5.5, Claude Sonnet 5.5","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":1}]}]}}}`

type usageProbeRecord struct {
	Args     []string `json:"args"`
	Dir      string   `json:"dir"`
	Mark     string   `json:"mark"`
	Socket   string   `json:"socket,omitempty"`
	Session  string   `json:"session,omitempty"`
	Hook     string   `json:"hook,omitempty"`
	Steering string   `json:"steering,omitempty"`
}

// fakeUsageProbe answers `agy usage --json`. It rejects a probe with the wrong
// argv, any subagent or steering environment variable, or a working directory
// other than AGYAGENT_USAGE_DIR. AGYAGENT_USAGE_MODE selects a failure shape.
func fakeUsageProbe(args []string) int {
	if !slices.Equal(args, []string{"usage", "--json"}) {
		return 3
	}
	for _, key := range []string{clihost.SocketEnv, clihost.SessionEnv, HookBinaryEnv, SteeringSocketEnv} {
		if _, ok := os.LookupEnv(key); ok {
			return 4
		}
	}
	dir, err := os.Getwd()
	if err != nil {
		return 4
	}
	if want := os.Getenv("AGYAGENT_USAGE_DIR"); want != "" {
		resolvedDir, dirErr := filepath.EvalSymlinks(dir)
		resolvedWant, wantErr := filepath.EvalSymlinks(want)
		if dirErr != nil || wantErr != nil || resolvedDir != resolvedWant {
			return 4
		}
	}
	if path := os.Getenv("AGYAGENT_USAGE_LOG"); path != "" {
		data, _ := json.Marshal(usageProbeRecord{
			Args: args, Dir: dir, Mark: os.Getenv("AGYAGENT_USAGE_MARK"),
			Socket: os.Getenv(clihost.SocketEnv), Session: os.Getenv(clihost.SessionEnv),
			Hook: os.Getenv(HookBinaryEnv), Steering: os.Getenv(SteeringSocketEnv),
		})
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return 5
		}
		_, err = fmt.Fprintln(f, string(data))
		if closeErr := f.Close(); err != nil || closeErr != nil {
			return 6
		}
	}
	out := agyUsageSample
	switch os.Getenv("AGYAGENT_USAGE_MODE") {
	case "unknown":
		out = strings.Replace(out, `"status":"SUCCESS"`, `"status":"FAILED"`, 1)
	case "bad":
		out = `{"status":`
	case "empty":
		out = `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[]}}}`
	}
	fmt.Println(out)
	if os.Getenv("AGYAGENT_USAGE_MODE") == "failed" {
		fmt.Fprintln(os.Stderr, "usage failed")
		return 1
	}
	return 0
}
