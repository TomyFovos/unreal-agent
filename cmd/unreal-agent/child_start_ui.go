package main

import (
	"context"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/secretguard"
	"github.com/unreallabsai/unreal-agent/internal/usertext"
	"regexp"
	"strings"
	"uuid"
)

// Only parse the header. Keep every character in the task after the
// delimiter, including indentation, newlines and subsequent "--" strings.
var childStartHeader = regexp.MustCompile(`^/children\s+start\s+(.+?)\s+--\s`)

func childStartParts(line string) ([]string, string) {
	match := childStartHeader.FindStringSubmatchIndex(line)
	if match == nil {
		return nil, ""
	}
	return strings.Fields(line[match[2]:match[3]]), line[match[1]:]
}

func childStartCommand(client *gateway.Client, id session.ID, next func(context.Context, string) (string, bool)) func(context.Context, string) (string, bool) {
	var retry *modelRequest
	return func(ctx context.Context, line string) (string, bool) {
		parts := strings.Fields(line)
		if len(parts) < 2 || parts[0] != "/children" {
			return next(ctx, line)
		}
		if parts[1] == "retry-start" {
			if len(parts) != 2 {
				return "usage: /children retry-start", true
			}
			if retry == nil {
				return "応答待ちの起動依頼はありません。", true
			}
		} else if parts[1] == "start" {
			args, task := childStartParts(line)
			if len(args) != 1 && len(args) != 4 || strings.TrimSpace(task) == "" {
				return "usage: /children start TEMPLATE [PROVIDER MODEL EFFORT] -- TASK (use - for no effort)", true
			}
			q := modelRequest{Action: "child.start", ID: id, InputID: inbox.ID(uuid.New().String()), Template: args[0], Task: task}
			if len(args) == 4 {
				effort := llm.ReasoningEffort(args[3])
				if args[3] == "-" {
					effort = ""
				}
				q.ChildRuntime = &subagent.RuntimeRequest{Provider: args[1], Model: args[2], Effort: effort}
			}
			retry = &q
		} else {
			return next(ctx, line)
		}
		v, e := client.Version(ctx, id)
		if e != nil {
			return "接続を確認できません。/children retry-start で再試行できます。", true
		}
		retry.Generation = v.Generation
		out, e := modelExchange(ctx, client.Extension, *retry)
		if e != nil {
			if out.Error == "" || out.Error == "child_start_failed" {
				// An interrupted exchange may already have committed the request.
				// Keep exactly this request for the idempotent retry command.
				return uncertainChildStart, true
			}
			text := childStartProblem(*retry, out)
			retry = nil
			return text, true
		}
		if out.Receipt == nil {
			return uncertainChildStart, true
		}
		retry = nil
		return "起動依頼を受け付けました。状態は /view orchestration で確認できます。", true
	}
}

const uncertainChildStart = "起動結果を確認できません。/children retry-start で同じ依頼を再確認できます。"

// The CLI and diagnostics keep machine-readable error codes. The interactive
// command only presents the affected role, selection and corrective action.
func childStartProblem(q modelRequest, reply modelReply) string {
	const prefix = "子を起動できません。"
	safe := func(s string) string {
		if secretguard.Sensitive(s) {
			return "（非表示）"
		}
		return viewer.SafeText(s)
	}
	role := safe(q.Template)
	switch reply.Error {
	case "invalid_model":
		if q.ChildRuntime != nil && q.ChildRuntime.Model != "" && !strings.Contains(reply.Hint, "配下の") && !strings.Contains(reply.Hint, "/model versions") {
			model := q.ChildRuntime.Model
			if q.ChildRuntime.Provider != "" {
				model = q.ChildRuntime.Provider + "/" + model
			}
			return prefix + role + " の " + safe(model) + " が見つかりません。/model refresh で一覧を更新してください。"
		}
		if reply.Hint != "" {
			return prefix + safe(reply.Hint)
		}
		return prefix + role + " のモデルを確認してください。"
	case "provider_unavailable", "unsupported_effort", "provider_required", "ambiguous_model":
		if reply.Hint == omitChildEffort {
			return prefix + "この接続では推論強度を指定できません。推論強度を省いて再試行してください。"
		}
		if reply.Hint == unregisteredChildProvider {
			return prefix + "指定した接続IDは未登録です。/model で接続先を確認してください。"
		}
		if reply.Hint != "" {
			return prefix + safe(reply.Hint)
		}
		return prefix + usertext.Failure(reply.Error, "", "")
	case "invalid_selection":
		return prefix + role + " のモデルと推論強度を確認してください。"
	case "subagent_model_unreadable":
		return prefix + "役割ごとのモデル設定を読み取れません。設定ファイルと権限を確認してください。"
	case "invalid_template":
		return prefix + role + " の役割設定が見つかりません。"
	case "permission_denied":
		return prefix + "起動に必要な権限がありません。/permissions を確認してください。"
	case "selection_unavailable", "incompatible_runtime":
		return prefix + "接続先とモデルの設定を確認してください。"
	default:
		return prefix + "役割とモデルの設定を確認してください。"
	}
}
