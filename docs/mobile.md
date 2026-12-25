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

## Using the bridge with a Docker Sandbox

`setup` and `--tailscale` are made for a PC. A Docker Sandbox has no `systemd --user`, its default network rules block Tailscale, and a port published with `sbx port publish` does not reach a service that listens only on `127.0.0.1` inside the sandbox. Run Tailscale on the PC that hosts the sandbox instead, and forward a port to the bridge over the [SSH access built into Docker Sandboxes](https://docs.docker.com/ai/sandboxes/integrations/). The bridge stays on loopback, and the sandbox needs no extra network rule, published port or Tailscale key.

```text
phone <-> Tailscale (HTTPS) <-> PC: tailscale serve -> 127.0.0.1:8787 <-> SSH <-> sandbox: unreal-mobile on 127.0.0.1:8787
```

Run these commands on the PC. Replace `my-sandbox` and `Asia/Tokyo` with your own values.

1. Set up SSH access to your sandboxes once:
   ```bash
   sbx setup ssh
   ```
2. Start the bridge and the port forward with one connection, and leave it open:
   ```bash
   ssh -T -o ExitOnForwardFailure=yes -L 127.0.0.1:8787:127.0.0.1:8787 my-sandbox.sbx "pkill -f '[u]nreal-agent mobile'; sleep 1; exec env TZ=Asia/Tokyo /home/agent/.local/bin/unreal-mobile"
   ```
   If the connection drops, run the same command again. It replaces the bridge that is still running in the sandbox. Hosts, Sessions and paired devices are kept.
3. Serve the port to your own devices. Tailscale asks you to enable HTTPS certificates the first time, which records the PC's machine name in public certificate logs:
   ```bash
   tailscale serve --bg 8787
   ```
4. Pair the phone, using the URL that `tailscale serve status` shows:
   ```bash
   sbx exec -it my-sandbox /home/agent/.local/bin/unreal-mobile pair --url https://<pc>.<tailnet>.ts.net
   ```

- Connecting over SSH starts a stopped sandbox. If a script keeps the connection open, check `sbx ls` first so that it does not restart a sandbox you stopped.
- Set `TZ` as shown when the sandbox runs on UTC. A Host started from the phone takes its time zone from the bridge, not from the `--time-zone` saved by the installer.
- Use `tailscale serve`, not `tailscale funnel`, which publishes the bridge to the internet.

Checked with Docker Sandboxes v0.54.1 on a Windows PC.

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
