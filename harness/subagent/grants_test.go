package subagent

import (
	"context"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/permission"
)

func grantController(t *testing.T, ctx context.Context) (*permission.Controller, context.Context, string) {
	t.Helper()
	c := permission.NewController(ctx, permission.DenyAll(), permission.Unrestricted(), 0)
	t.Cleanup(c.Close)
	key, release := c.AcquireControl()
	t.Cleanup(release)
	if err := c.SetMode(key, c.Snapshot().Revision, permission.Ask); err != nil {
		t.Fatal(err)
	}
	return c, permission.WithController(ctx, c), key
}

func grantLink(t *testing.T, parent context.Context) *endpoint {
	t.Helper()
	ep := &endpoint{ctx: t.Context(), connection: "connection", local: "child", remote: "parent"}
	ep.write = func(ctx context.Context, f frame) error {
		if f.Kind != "grant_check" || f.ID == "" || f.Grant == nil {
			t.Fatal("invalid query", f.Kind)
		}
		reply := frame{Connection: ep.connection, Sender: ep.remote, Target: ep.local, Kind: "grant_result", ID: f.ID, Granted: lookupGrant(parent, *f.Grant)}
		return ep.accept(reply)
	}
	return ep
}

func TestGrandchildLooksUpEachGrantAtRoot(t *testing.T) {
	root, rootCtx, key := grantController(t, t.Context())
	upstream := grantLink(t, rootCtx)
	child, childCtx, _ := grantController(t, context.WithValue(t.Context(), parentGrantsKey{}, upstream))
	downstream := grantLink(t, childCtx)
	r := permission.Request{ID: "seed", Tool: "Bash", Privileged: true, RememberKey: strings.Repeat("ab", 32)}
	check := func() bool { return downstream.consultGrant(t.Context(), r.Tool, r.RememberKey) }
	seed := func() {
		result := root.Request(rootCtx, r)
		if err := root.DecideAndRemember(key, root.Snapshot().Revision, r.ID); err != nil {
			t.Fatal(err)
		}
		p := <-result
		p.Release()
		if p.Denial != nil {
			t.Fatal(p.Denial)
		}
	}
	if check() {
		t.Fatal("allowed without grant")
	}
	seed()
	if !check() {
		t.Fatal("no grant for grandchild")
	}
	if err := child.Follow(permission.ReadOnly); err != nil || check() {
		t.Fatal("middle controller not in Ask", err)
	}
	if err := child.Follow(permission.Ask); err != nil || !check() {
		t.Fatal("missing grant on resumed Ask", err)
	}
	if err := root.Forget(key, root.Snapshot().Revision); err != nil || check() {
		t.Fatal("stale grant after forget", err)
	}
	seed()
	if err := root.SetMode(key, root.Snapshot().Revision, permission.ReadOnly); err != nil || check() {
		t.Fatal("stale child mode allowed a grant", err)
	}
	if err := root.SetMode(key, root.Snapshot().Revision, permission.Ask); err != nil {
		t.Fatal(err)
	}
	seed()
	root.Close()
	if check() {
		t.Fatal("closed root kept grants")
	}
}

func TestGrantLookupCancellationAndStaleReply(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ep := &endpoint{ctx: t.Context(), connection: "connection", local: "child", remote: "parent"}
	var reply frame
	ep.write = func(writeCtx context.Context, f frame) error {
		reply = frame{Connection: "other", Sender: ep.remote, Target: ep.local, Kind: "grant_result", ID: f.ID, Granted: true}
		if ep.accept(reply) == nil {
			t.Fatal("mismatched connection accepted")
		}
		cancel()
		if writeCtx.Err() != nil {
			t.Fatal("operation canceled connection")
		}
		return nil
	}
	if ep.consultGrant(ctx, "Bash", strings.Repeat("ab", 32)) || len(ep.grants) != 0 {
		t.Fatal("canceled lookup retained")
	}
	reply.Connection = ep.connection
	if err := ep.accept(reply); err != nil {
		t.Fatal("late reply should be ignored", err)
	}
}
