package permission

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"time"
)

func grantRequest(id string) Request {
	return Request{ID: id, Tool: "Bash", Scope: "same clipped text", Privileged: true, RememberKey: strings.Repeat("ab", 32)}
}

func remember(t *testing.T, c *Controller, ctx context.Context, key string) {
	t.Helper()
	r := grantRequest("seed")
	result := c.Request(ctx, r)
	s := c.Snapshot()
	if len(s.Pending) != 1 || !s.Pending[0].CanRemember {
		t.Fatal(s)
	}
	data, err := json.Marshal([]any{s, r})
	if err != nil || strings.Contains(string(data), r.RememberKey) {
		t.Fatal("private identity in public data", err)
	}
	if err := c.DecideAndRemember(key, s.Revision, r.ID); err != nil {
		t.Fatal(err)
	}
	p := getPermit(t, result)
	defer p.Release()
	if p.Denial != nil || p.Decision.State != "allow_session" || c.Snapshot().Remembered != 1 {
		t.Fatal(p.Decision, c.Snapshot())
	}
}

func TestSessionGrantExactMatchAndLifetime(t *testing.T) {
	c, ctx, key := humanController(t, Unrestricted(), 0)
	humanMode(t, c, key, Ask)
	remember(t, c, ctx, key)
	r := grantRequest("repeat")
	p := getPermit(t, c.Request(ctx, r))
	defer p.Release()
	if p.Denial != nil || p.Decision.State != "allow_session" || FromContext(p.Context).CheckProcess() != nil {
		t.Fatal(p.Decision)
	}
	constrained := getPermit(t, c.Request(WithPolicy(ctx, DenyAll()), grantRequest("restricted")))
	defer constrained.Release()
	if constrained.Context != nil && FromContext(constrained.Context).CheckProcess() == nil {
		t.Fatal("grant escaped caller ceiling")
	}
	changed := grantRequest("different")
	changed.RememberKey = strings.Repeat("cd", 32)
	otherTool := grantRequest("tool")
	otherTool.Tool = "write"
	changedResult, otherResult := c.Request(ctx, changed), c.Request(ctx, otherTool)
	s, ch := c.Watch()
	if len(s.Pending) != 2 {
		t.Fatal(s)
	}
	c.OnModeChange = func(m Mode) {
		if m == Ask {
			t.Error("same-mode selection notified mode storage")
		}
	}
	humanMode(t, c, key, Ask)
	select {
	case <-ch:
		t.Fatal("same-mode selection changed revision")
	default:
	}
	if p.Context.Err() != nil || c.Snapshot().Remembered != 1 || len(c.Snapshot().Pending) != 2 {
		t.Fatal("same-mode selection disturbed authority")
	}
	humanMode(t, c, key, ReadOnly)
	if p.Context.Err() == nil || c.Snapshot().Remembered != 0 {
		t.Fatal("mode change retained active authority")
	}
	for _, ch := range []<-chan Permit{changedResult, otherResult} {
		if p := getPermit(t, ch); p.Denial == nil || p.Decision.State != "revoked" {
			t.Fatal(p.Decision)
		}
	}
	if p := getPermit(t, c.Request(ctx, grantRequest("read-only"))); p.Denial == nil {
		t.Fatal("remembered under Read Only")
	}
	c.OnModeChange = nil
	humanMode(t, c, key, Ask)
	if c.AllowsSession(r.Tool, r.RememberKey) {
		t.Fatal("grant survived mode round trip")
	}
	remember(t, c, ctx, key)
	other, _, otherKey := humanController(t, Unrestricted(), 0)
	humanMode(t, other, otherKey, Ask)
	if other.AllowsSession(r.Tool, r.RememberKey) {
		t.Fatal("grant crossed sessions")
	}
	c.Close()
	if c.AllowsSession(r.Tool, r.RememberKey) || c.Snapshot().Remembered != 0 {
		t.Fatal("closed session retained grant")
	}
}

func TestSessionGrantHumanOnlyAndForget(t *testing.T) {
	c, ctx, key := humanController(t, Unrestricted(), 0)
	humanMode(t, c, key, Ask)
	r := grantRequest("pending")
	result := c.Request(ctx, r)
	rev := c.Snapshot().Revision
	if c.DecideAndRemember("", rev, r.ID) != ErrControl || c.DecideAndRemember(key, rev-1, r.ID) != ErrControl || c.DecideAndRemember(key, rev, "other") != ErrControl {
		t.Fatal("stale decision accepted")
	}
	if err := c.Answer(r.ID, true); err != nil {
		t.Fatal(err)
	}
	p := getPermit(t, result)
	p.Release()
	if p.Decision.State != "allow_once" || c.Snapshot().Remembered != 0 {
		t.Fatal("agent granted session access")
	}
	for _, invalid := range []string{"", strings.Repeat("?", 64)} {
		r.RememberKey = invalid
		result := c.Request(ctx, r)
		s := c.Snapshot()
		if len(s.Pending) != 1 || s.Pending[0].CanRemember || !errors.Is(c.DecideAndRemember(key, s.Revision, r.ID), ErrControl) {
			t.Fatal("invalid digest accepted", s)
		}
		if !c.Withdraw(r.ID) || c.Withdraw(r.ID) {
			t.Fatal("withdraw not single-use")
		}
		if p := getPermit(t, result); p.Denial == nil || p.Decision.State != "canceled" {
			t.Fatal(p.Decision)
		}
	}
	remember(t, c, ctx, key)
	rev = c.Snapshot().Revision
	if c.Forget("", rev) != ErrControl || c.Forget(key, rev-1) != ErrControl || c.Snapshot().Remembered != 1 {
		t.Fatal("stale forget accepted")
	}
	if err := c.Forget(key, rev); err != nil {
		t.Fatal(err)
	}
	result = c.Request(ctx, grantRequest("again"))
	if c.Snapshot().Remembered != 0 || !c.Withdraw("again") || getPermit(t, result).Denial == nil {
		t.Fatal("grant survived forget")
	}
}

func TestSessionGrantInheritedRace(t *testing.T) {
	c, ctx, key := humanController(t, Unrestricted(), time.Minute)
	humanMode(t, c, key, Ask)
	r := grantRequest("child")
	result := c.Request(ctx, r)
	if !c.ResolveInherited(r.ID, func(_ context.Context, tool, digest string) bool {
		if tool != r.Tool || digest != r.RememberKey {
			t.Fatal("incorrect identity")
		}
		if err := c.Answer(r.ID, false); err != nil {
			t.Fatal(err)
		}
		return true
	}) || getPermit(t, result).Denial == nil {
		t.Fatal("stale response overrode denial")
	}
	result = c.Request(ctx, r)
	if c.ResolveInherited(r.ID, func(context.Context, string, string) bool { return false }) {
		t.Fatal("miss bypassed parent")
	}
	if !c.ResolveInherited(r.ID, func(context.Context, string, string) bool { return true }) {
		t.Fatal("valid hit needs parent")
	}
	p := getPermit(t, result)
	defer p.Release()
	if p.Denial != nil || p.Decision.State != "allow_session" || c.Snapshot().Remembered != 0 || c.Withdraw(r.ID) {
		t.Fatal("grant improperly copied or revoked")
	}
	r.ID = "stale"
	result = c.Request(ctx, r)
	if !c.ResolveInherited(r.ID, func(context.Context, string, string) bool { humanMode(t, c, key, ReadOnly); return true }) || getPermit(t, result).Denial == nil {
		t.Fatal("late reply bypassed mode change")
	}
}
