# Mobile Bridge (`unreal-agent mobile`)

**Language:** English | [日本語](ja/mobile.md)

`unreal-agent mobile` (wrapped as `unreal-mobile`) runs a local HTTP/SSE bridge for mobile clients on Linux and macOS. It lists existing Sessions, attaches to or resumes their background Hosts, streams chat display, orchestration state, usage statistics, and notifications, and forwards input, commands, and permission decisions through the Host's canonical gateway.

## Commands

```bash
unreal-mobile [--port <n>] [--tailscale <name>]
unreal-mobile pair [--url <URL>]
unreal-mobile devices
unreal-mobile revoke <id>
unreal-mobile setup [--name <name>] [--port <n>]
unreal-mobile uninstall
```

- **Loopback serve:** `unreal-mobile` listens on `127.0.0.1` (`--port` defaults to `8787`; pass `0` for an ephemeral port).
- **Tailnet serve (`--tailscale <name>`):** joins your Tailscale tailnet via `tsnet` and serves HTTPS over the tailnet alongside the loopback listener. On first run it prints the Tailscale login URL once.
- **Pairing (`pair`, `devices`, `revoke`):** `unreal-mobile pair` generates a 10-minute pairing code (and prints a terminal QR code when `--url` or a saved tailnet URL is available). Paired clients authenticate with a bearer device token stored privately under `~/.local/state/unreal-agent-mobile/`. Use `devices` to list paired devices and `revoke <id>` to revoke access.

## Autostart Setup (`setup` / `uninstall`)

Both Linux and macOS support background registration over Tailscale:

- **Linux (`systemd --user`):**
  ```bash
  unreal-mobile setup [--name unreal-agent] [--port 8787]
  unreal-mobile uninstall
  ```
  Verifies `loginctl` linger, joins the tailnet to learn the URL, writes `~/.config/systemd/user/unreal-agent-mobile.service`, enables and starts it, and prints a 10-minute pairing code.
- **macOS (`launchd`):**
  ```bash
  unreal-mobile setup [--name unreal-agent-mac] [--port 8788]
  unreal-mobile uninstall
  ```
  Joins the tailnet to learn the URL, writes `~/Library/LaunchAgents/unreal-agent-mobile.plist`, loads it via `launchctl`, and prints a 10-minute pairing code. Logs go to `~/Library/Logs/unreal-agent-mobile.log`.

`uninstall` stops and removes the service registration while keeping Tailscale state and paired devices intact.

## Session Layouts and Boundaries

- **Linux:** discovers Sessions from the common development kit layout (`~/.config/unreal-agent-common/` and `~/.local/state/unreal-agent-common/`).
- **macOS:** discovers Sessions from the Mac `folders` layout (`~/.config/unreal-agent/` and `~/.local/state/unreal-agent/`).
- **Host ownership preserved:** the bridge never creates new Sessions, never stops or restarts a running Host whose configuration does not match, and forwards every approval, permission mode change, input, and command through the Host's canonical gateway.

## Using a PC and a mobile device together

- A paired device can read and operate the sessions the bridge discovers. On Linux the bridge skips sessions archived in the common kit. It resumes a session with the same shared credentials, model settings and subscription usage as the PC.
- Viewing a session leaves PC approvals available. If another device acts first, check the updated card before deciding again. Clients should return the card's `generation` and `revision` with `allow`. An older client can send just `allow` when the bridge can identify the original card and it has not changed.
- Pickers and pending retries belong to one device and session. The bridge keeps up to 16 pending retries in memory per device and session. With multiple pending actions, `/retry` opens a picker. Stop requests expire on a session restart. Revoking a device closes its streams and discards its pickers and pending retries.
- The orchestration stream supplies `parentId` for children and grandchildren. The root ID is always `main`, even in a named session. Use `order` for display and preserve the hierarchy across incremental updates.

## Installation options

If another program owns `unreal-mobile`, the installer keeps it intact. Use `unreal-agent mobile` on Linux or `~/.local/opt/unreal-agent/current/unreal-agent mobile` on macOS.

The default build supports Tailscale. To build a loopback-only bridge without linking Tailscale, run `go build -tags=disable_tailscale ./cmd/unreal-agent`. This build does not support `--tailscale` or `setup`.

`setup` and `uninstall` preserve an existing service with the same name if they cannot establish that the bridge created its configuration.
