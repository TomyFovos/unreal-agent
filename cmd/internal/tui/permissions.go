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
		old.Stopped == current.Stopped && old.Mode == current.Mode && slices.Equal(old.Pending, current.Pending) {
		return p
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
		} else if p.Selection < 3 {
			// On reconnect an untouched menu can follow the current mode.
			// Never carry a different choice over to a new revision.
			if len(old.Pending) == 0 && len(current.Pending) == 0 && permissionModes[p.Selection] == old.Mode {
				return permissionPicker(s)
			}
		} else {
			if i := slices.Index(current.Pending, old.Pending[p.Selection-3]); i >= 0 {
				next := permissionPicker(s)
				next.Selection = i + 3
				return next
			}
		}
		// A mode change would revoke all pending operations, including ones
		// that arrived while this menu was open. Require a fresh selection.
	}
	// A pending Enter must neither grant the next operation nor set a mode.
	return &Picker{Kind: "permission-changed", Title: "確認対象が変わりました", Options: []string{"権限一覧に戻る"}}
}

var permissionModes = [...]permission.Mode{permission.ReadOnly, permission.Ask, permission.FullAccess}

func permissionPicker(s Snapshot) *Picker {
	p := &Picker{Kind: "permissions", Title: "Permissions · " + s.Permissions.Mode.Label(), Hint: "権限を選んでください", permissionSelection: permissionView(s), Options: []string{"Read Only · 読むだけ", "Ask · 書き込みと実行の前に確認", "Full Access · 確認なし。OS の隔離ではありません"}}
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
	for _, op := range s.Permissions.Pending {
		p.Options = append(p.Options, "確認: "+SafeText(op.Tool)+" · "+SafeText(op.Scope))
	}
	return p
}

// operationPermissionConfirmation shows what will run first and starts on
// Allow once; Deny is one step down.
func operationPermissionConfirmation(s Snapshot, op permission.Pending) *Picker {
	p := &Picker{Kind: "permission-once", Title: "Allow " + toolLabel(SafeText(op.Tool)) + "?", Options: []string{"Allow once", "Deny"}, permissionSelection: permissionView(s), Instructions: []string{SafeText(op.Scope)}}
	p.permissionSelection.operation = op
	if op.Tool == "Bash" {
		p.Footer = append(p.Footer, "Runs as you, with your files, network and credentials; no OS sandbox.")
	}
	p.Footer = append(p.Footer,
		"Esc: answer later in /permissions. /stop cancels the operation.")
	return p
}

func toolLabel(name string) string {
	if name != "" && name[0] >= 'a' && name[0] <= 'z' {
		return string(name[0]-'a'+'A') + name[1:]
	}
	return name
}

// permissionGrants reports whether confirming the picker's selection grants.
func permissionGrants(p *Picker) bool {
	switch p.Kind {
	case "permission-once":
		return p.Selection == 0
	}
	return false
}

func permissionControlAction(p *Picker) permission.ControlRequest {
	r := permission.ControlRequest{Expected: p.permissionSelection.Revision}
	if p.Kind == "permission-once" {
		r.Action = "decide"
		r.Operation = p.permissionSelection.operation.ID
		r.Allow = permissionGrants(p)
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
