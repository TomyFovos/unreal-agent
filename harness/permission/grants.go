package permission

import (
	"context"
	"encoding/hex"
	"time"
)

// Only the interactive root holds grants. Descendants ask their live parent
// chain for a match, rather than keeping an independent copy in each child.
type grantIdentity struct {
	tool, digest string
}

func validRememberKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	var buf [32]byte
	_, err := hex.Decode(buf[:], []byte(key))
	return err == nil
}

func (p *pendingApproval) view() Pending {
	r := p.request
	return Pending{ID: r.ID, Tool: r.Tool, Scope: r.Scope, Deadline: p.deadline, CanRemember: validRememberKey(r.RememberKey)}
}

// Forget removes grants for subsequent admissions, without canceling
// already authorized work or answering unrelated pending requests.
func (c *Controller) Forget(key string, rev uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.validControl(key, rev) || c.mode != Ask {
		return ErrControl
	}
	if len(c.remembered) != 0 {
		c.lease = key
		clear(c.remembered)
		c.notifyLocked()
	}
	return nil
}

// Withdraw cancels an unanswered request. It never revokes a permit already
// issued, including one issued concurrently while a caller changed plans.
func (c *Controller) Withdraw(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.pending[id]
	if p == nil {
		return false
	}
	c.finishLocked(p, c.denied(c.mode, "canceled"))
	return true
}

// AllowsSession checks a descendant's request at the root of a live tree.
// It never grants access outside the descendant's own mode and ceiling.
func (c *Controller) AllowsSession(tool, digest string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.remembered[grantIdentity{tool, digest}]
	return ok && c.mode == Ask && c.ctx.Err() == nil
}

// ResolveInherited asks the parent before sending an approval request for
// a human-approved operation. The child's permission checks have already
// run in request. No transport or untrusted callbacks run under the lock.
// True means this request no longer needs a parent decision.
func (c *Controller) ResolveInherited(id string, lookup func(ctx context.Context, tool, digest string) bool) bool {
	c.mu.Lock()
	p := c.pending[id]
	if p == nil || c.ctx.Err() != nil {
		c.mu.Unlock()
		return true
	}
	if !validRememberKey(p.request.RememberKey) {
		c.mu.Unlock()
		return false
	}
	c.mu.Unlock()
	allowed := lookup(p.ctx, p.request.Tool, p.request.RememberKey)
	c.mu.Lock()
	defer c.mu.Unlock()
	// A withdrawal, mode change, or an explicit decision always wins over a
	// stale lookup. A new operation may reuse the old ID.
	if c.pending[id] != p || c.ctx.Err() != nil || c.mode != Ask || p.ctx.Err() != nil || !p.deadline.IsZero() && !time.Now().Before(p.deadline) {
		return true
	}
	if !allowed {
		return false
	}
	c.finishLocked(p, c.permitLocked(p.ctx, p.request, "allow_session", c.maximum))
	return true
}

// Awaiting distinguishes a real unanswered request from an admission in flight.
func (c *Controller) Awaiting(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.pending[id]
	return c.ctx.Err() == nil && p != nil && p.ctx.Err() == nil && (p.deadline.IsZero() || time.Now().Before(p.deadline))
}
