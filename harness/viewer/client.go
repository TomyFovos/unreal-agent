package viewer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

var ErrWatching = errors.New("a viewer is already watching this session")

type Notice struct {
	// ChangedChildren only prioritizes reads of already authorized targets.
	ChangedChildren []session.ID
	SessionID       session.ID
	Err             error
}

// Client owns one observation stream per session; callbacks run in Watch's
// goroutine and must return promptly. Model may be read concurrently by a UI.
type Client struct {
	Reader     Reader
	Model      *Model
	Controls   Controls
	PageSize   int
	Capacity   int
	RetryDelay time.Duration
	mu         sync.Mutex
	watching   map[session.ID]bool
}

func NewClient(reader Reader, model *Model, controls Controls) *Client {
	if model == nil {
		model = New(Options{})
	}
	return &Client{Reader: reader, Model: model, Controls: controls, PageSize: 128, Capacity: 128, RetryDelay: 250 * time.Millisecond,
		watching: map[session.ID]bool{}}
}
func (c *Client) sizes() (int, int) {
	page, capacity := c.PageSize, c.Capacity
	if page < 1 || page > 4096 {
		page = 128
	}
	if capacity < 1 || capacity > 4096 {
		capacity = 128
	}
	return page, capacity
}
func (c *Client) enter(id session.ID) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.watching[id] {
		return ErrWatching
	}
	c.watching[id] = true
	return nil
}
func (c *Client) leave(id session.ID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.watching, id)
	c.Model.mu.Lock()
	defer c.Model.mu.Unlock()
	if p := c.Model.sessions[id]; p != nil && p.runtime != RuntimeUnknown {
		p.runtime = RuntimeUnknown
		c.Model.rowChanged(id)
	}
}
func (c *Client) appendPage(ctx context.Context, id session.ID, after sessionstore.Sequence, view host.View) error {
	var removed []operation.ID
	if reader, ok := c.Reader.(OperationReader); ok {
		var unfinished []operation.ID
		c.Model.mu.Lock()
		if p := c.Model.sessions[id]; p != nil && !p.resync && p.cursor == after && p.view.Generation == view.Generation &&
			view.Revision > p.view.Revision {
			unfinished = slices.Collect(maps.Keys(p.unfinished))
		}
		c.Model.mu.Unlock()
		if len(unfinished) != 0 && view.Session.Session.ID == id && validPage(after, view.History) {
			var err error
			removed, err = ResolvePageOperations(ctx, reader, id, unfinished, &view)
			if err != nil {
				return err
			}
		}
	}
	return c.Model.appendPage(id, after, view, removed)
}

func (c *Client) pages(ctx context.Context, id session.ID, v host.View) error {
	if err := c.Model.Replace(id, v); err != nil {
		return err
	}
	page, _ := c.sizes()
	for v.History.More {
		after := v.History.NextAfter
		next, err := c.Reader.Inspect(ctx, id, after, page)
		if err != nil {
			return err
		}
		if err = c.appendPage(ctx, id, after, next); err != nil {
			return err
		}
		v = next
	}
	return nil
}

func (c *Client) seedPagedObservation(ctx context.Context, id session.ID) (host.View, bool, error) {
	if reader, ok := c.Reader.(PagedObservationReader); ok {
		var last host.View
		received := false
		err := reader.ObservePages(ctx, id, c.Model.options.RecentLimit, func(v host.View) error {
			if !received {
				received = true
				if err := c.Model.Replace(id, v); err != nil {
					return err
				}
			} else {
				if !last.History.More {
					return ErrInvalidPage
				}
				if err := c.Model.AppendPage(id, last.History.NextAfter, v); err != nil {
					return err
				}
			}
			v.History.Items, v.Operations = nil, nil
			last = v
			return nil
		})
		if received || !errors.Is(err, ErrUnavailable) {
			if err == nil && (!received || last.History.More) {
				err = ErrInvalidPage
			}
			return last, true, err
		}
	}
	return host.View{}, false, nil
}

func (c *Client) observe(ctx context.Context, id session.ID) (host.View, bool, error) {
	reader, ok := c.Reader.(ObservationReader)
	if !ok {
		return host.View{}, false, nil
	}
	v, err := reader.Observe(ctx, id, c.Model.options.RecentLimit)
	if errors.Is(err, ErrUnavailable) {
		return host.View{}, false, nil
	}
	return v, true, err
}

// Refresh reads current state without starting or resuming any runtime.
func (c *Client) Refresh(ctx context.Context, id session.ID) error {
	return c.refresh(ctx, id, false)
}

func (c *Client) refresh(ctx context.Context, id session.ID, topology bool) error {
	if c.Reader == nil {
		return ErrUnavailable
	}
	read := c.Reader.Inspect
	if r, ok := c.Reader.(topologyInspector); topology && ok {
		read = r.InspectTopology
	}
	if err := c.enter(id); err != nil {
		return err
	}
	defer func() { c.mu.Lock(); delete(c.watching, id); c.mu.Unlock() }()
	page, _ := c.sizes()
	c.Model.mu.Lock()
	previous := c.Model.sessions[id]
	after := sessionstore.BeforeFirst
	generation := ""
	var revision uint64
	if previous != nil && !previous.resync && !previous.more {
		after, generation, revision = previous.cursor, previous.view.Generation, previous.view.Revision
	}
	c.Model.mu.Unlock()
	inspect := func() (host.View, error) {
		if after == 0 {
			if v, used, err := c.seedPagedObservation(ctx, id); used {
				if err != nil {
					return host.View{}, err
				}
				after, generation, revision = v.History.NextAfter, v.Generation, v.Revision
			} else if v, used, err := c.observe(ctx, id); used {
				return v, err
			}
		}
		return read(ctx, id, after, page)
	}
	v, err := inspect()
	if after != 0 && (err != nil || v.Generation != generation || v.Revision < revision || !validPage(after, v.History)) {
		after = 0
		v, err = inspect()
	}
	if err != nil {
		c.Model.Disconnect(id)
		return err
	}
	if after == 0 {
		err = c.Model.Replace(id, v)
	} else {
		err = c.appendPage(ctx, id, after, v)
	}
	for err == nil && v.History.More {
		after = v.History.NextAfter
		v, err = read(ctx, id, after, page)
		if err == nil {
			err = c.appendPage(ctx, id, after, v)
		}
	}
	if err != nil {
		c.Model.Invalidate(id)
	}
	return err
}

// History returns an explicit bounded persisted transcript page without changing
// the live projection or token aggregates.
func (c *Client) History(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int) (host.HistoryPage, error) {
	if c.Reader == nil {
		return host.HistoryPage{}, ErrUnavailable
	}
	if limit < 1 || limit > 4096 {
		return host.HistoryPage{}, ErrInvalidPage
	}
	if r, ok := c.Reader.(interface {
		childHistory(context.Context, session.ID, sessionstore.Sequence, int) (host.HistoryPage, error)
	}); ok {
		page, err := r.childHistory(ctx, id, after, limit)
		if err != nil {
			return host.HistoryPage{}, err
		}
		if !validPage(after, page) {
			return host.HistoryPage{}, ErrInvalidPage
		}
		return page, nil
	}
	v, err := c.Reader.Inspect(ctx, id, after, limit)
	if err != nil {
		return host.HistoryPage{}, err
	}
	if v.Session.Session.ID != id || !validPage(after, v.History) {
		return host.HistoryPage{}, ErrInvalidPage
	}
	return copyValue(v.History)
}

// Watch resubscribes from canonical state after a gap or disconnected live
// stream. A stopped/read-only snapshot completes after its history is loaded.
func (c *Client) Watch(ctx context.Context, id session.ID, changed func(Notice)) error {
	if c.Reader == nil {
		return ErrUnavailable
	}
	if err := c.enter(id); err != nil {
		return err
	}
	defer c.leave(id)
	notify := func(err error, ids ...session.ID) {
		if changed != nil {
			changed(Notice{SessionID: id, Err: err, ChangedChildren: ids})
		}
	}
	for {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		page, capacity := c.sizes()
		c.Model.mu.Lock()
		after := sessionstore.BeforeFirst
		generation := ""
		stopped := false
		var revision uint64
		if p := c.Model.sessions[id]; p != nil && !p.resync && !p.more {
			after, generation = p.cursor, p.view.Generation
			stopped, revision = !p.view.Running, p.view.Revision
		}
		c.Model.mu.Unlock()
		if stopped && generation != "" {
			if reader, ok := c.Reader.(VersionReader); ok {
				if version, err := reader.Version(ctx, id); err == nil && version.Generation == generation && version.Revision == revision {
					return nil
				}
			}
		}
		version := c.Model.Version()
		subscribe := func() (host.Subscription, error) {
			if after == 0 {
				v, used, err := c.seedPagedObservation(ctx, id)
				if !used {
					v, used, err = c.observe(ctx, id)
					if used && err == nil {
						err = c.Model.Replace(id, v)
					}
				}
				if used {
					if err != nil {
						return host.Subscription{}, err
					}
					after, generation, revision = v.History.NextAfter, v.Generation, v.Revision
				}
			}
			return c.Reader.Subscribe(ctx, id, after, page, capacity)
		}
		sub, err := subscribe()
		if after != 0 && (err != nil || sub.Initial.Generation != generation || sub.Initial.Revision < revision || !validPage(after, sub.Initial.History)) {
			if err == nil && sub.Cancel != nil {
				sub.Cancel()
			}
			after = 0
			sub, err = subscribe()
		}
		if err == nil {
			if sub.Cancel == nil {
				sub.Cancel = func() {}
			}
			if after == 0 {
				err = c.pages(ctx, id, sub.Initial)
			} else {
				v := sub.Initial
				err = c.appendPage(ctx, id, after, v)
				for err == nil && v.History.More {
					after = v.History.NextAfter
					v, err = c.Reader.Inspect(ctx, id, after, page)
					if err == nil {
						err = c.appendPage(ctx, id, after, v)
					}
				}
			}
			running := sub.Initial.Running
			sub.Initial = host.View{}
			if err == nil {
				if c.Model.Version() != version {
					notify(nil)
				}
				if !running {
					sub.Cancel()
					return nil
				}
				err = c.consume(ctx, id, sub, notify)
			}
			sub.Cancel()
			if err == nil {
				return nil
			}
		}
		if context.Cause(ctx) != nil {
			return context.Cause(ctx)
		}
		c.Model.Invalidate(id)
		notify(err)
		delay := c.RetryDelay
		if delay <= 0 {
			delay = 250 * time.Millisecond
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return context.Cause(ctx)
		case <-timer.C:
		}
	}
}
func (c *Client) consume(ctx context.Context, id session.ID, sub host.Subscription, notify func(error, ...session.ID)) error {
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case event, ok := <-sub.Events:
			if !ok {
				return ErrResync
			}
			version := c.Model.Version()
			var children []session.ID
			err := c.Model.apply(id, event, &children)
			if errors.Is(err, ErrStale) {
				continue
			}
			if err != nil {
				return err
			}
			if c.Model.Version() != version {
				notify(nil, children...)
			}
			if event.Kind == "stopped" {
				return nil
			}
		}
	}
}
func (c *Client) request(child session.ID, inputID string, text string) (ControlRequest, error) {
	if inputID == "" {
		return ControlRequest{}, fmt.Errorf("control requires a stable input ID")
	}
	detail, ok := c.Model.Detail(child, time.Now())
	if !ok || detail.Row.ParentID == "" || detail.Row.Problem != "" || detail.Row.Finish != nil {
		return ControlRequest{}, ErrUnavailable
	}
	parent, ok := c.Model.Detail(detail.Row.ParentID, time.Now())
	if !ok || parent.Row.Generation == "" || parent.Row.Runtime != RuntimeRunning || parent.Row.NeedsResync || parent.Row.Problem != "" || terminal(detail.Row.ParentOperationStatus) {
		return ControlRequest{}, ErrUnavailable
	}
	return ControlRequest{ParentID: parent.Row.ID, ParentGeneration: parent.Row.Generation, OperationID: detail.Row.ParentOperationID, ChildID: child, InputID: inbox.ID(inputID), Text: text}, nil
}

// Steer, Cancel and Resume only call the owning Host control adapter. Success
// does not optimistically change displayed state; wait for committed events.
func (c *Client) Steer(ctx context.Context, child session.ID, inputID, text string) (host.Receipt, error) {
	if text == "" {
		return host.Receipt{}, fmt.Errorf("steering text is empty")
	}
	return c.control(ctx, "steer", child, inputID, text)
}
func (c *Client) Cancel(ctx context.Context, child session.ID, inputID, reason string) (host.Receipt, error) {
	return c.control(ctx, "cancel", child, inputID, reason)
}
func (c *Client) Resume(ctx context.Context, child session.ID, inputID string) error {
	_, err := c.control(ctx, "resume", child, inputID, "")
	return err
}
func (c *Client) control(ctx context.Context, action string, child session.ID, inputID, text string) (host.Receipt, error) {
	if c.Controls == nil {
		return host.Receipt{}, ErrUnavailable
	}
	req, err := c.request(child, inputID, text)
	if err != nil {
		return host.Receipt{}, err
	}
	var receipt host.Receipt
	switch action {
	case "steer":
		receipt, err = c.Controls.SteerChild(ctx, req)
	case "cancel":
		receipt, err = c.Controls.CancelChild(ctx, req)
	case "resume":
		err = c.Controls.ResumeChild(ctx, req)
	}
	return receipt, err
}
