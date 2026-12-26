package gateway

import (
	"context"
	"encoding/json/v2"
	"errors"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"io"
	"net/http"
	"sync"
)

func servePermissions(w http.ResponseWriter, r *http.Request, c Config) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	if !authenticated(r.Context()) {
		writeFrame(w, framePermissions, frame{Error: "unauthenticated_control"})
		return
	}
	body, err := io.ReadAll(r.Body)
	defer clear(body)
	var q request
	if err != nil || json.Unmarshal(body, &q, json.RejectUnknownMembers(true)) != nil || q.Permission == nil {
		writeFrame(w, framePermissions, frame{Error: "invalid_permission_control"})
		return
	}
	s, err := c.Host.Attach(q.ID)
	if err != nil {
		writeFrame(w, framePermissions, frame{Error: errorCode(err)})
		return
	}
	control, err := s.PermissionControl(q.Generation)
	if err != nil {
		writeFrame(w, framePermissions, frame{Error: "permission_control_unavailable"})
		return
	}
	p := q.Permission
	if !validPermissionRequest(*p) {
		writeFrame(w, framePermissions, frame{Error: "invalid_permission_control"})
		return
	}
	var reply permission.ControlReply
	switch p.Action {
	case "watch", "observe":
		acquire := control.AcquireControl
		if p.Action == "observe" {
			acquire = control.ObserveControl
		}
		key, release := acquire()
		defer release()
		for {
			snapshot, changed := control.Watch()
			reply = permission.ControlReply{Snapshot: snapshot, Lease: key}
			if writeFrame(w, framePermissions, frame{Permission: &reply}) != nil {
				return
			}
			key = "" // authority is sent once, never repeated in projections
			select {
			case <-r.Context().Done():
				return
			case <-s.Done():
				return
			case <-changed:
			}
		}
	case "set_mode":
		err = control.SetMode(p.Lease, p.Expected, p.Mode)
	case "remember":
		err = control.DecideAndRemember(p.Lease, p.Expected, p.Operation)
	case "forget":
		err = control.Forget(p.Lease, p.Expected)
	case "decide":
		err = control.Decide(p.Lease, p.Expected, p.Operation, p.Allow)
	default:
		err = permission.ErrControl
	}
	if err != nil {
		writeFrame(w, framePermissions, frame{Error: "stale_permission_control"})
		return
	}
	reply.Snapshot = control.Snapshot()
	writeFrame(w, framePermissions, frame{Permission: &reply})
}

func validPermissionRequest(p permission.ControlRequest) bool {
	if p.Action == "watch" || p.Action == "observe" {
		return p.Lease == "" && p.Expected == 0 && p.Mode == "" && p.Operation == "" && !p.Allow
	}
	if len(p.Lease) != 64 || p.Expected == 0 {
		return false
	}
	switch p.Action {
	case "set_mode":
		return p.Mode.Valid() && p.Operation == "" && !p.Allow
	case "remember":
		return p.Mode == "" && p.Operation != "" && !p.Allow
	case "forget":
		return p.Mode == "" && p.Operation == "" && !p.Allow
	case "decide":
		return p.Mode == "" && p.Operation != ""
	}
	return false
}

// WatchPermissions preserves the exclusive, preemptive lease for existing clients.
func (c *Client) WatchPermissions(ctx context.Context, id session.ID, generation string) (permission.ControlConnection, error) {
	return c.permissionStream(ctx, id, generation, "watch")
}

// ObservePermissions subscribes without taking control. On Request, the Host
// checks the displayed generation and revision and hands off control atomically.
func (c *Client) ObservePermissions(ctx context.Context, id session.ID, generation string) (permission.ControlConnection, error) {
	connection, err := c.permissionStream(ctx, id, generation, "observe")
	var failure *Error
	if errors.As(err, &failure) && (failure.Code == "invalid_permission_control" || failure.Code == "unknown_method") {
		// An older Host can offer only a preemptive lease. Falling back would
		// silently disconnect an existing user's control.
		return permission.ControlConnection{}, errors.ErrUnsupported
	}
	return connection, err
}

func (c *Client) permissionStream(ctx context.Context, id session.ID, generation, action string) (permission.ControlConnection, error) {
	child, cancel := context.WithCancel(ctx)
	response, scanner, err := c.connect(child, "permissions", request{ID: id, Generation: generation, Permission: &permission.ControlRequest{Action: action}})
	if err != nil {
		cancel()
		return permission.ControlConnection{}, err
	}
	first, err := next(scanner)
	if err != nil || first.Permission == nil || first.Permission.Lease == "" {
		scanner.release()
		response.Body.Close()
		cancel()
		if err == nil {
			err = &Error{Code: "invalid_permission_control"}
		}
		return permission.ControlConnection{}, err
	}
	lease := first.Permission.Lease
	updates := make(chan permission.ModeSnapshot, 1)
	var once sync.Once
	closeStream := func() { once.Do(func() { cancel(); response.Body.Close() }) }
	go func() {
		defer close(updates)
		defer scanner.release()
		defer closeStream()
		for {
			f, e := next(scanner)
			if e != nil || f.Permission == nil {
				return
			}
			select {
			case updates <- f.Permission.Snapshot:
			case <-child.Done():
				return
			}
		}
	}()
	return permission.ControlConnection{Initial: first.Permission.Snapshot, Updates: updates, Cancel: closeStream, Request: func(ctx context.Context, p permission.ControlRequest) (permission.ControlReply, error) {
		if child.Err() != nil {
			return permission.ControlReply{}, &Error{Code: "permission_control_disconnected"}
		}
		p.Lease = lease
		f, e := c.call(ctx, "permissions", request{ID: id, Generation: generation, Permission: &p})
		if e != nil {
			return permission.ControlReply{}, e
		}
		if f.Permission == nil {
			return permission.ControlReply{}, &Error{Code: "invalid_permission_control"}
		}
		return *f.Permission, nil
	}}, nil
}
