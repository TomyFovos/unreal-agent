package main

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm/clients/agyagent"
)

// The global hook entry carries no path: it only acts when Unreal Agent
// started the agy process and gave it its own hook binary on the environment.
const agyHookCommand = `if [ -n "${UNREAL_AGENT_AGY_HOOK:-}" ]; then exec "$UNREAL_AGENT_AGY_HOOK" agy-hook; fi; cat >/dev/null; echo '{}'`

const agyHookMember = "unreal-agent"

type agyHookCommandEntry struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

type agyHookMemberConfig struct {
	PreInvocation []agyHookCommandEntry `json:"PreInvocation"`
}

func runAgyHook(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		runAgyHookPreInvocation(stdin, stdout)
		return nil
	}
	switch args[0] {
	case "install":
		automatic := len(args) == 2 && args[1] == "--if-present"
		if len(args) != 1 && !automatic {
			return errors.New("usage: unreal-agent agy-hook install [--if-present]")
		}
		if automatic {
			if _, err := agyBinary(serveConfiguration{}, os.Getenv); err != nil {
				return nil
			}
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		return installAgyHook(home, stdout, automatic)
	case "uninstall":
		if len(args) != 1 {
			return errors.New("usage: unreal-agent agy-hook uninstall")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		return uninstallAgyHook(home)
	default:
		return fmt.Errorf("unknown agy-hook command %q", args[0])
	}
}

func runAgyHookPreInvocation(stdin io.Reader, stdout io.Writer) {
	empty := func() { _, _ = io.WriteString(stdout, "{}\n") }
	data, err := io.ReadAll(stdin)
	if err != nil {
		empty()
		return
	}
	var request struct {
		ConversationID string `json:"conversationId"`
		HookEventName  string `json:"hookEventName"`
	}
	if json.Unmarshal(data, &request) != nil || request.HookEventName != "PreInvocation" {
		empty()
		return
	}
	socket := os.Getenv(agyagent.SteeringSocketEnv)
	if socket == "" {
		empty()
		return
	}
	conn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		empty()
		return
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		empty()
		return
	}
	query, err := json.Marshal(struct {
		ConversationID string `json:"conversationId"`
	}{ConversationID: request.ConversationID})
	if err != nil {
		empty()
		return
	}
	if _, err := conn.Write(append(query, '\n')); err != nil {
		empty()
		return
	}
	line, _ := bufio.NewReader(conn).ReadBytes('\n')
	line = bytes.TrimSpace(line)
	var reply struct {
		Messages  []string `json:"messages"`
		Terminate bool     `json:"terminate"`
	}
	if len(line) == 0 || json.Unmarshal(line, &reply) != nil {
		empty()
		return
	}
	if reply.Terminate {
		_, _ = io.WriteString(stdout, "{\"terminationBehavior\":\"terminate\"}\n")
		return
	}
	if len(reply.Messages) == 0 {
		empty()
		return
	}
	steps := make([]struct {
		UserMessage string `json:"userMessage"`
	}, 0, len(reply.Messages))
	for _, message := range reply.Messages {
		steps = append(steps, struct {
			UserMessage string `json:"userMessage"`
		}{UserMessage: message})
	}
	output, err := json.Marshal(struct {
		InjectSteps []struct {
			UserMessage string `json:"userMessage"`
		} `json:"injectSteps"`
	}{InjectSteps: steps})
	if err != nil {
		empty()
		return
	}
	_, _ = stdout.Write(append(output, '\n'))
}

func agyHooksPath(home string) string {
	return filepath.Join(home, ".gemini", "config", "hooks.json")
}

// A Kit update must not replace a custom hook under the same name.
func ownedAgyHook(data jsontext.Value) bool {
	var cfg agyHookMemberConfig
	return json.Unmarshal(data, &cfg, json.RejectUnknownMembers(true)) == nil &&
		len(cfg.PreInvocation) == 1 && cfg.PreInvocation[0] == (agyHookCommandEntry{Type: "command", Command: agyHookCommand})
}

func installAgyHook(home string, stdout io.Writer, automatic bool) error {
	gemini := filepath.Join(home, ".gemini")
	if _, err := os.Stat(gemini); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(stdout, "agy was not found; hook not installed")
			return nil
		}
		return fmt.Errorf("check agy installation: %w", err)
	}
	path := agyHooksPath(home)
	members, mode, exists, err := readAgyHooks(path)
	if err != nil {
		return err
	}
	if !exists {
		mode = 0o600
	}
	if current, ok := members[agyHookMember]; ok {
		if ownedAgyHook(current) {
			return nil
		}
		if automatic {
			return errors.New("existing unreal-agent hook differs, left unchanged")
		}
	}
	entry, err := json.Marshal(agyHookMemberConfig{PreInvocation: []agyHookCommandEntry{{
		Type:    "command",
		Command: agyHookCommand,
	}}})
	if err != nil {
		return err
	}
	members[agyHookMember] = jsontext.Value(entry)
	return writeAgyHooks(path, members, mode)
}

func uninstallAgyHook(home string) error {
	path := agyHooksPath(home)
	members, mode, exists, err := readAgyHooks(path)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	current, ok := members[agyHookMember]
	if !ok {
		return nil
	}
	if !ownedAgyHook(current) {
		return errors.New("existing unreal-agent hook differs, left unchanged")
	}
	delete(members, agyHookMember)
	if len(members) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", path, err)
		}
		return nil
	}
	return writeAgyHooks(path, members, mode)
}

func readAgyHooks(path string) (map[string]jsontext.Value, os.FileMode, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]jsontext.Value{}, 0, false, nil
		}
		return nil, 0, false, fmt.Errorf("read %s: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, 0, false, fmt.Errorf("stat %s: %w", path, err)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, 0, false, fmt.Errorf("%s is not a JSON object; nothing changed", path)
	}
	members := map[string]jsontext.Value{}
	if err := json.Unmarshal(trimmed, &members); err != nil {
		return nil, 0, false, fmt.Errorf("%s is not a JSON object; nothing changed: %w", path, err)
	}
	return members, info.Mode().Perm(), true, nil
}

func writeAgyHooks(path string, members map[string]jsontext.Value, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	data, err := json.Marshal(members, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	data = append(data, '\n')
	temp, err := os.CreateTemp(dir, ".hooks.json.*")
	if err != nil {
		return fmt.Errorf("create temporary hooks file: %w", err)
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return fmt.Errorf("write %s: %w", tempName, err)
	}
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		return fmt.Errorf("chmod %s: %w", tempName, err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tempName, err)
	}
	if err := os.Rename(tempName, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}
