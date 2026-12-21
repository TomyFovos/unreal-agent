# モバイルブリッジ（`unreal-agent mobile`）

**言語:** [English](../mobile.md) | 日本語

`unreal-agent mobile`（ラッパー名 `unreal-mobile`）は、Linux と macOS でモバイルクライアント向けに動作するローカル HTTP/SSE ブリッジです。既存の Session の一覧取得、バックグラウンド Host への接続・再開、チャット表示・オーケストレーション状況・利用枠・通知の配信、および入力・コマンド・承認判断の転送をすべて Host の正規ゲートウェイ経由で行います。

## コマンド一覧

```bash
unreal-mobile [--port <n>] [--tailscale <名前>]
unreal-mobile pair [--url <URL>]
unreal-mobile devices
unreal-mobile revoke <id>
unreal-mobile setup [--name <名前>] [--port <n>]
unreal-mobile uninstall
```

- **ループバック起動:** `unreal-mobile` は `127.0.0.1` で待ち受けます（`--port` の既定は `8787`、`0` で空きポートを自動割当）。
- **Tailscale 配信（`--tailscale <名前>`）:** `tsnet` で Tailscale tailnet に参加し、ループバックと併せて tailnet 経由の HTTPS 配信を行います。初回ログイン時は認証 URL を 1 回表示します。
- **ペアリングと端末管理（`pair`, `devices`, `revoke`）:** `unreal-mobile pair` は 10 分間有効なペアリングコードを発行します（`--url` または保存済みの tailnet URL がある場合は端末に QR コードも表示します）。ペアリング済み端末は `~/.local/state/unreal-agent-mobile/` 配下のプライベート状態ファイルで管理され、bearer トークンで認証します。`devices` で一覧確認、`revoke <id>` で失効できます。

## 自動起動の登録と解除（`setup` / `uninstall`）

Linux・macOS の両方で Tailscale 経由の常駐起動を登録できます。

- **Linux（`systemd --user`）:**
  ```bash
  unreal-mobile setup [--name unreal-agent] [--port 8787]
  unreal-mobile uninstall
  ```
  `loginctl` の linger を確認し、tailnet に参加して URL を取得した上で `~/.config/systemd/user/unreal-agent-mobile.service` を作成・有効化・起動し、10 分有効なペアリングコードを表示します。
- **macOS（`launchd`）:**
  ```bash
  unreal-mobile setup [--name unreal-agent-mac] [--port 8788]
  unreal-mobile uninstall
  ```
  tailnet の URL を取得した上で `~/Library/LaunchAgents/unreal-agent-mobile.plist` を作成し、`launchctl` で登録・起動して 10 分有効なペアリングコードを表示します。ログは `~/Library/Logs/unreal-agent-mobile.log` に出力されます。

`uninstall` は自動起動の登録だけを解除・削除し、Tailscale の状態とペアリング済み端末は保持します。

## Session の探索と設計境界

- **Linux:** 共通開発キットのレイアウト（`~/.config/unreal-agent-common/`・`~/.local/state/unreal-agent-common/`）から Session を探索します。
- **macOS:** Mac ランチャーの `folders` レイアウト（`~/.config/unreal-agent/`・`~/.local/state/unreal-agent/`）から Session を探索します。
- **Host / Session 所有権の維持:** ブリッジは新規 Session の作成や設定不一致の稼働中 Host の停止・再起動を行わず、承認・権限モード切替・入力・コマンドをすべて Host の正規ゲートウェイ経由で処理します。

## PC とモバイルを併用するとき

- 端末を登録すると、ブリッジが検出した会話をその端末から閲覧・操作できます。Linux では共通キットでアーカイブ済みの会話を除外します。会話の再開には PC と同じ認証先、モデル設定、利用枠を使います。
- 閲覧中も PC で承認できます。承認または権限の変更が競合した場合は、最新の表示を確認してからもう一度操作してください。クライアントは承認カードの `generation` と `revision` を `allow` と一緒に返してください。旧形式の `allow` のみの応答は、元のカードを特定でき、内容に変更がない場合に限り受け付けます。
- 選択画面と再送待ちは端末・会話ごとに分かれます。再送待ちはメモリ内に最大 16 件まで保持されます。`/retry` は候補が複数あるときに選択画面を開きます。再開前の停止要求は失効します。登録解除後は該当端末の配信を閉じ、選択画面と再送待ちを破棄します。
- エージェントの配信では、子と孫に `parentId` が付きます。メインの ID は会話名にかかわらず `main` です。表示には `order` を使い、差分更新でも親子関係を維持できます。

## 導入時の選択肢

別のプログラムが `unreal-mobile` を使用している場合、インストーラーはそのファイルを保持します。Linux では `unreal-agent mobile`、macOS では `~/.local/opt/unreal-agent/current/unreal-agent mobile` を使用できます。

通常のビルドは Tailscale に対応します。ループバックだけで運用する場合は `go build -tags=disable_tailscale ./cmd/unreal-agent` で Tailscale を含めずにビルドできます。この場合、`--tailscale` と `setup` は使用できません。

`setup` と `uninstall` は、このブリッジが作成したと確認できない同名サービスの設定を保持します。
