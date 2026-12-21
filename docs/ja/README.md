# Unreal Agent

**言語:** [English](../../README.md) | 日本語

Unreal Agent はターミナルで使うコーディングエージェントです。1つの環境で Claude Code、ChatGPT（Codex）、GitHub Copilot、OpenCode Go、API 接続を使えます。役割ごとに異なるモデルを選べます。

[unreallabsai/unreal-agent](https://github.com/unreallabsai/unreal-agent) のバックグラウンド Host、Session、正規の Operation を引き継いだ個人開発向けフォークです。

## 主な特徴

- **接続先を選ぶ**　`/login` で公式 CLI のログインやキーの設定を行い、`/model` で接続先、モデル、対応する推論強度や Fast を選べます。
- **委譲方法を決める**　用途ごとにモデルの優先順位、親、並列数を設定できます。自動切替は既定で無効です。明示的に許可した候補だけに作業が渡り、切替先の利用枠を消費したり別途 API 料金が発生したりする場合があります。
- **画面を閉じても続くセッション:** 会話履歴と実行状態はバックグラウンドの Host プロセスが保持します。`Ctrl+D` でターミナル表示から離れても作業は継続し、いつでも再接続できます。

## クイックスタート

1. [インストール手順](install.md) に従って**共通キットを導入します**。接続設定は後からでも行えます。
2. **Session を開きます**。プロジェクトのディレクトリで次のコマンドを実行します。
   ```bash
   unreal development
   ```
   新規作成の確認が出たら `y` を入力します。
3. **接続先と権限を選びます**。
   - `/login` で接続を設定し、`/model` でモデルを選びます。[ログインと互換サービスの追加](connections.md)を参照してください。
   - `/permissions` で `Read Only`（読み取り専用）、`Ask for Approval`（都度確認）、`Full Access`（自動許可）を選択します。
4. **指示を送ります**。 タスクを入力して `Enter` で送信します。`Ctrl+D` で画面から離れ、再度 `unreal development` を実行すると再接続できます。

残りの利用枠や料金の報告は `/usage`、モデルごとの活動や文脈再構築、キャッシュの比較は `/analyze` で確認できます。別のディレクトリから Session を探す方法と `ucd` については[使い方](usage.md)を参照してください。

> **画面レイアウト:** 端末幅が 120 列以上の場合は **Split** ビュー（左にチャット、右にエージェント/ツールの稼働カード）、120 列未満の場合は **Chat** ビューで起動します。
>
> **セキュリティ上の注意:** `Full Access` は Unreal 内の承認確認を省略するモードであり、**OS レベルのサンドボックス隔離ではありません**。OS 環境の隔離が必要な場合はコンテナや VM 内で実行してください。

## ドキュメント一覧

### 利用者向けガイド

| ドキュメント | 内容 |
| --- | --- |
| [インストール (Install)](install.md) | 動作要件、ログイン準備、共通キットの導入、Docker Sandbox への転送、アップデート手順 |
| [使い方 (Usage)](usage.md) | セッションの起動・検索、画面の見方、キー操作、コピー・エクスポート、停止・再開、サブエージェント表示 |
| [ログインと接続設定](connections.md)・[プロバイダ設定](providers.md) | 公式 CLI、API キー、互換サービスとモデル一覧の更新 |
| [オーケストレーション設定](orchestration.md) | モデルの優先順位、自動切替の許可、並列作業とレビュー構成 |
| [外部保管](cold-archive.md) | 終了した子の記録の暗号化と復元 |
| [権限管理 (Permissions)](permissions.md) | 3つの権限モード、承認操作、再起動時のモード保持、ファイル操作の境界 |
| [モバイルブリッジ (Mobile)](mobile.md) | ローカル・Tailscale 配信、QR ペアリング、端末管理、Linux/macOS 自動起動設定 |
| [トラブルシューティング (Troubleshooting)](troubleshooting.md) | 認証切れ、起動失敗、モデル未表示、再接続、ログの場所、`/analyze` による診断 |

### 開発者・設計ガイド

| ドキュメント | 内容 |
| --- | --- |
| [コントリビューション (Contributing)](CONTRIBUTING.md) | 開発環境、ビルド手順、`make prepush`、CI、維持すべき設計原則 |
| [アーキテクチャ (Architecture)](architecture.md) | Host/Session の所有権、Operation 実行パイプライン、プロバイダ統合、ソースビルド版ランチャーのフラグ |
| [文脈と指示書](context.md)・[3層の文脈](context-3layer.md) | モデルに渡す会話、現在の状態、原文の参照とキャッシュ計測 |
| [Session の復元](session-restore.md)・[ローカル保管](settled-child-archive.md) | チェックポイントと終了した子の記録 |
| [ツールとファイル変更 (Tools)](tools.md) | ネイティブファイル操作、Tree-sitter AST 検索・編集、アトミックなファイル変更保証 |
| [配布とリリース (Distribution)](distribution.md) | snapshot と共通キットのビルド、GoReleaser、CI/Release ワークフロー、配布前の受入確認 |
| [TUI デザイン仕様書](../design/UNREAL_AGENT_TUI_DESIGN.md) | ターミナル UI のレイアウト・色・レスポンシブ挙動・状態遷移の完全仕様 |
| [ヘッドレスランナー (Runner)](cmd/unreal-agent-runner/README.md) | 開発・評価向けの単発プロンプト / JSON リクエスト実行と JSONL 出力 |
| [Harbor アダプタ (Harbor)](benchmarks/harbor/README.md) | Harbor / Terminal-Bench ベンチマーク評価のセットアップと実行 |
