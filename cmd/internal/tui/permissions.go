package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

// Keep one watch per running session. A failed dial and a stream that closes
// immediately both need a delay; never retry a permission decision.
func watchPermissions(ctx context.Context, generation string, watch func(context.Context, string) (permission.ControlConnection, error), events chan<- permissionWatchResult) {
	send := func(event permissionWatchResult) bool {
		event.generation = generation
		select {
		case events <- event:
			return true
		case <-ctx.Done():
			return false
		}
	}
	forward := func(conn permission.ControlConnection) {
		defer conn.Cancel()
		if !send(permissionWatchResult{connection: conn}) {
			return
		}
		for {
			select {
			case snapshot, ok := <-conn.Updates:
				if !ok || !send(permissionWatchResult{snapshot: &snapshot}) {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}
	delay := time.Second
	for ctx.Err() == nil {
		conn, err := watch(ctx, generation)
		if err == nil {
			started := time.Now()
			forward(conn)
			if time.Since(started) >= time.Second {
				delay = time.Second
			}
		}
		unsupported := errors.Is(err, errors.ErrUnsupported)
		if ctx.Err() != nil || !send(permissionWatchResult{disconnected: true, unsupported: unsupported}) || unsupported {
			return
		}
		var unavailable *gateway.Error
		if errors.As(err, &unavailable) && unavailable.Code == "permission_control_unavailable" {
			// Sessions without a permission controller cannot acquire one in this generation.
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(30*time.Second, delay*2)
		}
	}
}

func (m *Model) setPermissions(generation string, snapshot permission.ModeSnapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.Generation != generation || snapshot.Revision < m.state.Permissions.Revision {
		return
	}
	snapshot.Pending = append([]permission.Pending(nil), snapshot.Pending...)
	m.state.Permissions = snapshot
	m.state.Version++
}

// Bind menu rows and confirmations to the snapshot actually shown. The same
// row number can name an unrelated operation after the queue changes.
type permissionSelection struct {
	generation string
	permission.ModeSnapshot
	operation permission.Pending
}

func permissionView(s Snapshot) *permissionSelection {
	v := &permissionSelection{generation: s.Generation, ModeSnapshot: s.Permissions}
	v.Pending = slices.Clone(v.Pending)
	return v
}

func refreshPermissionPicker(p *Picker, s Snapshot) *Picker {
	if p == nil || p.permissionSelection == nil {
		return p
	}
	old, current := p.permissionSelection, s.Permissions
	if old.generation == s.Generation && old.Revision == current.Revision && old.Enabled == current.Enabled &&
		old.Stopped == current.Stopped && old.Mode == current.Mode && old.Remembered == current.Remembered && slices.Equal(old.Pending, current.Pending) {
		return p
	}
	if p.Kind == "permission-once" && (!current.Enabled || current.Stopped || old.Mode != current.Mode) {
		return nil
	}
	if !current.Enabled || current.Stopped || len(p.Options) == 0 {
		return permissionPicker(s)
	}
	if old.generation == s.Generation {
		if p.Kind == "permission-once" {
			if slices.Contains(current.Pending, old.operation) {
				next := operationPermissionConfirmation(s, old.operation)
				next.Selection = p.Selection
				return next
			}
		} else if p.Selection < len(permissionModes) {
			// On reconnect an untouched menu can follow the current mode.
			// Never carry a different choice over to a new revision.
			if len(old.Pending) == 0 && len(current.Pending) == 0 && permissionModes[p.Selection] == old.Mode {
				return permissionPicker(s)
			}
		} else if op, ok := old.operationAt(p.Selection); ok && old.Mode == current.Mode {
			if i := slices.Index(current.Pending, op); i >= 0 {
				next := permissionPicker(s)
				next.Selection = i + len(permissionModes)
				return next
			}
		}
		// A mode change would revoke all pending operations, including ones
		// that arrived while this menu was open. Require a fresh selection.
	}
	// A pending Enter must neither grant the next operation nor set a mode.
	return nil
}

var permissionModes = [...]permission.Mode{permission.ReadOnly, permission.Ask, permission.FullAccess}

// The first rows change mode. A trailing "forget" action is never a
// pending operation, even when the list grows while it is selected.
func (v *permissionSelection) operationAt(row int) (permission.Pending, bool) {
	i := row - len(permissionModes)
	if i < 0 || i >= len(v.Pending) {
		return permission.Pending{}, false
	}
	return v.Pending[i], true
}

func permissionPicker(s Snapshot) *Picker {
	p := &Picker{Kind: "permissions", Title: "Permissions", permissionSelection: permissionView(s), Options: []string{"Read Only · 読み取り操作のみ許可", "Ask · 書き込みや一部の実行前に確認", "Full Access · 許可された範囲で確認なしに実行"}}
	if s.Permissions.Stopped {
		p.Title = "Permissions · 停止中"
		p.Options = nil
		p.Hint = "/resume で再開すると、前に選んだ権限を使います"
		return p
	}
	if !s.Permissions.Enabled {
		p.Options = nil
		p.Hint = "この設定では権限を変更できません。権限を選べる設定で起動してください"
		return p
	}
	switch s.Permissions.Mode {
	case permission.Ask:
		p.Selection = 1
	case permission.FullAccess:
		p.Selection = 2
	}
	p.applied = p.Selection + 1
	for _, op := range s.Permissions.Pending {
		p.Options = append(p.Options, "確認: "+SafeText(op.Tool)+" · "+SafeText(op.Scope))
	}
	if n := s.Permissions.Remembered; n > 0 {
		p.Options = append(p.Options, fmt.Sprintf("この会話と配下の「今後も許可」をすべて解除（%d件）", n))
	}
	return p
}

// Only selectable decisions go in Options. Instructions and key hints are
// outside the cursor range. Older hosts never offer a reusable grant.
func operationPermissionConfirmation(s Snapshot, op permission.Pending) *Picker {
	options := []string{"今回だけ許可"}
	if op.CanRemember {
		options = append(options, "今後も許可（この会話と配下の同じ操作）")
	}
	p := &Picker{
		Kind: "permission-once", Title: toolLabel(SafeText(op.Tool)) + " を許可しますか？",
		Options: append(options, "拒否"), permissionSelection: permissionView(s),
		Instructions: []string{SafeText(op.Scope)},
		Footer:       []string{"Esc 閉じる　/permissions で再確認"},
	}
	switch {
	case !op.CanRemember:
		p.Footer = append(p.Footer, "この操作は許可を記憶できません。")
	case op.Tool == "write" || op.Tool == "edit":
		p.Footer = append(p.Footer, "「今後も許可」はこのファイルへの同種の変更すべてに適用します。")
	}
	p.permissionSelection.operation = op
	return p
}

func toolLabel(name string) string {
	if name != "" && name[0] >= 'a' && name[0] <= 'z' {
		return string(name[0]-'a'+'A') + name[1:]
	}
	return name
}

func permissionGrants(p *Picker) bool {
	return p != nil && p.Kind == "permission-once" && (p.Selection == 0 || p.Selection == 1 && p.permissionSelection.operation.CanRemember)
}

func permissionControlAction(p *Picker) permission.ControlRequest {
	v := p.permissionSelection
	r := permission.ControlRequest{Expected: v.Revision}
	if p.Kind == "permission-once" {
		r.Operation = v.operation.ID
		if v.operation.CanRemember && p.Selection == 1 {
			r.Action = "remember"
		} else {
			r.Action = "decide"
			r.Allow = permissionGrants(p)
		}
	} else if p.Kind == "permissions" && v.Remembered > 0 && p.Selection == len(permissionModes)+len(v.Pending) {
		r.Action = "forget"
	}
	return r
}

func permissionStatus(s Snapshot) string {
	if !s.Permissions.Enabled {
		return ""
	}
	if s.Permissions.Stopped {
		return "Permissions: expired · Session stopped (selected " + s.Permissions.SelectedMode.Label() + ")"
	}
	return fmt.Sprintf("Permissions: %s", s.Permissions.Mode.Label())
}

func permissionSeparator(label string) string {
	if label != "" {
		return "  "
	}
	return ""
}
func permissionBadge(s Snapshot) string {
	if !s.Permissions.Enabled {
		return ""
	}
	if s.Permissions.Stopped {
		return "EXPIRED "
	}
	switch s.Permissions.Mode {
	case permission.ReadOnly:
		return "RO "
	case permission.Ask:
		return "ASK "
	case permission.FullAccess:
		return "FULL "
	}
	return "? "
}
