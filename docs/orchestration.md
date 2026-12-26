# Orchestration settings

English | [日本語](ja/orchestration.md)

Open `/model` → オーケストレーション設定. Choose この Session for the current session or 今後の既定 for new sessions. Existing sessions retain their settings after an upgrade.

## Rank models for each purpose

Each row in モデル構成 is a purpose. Its candidates appear in priority order from left to right. Adding candidates does not start more agents.

1. Use ↑↓ to select a purpose and ←→ to select a candidate. Press Enter to edit the cell or choose the final **+ 追加** cell to add a candidate.
2. In the model list, search with `/`, choose effort with ←→ and toggle Fast with F where supported. Fast may consume more quota. Press Enter to set the cell. Space appends or removes a candidate. See [connections](connections.md) to set up connections.
3. In the table, press 1–9 to move a candidate to that rank or Del to remove it. In the model list, use `#` to enter any rank, including 10 and above.
4. Press S to review changes and scope. 保存のみ saves without switching the main model. With a main candidate in the current session, choose 保存して次のターンから適用 to apply it at the next eligible turn. Queued work keeps the settings selected when the request was accepted.

Use A to add a purpose, C to duplicate, N to rename, D to edit its description, T to change its runtime role, X to disable or enable it and `[` or `]` to reorder rows. Press `?` for all controls. Renaming preserves IDs. Without candidates, delegated purposes inherit existing `lead`, `worker` or `collector` settings. An empty main row keeps the current model or the launch selection for a new session.

## Approve individual alternatives

Existing and new lower ranks default to manual selection. On a candidate ranked second or lower, press B, review the connection and cost, choose この候補に限り許可 and save with S. When starting a child by purpose or explicitly applying the main selection, an availability check may rule out the preferred candidate. Only approved alternatives are then tried in order. For example, approving only the third candidate skips the second if the first is unavailable.

During normal use the main session may also resume on a lower approved candidate after an explicit pre-stream HTTP 429 quota rejection. The active selection must match the saved choice, with no manual switch pending. Generic throttling, network failures, partial responses, CLI exits and running children do not trigger this automatic resumption.

- The selected connection receives task content and may consume quota or incur separate API charges. For a child, `/model versions` still governs its first choice. Approve a successor explicitly before using it as an automatic alternative.
- Press B again to revoke permission. Approval follows the exact connection, model, effort and Fast setting within a purpose when reordered below first place. Replacing the candidate, changing effort or Fast, or moving it into first place clears approval. Duplicating a purpose leaves its copy without approvals.

## Set parents, concurrency and reviews

- Press **L** on a delegated purpose. Use Space to select allowed parents. Leave all unchecked to keep the existing scope. A lead can report to the main session. Workers and collectors can report to the main session or enabled leads. Existing permissions and depth limits still apply.
- Press Enter to edit the **tree-wide limit** (全体上限) for this purpose or its **per-parent limit** (親別上限). Zero removes that particular limit. The overall tree limit still applies. If one purpose is full, another eligible request may use an available slot first.
- Press **R** to define review groups. Add a group with A, toggle members with Space and confirm with Enter. A plus sign means all listed participants should take part. Agents can consult these groups through purpose discovery. Saving a group starts no agents.

Press **P** to add an editable preset to the draft. Existing model choices and reviews with the same names are preserved. New purposes start without model selections. Save with S after editing.

| Preset | Initial setup |
|---|---|
| Difficulty tiers and independent reviews | Renames the default main and implementation rows to 設計統括 and 通常作業者 and adds three specialist tiers. Small reviews use the implementation lead. Medium reviews add the main and a senior specialist. Large reviews use the implementation lead, main and expert specialist. |
| Verification leads and workers | Up to four verification leads under the main session and two workers per lead, with at most eight workers in total. |

## Delegate by purpose

For a compatible API the user has authorized, run `unreal-agent subagent providers` inside the Session or call SubagentStart with `{"action":"providers","template":"*"}`. Pass the listed IDs to `--provider` and `--model` exactly, including slashes in the model ID. A display name may differ from the provider ID. Omit `--effort` for Chat Completions.

This local lookup makes no inference request. Registration alone cannot confirm availability or quota. The candidate settings above control automatic fallback.

From a Session with delegation access, list the available purposes. Replace `review` with an enabled ID from the result.

```sh
unreal-agent subagent purposes
printf '%s\n' 'Review the changes and tests and report any gaps.' | unreal-agent subagent start --purpose-id review --work-id review-42
```
 For native SubagentStart use `{"action":"purposes","template":"*"}` to discover available purposes. Start with `{"template":"*","purpose_id":"review","work_id":"review-42","task":"Review this change and its tests"}`. The same API works for an authorized lead. Keep the work ID for reassignment under the same parent. Use a fresh ID for unrelated work. Independent reviews can run concurrently. Waiting leads still occupy admission slots. Filling all slots with leads waiting for queued children can stall progress.

See [usage](usage.md) for analysis and local comparison exports.
