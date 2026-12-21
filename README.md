# Unreal Agent

**Language:** English | [日本語](docs/ja/README.md)

Unreal Agent is a terminal coding agent. Use Claude Code, ChatGPT (Codex), GitHub Copilot, OpenCode Go or an API connection in one installation. Each role can use its own model.

This personal-use fork of [unreallabsai/unreal-agent](https://github.com/unreallabsai/unreal-agent) keeps Unreal’s background Host, Sessions and canonical Operations.

## Key Characteristics

- **Choose a connection.** `/login` starts an official CLI sign-in or lets you configure a key. `/model` selects a connection, a model and any supported effort or Fast setting.
- **Control delegation.** Rank candidates by purpose, choose parents and set concurrency limits. Automatic switching is off by default. Only candidates you explicitly approve can receive work as alternatives. They can use another account’s quota or incur separate API charges.
- **Persistent background sessions:** A background Host process owns the conversation history. Detaching from the terminal (`Ctrl+D`) leaves your Session running so you can reattach at any time.

## Quick Start

1. **Install the common kit** following the [installation guide](docs/install.md). You can set up a connection later.
2. **Start a Session** from the project directory.
   ```bash
   unreal development
   ```
   Enter `y` if prompted to create a new Session.
3. **Select a connection and permissions.**
   - Use `/login` for setup and `/model` to choose a model. See [sign-in and compatible services](docs/connections.md).
   - Run `/permissions` to select `Read Only`, `Ask for Approval`, or `Full Access`.
4. **Send a task.** Type a prompt and press `Enter`. Press `Ctrl+D` to detach. Run `unreal development` again to reconnect.

Open `/usage` to inspect reported allowances and charges. Use `/analyze` to compare model activity, context rebuilds and cache use. See [usage](docs/usage.md) for Session lookup from other folders and the `ucd` shell helper.

> **Note:** On terminals 120 columns or wider, Unreal opens in **Split** view (Chat on the left, live agent/tool cards on the right). Narrower terminals open in **Chat** view.
>
> **Security Note:** `Full Access` skips per-operation approval prompts inside Unreal, but it is **not** an OS sandbox. Run Unreal inside a container or VM if you need operating-system isolation.

## Documentation

### User Guides

| Document | Topics Covered |
| --- | --- |
| [Installation](docs/install.md) | System requirements, login setup, kit installation, Docker Sandbox transfer, and updates |
| [Usage](docs/usage.md) | Session lookup, TUI views, keyboard shortcuts, copy/export, stopping/resuming, and sub-agents |
| [Connections](docs/connections.md) · [Providers](docs/providers.md) | Official CLI logins, API keys, compatible endpoints and catalog refresh |
| [Orchestration](docs/orchestration.md) | Model priorities, alternative approvals, parallel work and review groups |
| [External storage](docs/cold-archive.md) | Export and restore encrypted records of finished children |
| [Permissions](docs/permissions.md) | Permission modes, approval prompts, persistence across restarts, and filesystem boundaries |
| [Mobile Bridge](docs/mobile.md) | Local and Tailscale bridge, QR pairing, device tokens, and Linux/macOS autostart setup |
| [Troubleshooting](docs/troubleshooting.md) | Fixing login expiration, startup issues, missing models, reconnecting, logs, and `/analyze` |

### Developer & Architecture Guides

| Document | Topics Covered |
| --- | --- |
| [Contributing](CONTRIBUTING.md) | Build prerequisites, test workflow, `make prepush`, and architectural invariants |
| [Architecture](docs/architecture.md) | Host/Session ownership, Operation execution pipeline, provider routing, and native launcher flags |
| [Context and instructions](docs/context.md) · [Three layers](docs/context-3layer.md) | Request windows, state, evidence and cache measurements |
| [Session recovery](docs/session-restore.md) · [Local archive](docs/settled-child-archive.md) | Checkpoints and local child records |
| [Tools & File Mutation](docs/tools.md) | Native file tools, Tree-sitter AST search/edit, and atomic file mutation guarantees |
| [Distribution](docs/distribution.md) | Building snapshots and common kits, GoReleaser setup, CI/Release workflows, and release verification |
| [TUI Design Specification](docs/design/UNREAL_AGENT_TUI_DESIGN.md) | Complete visual, layout, responsive, and state specification for the terminal UI |
| [Headless Runner](cmd/unreal-agent-runner/README.md) | Running single prompts or JSON requests with JSONL output for evaluation |
| [Harbor Adapter](benchmarks/harbor/README.md) | Running Harbor and Terminal-Bench evaluations |
