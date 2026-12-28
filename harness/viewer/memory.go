package viewer

import (
	"sync"
	"time"
	"unsafe"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// MemorySnapshot is aggregate-only; it includes the parent projection and all
// retained child projections, whether or not they presently appear on screen.
// ProjectionBytes estimates structs, occupied map slots (key + value), slice
// backing capacity and Operation raw buffers. It excludes map allocator
// overhead, nested HistoryItem payloads, string backing and other referents.
type MemorySnapshot struct {
	Projections               int   `json:"projection_count"`
	Operations                int   `json:"operation_count"`
	RecentItems               int   `json:"recent_item_count"`
	ChildPlanSlots            int   `json:"child_plan_slot_count"`
	ProjectionBytes           int64 `json:"projection_estimated_bytes"`
	OperationRawCapacityBytes int64 `json:"operation_raw_capacity_bytes"`
	// Slice capacity of the immutable history page currently owned by the Panel.
	TranscriptItemSlots int   `json:"transcript_item_slot_count"`
	LockNS              int64 `json:"-"` // Included in the TUI's longest_lock_ns.
}

type projectionMemory struct {
	mu       sync.Mutex
	snapshot MemorySnapshot
}

func measureProjection(p *projection) MemorySnapshot {
	if p == nil {
		return MemorySnapshot{}
	}
	bytes := int64(unsafe.Sizeof(*p)+unsafe.Sizeof(operation.ID(""))) + p.operationRawCapacity
	bytes += slots[OperationRow](cap(p.displayOps))
	bytes += slots[operation.Operation](len(p.operations)) + slots[operation.ID](len(p.operations)+len(p.unfinished))
	bytes += slots[decodedChild](len(p.children)) + slots[operation.ID](len(p.children))
	bytes += slots[host.HistoryItem](cap(p.recent))
	bytes += slots[timing](len(p.times)) + slots[operation.ID](len(p.times))
	bytes += slots[string](len(p.callTargets)*2+cap(p.callOrder)+len(p.targets)) + slots[operation.ID](len(p.targets))
	bytes += slots[operation.ID](len(p.opSequences)) + slots[sessionstore.Sequence](len(p.opSequences))
	bytes += slots[operation.ID](len(p.attempts)) + slots[childAttempt](len(p.attempts))
	bytes += slots[responseKey](len(p.responses)) + slots[bool](len(p.responses))
	operationCount := len(p.operations)
	if d := p.compact; d != nil {
		bytes += int64(unsafe.Sizeof(*d)) + slots[OperationRow](cap(d.Row.Operations)) + slots[time.Time](cap(d.Row.RecentActivity)) + slots[childDisplayEdge](cap(d.Edges))
		operationCount = len(d.Row.Operations)
	}
	return MemorySnapshot{Projections: 1, Operations: operationCount, RecentItems: len(p.recent), ChildPlanSlots: len(p.children),
		ProjectionBytes: bytes, OperationRawCapacityBytes: p.operationRawCapacity}
}

func slots[T any](n int) int64 {
	var sample T
	return int64(n) * int64(unsafe.Sizeof(sample))
}

func operationRawCapacity(op operation.Operation) int64 {
	return int64(cap(op.State)) + int64(cap(op.Idempotency()))
}

func (m *projectionMemory) replace(before, after MemorySnapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := &m.snapshot
	s.Projections += after.Projections - before.Projections
	s.Operations += after.Operations - before.Operations
	s.RecentItems += after.RecentItems - before.RecentItems
	s.ChildPlanSlots += after.ChildPlanSlots - before.ChildPlanSlots
	s.ProjectionBytes += after.ProjectionBytes - before.ProjectionBytes
	s.OperationRawCapacityBytes += after.OperationRawCapacityBytes - before.OperationRawCapacityBytes
}

func (p *Panel) MemorySnapshot() MemorySnapshot {
	m := &p.client.Model.memory
	m.mu.Lock()
	start := time.Now()
	snapshot := m.snapshot
	snapshot.LockNS = time.Since(start).Nanoseconds()
	m.mu.Unlock()
	snapshot.TranscriptItemSlots = int(p.transcriptSlots.Load())
	return snapshot
}
