package viewer

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// Include real submission, persistence and lookup. Compare fixed iteration
// counts so the two versions see the same number of new operations.
func BenchmarkPerfLineage(b *testing.B) {
	for _, remote := range []bool{false, true} {
		label := "Local"
		if remote {
			label = "Remote"
		}
		b.Run(label, func(b *testing.B) {
			dir := b.TempDir()
			ctx := b.Context()
			h, err := host.New(ctx, host.Config{Directory: dir, Build: func(context.Context, session.ID) (host.Runtime, error) {
				return host.Runtime{Builder: contextbuilder.NewBuilder(), LLM: &viewerLLM{}, Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: newHeldManager()}, nil
			}})
			if err != nil {
				b.Fatal(err)
			}
			defer h.Close()
			p, err := h.Create(ctx, host.Options{ID: "parent", Policy: permission.Unrestricted()})
			if err != nil {
				b.Fatal(err)
			}
			start, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "start", ParentID: p.ID, Template: "default", Text: "benchmark", Configuration: &subagent.Template{Workspace: dir, Runtime: jsontext.Value("{}")}})
			if err != nil {
				b.Fatal(err)
			}
			add := func(i int, name string, spec operation.Spec) {
				id := fmt.Sprintf("op-%d", i)
				if _, err := p.SubmitOperation(ctx, p.Generation, inbox.ID("req-"+id), operation.ID(id), name, spec); err != nil {
					b.Fatal(err)
				}
			}
			const existing = 256
			for i := range existing {
				add(i, "SubagentStart", start)
			}
			spec, err := operation.NewValueSpec(jsontext.Value("42"))
			if err != nil {
				b.Fatal(err)
			}
			name := "Value"
			if remote {
				name, spec = "SubagentStart", start
			}
			c := NewExtensionHandler(h, dir).cache
			child := subagent.ChildID(p.ID, "op-0")
			lookup := func() {
				if id, err := c.childOperation(p, child); err != nil || id != "op-0" {
					b.Fatalf("got %q %v", id, err)
				}
			}
			lookup()
			before := h.MemorySnapshot().ChildReadCache.OperationReinterpreted
			var lookupTime time.Duration
			i := existing
			b.ReportAllocs()
			for b.Loop() {
				add(i, name, spec)
				i++
				then := time.Now()
				lookup()
				lookupTime += time.Since(then)
			}
			after := h.MemorySnapshot().ChildReadCache.OperationReinterpreted
			b.ReportMetric(float64(lookupTime.Nanoseconds())/float64(b.N), "lookup-ns/op")
			b.ReportMetric(float64(after-before)/float64(b.N), "decoded/op")
		})
	}
}
