package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestChildProviderRegistrationGuidance(t *testing.T) {
	for _, id := range []string{"fireworks", "fireworks-ai", "compat-" + strings.Repeat("a", 32)} {
		t.Run(id, func(t *testing.T) {
			active := sessionstore.RuntimeSelection{Provider: "openai-codex", Model: "original"}
			choice := active
			request := &subagent.RuntimeRequest{Provider: id, Model: "requested"}
			var c agentrunner.RuntimeConfig
			_, _, result, err := selectChildModelOutcome(t.Context(), c, &choice, request, &active)
			var problem *subagent.RuntimeError
			if !errors.As(err, &problem) || problem.Code != "provider_unavailable" || !result.Unavailable ||
				!strings.Contains(problem.Hint, "未登録") || !strings.Contains(problem.Hint, "unreal subagent providers") || strings.Contains(problem.Hint, "codex login") {
				t.Fatalf("unexpected missing provider response: %#v, %v", result, err)
			}
			msg := childStartProblem(modelRequest{ChildRuntime: request}, modelReply{Error: problem.Code, Hint: problem.Hint})
			if !strings.Contains(msg, "/model") || strings.Contains(msg, "subagent providers") {
				t.Fatalf("interactive hint: %q", msg)
			}
			var reply modelReply
			_, ok := (modelUI{runtime: c}).validateSubagentChoice(t.Context(), subagentModelChoice{Provider: id, Model: request.Model}, &reply)
			if ok || reply.Error != "provider_unavailable" || !strings.Contains(reply.Hint, "未登録") || strings.Contains(reply.Hint, "codex login") {
				t.Fatalf("unexpected role setting hint: %s %s", reply.Error, reply.Hint)
			}
		})
	}
}

func TestChildProviderGuidanceKeepsFallback(t *testing.T) {
	const id = "compat-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	missing := &credential.Error{Code: "not_found"}
	for _, tc := range []struct {
		name, provider  string
		health, catalog error
		fallback        bool
		want            string
	}{
		{"missing key", id, missing, nil, true, "API キー"},
		{"catalog unavailable", id, nil, nil, false, "モデル一覧"},
		{"catalog failed", id, nil, errors.New("private detail"), false, "モデル一覧"},
		{"codex", "openai-codex", missing, nil, true, "codex login"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := agentrunner.RuntimeConfig{
				Backends: map[string]agentrunner.ProviderRuntime{tc.provider: {Provider: provider.Selection{Provider: tc.provider}}},
				Health:   map[string]func(context.Context) error{tc.provider: func(context.Context) error { return tc.health }},
				Catalogs: map[string]func(context.Context) (modelcatalog.Catalog, error){tc.provider: func(context.Context) (modelcatalog.Catalog, error) { return modelcatalog.Catalog{}, tc.catalog }},
			}
			_, _, unavailable, err := childProviderCatalog(t.Context(), c, tc.provider)
			var problem *subagent.RuntimeError
			if !errors.As(err, &problem) || problem.Code != "provider_unavailable" || unavailable != tc.fallback || !strings.Contains(problem.Hint, tc.want) || strings.Contains(problem.Hint, "private detail") {
				t.Fatalf("unexpected failure (%t): %v", unavailable, err)
			}
			if tc.provider == id && (strings.Contains(problem.Hint, "Codex") || strings.Contains(problem.Hint, "codex login") || strings.Contains(problem.Hint, "未登録")) {
				t.Fatalf("wrong provider guidance: %s", problem.Hint)
			}
		})
	}
}
