package viewer

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestCardMetadataUsesFrozenPurposeAndCurrentApproval(t *testing.T) {
	spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "start", ParentID: "parent", Template: "worker", Text: "移行処理検証\nprivate-instruction", Configuration: &subagent.Template{Workspace: t.TempDir(), Runtime: jsontext.Value("{}"), Layer: "worker", PurposeID: "standard", PurposeMaxActive: 12, PurposeMaxPerParent: 3}})
	must(t, err)
	op := opFromSpec("start", spec)
	id := subagent.ChildID("parent", op.ID)
	m := New(SubagentOptions())
	for _, pending := range []bool{true, false} {
		state, err := operation.DecodeRemoteJobState(op)
		must(t, err)
		handle := subagent.Handle{Version: 1, ParentID: "parent", ChildID: id, OperationID: op.ID, Started: true}
		if pending {
			handle.Approvals = []subagent.Approval{{ID: "approval", Tool: "Bash", Scope: "private-scope"}}
		}
		state.Handle, err = json.Marshal(handle)
		must(t, err)
		step, err := operation.UpdateRemoteJob(op, state, operation.StatusAwaiting)
		must(t, err)
		v := view("parent", "g", 1)
		v.Operations = []operation.Operation{*step.Operation}
		must(t, m.Replace("parent", v))
		r := row(t, m, id)
		if r.Label != "移行処理検証" || r.PurposeID != "standard" || r.Layer != "worker" || r.PurposeMaxActive != 12 || r.PurposeMaxPerParent != 3 || r.ParentApprovalPending != pending {
			t.Fatalf("metadata %+v", r)
		}
		child, ok, err := DecodeSubagent("parent", *step.Operation)
		must(t, err)
		data, err := json.Marshal(child)
		must(t, err)
		if !ok || strings.Contains(string(data), "private-") {
			t.Fatal("overview exposes request content")
		}
	}
}
