package viewer

import (
	"fmt"
	"slices"
	"sync"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
)

type parentIdentity struct {
	generation  string
	revision    uint64
	children    map[session.ID][]operation.ID
	byOperation map[operation.ID]session.ID
	problems    map[operation.ID]error
}

func (p *parentIdentity) apply(parent session.ID, op operation.Operation) {
	child, ok, err := DecodeSubagent(parent, op)
	if err != nil {
		if p.problems == nil {
			p.problems = make(map[operation.ID]error)
		}
		p.problems[op.ID] = err
	} else {
		delete(p.problems, op.ID)
	}
	if previous, found := p.byOperation[op.ID]; found {
		if ok && previous == child.ID {
			return
		}
		ids := p.children[previous]
		if len(ids) == 1 {
			delete(p.children, previous)
		} else {
			i := slices.Index(ids, op.ID)
			p.children[previous] = slices.Delete(ids, i, i+1)
		}
		delete(p.byOperation, op.ID)
	}
	if ok {
		p.byOperation[op.ID] = child.ID
		p.children[child.ID] = append(p.children[child.ID], op.ID)
	}
}

// This cache belongs to the serving Host, never to a Session or its writer.
// Every request still checks the owning parent and the child's configuration.
type parentReadCache struct {
	mu      sync.Mutex
	parents map[session.ID]parentIdentity
	visible map[session.ID]*indexedChild
	proofs  map[session.ID]*childLineageProof
	scopes  map[string]*childScope
	metrics *host.ChildReadCacheMetrics
}

func newParentReadCache() *parentReadCache {
	return &parentReadCache{parents: make(map[session.ID]parentIdentity),
		visible: make(map[session.ID]*indexedChild), proofs: make(map[session.ID]*childLineageProof), scopes: make(map[string]*childScope)}
}

// Caller holds c.mu. Root edges use the owner's committed operations.
func (c *parentReadCache) childOperation(owner *host.Session, id session.ID) (operation.ID, error) {
	parent := owner.ID
	p := c.parents[parent]
	if p.generation != owner.Generation {
		p = parentIdentity{}
	}
	var reinterpreted uint64
	revision, err := owner.SyncRemoteOperations(p.revision, func() {
		p = parentIdentity{generation: owner.Generation, children: make(map[session.ID][]operation.ID), byOperation: make(map[operation.ID]session.ID)}
	}, func(op operation.Operation) {
		reinterpreted++
		p.apply(parent, op)
	})
	c.reinterpreted(reinterpreted)
	if err != nil {
		delete(c.parents, parent)
		return "", err
	}
	p.revision = revision
	c.parents[parent] = p
	if len(p.problems) > 0 {
		var first operation.ID
		for op := range p.problems {
			if first == "" || op < first {
				first = op
			}
		}
		return "", p.problems[first]
	}
	ids := p.children[id]
	switch len(ids) {
	case 0:
		return "", ErrUnavailable
	case 1:
		return ids[0], nil
	default:
		return "", fmt.Errorf("ambiguous child identity")
	}
}

func (c *parentReadCache) reinterpreted(n uint64) {
	if c.metrics != nil && n != 0 {
		c.metrics.Reinterpreted(n)
	}
}
