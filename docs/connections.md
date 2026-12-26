# Sign in and add a compatible service

English | [日本語](ja/connections.md)

In a standard launch, including the common kit’s `unreal`, run `/login` to sign in or manage connections. Use ↑↓ and Enter, Esc to go back or Ctrl+C to cancel input. Unreal rediscovers connections after sign-in or key storage. Select the one to use in [`/model`](providers.md).

## Subscriptions

Install the corresponding CLI where Unreal runs. The TUI temporarily hands the terminal to that CLI and returns when the command exits. Follow its prompts. Keep passwords and verification codes out of chat.

| Choice | Official command |
|---|---|
| ChatGPT | [`codex login`](https://developers.openai.com/codex/cli/reference/#codex-login) |
| Claude | [`claude auth login`](https://code.claude.com/docs/en/cli-reference) |
| GitHub Copilot | [`copilot login`](https://docs.github.com/en/copilot/how-tos/copilot-cli/set-up-copilot-cli/authenticate-copilot-cli) |

`/login` leaves host-proxied Docker Sandbox authorization and disabled routes under their existing management. A successful CLI login does not override those settings.

Over SSH or in a detected Sandbox, ChatGPT uses device authentication unless the [desktop terminal](../scripts/desktop/README.md) can temporarily forward the browser callback on loopback port 1455. GitHub Copilot uses a device code. Follow the official Claude CLI prompts for Claude.

## OpenCode Go

Choose OpenCode Go, paste the subscription key in the masked field and press Enter. Repeat to rotate the key. If you enable Extra Usage with the service, usage above the allowance may be billed separately. Builds that disable Go omit this option. See [OpenCode Go](opencode-go.md).

## Other compatible services

1. In `/login` or `/model`, select **その他の互換サービス**.
2. Paste the complete request URL from the provider’s example, such as `https://example.com/team/v1/chat/completions`. Unreal detects the protocol from the suffix. A base URL alone works if an existing registration identifies one protocol unambiguously. Omit credentials, parameters and shell commands. Use HTTPS except for localhost or loopback IP addresses.
3. Keep the suggested host name or enter a name for the connection. To rotate a registered key, select that connection in `/login`.
4. Check the destination, enter the key in its field and press Enter to fetch the model catalog. No inference request is made.
5. Select a model and press Enter. For several models use Space, then Enter. To enter missing IDs, choose **モデル ID を手動で追加** and separate IDs with commas. Choose the active model in `/model`.

## Add new models

Open the connection in `/model` and press `R` or select **モデル一覧を更新**. You can also use `/login` → connection → **モデル一覧・更新**. To rediscover all connections, choose **接続先を再検出** in `/model`.

- Refresh fetches that service’s `/models`. Adding discovered models leaves the conversation, defaults, role priorities and approvals for automatic alternatives intact.
- A failed refresh keeps registered models. Previously discovered choices can be reused with the same key. Refresh again after changing keys. A configured connection still needs inference access.
- Extra model IDs are stored separately from the initial profile and key. To rename a connection or change its destination, add a new one.

## Remove a compatible connection

Open `/login`, select the saved connection, then **接続先を削除**. The confirmation defaults to cancel. Removal clears the local profile, dedicated key, model list and route mark. Shared display names stay. The provider will not revoke the key. Switch away from the connection and remove it from saved defaults, roles and fallback lists first. Other running hosts are not queried.

## Display

In `/display`, set a model label, connection marker or Split layout. Select the model before typing a label. All connections using that ID share its label. Choose **標準に戻す** to reset it. This leaves the active model unchanged. Use `/model` to choose which model generations are visible.

## Protocol and storage

Responses uses streaming `/responses`. Chat Completions uses non-streaming `/chat/completions` with text and function calls and omits tool-result images. Both use bearer authentication. For Responses, select a reasoning effort only if the model accepts it. The available choices are manual overrides. The default omits the effort parameter. Chat Completions always omits it. Neither protocol requests Fast mode. Unreal never probes or retries inference to guess the protocol. The selected service’s rates apply.

The main, lead, workers and collector can use different connections. Public settings go in a dedicated `.profile`. The key stays in the private credential store, shared across workspaces in the common kit.

Network restrictions in a running Host may reject a newly added destination. After saving your work, restart that Host to load registered destinations on a standard launch. Change operator settings or externally configured key files and environment variables at their source.
