// Package clihost is what the CLI routes (Claude Code, the Copilot CLI) share
// about the Host's own commands, which the model runs through the CLI's shell:
// recognizing the subagent, state and record commands, which need no
// approval; rewriting one that names an old Unreal executable to this Host's;
// and the delegation guidance for the system prompt (U21, U34).
package clihost

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/delegation"
)

// Dropped reports a file the user sent from Windows into ~/drop: reading it is
// reading what the user handed over, in every mode.
func Dropped(path string) bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	return dropped(home, path)
}

// dropped is Dropped with the home directory named, so a test needs no HOME of
// its own. The drop directory itself is not one of the files the user sent.
func dropped(home, path string) bool {
	dir := filepath.Join(home, "drop")
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	rel, err := filepath.Rel(dir, filepath.Clean(path))
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..")
}

// DenialMessage is what the model reads when Unreal's permission denied one
// of the CLI's tool calls, by the decision's state.
func DenialMessage(state string) string {
	switch state {
	case "read_only":
		return "Unreal Agent is in Read Only mode, so this tool call was denied."
	case "timeout":
		return "No one approved this tool call in Unreal Agent in time, so it was denied."
	case "canceled", "revoked":
		return "Unreal Agent canceled the approval for this tool call."
	}
	return "Unreal Agent denied this tool call."
}

// SubagentCLI lets the model drive the Session's children through the CLI's
// shell with the Host's own "subagent" command (U21). Zero means the Session
// has none.
type SubagentCLI struct {
	// PurposeCommand is present only for hosts offering configurable delegation.
	// It stays available if the default role's connection is down.
	PurposeCommand string `json:"-"`
	// SettingsCommand remains available when no Unreal child provider is available.
	SettingsCommand string `json:"-"`
	// ContextCommand connects the main Session to its state and record CLI.
	ContextCommand string `json:"-"`
	// ChildCommand lets a child send messages to its parent through Bash.
	ChildCommand string   `json:"-"`
	Binary       string   // stable kit launcher, or the executable for a source build
	Socket       string   // the Host's gateway socket
	Templates    []string // the child templates, for the prompt
	LeadModel    string
	LeadEffort   string
	// Models names what the templates run now; it is read for each turn, so a
	// model chosen with subagent model shows from the next turn. Nil is GPT.
	Models func() SubagentModels
	// Available checks the Host's existing provider health/catalog at each turn.
	// Nil retains the explicitly configured CLI behavior.
	Available func(context.Context) bool `json:"-"`
	// Roles resolves explicitly selected role groups once per turn. An empty
	// result preserves the legacy all-roles delegation behavior.
	Roles       func(context.Context) []SubagentRole `json:"-"`
	RoleChoices []SubagentRole                       `json:"-"`
}

type SubagentRole struct {
	Role, Provider, Model, Effort string
	Templates                     []string
	Available                     bool
}

// SubagentModels names the children's models for the prompt.
type SubagentModels struct {
	Family    string // who does the work: "GPT"
	Lead      string // the lead's and the workers' model: "gpt-6.2-sol"
	Collector string // the collector's model when it is another one: "gpt-6-luna"
}

// The environment that tells the subagent command its Host and Session.
const (
	SocketEnv  = "UNREAL_AGENT_SOCKET"
	SessionEnv = "UNREAL_AGENT_SESSION"
)

// ForTurn resolves the roles and availability for one turn of session. A
// request without a Session has no children.
func (s SubagentCLI) ForTurn(ctx context.Context, session string) SubagentCLI {
	if s.Roles != nil {
		s.RoleChoices = s.Roles(ctx)
	}
	if len(s.RoleChoices) > 0 {
		s.Templates = nil
		for _, role := range s.RoleChoices {
			if role.Available {
				s.Templates = append(s.Templates, role.Templates...)
			}
		}
		if len(s.Templates) == 0 {
			s.Binary = ""
		}
	} else if s.Available != nil && !s.Available(ctx) {
		s.Binary, s.Templates = "", nil
	}
	if session == "" {
		return SubagentCLI{}
	}
	return s
}

// Environment is what the CLI's shell needs to reach this Host and Session
// with the Host's commands, or nil when the Session has none.
func (s SubagentCLI) Environment(session string) []string {
	if !SessionCommandAvailable(s) {
		return nil
	}
	return []string{SocketEnv + "=" + s.Socket, SessionEnv + "=" + session}
}

// HostCommand reports whether a shell command only runs one of the Host's
// commands that need no approval: cli's subagent command, or contextCLI's
// state and record commands. A child follows the Session's mode and asks its
// parent (U17).
func HostCommand(command, cli, contextCLI string) bool {
	return SubagentCommand(command, cli) || LiteralSessionCommand(command, contextCLI, "state", "record")
}

// CurrentHostCommand rewrites a Host command that names another Unreal
// executable to this Host's, as CurrentSubagentCommand and
// CurrentSessionCommand do.
func CurrentHostCommand(command, cli, contextCLI string) (string, bool) {
	if rewritten, ok := CurrentSubagentCommand(command, cli); ok {
		return rewritten, true
	}
	return CurrentSessionCommand(command, contextCLI, "state", "record")
}

// SubagentCommand reports whether a Bash command only runs the Host's
// subagent command: cli, then "subagent", then literal words, with at most a
// quoted heredoc as its input. Such orchestration needs no approval: a child
// follows the Session's mode and asks its parent (U17).
func SubagentCommand(command, cli string) bool {
	return LiteralSessionCommand(command, cli, "subagent")
}

func LiteralSessionCommand(command, cli string, groups ...string) bool {
	if cli == "" {
		return false
	}
	first, body, multiline := strings.Cut(command, "\n")
	words, delimiter, ok := LiteralWords(first)
	if !ok || len(words) < 2 || words[0] != cli || !slices.Contains(groups, words[1]) {
		return false
	}
	if delimiter == "" {
		return !multiline || strings.TrimSpace(body) == ""
	}
	if !multiline {
		return false
	}
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if line == delimiter {
			return strings.TrimSpace(strings.Join(lines[i+1:], "\n")) == ""
		}
	}
	return false
}

// CurrentSubagentCommand rewrites a subagent command that names another
// Unreal executable (a versioned path the model kept from before an update,
// or the bare name) to this Host's command. Running the old binary would reach
// an old Host, and an unrecognized path would stop the user for approval.
func CurrentSubagentCommand(command, cli string) (string, bool) {
	return CurrentSessionCommand(command, cli, "subagent")
}

func CurrentSessionCommand(command, cli string, groups ...string) (string, bool) {
	if cli == "" || LiteralSessionCommand(command, cli, groups...) {
		return "", false
	}
	first, rest, multiline := strings.Cut(command, "\n")
	words, _, ok := LiteralWords(first)
	if !ok || len(words) < 2 || !slices.Contains(groups, words[1]) {
		return "", false
	}
	if name := filepath.Base(words[0]); name != "unreal" && name != "unreal-agent" {
		return "", false
	}
	line := strings.TrimLeft(first, " \t")
	end := strings.IndexAny(line, " \t")
	if line[0] == '\'' || line[0] == '"' {
		end = strings.IndexByte(line[1:], line[0]) + 2
	}
	if end <= 0 || end > len(line) {
		return "", false
	}
	token := cli
	if !LiteralCLI(cli) {
		token = "'" + cli + "'"
	}
	rewritten := token + line[end:]
	if multiline {
		rewritten += "\n" + rest
	}
	if !LiteralSessionCommand(rewritten, cli, groups...) {
		return "", false
	}
	return rewritten, true
}

// LiteralWords splits one shell line into words that expand to themselves:
// plain characters, single-quoted text, and double-quoted text without $, `
// or \. A final <<'TAG' or <<"TAG" names a quoted heredoc's delimiter.
// Anything else (operators, expansions, redirections) is not literal.
func LiteralWords(line string) (words []string, delimiter string, ok bool) {
	var word strings.Builder
	inWord := false
	flush := func() {
		if inWord {
			words = append(words, word.String())
			word.Reset()
			inWord = false
		}
	}
	for i := 0; i < len(line); {
		ch := line[i]
		switch {
		case ch == ' ' || ch == '\t':
			flush()
			i++
		case ch == '\'' || ch == '"':
			end := strings.IndexByte(line[i+1:], ch)
			if end < 0 {
				return nil, "", false
			}
			text := line[i+1 : i+1+end]
			if ch == '"' && strings.ContainsAny(text, "$`\\") {
				return nil, "", false
			}
			word.WriteString(text)
			inWord = true
			i += end + 2
		case strings.HasPrefix(line[i:], "<<") && !inWord:
			flush()
			tag := strings.TrimRight(line[i+2:], " \t")
			if len(tag) < 3 || tag[0] != '\'' && tag[0] != '"' || tag[len(tag)-1] != tag[0] {
				return nil, "", false
			}
			tag = tag[1 : len(tag)-1]
			if tag == "" || strings.Trim(tag, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_") != "" {
				return nil, "", false
			}
			return words, tag, true
		case 'a' <= ch && ch <= 'z' || 'A' <= ch && ch <= 'Z' || '0' <= ch && ch <= '9' || strings.IndexByte("_./:=@%+,-", ch) >= 0:
			word.WriteByte(ch)
			inWord = true
			i++
		default:
			return nil, "", false
		}
	}
	flush()
	return words, "", true
}

// CommandPath keeps the settings CLI reachable without child templates.
func CommandPath(s SubagentCLI) string {
	if s.Binary != "" {
		return s.Binary
	}
	if s.ChildCommand != "" {
		return s.ChildCommand
	}
	return s.SettingsCommand
}

func SessionCommandAvailable(s SubagentCLI) bool {
	return CommandPath(s) != "" || s.ContextCommand != ""
}

// Prompt is the delegation guidance appended to the system prompt. monitor is
// one sentence saying that the CLI's own way to wait for background work does
// not wait for Unreal's children, or empty when the CLI has none.
func Prompt(s SubagentCLI, monitor string) string {
	prompt := workPrompt(s, monitor)
	// Lookup stays available when the default role is down. Keep actual
	// connection IDs out of the recurring prompt and discover them on demand.
	if cli := cmp.Or(s.PurposeCommand, s.SettingsCommand, s.Binary); cli != "" {
		if !LiteralCLI(cli) {
			cli = "'" + cli + "'"
		}
		prompt += fmt.Sprintf("\nFor authorized API overrides, get exact IDs from %s subagent providers and omit --effort when indicated. Never guess IDs.", cli)
	}
	if cli := s.PurposeCommand; cli != "" {
		if !LiteralCLI(cli) {
			cli = "'" + cli + "'"
		}
		prompt += fmt.Sprintf("\nCheck %s subagent purposes before delegation. Use --all to explain missing purposes and --count N to compare N concurrent starts under one parent with configured limits. Report conflicts before starting. Use subagent start --purpose-id ID even with --model or --provider. If no purposes are configured, use --template NAME alone. Omitting the ID skips purpose parents and limits. Do not switch to a direct template to evade a conflict. Use --work-id ID for reassignments. Review members work together. Main and lead sessions can request independent reviews in parallel.", cli)
	}
	if cli := s.ChildCommand; cli != "" {
		if !LiteralCLI(cli) {
			cli = "'" + cli + "'"
		}
		prompt += fmt.Sprintf("\n\nYou own the task from your parent. To use SendParent, run %s subagent send-parent --text 'MESSAGE' in Bash; add --progress for an update that should not wake the parent. End your turn after asking a question or while waiting for children. When all work is done, your final reply is your Finish report. Include changed files, tests and blockers in the reply. If the task failed, start the reply with the line Status: failed.", cli)
	}
	if cli := s.SettingsCommand; cli != "" {
		if !LiteralCLI(cli) {
			cli = "'" + cli + "'"
		}
		prompt += fmt.Sprintf("\nOn the user's instruction, read this Session's role settings with %[1]s subagent model show. Set them with %[1]s subagent model set --role lead|worker|collector|all --provider ID --model ID [--effort LEVEL]. The Host validates and records the choice. Use API-key providers only when the user explicitly chooses them; never substitute another provider.", cli)
	}
	if cli := s.ContextCommand; cli != "" {
		if !LiteralCLI(cli) {
			cli = "'" + cli + "'"
		}
		prompt += fmt.Sprintf("\nUse these Session commands through literal Bash in every permission mode. Read current state with %[1]s state show. Record decisions with %[1]s state decide 'TEXT' [--why 'TEXT'] and steps with %[1]s state plan ID --text 'TEXT' --status todo|doing|done|dropped. Quote a user's explicit rule with %[1]s state rule add 'EXCERPT' --source LOCATOR. Record child reviews with %[1]s state accept HANDLE or %[1]s state reject HANDLE [--why 'TEXT']; these use the same review as subagent review. Use %[1]s state question 'TEXT' to note a question and %[1]s state answer ID --source LOCATOR to link the user message that answers it. Questions beginning with 【要確認】 in your reply are recorded automatically. Find raw evidence with %[1]s record find 'QUERY' and read it with %[1]s record show 'LOCATOR'. Use --help after a command for its flags.", cli)
	}
	return prompt
}

// sentence is monitor followed by the space before the next sentence.
func sentence(monitor string) string {
	if monitor == "" {
		return ""
	}
	return monitor + " "
}

const machineCheckGuidance = "When a command can decide acceptance, pass both flags to subagent start: --check-command TEXT --check-paths GLOBS. " +
	"--verification and --acceptance-criteria alone do not run a check. " +
	"In Full Access, after the child finishes, the harness runs TEXT in the work root and checks every changed file against GLOBS (comma-separated, relative to that root). " +
	"If the command exits 0 and all paths match, the harness accepts the work and leaves a one-line note without waking you. Otherwise it wakes you as usual."

func workPrompt(s SubagentCLI, monitor string) string {
	if len(s.RoleChoices) > 0 {
		return rolePrompt(s, monitor)
	}
	if s.ChildCommand != "" {
		if s.Binary == "" {
			return ""
		}
		return fmt.Sprintf("\n\nDelegate with Unreal's SubagentStart through Bash. Templates: %s.\n", strings.Join(s.Templates, ", ")) + delegation.Guidance + "\n" + roleCommands(s, monitor)
	}
	if s.Binary == "" {
		return "\n\nUse Unreal's SubagentStart for all delegation. If the requested role is unavailable, report the connection problem. Check the provider ID first. For authentication errors, use /login and run /model refresh after signing in."
	}
	cli := s.Binary
	if !LiteralCLI(cli) {
		cli = "'" + cli + "'"
	}
	m := SubagentModels{Family: "GPT", Lead: "gpt-6.2-sol", Collector: "gpt-6-luna"}
	overrides := " Add --model ID to choose a model for this start, --provider ID to select its connection when needed, and --effort LEVEL to set its reasoning effort."
	if s.Models != nil {
		if chosen := s.Models(); chosen.Family != "" && chosen.Lead != "" {
			m = chosen
		}
	}
	collector := "the collector template (" + m.Collector + ") and never to a " + m.Lead + " worker"
	if m.Collector == "" {
		collector = "the collector template (" + m.Lead + " at low effort) and never to a higher-effort worker"
	}
	prompt := fmt.Sprintf("\n\nYour role in this Session is to run the project: you design, decide, keep the work moving and talk with the user; %[3]s does the work, because %[3]s models cost less than you. Keep your own reasoning to design and verification planning; do not solve the task yourself, including calculations, search, algorithm trials or substantial code. Delegate that work to the lead or a worker. Review what %[3]s delivers before accepting it, especially for over-implementation: limits, checks, abstractions or features nobody asked for, and changes beyond the task. Send back what goes beyond the specification, and keep the project moving rather than redoing %[3]s's work yourself.\n"+
		"For implementation work, give your design to the implementation lead, which runs %[4]s at max effort and works through its own %[3]s workers in parallel (worker-low through worker-max). Each %[3]s agent reads the whole AGENTS.md again. Worker and collector templates you start directly use their own role's provider, model and effort. Send hands-on work through a lead, which delegates to workers and collectors and reviews their results before reporting to you.\n"+
		"Collector tasks, which must go to %[5]s: fetching a URL or API (curl, gh api, gh pr/issue/run view) and reporting fields; checking CI or run status and pulling the failing log lines; listing or searching files (ls, find, rg, grep) and reporting matches; reading files or logs to extract specific values, counts or sections; read-only git summaries (status, log, diff, show); disk, process and environment checks (df, du, ps); summarizing an existing report or document. Give one collector several such questions at once. A single read-only command that answers your question directly you may still run yourself; do not split such a step off.\n"+
		"Use unreal-agent subagent for all delegation and waits. %[7]sTo delegate to another model, use the selected Unreal role or set its connection and model on the user's instruction. Continue independent work while children run. Their questions, approval requests and reports arrive at your next tool-batch boundary. If you are idle, their messages start a new turn. While children work, the user can talk to you.\n"+
		"Turns that children's messages start run in the background: the chat folds children's messages and your own tool runs into one-line summaries and shows your text. Handle there what you can decide within the design and the permission mode: answer questions, approve or deny requests, send follow-up instructions, review results and have problems fixed. You decide; children do the work. Hand investigations, data analysis, log and file reading beyond the few files a decision needs, GitHub checks, builds and tests, writing documents and commits to the lead or a worker, and review what they report. In background turns, run yourself only commands that need no approval (reading files, read-only commands such as git diff), since your own other commands would stop the user for approval. Address the user only for what needs them, and start that message with 【報告】 (the work the user asked for is done, or failed in a way you cannot resolve) or 【要確認】 (a decision or approval beyond your authority, a change of requirements or design direction, publishing, or anything you are unsure about). When the user writes while a background turn runs, their message comes first.\n"+
		delegation.Guidance+"\n"+
		"Set --title to a one-line title for the child view, or put the title on the first line of the task text.\n"+
		"Always use the command path shown below, including after an update; ignore versioned command paths in older messages. Run these commands with Bash exactly in these forms. Unreal Agent approves them itself in every permission mode, Read Only included; the children follow the mode, so in Read Only they read files and run read-only commands such as git log, git show or rg, which is enough for investigations:\n"+
		"- Start the lead with %[1]s subagent start %[8]s <<'EOF' (task instructions, then EOF). The command accepts optional --title, --purpose, --inputs, --outputs, --verification and --acceptance-criteria, and --task for free text. The harness fills the launch conditions and report guidance and prints the brief the child receives.\n"+
		"- "+machineCheckGuidance+"\n"+
		"- Answer a child's approval request: %[1]s subagent approve HANDLE REQUEST allow|deny. Children ask you instead of the user.\n"+
		"- Send more instructions or answers: %[1]s subagent send HANDLE <<'EOF' (text, then EOF). Stop a child: %[1]s subagent cancel HANDLE. Active children and ended counts: %[1]s subagent list; all children: %[1]s subagent list --all. The ended notice includes the completion report. Use %[1]s subagent show HANDLE to reread it, with --task for the brief. Optionally record your assessment: %[1]s subagent review HANDLE accept|reject [--reason TEXT] (reason optional, for /analyze). After a child ends, use %[1]s subagent continue HANDLE <<'EOF' (instructions, then EOF) only for same-scope rework, re-review or a missing Finish. Start a new child for different work. Do not use wait unless you know the result will arrive within tens of seconds; use at most --timeout 60s: %[1]s subagent wait HANDLE --timeout 60s.\n"+
		"Templates: %[2]s.%[6]s", cli, strings.Join(s.Templates, ", "), m.Family, m.Lead, collector, overrides, sentence(monitor), startExample(s, "lead"))
	if m.Family == "GPT" {
		if s.LeadModel != "" {
			prompt = strings.ReplaceAll(prompt, "gpt-6.2-sol", s.LeadModel)
		}
		if s.LeadEffort != "" {
			prompt = strings.ReplaceAll(prompt, "at max effort", "at "+s.LeadEffort+" effort")
		}
	}
	return prompt
}

// Role guidance names only the templates available on each selected provider.
// A missing route is an error for that role.
func rolePrompt(s SubagentCLI, monitor string) string {
	var p strings.Builder
	if s.ChildCommand == "" {
		p.WriteString("\n\nRun the project: design, decide, communicate with the user, delegate work and review the results for correctness and unrequested changes.")
	}
	p.WriteString("\n\nUse Unreal's SubagentStart for these roles:\n")
	cli := s.Binary
	if cli != "" && !LiteralCLI(cli) {
		cli = "'" + cli + "'"
	}
	unavailable := false
	for _, role := range s.RoleChoices {
		fmt.Fprintf(&p, "- %s: %s · %s", role.Role, role.Provider, role.Model)
		if role.Effort != "" {
			fmt.Fprintf(&p, " · %s effort", role.Effort)
		}
		if !role.Available {
			unavailable = true
			p.WriteString(" · unavailable (provider_unavailable)\n")
		} else if s.ChildCommand == "" && role.Role != "lead" {
			fmt.Fprintf(&p, " · Templates: %s. Use these through a lead.\n", strings.Join(role.Templates, ", "))
		} else {
			fmt.Fprintf(&p, " · Templates: %s. Start with %s subagent start %s <<'EOF' (task instructions, then EOF).", strings.Join(role.Templates, ", "), cli, startExample(s, role.Templates[0]))
			if role.Provider == "openai-codex" {
				p.WriteString(" For this role only, --model ID and --effort LEVEL may override the template.")
			}
			p.WriteByte('\n')
		}
	}
	if unavailable {
		p.WriteString("Report unavailable roles and check the provider ID first. For authentication errors, use /login and run /model refresh after signing in. Change providers only on the user's instruction.\n")
	}
	p.WriteString("Use lead for implementation ownership, workers for hands-on implementation, investigation and tests, and collector for URL/API retrieval, CI/log checks, file searches and extraction, read-only git summaries and document summaries. Roles may use different providers; do not assume the lead's workers use its provider or model.\n")
	if s.ChildCommand == "" {
		p.WriteString("Worker and collector templates you start directly use their own role's provider, model and effort. Send hands-on work through a lead, which delegates and reviews results before reporting to you.\n")
	}
	if cli != "" {
		p.WriteString("For Unreal children, start accepts optional --title, --purpose, --inputs, --outputs, --verification and --acceptance-criteria. Task instructions can go in --task or a quoted heredoc. The command prints the brief the child receives. The ended notice includes the completion report.\n")
		fmt.Fprintf(&p, "Optionally record your assessment with %s subagent review HANDLE accept|reject [--reason TEXT]; reason is optional. This supports /analyze. Reuse the task title for rework, and report how you verified the result.\n", cli)
		p.WriteString(roleCommands(s, monitor))
	}
	return p.String()
}

// Keep the examples consistent with purpose discovery, including for leads.
func startExample(s SubagentCLI, template string) string {
	if s.PurposeCommand != "" {
		if template == "NAME" {
			return "--purpose-id ID"
		}
		return "--template " + template + " --purpose-id ID"
	}
	return "--template " + template
}

func roleCommands(s SubagentCLI, monitor string) string {
	cli := s.Binary
	if !LiteralCLI(cli) {
		cli = "'" + cli + "'"
	}
	return fmt.Sprintf("Use exactly %[1]s subagent for Unreal children. Start with %[1]s subagent start %[3]s <<'EOF' (task instructions, then EOF). Use --model ID to choose a model for this start, --provider ID when the model has multiple connections, and --effort LEVEL to set its reasoning effort. Begin each task with a one-line title. Continue independent work while children run. Their questions, approval requests and reports arrive at your next tool-batch boundary or wake you when idle. %[2]sDo not wait unless the result is due within tens of seconds. Use at most --timeout 60s.\n"+
		machineCheckGuidance+"\n"+
		"Answer child approvals with %[1]s subagent approve HANDLE REQUEST allow|deny. Send instructions with %[1]s subagent send HANDLE <<'EOF' (text, then EOF). After a child ends, use %[1]s subagent continue HANDLE <<'EOF' (instructions, then EOF) only for same-scope rework, re-review or a missing Finish. Start a new child for different work. Inspect with %[1]s subagent list or %[1]s subagent show HANDLE. Cancel with %[1]s subagent cancel HANDLE. Children follow the Session's permission mode and ask you for approvals.\n", cli, sentence(monitor), startExample(s, "NAME"))
}

func LiteralCLI(path string) bool {
	words, delimiter, ok := LiteralWords(path)
	return ok && delimiter == "" && len(words) == 1 && words[0] == path
}

// This is only a scheduling hint, never an approval decision. Expansions,
// wrappers and pipes must not hide a wait. SubagentCommand stays strict.
var subagentWaitWords = regexp.MustCompile(`\bsubagent['"]?[\t\r\n ]+['"]?wait\b`)

// SubagentWait reports a shell command that may wait for a child.
func SubagentWait(command string) bool {
	return subagentWaitWords.MatchString(command)
}
