package permission

import (
	"path/filepath"
	"regexp"
	"strings"
)

// RecursiveSearch recognizes read-only shell searches for resource accounting.
// It never grants permission. A mixed script (build, write, unknown command)
// must retain its normal lifetime, even if a stage searches files.
func RecursiveSearch(line string) bool {
	if !strings.Contains(line, "find") && !strings.Contains(line, "grep") && !strings.Contains(line, "rg") {
		return false
	}
	found := false
	if strings.Contains(line, "for ") {
		var ok bool
		line, ok = expandForLoopsMatching(line, func(body string) {
			if !found {
				found = RecursiveSearch(body)
			}
		})
		if !ok {
			return false
		}
	}
	cmds, ok := plainCommands(line)
	if !ok {
		return false
	}
	for _, cmd := range cmds {
		if cmd[0].glob {
			return false
		}
		if programName(cmd[0].text) == "timeout" {
			cmd = unwrapTimeout(cmd[1:])
			if len(cmd) == 0 || cmd[0].glob {
				return false
			}
		}
		name := programName(cmd[0].text)
		cmd[0].text = name
		if !readOnlyProgram(cmd) {
			return false
		}
		switch name {
		case "find", "rg":
			found = true
		case "grep":
			for _, word := range cmd[1:] {
				flag := word.text
				if flag == "--" {
					break
				}
				if flag == "--recursive" || flag == "--dereference-recursive" || (strings.HasPrefix(flag, "-") && !strings.HasPrefix(flag, "--") && strings.ContainsAny(flag, "rR")) {
					found = true
					break
				}
			}
		}
	}
	return found
}

func programName(name string) string {
	if dir := filepath.Dir(name); dir == "/bin" || dir == "/usr/bin" {
		return filepath.Base(name)
	}
	return name
}

var timeoutDuration = regexp.MustCompile("^[0-9]+([.][0-9]+)?[smhd]?$")

func unwrapTimeout(args []shellWord) []shellWord {
	for len(args) > 0 {
		word := args[0].text
		args = args[1:]
		switch {
		case timeoutDuration.MatchString(word):
			return args
		case word == "--foreground" || word == "--preserve-status" || word == "--verbose" || word == "--":
		case word == "-k" || word == "--kill-after" || word == "-s" || word == "--signal":
			if len(args) == 0 {
				return nil
			}
			args = args[1:]
		case strings.HasPrefix(word, "--kill-after=") || strings.HasPrefix(word, "--signal="):
		default:
			return nil
		}
	}
	return nil
}
