# モバイルブリッジ（`unreal-agent mobile`）

**言語:** [English](../mobile.md) | 日本語

`unreal-agent mobile`（ラッパー名 `unreal-mobile`）は、Linux と macOS でモバイルクライアント向けに動作するローカル HTTP/SSE ブリッジです。既存の Session の一覧取得、バックグラウンド Host への接続・再開、チャット表示・オーケストレーション状況・利用枠・通知の配信、および入力・コマンド・承認判断の転送をすべて Host の正規ゲートウェイ経由で行います。

## コマンド一覧

```bash
unreal-mobile [--port <n>] [--tailscale <名前>] [--apns-key-id <ID> --apns-team-id <ID> --apns-key-file <パス>]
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

## プッシュ通知（APNs）

iPhone アプリを閉じているときも、応答の完了、承認待ち、`【要確認】`、エラーを Apple Push Notification service（APNs）で知らせます。通知に載るのは会話名、会話の ID、上の種類を示す短い文だけで、会話の本文は送りません。

設定には、Apple Developer で作成した APNs 用の `.p8` 秘密鍵、その Key ID、Team ID が必要です。

1. `.p8` を作業ディレクトリやリポジトリの外に置き、自分だけが読めるようにします。
   ```bash
   install -d -m 700 ~/.config/unreal-agent-mobile
   install -m 600 <ダウンロードした .p8> ~/.config/unreal-agent-mobile/apns.p8
   ```
2. `~/.local/state/unreal-agent-mobile/apns.json` を作り、権限を `0600` にします（`chmod 600`）。`keyFile` は絶対パスで書きます。`~` は展開されません。
   ```json
   {"keyId": "ABCDE12345", "teamId": "TEAM123456", "keyFile": "/Users/you/.config/unreal-agent-mobile/apns.p8"}
   ```
3. ブリッジを再起動します。`setup` で登録した常駐ブリッジも、この設定ファイルを読みます。

設定は次の順に探し、最初に見つかった 1 か所だけを使います。項目ごとに組み合わせることはありません。

| 順位 | 設定元 | 項目 | 不足や誤りがあるとき |
| --- | --- | --- | --- |
| 1 | 起動時の引数 | `--apns-key-id`、`--apns-team-id`、`--apns-key-file` | エラーで終了 |
| 2 | 環境変数 | `UNREAL_MOBILE_APNS_KEY_ID`、`UNREAL_MOBILE_APNS_TEAM_ID`、`UNREAL_MOBILE_APNS_KEY_FILE` | 警告を出し、プッシュ通知なしで起動 |
| 3 | `apns.json` | `keyId`、`teamId`、`keyFile` | 警告を出し、プッシュ通知なしで起動 |

- **未設定のとき:** ブリッジは今までどおり動きます。iPhone からの登録は保存しますが、送信はしません。後から設定して再起動すると、保存済みの登録へ送り始めます。
- **以前のブリッジから更新したとき:** プッシュ通知に未対応のブリッジへ接続していた iPhone アプリは、登録の送信をやめています。更新後に一度アプリを終了し、開き直してください。
- **登録の解除:** `revoke <id>` で端末を無効にすると、プッシュ通知の登録も消えます。APNs が無効と返した登録は自動で消えます。
- **複数のブリッジ:** 同じホームディレクトリで送信するのは、先に起動した 1 つだけです。iPhone は、そのブリッジに接続してください。
- **Docker Sandbox:** 既定では対象外です。Sandbox 内のブリッジからの送信は確認していません。

## Docker Sandbox で使うとき

`setup` と `--tailscale` は PC 向けの機能です。Docker Sandbox には `systemd --user` がなく、既定の通信規則では Tailscale に接続できません。`sbx port publish` で公開したポートも、Sandbox 内の `127.0.0.1` だけで待ち受けるサービスには届きません。そこで、Sandbox を動かしている PC 側で Tailscale を使い、[Docker Sandboxes に標準で備わる SSH 接続](https://docs.docker.com/ai/sandboxes/integrations/)でブリッジへポートを転送します。ブリッジはループバックのままで、Sandbox に通信規則、公開ポート、Tailscale の鍵を追加する必要はありません。

```text
スマートフォン <-> Tailscale (HTTPS) <-> PC: tailscale serve -> 127.0.0.1:8787 <-> SSH <-> Sandbox: unreal-mobile (127.0.0.1:8787)
```

次のコマンドは PC で実行します。`my-sandbox` と `Asia/Tokyo` は自分の環境に合わせて置き換えてください。

1. Sandbox への SSH 接続を設定します（初回だけ）。
   ```bash
   sbx setup ssh
   ```
2. 1 本の接続でブリッジの起動とポート転送を行い、開いたままにします。
   ```bash
   ssh -T -o ExitOnForwardFailure=yes -L 127.0.0.1:8787:127.0.0.1:8787 my-sandbox.sbx "pkill -f '[u]nreal-agent mobile'; sleep 1; exec env TZ=Asia/Tokyo /home/agent/.local/bin/unreal-mobile"
   ```
   接続が切れたら、同じコマンドをもう一度実行します。Sandbox 内に残っているブリッジは置き換わり、Host、Session、ペアリング済みの端末はそのまま残ります。
3. 転送したポートを自分の端末に配信します。初回は Tailscale が HTTPS 証明書の有効化を求めます。有効にすると、PC の名前が公開の証明書記録に載ります。
   ```bash
   tailscale serve --bg 8787
   ```
4. `tailscale serve status` に出る URL を指定して、スマートフォンをペアリングします。
   ```bash
   sbx exec -it my-sandbox /home/agent/.local/bin/unreal-mobile pair --url https://<pc>.<tailnet>.ts.net
   ```

- SSH で接続すると、停止中の Sandbox が起動します。スクリプトで接続を保つ場合は、停止した Sandbox を起動しないよう、先に `sbx ls` で状態を確認してください。
- Sandbox の時刻が UTC の場合は、上のように `TZ` を指定してください。スマートフォンから起動した Host は、インストール時に保存した `--time-zone` ではなく、ブリッジの時間帯を使います。
- `tailscale funnel` はブリッジをインターネットに公開するため、`tailscale serve` を使ってください。

Windows PC の Docker Sandboxes v0.54.1 で確認しています。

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
