package tui

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/permission"
)

func TestStoppedPermissionDisplayCannotGrant(t *testing.T) {
	s := Snapshot{Permissions: permission.ModeSnapshot{Enabled: true, Mode: permission.ReadOnly, SelectedMode: permission.FullAccess, Stopped: true}}
	if p := permissionPicker(s); len(p.Options) != 0 || !strings.Contains(p.Title, "停止中") {
		t.Fatal("stopped picker permits privilege selection")
	}
	if !strings.Contains(permissionStatus(s), "Session stopped") || permissionBadge(s) == "FULL " {
		t.Fatal("stopped status claims active Full Access")
	}
}

func humanUI(t *testing.T) (*permission.Controller, chan Key, *screenObserver, *fakeClient, <-chan error) {
	t.Helper()
	c := permission.NewController(t.Context(), permission.Unrestricted(), permission.Unrestricted(), time.Second)
	t.Cleanup(c.Close)
	f, keys, screen := newFake(), make(chan Key, 32), &screenObserver{}
	theme := Theme{Plain: true}
	done := make(chan error, 1)
	watch := func(ctx context.Context, generation string) (permission.ControlConnection, error) {
		key, release := c.AcquireControl()
		updates := make(chan permission.ModeSnapshot, 1)
		go func() {
			defer close(updates)
			defer release()
			for {
				s, changed := c.Watch()
				select {
				case updates <- s:
				case <-ctx.Done():
					return
				}
				select {
				case <-changed:
				case <-ctx.Done():
					return
				}
			}
		}()
		return permission.ControlConnection{Initial: c.Snapshot(), Updates: updates, Cancel: release,
			Request: func(ctx context.Context, r permission.ControlRequest) (permission.ControlReply, error) {
				var out permission.ControlReply
				var err error
				switch r.Action {
				case "set_mode":
					err = c.SetMode(key, r.Expected, r.Mode)
				case "decide":
					err = c.Decide(key, r.Expected, r.Operation, r.Allow)
				}
				out.Snapshot = c.Snapshot()
				return out, err
			}}, nil
	}
	go func() {
		done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: screen, Theme: &theme, Size: func() (int, int) { return 80, 24 }, WatchPermissions: watch})
	}()
	waitFor(t, func() bool { return strings.Contains(screen.text(), "[Read Only]") })
	return c, keys, screen, f, done
}

func stopHumanUI(t *testing.T, keys chan Key, done <-chan error) {
	t.Helper()
	keys <- Key{Name: "detach"}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("detach hung")
	}
}

func TestHumanTUIFullSelectionAppliesImmediatelyAndCanRevoke(t *testing.T) {
	c, keys, screen, f, done := humanUI(t)
	defer stopHumanUI(t, keys, done)
	keys <- Key{Text: "/permissions"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(screen.text(), "権限を選んでください") })
	keys <- Key{Name: "down"}
	keys <- Key{Name: "down"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool {
		return c.Snapshot().Mode == permission.FullAccess && strings.Contains(screen.text(), "[Full Access]")
	})
	keys <- Key{Text: "/permissions"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(screen.text(), "権限を選んでください") })
	keys <- Key{Name: "up"}
	keys <- Key{Name: "up"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return c.Snapshot().Mode == permission.ReadOnly })
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.inputs) != 0 {
		t.Fatal("permissions control became chat")
	}
}

func TestHumanTUIOnceDenyAndDetachNeverApprovePending(t *testing.T) {
	for _, action := range []string{"allow", "deny", "detach"} {
		t.Run(action, func(t *testing.T) {
			c, keys, screen, _, done := humanUI(t)
			keys <- Key{Text: "/permissions"}
			keys <- Key{Name: "enter"}
			waitFor(t, func() bool { return strings.Contains(screen.text(), "権限を選んでください") })
			keys <- Key{Name: "down"}
			keys <- Key{Name: "enter"}
			waitFor(t, func() bool {
				return c.Snapshot().Mode == permission.Ask && strings.Contains(screen.text(), "[Ask]")
			})
			operationCtx, cancelOperation := context.WithCancel(t.Context())
			defer cancelOperation()
			ctx := permission.WithController(permission.WithPolicy(operationCtx, permission.Unrestricted()), c)
			result := c.Request(ctx, permission.Request{ID: "pending-op", Tool: "Bash", Privileged: true, Scope: "AMBIENT filesystem, network, environment, credentials and shared mounts; no OS sandbox"})
			waitFor(t, func() bool {
				return strings.Contains(screen.text(), "Allow once") && strings.Contains(screen.text(), "Allow Bash?") && !strings.Contains(screen.text(), "pending-op") && strings.Contains(screen.text(), "AMBIENT")
			})
			if action == "detach" {
				stopHumanUI(t, keys, done)
				select {
				case <-result:
					t.Fatal("detach answered pending operation")
				default:
				}
				cancelOperation()
			} else {
				// Allow once is selected first; Deny is one step down.
				if action == "deny" {
					keys <- Key{Name: "down"}
				}
				keys <- Key{Name: "enter"}
			}
			select {
			case grant := <-result:
				if (grant.Denial == nil) != (action == "allow") {
					t.Fatal("unexpected permission outcome", grant.Decision)
				}
				if grant.Release != nil {
					grant.Release()
				}
			case <-time.After(2 * time.Second):
				t.Fatal("permission decision did not finish")
			}
			if action != "detach" {
				stopHumanUI(t, keys, done)
			}
		})
	}
}

func TestHumanTUIPermissionProjectionAndSmallDisplay(t *testing.T) {
	s := idleSnapshot()
	s.Permissions = permission.ModeSnapshot{Enabled: true, Mode: permission.ReadOnly, Revision: 5}
	for _, size := range [][2]int{{80, 24}, {16, 8}, {160, 40}} {
		u := plainUI()
		u.Picker = operationPermissionConfirmation(s, permission.Pending{ID: "op", Tool: "Bash", Scope: "echo test"})
		if size[0] == 160 {
			u.View = ViewSplit
		}
		frame := RenderFrame(s, u, size[0], size[1])
		bounds(t, frame, size[0], size[1])
		if size[0] == 16 && !strings.Contains(frameText(frame), "Allow once") {
			t.Fatal("small terminal hid approval options")
		}
		if strings.Contains(frameText(frame), "private-control-challenge") {
			t.Fatal("private control key displayed")
		}
	}
	m := NewModel("s")
	m.state.Generation = "current"
	m.state.Permissions = s.Permissions
	m.setPermissions("old", permission.ModeSnapshot{Enabled: true, Mode: permission.FullAccess, Revision: 8})
	m.setPermissions("current", permission.ModeSnapshot{Enabled: true, Mode: permission.FullAccess, Revision: 4})
	if m.Snapshot().Permissions.Mode != permission.ReadOnly {
		t.Fatal("stale projection changed current mode")
	}
	confirm := operationPermissionConfirmation(s, permission.Pending{ID: "op", Tool: "write", Scope: "Claude Code Write: /w/a.txt"})
	if confirm.Title != "Allow Write?" || confirm.Instructions[0] != "Claude Code Write: /w/a.txt" {
		t.Fatalf("confirmation does not lead with the action: %q %q", confirm.Title, confirm.Instructions)
	}
	if !permissionControlAction(confirm).Allow {
		t.Fatal("confirmation must start on Allow once")
	}
	confirm.move(1)
	if permissionControlAction(confirm).Allow || permissionGrants(confirm) {
		t.Fatal("Deny must deny")
	}

}

func runPermissionWatch(t *testing.T, watch func(context.Context, string) (permission.ControlConnection, error)) (chan Key, *screenObserver, <-chan error) {
	t.Helper()
	keys, screen, done := make(chan Key, 16), &screenObserver{}, make(chan error, 1)
	go func() {
		done <- Run(t.Context(), Config{Client: newFake(), ID: "s", Keys: keys, Output: screen,
			InitialView: ViewChat, Theme: &Theme{Plain: true}, Size: func() (int, int) { return 120, 34 }, WatchPermissions: watch})
	}()
	synctest.Wait()
	return keys, screen, done
}

func TestRunPermissionSelectionTracksOperation(t *testing.T) {
	for _, change := range []string{"reorder", "removed", "new scope", "new id"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := permission.Pending{ID: "a", Tool: "Write", Scope: "alpha.txt"}
				b := permission.Pending{ID: "b", Tool: "Write", Scope: "beta.txt"}
				state := permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 3, Pending: []permission.Pending{a, b}}
				updates := make(chan permission.ModeSnapshot, 1)
				var requests []permission.ControlRequest
				keys, screen, done := runPermissionWatch(t, func(context.Context, string) (permission.ControlConnection, error) {
					return permission.ControlConnection{Initial: state, Updates: updates, Cancel: func() {},
						Request: func(_ context.Context, r permission.ControlRequest) (permission.ControlReply, error) {
							requests = append(requests, r)
							return permission.ControlReply{}, nil
						}}, nil
				})
				defer stopHumanUI(t, keys, done)
				if !strings.Contains(screen.text(), "alpha.txt") {
					t.Fatal("initial confirmation missing", screen.text())
				}
				if change == "removed" || change == "reorder" {
					// Dismiss the first notification, then select alpha in the list.
					keys <- Key{Name: "escape"}
					keys <- Key{Text: "/permissions"}
					keys <- Key{Name: "enter"}
					keys <- Key{Name: "down"}
					keys <- Key{Name: "down"}
					synctest.Wait()
				}
				state.Revision++
				switch change {
				case "reorder":
					state.Pending = []permission.Pending{b, a}
				case "removed":
					state.Pending = []permission.Pending{b}
				case "new scope", "new id":
					if change == "new scope" {
						a.Scope = "changed.txt"
					} else {
						a.ID = "other"
					}
					state.Pending = []permission.Pending{a, b}
				}
				updates <- state
				synctest.Wait()
				if change != "reorder" {
					if strings.Contains(screen.text(), "alpha.txt") || strings.Contains(screen.text(), "Allow once") {
						t.Fatal("expired operation still offered", screen.text())
					}
					keys <- Key{Name: "enter"}
					synctest.Wait()
					if len(requests) != 0 || !strings.Contains(screen.text(), "beta.txt") || !strings.Contains(screen.text(), "権限を選んでください") {
						t.Fatal("stale Enter must only return to the updated list", requests, screen.text())
					}
					return
				}
				keys <- Key{Name: "enter"}
				synctest.Wait()
				if !strings.Contains(screen.text(), "Allow Write?") || !strings.Contains(screen.text(), "alpha.txt") {
					t.Fatal("queue reorder retargeted the confirmation", screen.text())
				}
				keys <- Key{Name: "down"} // Keep Deny even if another operation completes.
				synctest.Wait()
				state.Revision++
				state.Pending = []permission.Pending{a}
				updates <- state
				synctest.Wait()
				keys <- Key{Name: "enter"}
				synctest.Wait()
				want := permission.ControlRequest{Action: "decide", Expected: state.Revision, Operation: a.ID}
				if len(requests) != 1 || requests[0] != want {
					t.Fatalf("got %+v, want %+v", requests, want)
				}
			})
		})
	}
}

func TestPermissionConfirmationCannotCrossSessions(t *testing.T) {
	op := permission.Pending{ID: "same-id", Tool: "Write", Scope: "same-file"}
	s := Snapshot{Generation: "one", Permissions: permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 3, Pending: []permission.Pending{op}}}
	p := operationPermissionConfirmation(s, op)
	next := s
	next.Generation = "two"
	if changed := refreshPermissionPicker(p, next); changed.Kind != "permission-changed" || permissionGrants(changed) {
		t.Fatal("same-looking operation in another session reused a decision")
	}
	s.Permissions.Stopped = true
	if stopped := refreshPermissionPicker(p, s); len(stopped.Options) != 0 || permissionGrants(stopped) {
		t.Fatal("confirmation remained active after stop")
	}
}

func TestRunPermissionWatchRecoversWhileOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		var requests []permission.ControlRequest
		keys, screen, done := runPermissionWatch(t, func(context.Context, string) (permission.ControlConnection, error) {
			calls := attempts.Add(1)
			if calls == 1 {
				return permission.ControlConnection{}, errors.New("transient")
			}
			updates := make(chan permission.ModeSnapshot)
			initial := permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: uint64(calls)}
			if calls == 2 {
				initial.Mode = permission.ReadOnly
				close(updates)
			}
			return permission.ControlConnection{Initial: initial, Updates: updates, Cancel: func() {},
				Request: func(_ context.Context, r permission.ControlRequest) (permission.ControlReply, error) {
					requests = append(requests, r)
					return permission.ControlReply{}, nil
				}}, nil
		})
		defer stopHumanUI(t, keys, done)
		keys <- Key{Text: "/permissions"}
		keys <- Key{Name: "enter"}
		synctest.Wait()
		for i, delay := range []time.Duration{time.Second, 2 * time.Second} {
			time.Sleep(delay - time.Nanosecond)
			synctest.Wait()
			if calls := int(attempts.Load()); calls != i+1 {
				t.Fatalf("retry loop: got %d attempts before retry %d", calls, i+1)
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			if calls := int(attempts.Load()); calls != i+2 {
				t.Fatalf("did not retry: got %d attempts after retry %d", calls, i+1)
			}
		}
		if !strings.Contains(screen.text(), "Permissions · Ask for Approval") || !strings.Contains(screen.text(), "権限を選んでください") {
			t.Fatal("open picker missed recovery", screen.text())
		}
		keys <- Key{Name: "up"}
		keys <- Key{Name: "enter"}
		synctest.Wait()
		if len(requests) != 1 || requests[0].Mode != permission.ReadOnly || requests[0].Expected != 3 {
			t.Fatalf("wrong revision after reconnect: %+v", requests)
		}
	})
}

func TestPermissionModeRequiresNewSelectionAfterRemoteChange(t *testing.T) {
	s := Snapshot{Generation: "one", Permissions: permission.ModeSnapshot{Enabled: true, Mode: permission.Ask, Revision: 4}}
	picker := permissionPicker(s)
	picker.Selection = 2
	for _, change := range []string{"mode", "pending", "revision"} {
		next := s
		next.Permissions.Revision++
		switch change {
		case "mode":
			next.Permissions.Mode = permission.ReadOnly
		case "pending":
			next.Permissions.Pending = []permission.Pending{{ID: "new", Tool: "Write"}}
		}
		changed := refreshPermissionPicker(picker, next)
		if changed.Kind != "permission-changed" || permissionGrants(changed) {
			t.Errorf("%s change kept an old Full Access choice actionable: %+v", change, changed)
		}
	}
}

func TestPermissionWatchOlderHostDoesNotRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		keys, screen, done := runPermissionWatch(t, func(context.Context, string) (permission.ControlConnection, error) {
			attempts.Add(1)
			return permission.ControlConnection{}, errors.ErrUnsupported
		})
		defer stopHumanUI(t, keys, done)
		keys <- Key{Text: "/permissions"}
		keys <- Key{Name: "enter"}
		synctest.Wait()
		keys <- Key{Name: "enter"}
		synctest.Wait()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if attempts.Load() != 1 || !strings.Contains(screen.text(), "Host を更新してください") {
			t.Fatal("unsupported old Host was retried or not explained", attempts.Load(), screen.text())
		}
	})
}
