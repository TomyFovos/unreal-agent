package agyagent

import (
	"encoding/json/jsontext"
	"encoding/json/v2"

	"github.com/unreallabsai/unreal-agent/harness/llm/clients/clihost"
)

func subagentWait(command string) bool {
	return clihost.SubagentWait(command)
}

// waitCommand reports whether a tool call runs a `subagent wait` command.
func waitCommand(name string, rawInput jsontext.Value) bool {
	if name != "run_command" || len(rawInput) == 0 || string(rawInput) == "null" {
		return false
	}
	var input struct {
		CommandLine string `json:"CommandLine"`
	}
	if json.Unmarshal(rawInput, &input) != nil {
		return false
	}
	return subagentWait(input.CommandLine)
}
