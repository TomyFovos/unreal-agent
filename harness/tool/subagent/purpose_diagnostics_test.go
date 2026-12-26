package subagent

import (
	"context"
	"encoding/json/v2"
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

// A lead checks a six-worker request before spending a launch or changing the team.
func TestPurposeDiagnosticsFromNestedTool(t *testing.T) {
	owner := &host.Session{ID: "lead"}
	templates := map[string]runtime.Template{"worker-medium": {}}
	exts, err := Extensions(owner.ID, templates, true)
	if err != nil {
		t.Fatal(err)
	}
	source := runtime.PurposeSource(func(context.Context, session.ID) ([]runtime.Purpose, error) {
		return []runtime.Purpose{
			{ID: "build", Name: "Build", CallerPurpose: "impl", Role: "worker", Parents: []string{"qa"}, MaxActive: 12, MaxPerParent: 3, Description: "not for this caller", First: &runtime.PurposeCandidate{Model: "private-model"}},
			{ID: "review", Name: "Review", CallerPurpose: "impl", Role: "worker", MaxActive: 4, MaxPerParent: 6},
			{ID: "lead", CallerPurpose: "impl", Role: "lead"},
		}, nil
	})
	BindRuntime(exts, t.Context(), owner, func(context.Context, *host.Session, string, runtime.Template, *runtime.RuntimeRequest) (runtime.Template, error) {
		t.Fatal("preflight resolved a model")
		return runtime.Template{}, nil
	}, source)
	i := slices.IndexFunc(exts, func(e tool.Extension) bool { return e.Enabled && e.Definition.Tool.Name == "SubagentStart" })
	if i < 0 {
		t.Fatal("missing SubagentStart")
	}
	tr := exts[i].Translator
	for _, bad := range []string{`{"action":"purposes","template":"*","planned_count":0}`, `{"action":"purposes","template":"*","planned_count":-1}`, `{"template":"worker-medium","planned_count":1}`} {
		c := &ctx{}
		if status := tr.Translate(c, llm.ToolCall{Name: "SubagentStart", Arguments: bad}); status.Error == "" || len(c.specs) > 0 {
			t.Fatal(bad, status)
		}
	}
	c := &ctx{}
	status := tr.Translate(c, llm.ToolCall{Name: "SubagentStart", Arguments: `{"action":"purposes","template":"*","all":true,"planned_count":6}`})
	if status.Error != "" || len(c.specs) != 1 {
		t.Fatal(status)
	}
	spec := c.specs[0]
	op := operation.Operation{ID: "lookup", ToolName: "SubagentStart", Type: spec.Type, Version: spec.Version, State: spec.State, MaxOutputLength: spec.MaxOutputLength, Status: operation.StatusAwaiting}
	m, err := runtime.NewManager(t.Context(), runtime.Config{Owner: owner, Templates: templates, Purposes: source, Directory: t.TempDir(), Binary: "/test/no-child-start"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err = m.AddRemoteJob(op); err != nil {
		t.Fatal(err)
	}
	select {
	case done := <-m.RemoteJobUpdates():
		reply, err := tr.TranslateResult("call", status, []operation.Operation{done})
		if err != nil || done.Status != operation.StatusCompleted || len(reply.Output) != 1 {
			t.Fatalf("reply %+v %v", reply, err)
		}
		text := reply.Output[0].Value
		var got struct {
			Caller    string `json:"caller_purpose"`
			Available []struct {
				ID      string   `json:"purpose_id"`
				Exceeds []string `json:"exceeds"`
			} `json:"available"`
			Unavailable []struct {
				ID               string `json:"purpose_id"`
				Reason           string `json:"reason"`
				Parents, Exceeds []string
				Max              int `json:"max_per_parent"`
			} `json:"unavailable"`
		}
		if err = json.Unmarshal([]byte(text), &got, json.MatchCaseInsensitiveNames(true)); err != nil {
			t.Fatal(err)
		}
		if got.Caller != "impl" || len(got.Available) != 1 || got.Available[0].ID != "review" || !slices.Equal(got.Available[0].Exceeds, []string{"max_active"}) || len(got.Unavailable) != 2 {
			t.Fatal(text)
		}
		p := got.Unavailable[0]
		if p.ID != "build" || p.Reason != "purpose_parent_mismatch" || !slices.Equal(p.Parents, []string{"qa"}) || !slices.Equal(p.Exceeds, []string{"max_per_parent"}) || p.Max != 3 || got.Unavailable[1].Reason != "purpose_role_unavailable" || strings.Contains(text, "private-model") || strings.Contains(text, "not for this caller") {
			t.Fatal(text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("purpose query timed out")
	}
}
