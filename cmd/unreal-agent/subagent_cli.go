package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/subagent/machinecheck"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// The Host names its gateway and the Session in the environment of the agent
// it runs, so the agent's own shell can drive that Session's children. The
// Claude route has no Unreal tools, only this command through Bash (U21).
const (
	subagentSocketEnv  = "UNREAL_AGENT_SOCKET"
	subagentSessionEnv = "UNREAL_AGENT_SESSION"
)

// defaultWait stays under Claude Code's ten-minute Bash limit.
const defaultWait = 9 * time.Minute

const subagentUsage = `usage: unreal-agent subagent COMMAND
  model show [--role lead|worker|collector|all]  show saved subagent settings
  model set --role ROLE --provider ID --model ID [--effort LEVEL] [--fast on|off] [--all-sessions]
  model set --role ROLE --fast on|off [--all-sessions]
                                         save settings for the calling Session
  providers                              list registered API connection IDs and model IDs
  purposes [--all] [--count N]           list available purposes. --all explains exclusions.
                                         --count N checks N concurrent starts from this parent.
                                         Keep --purpose-id with --model for purpose limits.
  start [--purpose-id ID] [--work-id ID] [--template NAME]
        [--provider ID] [--model ID] [--effort LEVEL] [--task TEXT]
        [--title TEXT] [--purpose TEXT] [--inputs TEXT] [--outputs TEXT]
        [--verification TEXT] [--budget-steps N] [--acceptance-criteria TEXT]
        [--check-command TEXT --check-paths GLOBS]
                                         start a child and display its brief
                                         optional task instructions can come from stdin
  wait [HANDLE ...] [--timeout 9m]        wait until a child finishes or asks for approval
  approve HANDLE REQUEST allow|deny       answer a child's approval request
  review HANDLE accept|reject [--reason TEXT]
                                         optionally record the parent's assessment
  continue HANDLE [--text TEXT]           rework the same task after the child ends (stdin without --text)
  send HANDLE [--text TEXT]               send a child more instructions (stdin without --text)
  send-parent [--text TEXT] [--progress]  send a message from a child to its parent
  cancel HANDLE                           stop a child
  list [--all]                            show active children and ended counts; --all shows every child
  show HANDLE [--task]                    show a child's report; --task includes its instructions`

// isSubagentCommand reports whether args are this command: always for
// unreal-agent, and for unreal only inside an agent's shell, where
// "unreal subagent" would otherwise name a Session.
func isSubagentCommand(name string, args []string) bool {
	return len(args) > 0 && args[0] == "subagent" && (name != "unreal" || os.Getenv(subagentSessionEnv) != "")
}

func runSubagentCLI(ctx context.Context, args []string, stdin io.Reader, out io.Writer) error {
	socket, parent := os.Getenv(subagentSocketEnv), session.ID(os.Getenv(subagentSessionEnv))
	if len(args) == 0 {
		return errors.New(subagentUsage)
	}
	if socket == "" || parent == "" {
		return errors.New("unreal-agent subagent runs inside an Unreal Agent Session's shell (" + subagentSocketEnv + " and " + subagentSessionEnv + " are not set)")
	}
	client := gateway.NewClient(socket)
	defer client.Close()
	c := subagentCLI{client: client, parent: parent, out: out, name: os.Args[0]}
	flags := flag.NewFlagSet("unreal-agent subagent "+args[0], flag.ContinueOnError)
	flags.SetOutput(out)
	switch args[0] {
	case "model":
		return c.model(ctx, args[1:])
	case "purposes", "providers":
		req := modelRequest{Action: "child." + args[0], ID: c.parent}
		if args[0] == "purposes" {
			flags.BoolVar(&req.InspectAll, "all", false, "explain unavailable purposes")
			flags.IntVar(&req.PlannedCount, "count", 0, "planned concurrent starts under this parent")
			if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
				return errors.New(subagentUsage)
			}
			var counted bool
			flags.Visit(func(f *flag.Flag) {
				if f.Name == "count" {
					counted = true
				}
			})
			if counted && req.PlannedCount < 1 {
				return errors.New("--count must be positive")
			}
		} else if len(args) != 1 {
			return errors.New(subagentUsage)
		}
		reply, err := modelExchange(ctx, c.client.Extension, req)
		if err != nil {
			return err
		}
		listing := reply.ChildPurposes
		if args[0] == "providers" {
			listing = reply.ChildProviders
		}
		_, err = fmt.Fprintln(c.out, listing)
		return err
	case "start":
		template := flags.String("template", "", "child template, defaults to lead or the selected purpose's role")
		purposeID := flags.String("purpose-id", "", "configured orchestration purpose ID (see subagent purposes)")
		workID := flags.String("work-id", "", "optional stable ID for reassignment of the same task")
		task := flags.String("task", "", "task text, read from stdin when empty")
		var brief subagent.BriefFields
		flags.StringVar(&brief.Title, "title", "", "short task title")
		flags.IntVar(&brief.BudgetSteps, "budget-steps", 0, "expected model calls for the child and its descendants")
		flags.StringVar(&brief.Purpose, "purpose", "", "what the work will help decide")
		flags.StringVar(&brief.Inputs, "inputs", "", "paths and references to read")
		flags.StringVar(&brief.Outputs, "outputs", "", "artifacts and destinations")
		flags.StringVar(&brief.Verification, "verification", "", "checks and expected results")
		flags.StringVar(&brief.AcceptanceCriteria, "acceptance-criteria", "", "what to check before accepting")
		checkCommand := flags.String("check-command", "", "command the harness runs in the work root after the child finishes")
		checkPaths := flags.String("check-paths", "", "files the child may change: comma-separated globs relative to the work root")
		provider := flags.String("provider", "", "registered provider ID for the requested model")
		model := flags.String("model", "", "model ID in an available provider catalog")
		effort := flags.String("effort", "", "override reasoning effort: low, medium, high, xhigh, max")
		if rest, err := parseAll(flags, args[1:]); err != nil || len(rest) != 0 {
			return errors.New(subagentUsage)
		}
		if (*checkCommand == "") != (*checkPaths == "") {
			return errors.New("use --check-command and --check-paths together")
		}
		brief.MachineCheck = subagent.MachineCheck{Command: *checkCommand, Paths: *checkPaths}
		var runtime *subagent.RuntimeRequest
		if *provider != "" || *model != "" || *effort != "" {
			runtime = &subagent.RuntimeRequest{Provider: *provider, Model: *model, Effort: llm.ReasoningEffort(*effort).Normalize()}
			if runtime.Effort != "" && !runtime.Effort.Valid() {
				return fmt.Errorf("invalid effort %q; use low, medium, high, xhigh or max", *effort)
			}
		}
		if *task == "" && stdin != nil {
			data, err := io.ReadAll(stdin)
			if err != nil {
				return err
			}
			*task = string(data)
		}
		if *template == "" && *purposeID == "" {
			*template = "lead"
		}
		return c.start(ctx, *template, strings.TrimSpace(*task), brief, runtime, *purposeID, *workID)
	case "wait":
		timeout := flags.Duration("timeout", defaultWait, "longest wait")
		handles, err := parseAll(flags, args[1:])
		if err != nil {
			return errors.New(subagentUsage)
		}
		return c.wait(ctx, handles, *timeout)
	case "approve":
		if len(args) != 4 || args[3] != "allow" && args[3] != "deny" {
			return errors.New(subagentUsage)
		}
		return c.control(ctx, "approve", args[1], viewer.ControlRequest{Request: args[2], Allow: args[3] == "allow"})
	case "review":
		reason := flags.String("reason", "", "optional review reason")
		args, err := parseAll(flags, args[1:])
		if err != nil || len(args) != 2 || args[1] != "accept" && args[1] != "reject" {
			return errors.New(subagentUsage)
		}
		return c.control(ctx, "review", args[0], viewer.ControlRequest{Review: args[1], Text: *reason})
	case "send", "continue":
		text := flags.String("text", "", "message; read from stdin when empty")
		handle, err := parseAll(flags, args[1:])
		if err != nil || len(handle) != 1 {
			return errors.New(subagentUsage)
		}
		message, err := textArgument(*text, stdin)
		if err != nil {
			return err
		}
		return c.control(ctx, args[0], handle[0], viewer.ControlRequest{Text: message})
	case "send-parent":
		text := flags.String("text", "", "message; read from stdin when empty")
		progress := flags.Bool("progress", false, "send progress without waking the parent")
		rest, err := parseAll(flags, args[1:])
		if err != nil || len(rest) != 0 {
			return errors.New(subagentUsage)
		}
		message, err := textArgument(*text, stdin)
		if err != nil {
			return err
		}
		return c.sendParent(ctx, message, *progress)
	case "cancel":
		if len(args) != 2 {
			return errors.New(subagentUsage)
		}
		return c.control(ctx, "cancel", args[1], viewer.ControlRequest{})
	case "list":
		all := flags.Bool("all", false, "include ended children")
		if rest, err := parseAll(flags, args[1:]); err != nil || len(rest) != 0 {
			return errors.New(subagentUsage)
		}
		children, err := c.children(ctx)
		if err != nil {
			return err
		}
		if len(children) == 0 {
			fmt.Fprintln(out, "No children in this Session.")
		}
		c.loadUsage(ctx, children)
		ended := map[operation.Status]int{}
		for _, child := range children {
			if *all || child.running() {
				child.summary(out)
			} else {
				ended[child.Status]++
			}
		}
		if len(ended) > 0 {
			fmt.Fprintf(out, "ended: %d completed, %d failed, %d canceled (subagent list --all)\n", ended[operation.StatusCompleted], ended[operation.StatusFailed], ended[operation.StatusCanceled])
		}
		return nil
	case "show":
		task := flags.Bool("task", false, "include the child's instructions")
		handles, err := parseAll(flags, args[1:])
		if err != nil || len(handles) != 1 {
			return errors.New(subagentUsage)
		}
		child, err := c.child(ctx, handles[0])
		if err != nil {
			return err
		}
		states := []childState{child}
		c.loadUsage(ctx, states)
		states[0].report(out, c.name, *task)
		return nil
	}
	return errors.New(subagentUsage)
}

// parseAll accepts flags before and after the positional arguments.
func parseAll(flags *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := flags.Parse(args); err != nil {
			return nil, err
		}
		if args = flags.Args(); len(args) == 0 {
			return positional, nil
		}
		positional, args = append(positional, args[0]), args[1:]
	}
}

func textArgument(value string, stdin io.Reader) (string, error) {
	if value == "" {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return "", err
		}
		value = string(data)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("the text is empty")
	}
	return value, nil
}

type subagentCLI struct {
	client *gateway.Client
	parent session.ID
	out    io.Writer
	name   string // this command as invoked, for the next commands it suggests
}

// model uses the Host's settings endpoint; the CLI never reads shared state itself.
func (c subagentCLI) model(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "show" && args[0] != "set" {
		return errors.New(subagentUsage)
	}
	flags := flag.NewFlagSet("unreal-agent subagent model "+args[0], flag.ContinueOnError)
	flags.SetOutput(c.out)
	role := flags.String("role", "all", "role: lead, worker, collector or all")
	var selection sessionstore.RuntimeSelection
	var fastSet, allSessions bool
	if args[0] == "set" {
		flags.StringVar(&selection.Provider, "provider", "", "registered provider ID")
		flags.StringVar(&selection.Model, "model", "", "model ID in the provider's catalog")
		flags.BoolVar(&allSessions, "all-sessions", false, "update saved Sessions sharing these defaults, and future Sessions")
		flags.Func("effort", "reasoning effort offered by the model", func(value string) error {
			selection.Effort = llm.ReasoningEffort(value)
			if !slices.Contains(workerEfforts, selection.Effort) {
				return fmt.Errorf("invalid effort %q; use low, medium, high, xhigh or max", value)
			}
			return nil
		})
		flags.Func("fast", "Fast mode on or off (supported ChatGPT subscription models)", func(value string) error {
			switch value {
			case "on", "off":
				selection.Fast = value == "on"
				fastSet = true
				return nil
			default:
				return fmt.Errorf("invalid fast mode %q; use on or off", value)
			}
		})
	}
	rest, err := parseAll(flags, args[1:])
	if err != nil {
		return err
	}
	if len(rest) != 0 || !slices.Contains(append([]string{"all"}, subagentRoleGroups...), *role) {
		return errors.New(subagentUsage)
	}
	fastOnly := fastSet && selection.Provider == "" && selection.Model == "" && selection.Effort == ""
	if args[0] == "set" && !fastOnly && (selection.Provider == "" || selection.Model == "") {
		return errors.New("subagent model set requires --provider and --model; " + subagentUsage)
	}
	version, err := c.client.Version(ctx, c.parent)
	if err != nil {
		return fmt.Errorf("cannot reach this Session's Host: %w", err)
	}
	action := "subagent.providers"
	if args[0] == "set" {
		action = "subagent.select"
	}
	reply, err := modelExchange(ctx, c.client.Extension, modelRequest{Action: action, ID: c.parent, Generation: version.Generation, Role: *role, Selection: selection, FastOnly: fastOnly, AllSessions: allSessions})
	if err != nil {
		return err
	}
	for _, group := range subagentRoleGroups {
		if *role != "all" && *role != group {
			continue
		}
		choice := reply.SubagentRoles[group]
		model, effort := choice.Model, string(choice.Effort)
		if model == "" {
			model = "template default"
		}
		if effort == "" {
			effort = "template default"
		}
		fast := "off"
		if choice.Fast {
			fast = "on"
		}
		fmt.Fprintf(c.out, "%s: provider=%s model=%s effort=%s fast=%s\n", group, choice.Provider, model, effort, fast)
	}
	if args[0] == "set" {
		if reply.Pending {
			fmt.Fprintln(c.out, "Saved. This Host has no built-in children; restart the Host to enable them.")
		} else if allSessions {
			fmt.Fprintln(c.out, "Saved for all Sessions. Applies to the next child start.")
		} else {
			fmt.Fprintln(c.out, "Saved. Applies to the next child start.")
		}
	}
	return nil
}

// childState is one child as its parent's start Operation records it.
type childState struct {
	Rework     uint64       `json:",omitzero"`
	Attempt    operation.ID `json:",omitzero"`
	Handle     operation.ID
	Child      session.ID `json:"-"`
	Template   string
	Task       string                    `json:"-"`
	Brief      *subagent.DelegationBrief `json:"-"`
	Status     operation.Status
	Runtime    *sessionstore.RuntimeSelection `json:",omitzero"`
	Finish     *sessionstore.FinishRecord     `json:",omitzero"`
	Approvals  []subagent.Approval            `json:",omitzero"`
	Message    string                         `json:",omitzero"`
	Queue      *int                           `json:",omitzero"`
	Started    bool                           `json:",omitzero"`
	Check      *machinecheck.Result           `json:",omitzero"`
	StartUsage []string                       `json:"-"`
	Selection  string                         `json:"-"`
	Budget     string
	// VersionNotes are the model-version lines recorded for this start
	// (Job 4, sections 4-a/5), carried in the canonical start Plan.
	VersionNotes []subagent.ModelVersionNote `json:",omitzero"`
	ledger       *subagent.SessionUsage
}

// versionNoteLines renders this child's recorded model-version lines.
func (s childState) versionNoteLines() []string {
	lines := make([]string, 0, len(s.VersionNotes))
	for _, n := range s.VersionNotes {
		if n.Text != "" {
			lines = append(lines, n.Text)
		}
	}
	return lines
}

func (s childState) running() bool {
	return s.Status != operation.StatusCompleted && s.Status != operation.StatusFailed && s.Status != operation.StatusCanceled
}

func (s *childState) inherit(start childState) {
	s.Template, s.Task, s.Selection, s.Budget, s.Runtime = start.Template, start.Task, start.Selection, start.Budget, start.Runtime
	if s.Brief == nil {
		s.Brief = start.Brief
	}
}

// decodeChildState accepts only starts and continuations owned by parent.
func decodeChildState(parent session.ID, op operation.Operation) (childState, bool) {
	plan, err := subagent.DecodePlan(op)
	if err != nil || plan.Action != "start" && plan.Action != "continue" || plan.ParentID != parent {
		return childState{}, false
	}
	state := childState{Handle: plan.ChildHandle(op.ID), Rework: plan.Rework, Child: plan.ChildID, Template: plan.Template, Task: plan.Text, Status: op.Status,
		Selection: plan.SelectionText(), Budget: plan.BudgetText(), VersionNotes: plan.VersionNotes}
	if plan.Action == "continue" {
		state.Attempt = op.ID
	}
	if plan.Configuration != nil {
		state.Runtime = sessionstore.SelectionFromConfiguration(plan.Configuration.Runtime)
	}
	if handle, err := subagent.DecodeHandle(op); err == nil && handle.ParentID == parent {
		state.Finish, state.Approvals = handle.Finish, handle.Approvals
		state.Brief = handle.Brief
		state.Queue, state.Started, state.StartUsage = handle.QueuedAhead, handle.Started, handle.UsageAtStart
		state.Check = handle.Check
	}
	if remote, err := operation.DecodeRemoteJobState(op); err == nil {
		state.Message = remote.TerminalError
		if state.Message == "" && state.Finish == nil {
			state.Message = remote.TerminalResult
		}
	}
	if op.Denial != nil {
		state.Message = op.Denial.Error()
	}
	return state, true
}

func (c subagentCLI) children(ctx context.Context) ([]childState, error) {
	out, err := modelExchange(ctx, c.client.Extension, modelRequest{Action: "child.list", ID: c.parent})
	if err != nil {
		if out.Error == "session_unavailable" {
			err = &gateway.Error{Code: "not_found", Reason: fs.ErrNotExist.Error()}
		}
		return nil, fmt.Errorf("cannot reach this Session's Host: %w", err)
	}
	return out.Children, nil
}

func (c subagentCLI) child(ctx context.Context, handle string) (childState, error) {
	op, err := c.client.Operation(ctx, c.parent, operation.ID(handle))
	if err == nil {
		if state, ok := decodeChildState(c.parent, op); ok && state.Handle == op.ID {
			if !state.running() {
				out, e := modelExchange(ctx, c.client.Extension, modelRequest{Action: "child.list", ID: c.parent, Handle: op.ID})
				if e != nil {
					return childState{}, e
				}
				if len(out.Children) == 1 && out.Children[0].Rework != 0 {
					latest, e := c.client.Operation(ctx, c.parent, out.Children[0].Attempt)
					if e != nil {
						return childState{}, e
					}
					if current, ok := decodeChildState(c.parent, latest); ok && current.Handle == op.ID {
						current.inherit(state)
						return current, nil
					}
				}
			}
			return state, nil
		}
	} else {
		// A missing Session and a missing handle both use not_found on the
		// wire. Keep the CLI's distinct diagnostics without reading history.
		if errors.Is(err, fs.ErrNotExist) {
			_, err = c.client.Version(ctx, c.parent)
		}
		if err != nil {
			return childState{}, fmt.Errorf("cannot reach this Session's Host: %w", err)
		}
	}
	return childState{}, fmt.Errorf("this Session has no child %q; see %s subagent list --all", handle, c.name)
}

func (c subagentCLI) start(ctx context.Context, template, task string, brief subagent.BriefFields, runtime *subagent.RuntimeRequest, purposeID, workID string) error {
	version, err := c.client.Version(ctx, c.parent)
	if err != nil {
		return fmt.Errorf("cannot reach this Session's Host: %w", err)
	}
	if purposeID == "" && runtime != nil {
		fmt.Fprintln(c.out, subagent.UnscopedStartNotice)
	}
	input := inbox.ID("cli-start-" + uuid.New().String())
	if _, err = modelExchange(ctx, c.client.Extension, modelRequest{Action: "child.start", PurposeID: purposeID, WorkID: workID, ID: c.parent, Generation: version.Generation, InputID: input, Template: template, Task: task, Brief: brief, ChildRuntime: runtime}); err != nil {
		if purposeID != "" {
			return fmt.Errorf("could not start purpose %q: %w", purposeID, err)
		}
		return fmt.Errorf("could not start %q: %w", template, err)
	}
	if purposeID != "" {
		template = fmt.Sprintf("purpose %q", purposeID)
	}
	return c.startReceipt(ctx, template, subagent.StartOperationID(c.parent, input), c.child)
}

// A successful child.start accepts a single Operation. It may take longer
// than the CLI's wait for the Host to publish the launch checkpoint.
func (c subagentCLI) startReceipt(ctx context.Context, template string, handle operation.ID, lookup func(context.Context, string) (childState, error)) error {
	wait, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var child childState
	var err error
	for delay := 100 * time.Millisecond; wait.Err() == nil; delay = min(2*delay, time.Second) {
		next, readErr := lookup(wait, string(handle))
		// A final poll can race our own deadline. Preserve a confirmed ready
		// checkpoint in that case, never a missing or failed read.
		if child.Status == operation.StatusReady && err == nil && wait.Err() == context.DeadlineExceeded && errors.Is(readErr, context.DeadlineExceeded) {
			break
		}
		child, err = next, readErr
		if err == nil && (child.Brief != nil || child.Started || child.Queue != nil || !child.running() || child.Status == operation.StatusCanceling) {
			break
		}
		select {
		case <-wait.Done():
		case <-time.After(delay):
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("accepted %s as %s but could not verify its status: %w; check %s subagent show %s before retrying", template, handle, err, c.name, handle)
	}
	switch {
	case child.Status == operation.StatusFailed || child.Status == operation.StatusCanceled || child.Status == operation.StatusCanceling:
		reason := firstLine(child.Message)
		if reason == "" {
			reason = fmt.Sprintf("check %s subagent show %s", c.name, handle)
		}
		return fmt.Errorf("%s %s as %s: %s", child.Status, template, handle, reason)
	case child.Queue != nil && !child.Started:
		fmt.Fprintf(c.out, "Queued %s as %s (%d ahead).\n", template, handle, *child.Queue)
	case child.running() && !child.Started && child.Brief == nil:
		_, err = fmt.Fprintf(c.out, "Accepted %s as %s. Start pending. Do not submit again. Check with %s subagent show %s\n", template, handle, c.name, handle)
		return err
	default:
		fmt.Fprintf(c.out, "Started %s as %s.\n", template, handle)
	}
	fmt.Fprintf(c.out, "Provider / model / effort: %s\nBudget: %s\n", child.Selection, child.Budget)
	for _, line := range child.versionNoteLines() {
		fmt.Fprintln(c.out, line)
	}
	if len(child.StartUsage) == 0 {
		fmt.Fprintln(c.out, "Session tree usage unknown")
	}
	for _, line := range child.StartUsage {
		fmt.Fprintln(c.out, line)
	}
	if child.running() {
		fmt.Fprintln(c.out, "End your turn to receive the completion report.")
	}
	if child.Brief != nil {
		fmt.Fprintln(c.out, child.Brief.Render(child.Task))
	}
	return nil
}

func (c subagentCLI) sendParent(ctx context.Context, message string, progress bool) error {
	version, err := c.client.Version(ctx, c.parent)
	if err != nil {
		return err
	}
	id := inbox.ID("cli-parent-" + uuid.New().String())
	if _, err = modelExchange(ctx, c.client.Extension, modelRequest{Action: "child.send-parent", ID: c.parent, Generation: version.Generation, InputID: id, Task: message, Progress: progress}); err != nil {
		return err
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		op, err := c.client.Operation(ctx, c.parent, operation.ID(id))
		if errors.Is(err, fs.ErrNotExist) {
			_, err = c.client.Version(ctx, c.parent)
		}
		if err != nil {
			return err
		}
		switch op.Status {
		case operation.StatusCompleted:
			state, err := operation.DecodeRemoteJobState(op)
			if err != nil {
				return err
			}
			var receipt subagent.ParentMessageReceipt
			if json.Unmarshal(state.Handle, &receipt) == nil && receipt.Answer != "" {
				fmt.Fprintln(c.out, receipt.Answer)
			} else {
				fmt.Fprintln(c.out, "Message sent to parent.")
			}
			return nil
		case operation.StatusFailed, operation.StatusCanceled:
			state, _ := operation.DecodeRemoteJobState(op)
			return fmt.Errorf("SendParent %s: %s", op.Status, state.TerminalError)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// wait returns when a watched child finishes or asks for approval, or when
// timeout passes. Without handles it watches every running child.
func (c subagentCLI) wait(ctx context.Context, handles []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	watched := map[operation.ID]bool{}
	for _, h := range handles {
		watched[operation.ID(h)] = true
	}
	seen := map[string]bool{}
	first := true
	for {
		children, err := c.children(ctx)
		if err != nil {
			return err
		}
		var selected []childState
		for _, child := range children {
			if len(handles) == 0 && first && child.running() {
				watched[child.Handle] = true
			}
			if watched[child.Handle] {
				selected = append(selected, child)
			}
		}
		if len(handles) > 0 && len(selected) != len(handles) {
			return fmt.Errorf("this Session has no child among %s; see %s subagent list --all", strings.Join(handles, " "), c.name)
		}
		if first && len(selected) == 0 {
			// Nothing runs anymore: report the latest child in full, which a
			// wait right after a quick child's start is about.
			fmt.Fprintln(c.out, "No running children.")
			c.loadUsage(ctx, children)
			for i, child := range children {
				if i == len(children)-1 {
					child.report(c.out, c.name, false)
				} else {
					child.summary(c.out)
				}
			}
			return nil
		}
		first = false
		ready := false
		for _, child := range selected {
			if !child.running() {
				ready = true
			}
			for _, a := range child.Approvals {
				if !seen[string(child.Handle)+"\x00"+a.ID] {
					seen[string(child.Handle)+"\x00"+a.ID] = true
					ready = true
				}
			}
		}
		if ready || !time.Now().Before(deadline) {
			c.loadUsage(ctx, selected)
			for _, child := range selected {
				child.report(c.out, c.name, false)
			}
			if !ready {
				queued := slices.ContainsFunc(selected, func(child childState) bool { return child.displayStatus() == "queued" })
				if queued {
					fmt.Fprintln(c.out, "Still waiting for children. End your turn to receive completion notices.")
				} else {
					fmt.Fprintln(c.out, "Still running. End your turn; completion will be sent as a message.")
				}
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (c subagentCLI) control(ctx context.Context, action, handle string, request viewer.ControlRequest) error {
	version, err := c.client.Version(ctx, c.parent)
	if err != nil {
		return fmt.Errorf("cannot reach this Session's Host: %w", err)
	}
	child, err := c.child(ctx, handle)
	if err != nil {
		return err
	}
	if action == "send" && !child.running() {
		fmt.Fprintln(c.out, subagent.EndedMessage(child.Handle, child.Status))
		return nil
	}
	request.ParentID, request.ParentGeneration = c.parent, version.Generation
	request.OperationID, request.ChildID = child.Handle, child.Child
	request.InputID = inbox.ID("cli-" + action + "-" + uuid.New().String())
	remote := viewer.Remote{ParentID: c.parent, Call: c.client.Extension}
	switch action {
	case "continue":
		_, err = modelExchange(ctx, c.client.Extension, modelRequest{Action: "child.continue", ID: c.parent, Generation: version.Generation, InputID: request.InputID, Handle: child.Handle, Task: request.Text})
	case "review":
		_, err = remote.ReviewChild(ctx, request)
	case "send":
		_, err = remote.SteerChild(ctx, request)
	case "cancel":
		_, err = remote.CancelChild(ctx, request)
	case "approve":
		if !slices.ContainsFunc(child.Approvals, func(a subagent.Approval) bool { return a.ID == request.Request }) {
			return fmt.Errorf("%s is not waiting for request %q", handle, request.Request)
		}
		_, err = remote.ApproveChild(ctx, request)
	}
	if err != nil {
		return fmt.Errorf("could not %s %s: %w", action, handle, err)
	}
	switch {
	case action == "review":
		fmt.Fprintf(c.out, "Recorded %s review for %s.\n", request.Review, handle)
	case action == "approve" && request.Allow:
		fmt.Fprintf(c.out, "Allowed request %s of %s.\n", request.Request, handle)
	case action == "approve":
		fmt.Fprintf(c.out, "Denied request %s of %s.\n", request.Request, handle)
	case action == "continue":
		fmt.Fprintf(c.out, "Continued %s (rework %d). End your turn to receive the completion report.\n", handle, child.Rework+1)
	case action == "send":
		fmt.Fprintf(c.out, "Sent to %s.\n", handle)
	default:
		fmt.Fprintf(c.out, "Canceled %s.\n", handle)
	}
	return nil
}

func (s childState) label() string {
	label := s.Template
	if s.Runtime != nil {
		label += " (" + s.Runtime.Model
		if s.Runtime.Effort != "" {
			label += " " + string(s.Runtime.Effort)
		}
		label += ")"
	}
	return label
}

func (c subagentCLI) loadUsage(ctx context.Context, children []childState) {
	if len(children) == 0 {
		return
	}
	report, err := (viewer.Remote{ParentID: c.parent, Call: c.client.Extension}).UsageTree(ctx, time.Hour)
	if err != nil {
		return
	}
	byHandle := make(map[operation.ID]*subagent.SessionUsage, len(report.TopChildren))
	for i := range report.TopChildren {
		row := &report.TopChildren[i]
		byHandle[row.Handle] = row
	}
	for i := range children {
		children[i].ledger = byHandle[children[i].Handle]
	}
}

func (s childState) displayStatus() string {
	if s.running() && s.Status != operation.StatusCanceling {
		if s.Queue != nil && !s.Started || s.ledger != nil && s.ledger.State == "queued" {
			return "queued"
		}
	}
	return string(s.Status)
}

func (s childState) usageText() string {
	if s.ledger == nil {
		return fmt.Sprintf("calls unknown / budget %s · charge unknown", s.Budget)
	}
	return s.ledger.UsageText()
}

func (s childState) summary(out io.Writer) {
	line := fmt.Sprintf("%s  %s  %s", s.Handle, s.label(), s.displayStatus())
	switch {
	case len(s.Approvals) > 0:
		line += fmt.Sprintf("  waiting for %d approval(s)", len(s.Approvals))
	case s.Finish != nil:
		line += "  " + firstLine(s.Finish.Result.Summary)
	case s.Message != "":
		line += "  " + firstLine(s.Message)
	}
	fmt.Fprintln(out, line+"  "+s.usageText())
}

func (s childState) report(out io.Writer, name string, includeTask bool) {
	fmt.Fprintf(out, "== %s  %s  %s\n", s.Handle, s.label(), s.displayStatus())
	fmt.Fprintln(out, s.usageText())
	if s.Rework > 0 {
		fmt.Fprintf(out, "rework: %d\n", s.Rework)
	}
	if includeTask {
		if s.Brief != nil {
			fmt.Fprintln(out, s.Brief.Render(s.Task))
		} else {
			fmt.Fprintf(out, "task: %s\n", s.Task)
		}
	}
	for _, a := range s.Approvals {
		fmt.Fprintf(out, "approval needed: request %s: %s %s\n  answer: %s subagent approve %s %s allow|deny\n", a.ID, a.Tool, a.Scope, name, s.Handle, a.ID)
	}
	s.checkReport(out)
	if s.Finish != nil {
		r := s.Finish.Result
		fmt.Fprintf(out, "result: %s\nsummary: %s\n", r.Status, r.Summary)
		list := func(name string, items []string) {
			if len(items) == 0 {
				fmt.Fprintf(out, "%s: none\n", name)
				return
			}
			fmt.Fprintf(out, "%s:\n", name)
			for _, item := range items {
				fmt.Fprintf(out, "  - %s\n", item)
			}
		}
		list("changed files", r.ChangedFiles)
		list("tests", r.Tests)
		list("blockers", r.Blockers)
	} else if s.Message != "" && !s.running() {
		fmt.Fprintf(out, "%s\n", s.Message)
	}
}

// checkReport shows what the harness found when the child ended. The report
// keeps the end of the check's output, so a failure can be read without the
// full log the child kept.
func (s childState) checkReport(out io.Writer) {
	check := s.Check
	if check == nil {
		return
	}
	state := "failed"
	switch {
	case check.Passed:
		state = "passed"
	case check.NotRun != "":
		state = "not run"
	}
	fmt.Fprintf(out, "machine check: %s\n", state)
	if check.NotRun != "" {
		fmt.Fprintf(out, "  reason: %s\n", check.NotRun)
	}
	if check.Command != "" {
		fmt.Fprintf(out, "  command: %s\n", check.Command)
	}
	if check.NotRun == "" {
		fmt.Fprintf(out, "  exit: %d\n  time: %.1fs\n", check.Exit, check.Duration.Seconds())
	}
	list := func(name string, items []string) {
		if len(items) == 0 {
			fmt.Fprintf(out, "  %s: none\n", name)
			return
		}
		fmt.Fprintf(out, "  %s:\n", name)
		for _, item := range items {
			fmt.Fprintf(out, "    - %s\n", item)
		}
	}
	list("commits", check.Commits)
	list("changed files", check.Changed)
	list("reasons", check.Reasons)
	if check.OutputTail != "" {
		fmt.Fprintln(out, "  output:")
		for line := range strings.Lines(check.OutputTail) {
			fmt.Fprintf(out, "    %s", line)
		}
	}
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if len(line) > 160 {
		end := 157
		for !utf8.RuneStart(line[end]) {
			end--
		}
		line = line[:end] + "..."
	}
	return line
}

// claudeSubagents tells the Claude route how its Bash reaches this Host's
// children: this executable's subagent command and the gateway socket, and
// access to role settings when modelFile is set.
func claudeSubagents(templates map[string]subagent.Template, socket, modelFile string) (claudeagent.SubagentCLI, error) {
	binary, err := os.Executable()
	if err != nil {
		return claudeagent.SubagentCLI{}, err
	}
	if binary, err = filepath.Abs(binary); err != nil {
		return claudeagent.SubagentCLI{}, err
	}
	if home, err := os.UserHomeDir(); err == nil {
		binary = subagentCLIPath(binary, home)
	}
	if socket, err = filepath.Abs(socket); err != nil {
		return claudeagent.SubagentCLI{}, err
	}
	names := slices.Sorted(maps.Keys(templates))
	cli := claudeagent.SubagentCLI{Socket: socket, Templates: names, ContextCommand: binary}
	if len(templates) > 0 {
		cli.Binary = binary
	}
	if modelFile != "" {
		cli.SettingsCommand = binary
	}
	if lead, ok := templates["lead"]; ok && lead.Default != nil {
		cli.LeadModel, cli.LeadEffort = lead.Default.Model, string(lead.Default.Effort)
	}
	return cli, nil
}

func subagentCLIPath(binary, home string) string {
	// Only kit installations use the kit's launcher. A source build must keep
	// its own CLI rather than pick up an unrelated installed executable.
	root := filepath.Join(home, ".local", "opt", "unreal-agent-pilot") + string(filepath.Separator)
	if strings.HasPrefix(binary, root) {
		stable := filepath.Join(home, ".local", "bin", "unreal-agent")
		if info, err := os.Stat(stable); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return stable
		}
	}
	return binary
}
