# Usage

**Language:** English | [日本語](ja/usage.md)

This guide covers daily usage with the **installed common-kit `unreal` command**. (For flags on the source-built binary, see [Architecture — Native launcher](architecture.md#native-launcher).)

---

## Starting and Finding Sessions

A **Session** is a persistent conversation tied to a workspace (your Git worktree root, or the current directory outside Git).

1. Open Bash in your project directory and run:
   ```bash
   unreal development
   ```
2. If no Session named `development` exists yet, enter `y` to create it.
3. Later, run `unreal development` from **any directory** to reconnect to that Session.

### CLI Commands

| Command | What It Does |
| --- | --- |
| `unreal` | Lists existing main Sessions (newest first) so you can pick one by number |
| `unreal <name>` | Attaches to `<name>` from any directory; the Session runs in the workspace where it was created (offers to create it in the current workspace when no Session has that name) |
| `unreal --where <name>` | Prints the workspace directory path for Session `<name>` |
| `ucd <name>` | Changes your current Bash directory (`cd`) to Session `<name>`'s workspace |
| `unreal --workspace-info` | Prints Workspace, Config, State, and Socket for the current workspace |
| `unreal --readme` | Displays the README bundled inside the installed kit |

> **Notes:**
> - Running bare `unreal` without a name only lists existing Sessions; it never creates a new one.
> - **A Session name refers to exactly one Session.** Names never coexist: calling a name from any directory works in that Session's original workspace, and a new Session cannot take a name that is already used (not even with `--instance`).
> - One workspace keeps one instance: kit updates and provider settings changes reuse it.
> - If an older version left several Sessions with one name, opening it prints a warning and a list (Enter opens the newest one with a running Host). Retire the extra ones with `unreal --archive-session <name> --workspace <path>` (add `--instance` when one workspace has several); records are kept, and a retired name can be used for a new Session.
> - Advanced flags `--instance` and `--config` target an explicit operator instance in the current workspace and bypass global Session lookup; they still refuse a name used by another Session.

---

## Working in the Terminal (TUI)

### Basic Workflow

1. **Slash commands:** Type `/` to open the command menu. Use `Up`/`Down` to navigate, `Tab` to autocomplete, and `Enter` to select.
2. **Choose model & permissions:**
   - `/login` — [Sign in, update managed keys or add a compatible service](connections.md).
   - `/model` — Select the connection, model and supported effort, or open [orchestration settings](orchestration.md).
   - `/display` — Change model names, connection markers and Split layout.
   - `/permissions` — Review pending actions or change permission mode.
3. **Send tasks:** Type your message and press `Enter`.
4. **Navigate:** Use `Page Up` / `Page Down` (or mouse wheel) to scroll history. Run `/help` at any time to view commands and shortcuts.

### Views (`/view`)

- **Split (default on terminals ≥120 columns):** Shows **Chat** on the left and the **Work pane** (live main/child agent cards) on the right. Automatically switches to Chat if you narrow the window below 120 columns.
- **Chat:** Focuses on the conversation. Children appear in a compact 1-line dock above the input bar at every width. The right Work pane is reserved for Split.
- **Orchestration:** Uses the full main area to display agent cards and progress beads. Scroll with `Page Up` / `Page Down`.

The terminal tab is titled `[N]<Session>` (for example `[12]jh`), where N counts the main agent and every working child and grandchild. On exit the TUI restores the previous title; Windows Terminal has no title stack, so there the TUI clears its title and the tab returns to Windows Terminal's own title. Under tmux, turn on `set-titles` (`set-titles-string '#T'` shows this title alone).

### Footer Gauges

The bottom bar holds the last completed reply while the next answer streams or runs tools. It updates the three metrics together. Unknown readings show `—`. On narrow screens the numbers take priority over charts and labels.

- **Cache hit (`キャッシュヒット`)** divides the cached input by all input for that reply, including tool rounds. Incomplete cache counters leave the rate unknown.
- **Speed (`速度`)** divides measured output tokens by measured generation time in seconds. A `~` prefix indicates client-clock timing. Tool execution and approval waits are excluded. The bars show up to eight completed replies.
- **Context (`コンテキスト`)** shows input tokens for the final model request and the model window if known, for example `394k/1m`.

Use **`/usage`** for remaining subscription allowances observed across the Session tree, including archived children and live subscription observations shared through `subscription-usage.json` in the shared state directory, and today's charges and hourly spending rate where reported. Per-Session token usage stays isolated to the Session tree. Use `PgUp` and `PgDn` to page through the panel and `Esc` to close. Open **Subscription usage** in `/analyze` for reset and observation times. Keyboard shortcuts are available through `/help` while composing.

After signing in again to ChatGPT, Claude or GitHub Copilot through `/login`, the allowance for that provider appears on the next observation. Past Session token counts remain intact. If you change accounts outside Unreal, check the observation time.

---

## Inspecting Session usage

From a Session shell, run `unreal-agent usage`. Add `--since 30m` for a custom recent window or `--json` for a supervisor script. The ledger includes the caller and all descendants, including archived children. It reports total, 10-minute and 60-minute calls and token counters, provider/model and role breakdowns, top children, charges and allowance forecasts when observed. A partial total includes only available records. Unreported charges remain unknown.

To inspect an offline copy, pass `--session-directory PATH --session ID` together. Point to its `sessions/` directory with `sessions-archive/` beside it. This reads the logs without opening a Host or writing to the copy.

### Inspecting main switches and team usage

Open **Layers** in `/analyze` for team, main and descendant token totals. Use `[` and `]` to browse applied intervals and `0` to follow the current main. A selected historical interval stays pinned when the main changes. Press `G` to combine identical provider, model, effort and Fast settings, or `W` to inspect delegated jobs and attempts. Press the same key again to return.

A → B → A produces three intervals. Saving preferences, queuing a change or resuming the same configuration leaves the current interval intact. If A orders a job and B later accepts it, the order belongs to A and the acceptance belongs to B. Usage belongs to each executor once. The display distinguishes no observations, unknown intervals and missing counters. Team totals exclude inherited fork history.

### Exporting data for comparisons

Choose **Research JSON** or **CSV** under **Export** in `/analyze`. The original **JSON** and **Markdown** reports remain separate. In CSV, `record` identifies the row type and `metadata_json` carries that row's details.

| CSV record | Interpretation |
| --- | --- |
| `report`, `actor` | Schema, analyzer build, observation time and coverage, executor, parent, purpose, settings revision and totals |
| `interval` | Interval ID, application sequence, provider, model, effort, Fast, start and end |
| `execution`, `inherited` | Reconciled usage and source for each executor. Sum token columns on `execution` rows only. Fork history is marked `inherited` |
| `input`, `attempt`, `judgment`, `decision` | Join inputs, attempts, assessments and decision evidence by ID. Completion and acceptance are separate events |
| `delay` | Observed waits and retries. Parallel waits may overlap, so their sum can exceed elapsed time |

Input includes cache reads and writes. Output includes reasoning. A CLI total may cover multiple calls. Blank token cells mean unavailable counters, and `Partial` signals incomplete coverage. Consult `/usage` for reported charges and subscription allowances.

The two comparison formats omit message bodies, commands, endpoint URLs and credentials. They use consistent pseudonyms for Session names and custom connections. Pseudonyms, model names, timestamps and usage can still link records across exports. Review the data before sharing.

## Native File Tools

Providers with Unreal's native tools can read several files and line ranges in one `read` call. Prefer one batch for the evidence needed for the current step. Each file returns its own status and whole-file revision. Ranges are 1-based. Omitting `ranges` reads the file from line 1 within the shared output budget. The single-file `path`, `start_line`, and `lines` arguments still work.

```json
{"files":[{"path":"main.go","ranges":[{"start_line":20,"lines":40},{"start_line":120,"lines":25}]},{"path":"config.go","ranges":[{"lines":50}]}],"max_bytes":24000}
```

Set `context_lines` on `grep` to get surrounding lines in the same response as each match. `before` and `after` list preceding and following lines in file order.

```json
{"path":".","glob":"**/*.go","pattern":"func build","context_lines":5}
```

Each call shares one `max_bytes` allowance across its results. The default is 16 KiB and the maximum is 64 KiB. When `truncated` is true, the call stopped at its output limit. The receipt's `locator` can retrieve the bounded result from L3 after the context window excerpts it. [Three-layer evidence reads](context-3layer.md)

## Keyboard Shortcuts & Text Input

| Key / Action | Effect |
| --- | --- |
| `Enter` | In chat, send a message or run a slash command. In a question’s reply field, insert a newline. |
| `Ctrl+Enter` or `Ctrl+J` | Send a message or submit an answer |
| `Shift+Enter` or `Alt+Enter` | Insert a newline (if supported by your terminal) |
| `\` at end of line + `Enter` | Insert a newline (works in all terminals) |
| `@` | Search and insert workspace file paths |
| `Ctrl+A` | Select all text in the input box |
| Type / Paste while selected | Replace selected text |
| `Backspace` / `Delete` while selected | Clear selected text |
| `Esc` or Arrow keys | Clear selection |
| `Home` / `End` | Move to start / end of input (or top / bottom of chat when input is empty) |
| `Page Up` / `Page Down` | Scroll conversation or Orchestration cards |
| `Ctrl+D` | Detach from TUI (Session keeps running in the background) |
| `Ctrl+O` | Toggle per-line tool call details in the conversation |
| `Ctrl+C` | Cancel pending submission wait; otherwise stop the Session |

### Pasting and File Drop

- **Multiline paste:** Long pastes collapse into `[Pasted text #1 +N lines]` in the input box and never auto-submit until you press `Enter`.
- **[Desktop terminal](../scripts/desktop/README.md)** — On your PC, run `npm ci --ignore-scripts` in `scripts/desktop`, then `node desktop.cjs SSH_ALIAS SESSION`. Drop a file into that window to attach it to a draft. Press Enter to submit. Select a workspace file with `@` and press Ctrl+S to download it. Click HTTP or HTTPS links to open them on the PC.

- **Windows Sandbox file drop:** You can copy [`scripts/windows/sandbox-drop.cmd`](../scripts/windows/sandbox-drop.cmd) into your Windows `SendTo` folder and rename it to `<sandbox-name>.cmd` (e.g., `development.cmd`). Dropping files onto it copies them into `/home/agent/drop/` inside the Sandbox and places their paths on your clipboard.

---

## Copying and Exporting Conversations

### Copy to Clipboard (`/copy`)

- `/copy` — Choose **すべて** for the full conversation or use ↑↓ to pick messages. Press `Space` to select several, `Enter` to copy or `L` for the latest public reply. The picker loads earlier pages as needed.
- `/copy last` — Copies the latest public agent response.
- `/copy all` — Copies the entire public conversation as Markdown.

> **Note:** `/copy` uses the OSC 52 terminal escape sequence. If your terminal or multiplexer (`tmux`/`ssh`) blocks OSC 52 clipboard writes, use `/export` instead.

### Export to Markdown File (`/export`)

- `/export` — Opens a menu to export the **Latest response**, **Full conversation**, or **Choose a response**.
- Direct shortcuts: `/export last`, `/export all`, `/export pick`.
- Files are written to `${XDG_STATE_HOME:-$HOME/.local/state}/unreal-agent/exports` and the exact path is printed in the TUI.

Both `/copy` and `/export` read from the complete canonical history (even messages scrolled off-screen) and omit internal reasoning, compaction markers, and routine background child traffic. Opening the picker starts with the newest page. For context beyond the public transcript, [look up original evidence](context-3layer.md) or [restore an externally stored child](cold-archive.md).

---

## Stopping, Detaching, and Resuming

### Stopping Work (`/stop`)

Running `/stop` opens a menu with four scopes (**Main agent** is focused by default):

| Option | Shortcut Command | What It Stops |
| --- | --- | --- |
| **Sub-agents** | `/stop sub` | Cancels all running child agents; main agent continues |
| **Main agent** | `/stop main` | Interrupts the main agent's current turn; children continue |
| **Main agent and sub-agents** | `/stop main+sub` | Interrupts the main agent and cancels all children |
| **Session** | `/stop session` | Stops the entire Session (resume later with `/resume`) |

### Detaching and Resuming

- **Detach (`Ctrl+D` or `/detach`):** Closes the terminal UI while the Session continues running in the background.
- **Resume (`/resume` or `unreal <name>`):** Resumes a stopped Session and restores your last selected permission mode. If the previous provider is unavailable, switch providers with `/model` first and then run `/resume`.
- **Retry (`/retry`):** If a message submission fails or times out with an uncertain state, `/retry` safely resends it using the original submission ID so it is never duplicated.

---

## Delegated Background Work (Child Agents)

The main agent can delegate implementation or research to Unreal children using templates such as `lead`, `worker-*`, and `collector`. Claude Code calls `SubagentStart` through Bash with `unreal-agent subagent start`. The built-in `Agent` and `Task` tools are disabled. A Claude child sends questions with `unreal-agent subagent send-parent` and delivers its final reply as the completion report.

For a single start, add `--model deepseek-v4.1-flash --effort max`. Add `--provider opencode-go` to choose that connection explicitly. Use `subagent model set` to save role choices for the calling Session and its future delegation. See [Choosing subagent models](providers.md#choosing-subagent-models).

- **Automatic wake-up.** User input, a child completion notice, or a forwarded question or approval wakes an idle parent, including after a failed parent model turn. During a usage-limit wait, the parent picks up queued reports when the wait ends. Ready and progress notifications stay quiet.
- **Compact chat display:** Messages from child agents (questions, progress, completion notices) are folded into a single summary line (`┄ 裏の作業 ...`). The main agent's own tool runs (Bash, Read, Edit, ...) count in that line too. The chat keeps the main agent's text and its child dispatches, including those in turns that a child's message started.
- **Questions for you** appear in the center. Select an option or type a reply and press Ctrl+Enter to send it. Press Enter to insert a newline in the reply field. If your terminal cannot send Ctrl+Enter, use Ctrl+J instead. Esc lets you work on other messages without answering. Click the count in the header or press F8 to return. If several requests are waiting, pick one from the list. Answering a question does not grant execution permission.
- **Approvals:** Child tool requests follow the parent Session's permission mode and are mediated by the parent agent. See [Providers — Delegated GPT work](providers.md#delegated-gpt-work) and [Permissions](permissions.md).

### Delegation brief

`SubagentStart` accepts an optional `brief` with `title`, `purpose`, `inputs`, `outputs`, `verification`, `acceptance_criteria`, and `budget_steps`. The Bash command accepts the same fields.

```bash
unreal-agent subagent start --template lead --title 'Check report totals' \
  --purpose 'Decide whether to accept the report' --inputs 'report.json' \
  --outputs 'A list of discrepancies' --verification 'Recompute the totals' \
  --acceptance-criteria 'Cite each discrepancy and its source' --budget-steps 40 --task 'Use the current fixture.'
```

Free-text `task`, `--task`, and a quoted heredoc still work. Omitted fields appear as `未指定/unspecified`. The harness adds the absolute work root and any differing process working directory, the selected permission mode and configured write scope, `TMPDIR`, restrictions from the settings and explicit instructions, the report format, certainty labels with sources, and a next-action placeholder. An explicitly labelled `Prohibitions: …` line from the task or acceptance criteria is reproduced in the brief. The child receives the same text shown in the start preview and in `subagent show HANDLE --task`.

A child can ask `SendParent` for the exact value of one field using `brief <field>`, such as `brief root` or `brief verification`. The tool returns the stored value when present. Other questions go to the parent unchanged. The ended notice includes the full recorded completion report. The parent reviews the evidence and decides whether to accept.

`/analyze` → **Overview** shows measured handled and forwarded counts per routing rule. It labels the estimated parent wakeups saved as an upper bound from brief replies, since multiple messages can share a parent turn.

### Budgets, notices and queued children

`--budget-steps N` sets the expected model calls across the child and its descendants. Omit it or use zero for no budget. Start reports the provider, model, effort, budget and usage by provider. It includes the caller and unchanged, already counted descendants. A `partial` label means some history is missing from this snapshot. Use `unreal-agent usage` for the full ledger. The child is asked to tell the parent before exceeding the budget.

If the CLI confirms acceptance but is still waiting for the launch checkpoint after 15 seconds, it prints `Start pending`. Check the existing ID with `subagent show` instead of submitting the task again.

At 80%, the child receives a notice. At 100% and each further 50 percentage points of the original budget, the parent receives a waking notice with the subtree call count and provider breakdown. Without a budget, 250, 500, 1,000 and each further doubling are reported as quiet progress in the parent’s next request. Notices are recorded so each threshold is delivered once across restarts. The model or operator decides whether to continue, stop or split the work.

`subagent list`, `show` and `wait` report each child’s subtree calls, budget, charge and state. Native callers use `SubagentStart` with `action` set to `list`, `show` or `wait`, and `template` set to a name or `"*"`. Pass `handle` for `show`, and optionally for `wait`. `list` accepts `all: true` for ended children.

When [the concurrency limit](install.md#limiting-concurrent-children) is set and the tree has no free slot, the start returns a queued handle and its initial position. The tree takes queued starts in order as slots free up. Queued handles work with `list`, `show`, `wait` and `cancel`, and the queue is restored when the Host reopens the Session. Running parents below the root also occupy slots, including while waiting for their children.
