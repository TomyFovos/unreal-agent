package subagent

import (
	"context"
	"time"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

// This capability follows the trusted session context into its children.
// No grants are cached, copied into a task, or sent as model messages.
type parentGrantsKey struct{}
type grantQuery struct {
	Tool, Digest string
}

func lookupGrant(ctx context.Context, q grantQuery) bool {
	c := permission.ControllerFromContext(ctx)
	if c == nil || ctx.Err() != nil {
		return false
	}
	if parent, _ := ctx.Value(parentGrantsKey{}).(*endpoint); parent != nil {
		return c.Snapshot().Mode == permission.Ask &&
			parent.consultGrant(ctx, q.Tool, q.Digest) &&
			c.Snapshot().Mode == permission.Ask
	}
	return c.AllowsSession(q.Tool, q.Digest)
}

func (e *endpoint) consultGrant(ctx context.Context, tool, digest string) bool {
	if ctx.Err() != nil || e.ctx.Err() != nil {
		return false
	}
	f := e.envelope("grant_check")
	f.ID = inbox.ID(uuid.New().String())
	f.Grant = &grantQuery{tool, digest}
	ch := make(chan bool, 1)
	e.mu.Lock()
	if e.grants == nil {
		e.grants = make(map[inbox.ID]chan bool)
	}
	e.grants[f.ID] = ch
	e.mu.Unlock()
	defer func() { e.mu.Lock(); delete(e.grants, f.ID); e.mu.Unlock() }()

	// Canceling a single operation must never tear down the shared pipe.
	if e.write(e.ctx, f) != nil {
		return false
	}
	// An unavailable lookup falls back to the existing parent decision.
	// This deadline never decides the operation or expires a human prompt.
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case allowed := <-ch:
		return allowed && e.ctx.Err() == nil && ctx.Err() == nil
	case <-ctx.Done():
	case <-e.ctx.Done():
	case <-timer.C:
	}
	return false
}
