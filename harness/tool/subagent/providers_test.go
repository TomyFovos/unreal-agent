package subagent

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	runtime "github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

func TestSubagentStartProviderDiscovery(t *testing.T) {
	const listing = "provider=custom name=Example models: test-model"
	for _, child := range []bool{false, true} {
		extensions, err := Extensions("owner", map[string]runtime.Template{"worker": {}}, child)
		if err != nil {
			t.Fatal(err)
		}
		owner := &host.Session{ID: "owner"}
		resolve := func(context.Context, *host.Session, string, runtime.Template, *runtime.RuntimeRequest) (runtime.Template, error) {
			t.Fatal("discovery must not resolve a runtime")
			return runtime.Template{}, nil
		}
		purposes := func(context.Context, session.ID) ([]runtime.Purpose, error) {
			t.Fatal("discovery must not depend on purposes")
			return nil, nil
		}
		BindRuntime(extensions, t.Context(), owner, resolve, purposes)
		i := slices.IndexFunc(extensions, func(e tool.Extension) bool { return e.Enabled && e.Definition.Tool.Name == "SubagentStart" })
		if i < 0 {
			t.Fatal("missing SubagentStart")
		}
		start := extensions[i]
		call := llm.ToolCall{Name: "SubagentStart", Arguments: `{"action":"providers","template":"*"}`}
		c := &ctx{}
		if got := start.Translator.Translate(c, call); got.Error == "" || len(c.specs) != 0 {
			t.Fatal("unavailable discovery submitted a job", got)
		}
		BindProviderDiscovery(extensions)
		props := start.Definition.Tool.Parameters["properties"].(map[string]any)
		actions := props["action"].(map[string]any)["enum"].([]string)
		if !slices.Contains(actions, "purposes") || !slices.Contains(actions, "providers") {
			t.Fatal(actions)
		}
		for _, args := range []string{
			`{"action":"providers","template":"worker"}`,
			`{"action":"providers","template":"*","purpose_id":"review"}`,
		} {
			if got := start.Translator.Translate(c, llm.ToolCall{Name: call.Name, Arguments: args}); got.Error == "" || len(c.specs) != 0 {
				t.Fatal("unexpected role-dependent lookup", args, got)
			}
		}
		status := start.Translator.Translate(c, call)
		if status.Error != "" || len(c.specs) != 1 {
			t.Fatal(status)
		}
		spec := c.specs[0]
		op := operation.Operation{ID: "op", ToolName: call.Name, Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength, Status: operation.StatusAwaiting}
		plan, err := runtime.DecodePlan(op)
		if err != nil || plan.Action != "providers" || plan.ChildID != "" || plan.Configuration != nil || plan.RuntimeOverride != nil || plan.UsageReceipt || strings.Contains(string(spec.State), "test-model") {
			t.Fatal("unexpected discovery plan", plan, err)
		}
		manager, err := runtime.NewManager(t.Context(), runtime.Config{Owner: owner, DescribeProviders: func() string { return listing }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { manager.Close() })
		if err = manager.AddRemoteJob(op); err != nil {
			t.Fatal(err)
		}
		select {
		case done := <-manager.RemoteJobUpdates():
			reply, err := start.Translator.TranslateResult("call", status, []operation.Operation{done})
			if err != nil || done.Status != operation.StatusCompleted || len(reply.Output) != 1 || reply.Output[0].Value != listing {
				t.Fatalf("child=%t: unexpected reply %+v: %v", child, reply, err)
			}
			if input, err := manager.CompletedInput(done); err != nil || input != nil {
				t.Fatal("discovery produced a child notification", input, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("provider discovery timed out")
		}
	}
}
