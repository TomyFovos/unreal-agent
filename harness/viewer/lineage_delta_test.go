package viewer

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
)

func TestChildIdentityDeltaUsesCommittedRemoteChanges(t *testing.T) {
	f := ownershipFixture(t)
	p := f.parent
	c := NewExtensionHandler(f.host, f.dir).cache
	lookup := func(id operation.ID, want uint64) {
		t.Helper()
		got, err := c.childOperation(p, subagent.ChildID(p.ID, id))
		if err != nil || got != id {
			t.Fatalf("lookup %q got %q, %v", id, got, err)
		}
		if n := f.host.MemorySnapshot().ChildReadCache.OperationReinterpreted; n != want {
			t.Fatalf("decoded %d want %d", n, want)
		}
	}
	lookup("start-op", 1)
	local, err := operation.NewValueSpec(jsontext.Value("42"))
	must(t, err)
	_, err = p.SubmitOperation(t.Context(), p.Generation, "unrelated", "value", "Value", local)
	must(t, err)
	lookup("start-op", 1)
	_, err = p.SubmitOperation(t.Context(), p.Generation, "another", "next", "SubagentStart", startSpec(t, p.ID, f.dir))
	must(t, err)
	lookup("next", 2)
	lookup("start-op", 2)
	index := c.parents[p.ID]
	bad := opFromSpec("next", startSpec(t, "other-parent", f.dir))
	index.apply(p.ID, bad)
	c.parents[p.ID] = index
	if _, err = c.childOperation(p, f.child.ID); err == nil {
		t.Fatal("ignored invalid parent")
	}
	index.apply(p.ID, opFromSpec("next", startSpec(t, p.ID, f.dir)))
	lookup("next", 2)
}
