package viewer

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/usage"
)

const maxExtensionRequest = 128 << 10
const maxExtensionReply = 32 << 20

type extensionRequest struct {
	AnalysisView
	Action            string
	ParentID          session.ID
	ID                session.ID
	After             sessionstore.Sequence
	Limit             int
	Control           ControlRequest
	Since             string                   `json:",omitzero"`
	Display           string                   `json:",omitzero"` // view.set: chat, orchestration or split
	SubscriptionAfter *host.ObservationVersion `json:",omitzero"`
	Now               time.Time                `json:",omitzero"`
	Rows              []analysisRow            `json:",omitzero"`
	OperationID       operation.ID             `json:",omitzero"`
	Scope             string                   `json:",omitzero"`
	Visible           []session.ID             `json:",omitzero"`
}

// Only live row fields consulted by analysis cross the gateway. Short names
// keep large visible trees within the existing request cap.
type analysisRow struct {
	ID             session.ID `json:"i"`
	Runtime        Liveness   `json:"r"`
	LastActivityAt time.Time  `json:"a,omitzero"`
}
type extensionReply struct {
	ChangedChildren     []session.ID                 `json:",omitzero"`
	ScopeReady          bool                         `json:",omitzero"`
	Child               *childDisplay                `json:",omitzero"`
	History             *host.HistoryPage            `json:",omitzero"`
	AnalysisLedger      *analysisLedger              `json:",omitzero"`
	Analysis            jsontext.Value               `json:",omitzero"`
	Usage               *subagent.UsageReport        `json:",omitzero"`
	Spend               *[]usage.Spend               `json:",omitzero"`
	Operation           *operation.Operation         `json:",omitzero"`
	View                *host.View                   `json:",omitzero"`
	Receipt             *host.Receipt                `json:",omitzero"`
	SubscriptionVersion *host.ObservationVersion     `json:",omitzero"`
	SubscriptionUsage   llm.SubscriptionObservations `json:",omitzero"`
	Display             string                       `json:",omitzero"` // view.get
	Error               string                       `json:",omitzero"`
}
type ExtensionError struct{ Code string }

func (e *ExtensionError) Error() string { return "viewer: " + e.Code }
func (e *ExtensionError) Is(target error) bool {
	switch e.Code {
	case "unavailable":
		return target == ErrUnavailable
	case "stale_generation":
		return target == host.ErrStaleGeneration
	case "stopped":
		return target == host.ErrStopped
	case "conflict":
		return target == host.ErrConflict
	case "not_found":
		return target == fs.ErrNotExist
	case "invalid_page":
		return target == ErrInvalidPage
	}
	return false
}
func extensionError(err error) string {
	switch {
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	case errors.Is(err, host.ErrStaleGeneration):
		return "stale_generation"
	case errors.Is(err, host.ErrStopped):
		return "stopped"
	case errors.Is(err, host.ErrConflict):
		return "conflict"
	case errors.Is(err, fs.ErrNotExist):
		return "not_found"
	case errors.Is(err, ErrInvalidPage):
		return "invalid_page"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "request_failed"
	}
}

// ExtensionHandler is mounted only on the authenticated private local gateway.
// It revalidates parent/child identity at the owning Host for every action.
type ExtensionHandler struct {
	cache          *parentReadCache
	usage          *subagent.UsageReader
	Host           *host.Host
	Directory      string
	AnalysisRead   func(context.Context, *host.Session, time.Time, []Row, AnalysisView) (jsontext.Value, error)
	AnalysisExport func(context.Context, *host.Session, time.Time, []Row) (jsontext.Value, error)
	// SharedSubscription, when set, supplies allowance observations shared
	// across Sessions and folders to watch_subscription callers.
	SharedSubscription func() (llm.SubscriptionObservations, error)
}

// NewExtensionHandler shares immutable read projections across the scoped
// child polls of this Host. Direct struct construction remains supported.
func NewExtensionHandler(owner *host.Host, directory string) ExtensionHandler {
	reader, _ := subagent.OpenUsageReader(directory)
	cache := newParentReadCache()
	if owner != nil {
		cache.metrics = owner.ChildReadCacheMetrics()
	}
	return ExtensionHandler{Host: owner, Directory: directory, cache: cache, usage: reader}
}

func (h ExtensionHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.Host != "localhost" || r.Header.Get("Origin") != "" {
		http.Error(w, "invalid local request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxExtensionRequest))
	defer clear(body)
	var q extensionRequest
	if err == nil {
		err = json.Unmarshal(body, &q, json.RejectUnknownMembers(true))
	}
	out := extensionReply{}
	if err != nil {
		out.Error = "invalid_request"
	} else {
		switch q.Action {
		case "usage", "spend":
			if _, err = (HostControls{Host: h.Host}).owner(r.Context(), ControlRequest{ParentID: q.ParentID}); err != nil {
				break
			}
			var since time.Duration
			if q.Action == "usage" {
				var parseErr error
				since, parseErr = time.ParseDuration(q.Since)
				if parseErr != nil || since <= 0 {
					out.Error = "invalid_duration"
					break
				}
			}
			reader := h.usage
			if reader == nil {
				reader, err = subagent.OpenUsageReader(h.Directory)
				if err != nil {
					break
				}
			}
			if q.Action == "spend" {
				var rows []usage.Spend
				rows, err = reader.ReadSpend(r.Context(), q.ParentID, time.Now())
				if err == nil {
					out.Spend = &rows
				}
				break
			}
			var report subagent.UsageReport
			if q.View == "Agents" {
				report.Root = q.ParentID
				report.Sessions, err = reader.ReadSessionUsage(r.Context(), q.ParentID, time.Now())
			} else {
				report, err = reader.Read(r.Context(), q.ParentID, time.Now(), since)
			}
			if err == nil {
				switch q.View {
				case "Usage", "Agents":
					out.AnalysisLedger = projectAnalysisLedger(report, q.View)
				default:
					out.Usage = &report
				}
			}
		case "analyze_tree", "analyze_export":
			export := q.Action == "analyze_export"
			if export && h.AnalysisExport == nil || !export && h.AnalysisRead == nil {
				out.Error = "unsupported_action"
				break
			}
			var owner *host.Session
			owner, err = (HostControls{Host: h.Host}).owner(r.Context(), ControlRequest{ParentID: q.ParentID})
			if err != nil {
				break
			}
			rows := make([]Row, len(q.Rows))
			for i, row := range q.Rows {
				rows[i] = Row{ID: row.ID, Runtime: row.Runtime, LastActivityAt: row.LastActivityAt}
			}
			var report jsontext.Value
			if export {
				report, err = h.AnalysisExport(r.Context(), owner, q.Now, rows)
			} else {
				report, err = h.AnalysisRead(r.Context(), owner, q.Now, rows, q.AnalysisView)
			}
			if err != nil {
				break
			}
			if len(report) > maxExtensionReply-len(`{"Analysis":}`) && report.IsValid() {
				writeAnalysisPages(w, report)
				return
			}
			out.Analysis = report
		case "watch_subscription":
			reader := ParentReader{Host: h.Host, ParentID: q.ParentID, SharedSubscription: h.SharedSubscription}
			var version, after host.ObservationVersion
			if q.SubscriptionAfter != nil {
				after = *q.SubscriptionAfter
			}
			version, out.SubscriptionUsage, err = reader.watchSubscription(r.Context(), after)
			if err == nil {
				out.SubscriptionVersion = &version
			}
		case "child_scope", "child_scope.watch":
			h.serveChildScope(w, r, q)
			return
		case "child_scope.set":
			if h.cache == nil {
				err = ErrUnavailable
			} else {
				err = h.cache.updateScope(q.Scope, q.ParentID, q.Visible)
			}
		case "child_view":
			reader := ParentReader{Host: h.Host, ParentID: q.ParentID, Directory: h.Directory, cache: h.cache}
			var child childDisplay
			child, err = reader.visibleChild(r.Context(), q.ID, q.Scope)
			if err == nil {
				out.Child = &child
			}
		case "child_history":
			reader := ParentReader{Host: h.Host, ParentID: q.ParentID, Directory: h.Directory, cache: h.cache}
			var v host.View
			v, err = reader.childPage(r.Context(), q.ID, q.After, q.Limit, true, false)
			if err == nil {
				out.History = &v.History
			}
		case "child_operation":
			reader := ParentReader{Host: h.Host, ParentID: q.ParentID, Directory: h.Directory, cache: h.cache}
			var value operation.Operation
			value, err = reader.childOperation(r.Context(), q.ID, q.Scope, q.OperationID)
			if err == nil {
				out.Operation = &value
			}
		case "inspect_topology":
			reader := ParentReader{Host: h.Host, ParentID: q.ParentID, Directory: h.Directory, cache: h.cache}
			var v host.View
			v, err = reader.InspectTopology(r.Context(), q.ID, q.After, q.Limit)
			if err == nil {
				out.View = &v
			}
		case "observe":
			v, e := (ParentReader{Host: h.Host, ParentID: q.ParentID, Directory: h.Directory, cache: h.cache}).Observe(r.Context(), q.ID, q.Limit)
			if e != nil {
				err = e
			} else {
				out.View = &v
			}
		case "inspect":
			v, e := (ParentReader{Host: h.Host, ParentID: q.ParentID, Directory: h.Directory, cache: h.cache}).Inspect(r.Context(), q.ID, q.After, q.Limit)
			if e != nil {
				err = e
			} else {
				out.View = &v
			}
		case "view.get":
			if view, e := readViewPreference(h.Directory, q.ParentID); e == nil {
				out.Display = view
			} else if !errors.Is(e, fs.ErrNotExist) {
				err = e
			}
		case "view.set":
			err = writeViewPreference(h.Directory, q.ParentID, q.Display)
		case "steer", "cancel", "resume", "approve", "review":
			controls := HostControls{Host: h.Host}
			var receipt host.Receipt
			switch q.Action {
			case "review":
				receipt, err = controls.ReviewChild(r.Context(), q.Control)
			case "steer":
				receipt, err = controls.SteerChild(r.Context(), q.Control)
			case "approve":
				receipt, err = controls.ApproveChild(r.Context(), q.Control)
			case "cancel":
				receipt, err = controls.CancelChild(r.Context(), q.Control)
			case "resume":
				err = controls.ResumeChild(r.Context(), q.Control)
			}
			if err == nil && q.Action != "resume" {
				out.Receipt = &receipt
			}
		default:
			out.Error = "unsupported_action"
		}
		if err != nil {
			out.Error = extensionError(err)
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil || len(encoded) > maxExtensionReply {
		encoded = []byte(`{"Error":"reply_too_large"}`)
	}
	gateway.ObserveExtensionFrame(int64(len(encoded)))
	_, _ = w.Write(encoded)
}

type ExtensionCall func(context.Context, jsontext.Value) (jsontext.Value, error)

// Remote uses a gateway's existing private-socket transport. Parent subscription
// stays on the normal Host API; scoped child reads and controls use Extension.
type Remote struct {
	ParentID  session.ID
	Parent    Reader
	Call      ExtensionCall
	CallPages func(context.Context, jsontext.Value, func(jsontext.Value) error) error
}

func (r Remote) Version(ctx context.Context, id session.ID) (host.ObservationVersion, error) {
	if id == r.ParentID {
		if reader, ok := r.Parent.(VersionReader); ok {
			return reader.Version(ctx, id)
		}
	}
	return host.ObservationVersion{}, ErrUnavailable
}

func (r Remote) exchange(ctx context.Context, q extensionRequest) (extensionReply, error) {
	if r.Call == nil {
		return extensionReply{}, ErrUnavailable
	}
	encoded, err := json.Marshal(q)
	if err != nil {
		return extensionReply{}, err
	}
	data, err := r.Call(ctx, encoded)
	if err != nil {
		return extensionReply{}, err
	}
	if len(data) > maxExtensionReply {
		return extensionReply{}, &ExtensionError{Code: "reply_too_large"}
	}
	var reply extensionReply
	if err = json.Unmarshal(data, &reply, json.RejectUnknownMembers(true)); err != nil {
		return reply, &ExtensionError{Code: "invalid_reply"}
	}
	if reply.Error != "" {
		return reply, &ExtensionError{Code: reply.Error}
	}
	return reply, nil
}
func (r Remote) Inspect(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int) (host.View, error) {
	if id == r.ParentID {
		if r.Parent == nil {
			return host.View{}, ErrUnavailable
		}
		return r.Parent.Inspect(ctx, id, after, limit)
	}
	reply, err := r.exchange(ctx, extensionRequest{Action: "inspect", ParentID: r.ParentID, ID: id, After: after, Limit: limit})
	if err != nil {
		return host.View{}, err
	}
	if reply.View == nil || reply.View.Session.Session.ID != id {
		return host.View{}, &ExtensionError{Code: "invalid_reply"}
	}
	return *reply.View, nil
}

func (r Remote) Operation(ctx context.Context, id session.ID, oid operation.ID) (operation.Operation, error) {
	if id == r.ParentID {
		if reader, ok := r.Parent.(OperationReader); ok {
			return reader.Operation(ctx, id, oid)
		}
		return operation.Operation{}, ErrUnavailable
	}
	reply, err := r.exchange(ctx, extensionRequest{Action: "child_operation", ParentID: r.ParentID, ID: id, OperationID: oid})
	if err != nil {
		return operation.Operation{}, err
	}
	if reply.Operation == nil || reply.Operation.ID != oid {
		return operation.Operation{}, &ExtensionError{Code: "invalid_reply"}
	}
	return *reply.Operation, nil
}

func (r Remote) Observe(ctx context.Context, id session.ID, recent int) (host.View, error) {
	if id != r.ParentID {
		return host.View{}, ErrUnavailable
	}
	reply, err := r.exchange(ctx, extensionRequest{Action: "observe", ParentID: r.ParentID, ID: id, Limit: recent})
	var extension *ExtensionError
	if errors.As(err, &extension) && (extension.Code == "unsupported_action" || extension.Code == "reply_too_large") {
		// Older Hosts and observations exceeding the transport's existing frame
		// size retain the ordinary paged history protocol.
		return host.View{}, ErrUnavailable
	}
	if err != nil {
		return host.View{}, err
	}
	if reply.View == nil || reply.View.Session.Session.ID != id {
		return host.View{}, &ExtensionError{Code: "invalid_reply"}
	}
	return *reply.View, nil
}

func (r Remote) ObservePages(ctx context.Context, id session.ID, recent int, consume func(host.View) error) error {
	if reader, ok := r.Parent.(PagedObservationReader); ok && id == r.ParentID {
		err := reader.ObservePages(ctx, id, recent, consume)
		if !errors.Is(err, errors.ErrUnsupported) {
			return err
		}
	}
	return ErrUnavailable
}

func (r Remote) Subscribe(ctx context.Context, id session.ID, after sessionstore.Sequence, limit, capacity int) (host.Subscription, error) {
	if id == r.ParentID {
		if r.Parent == nil {
			return host.Subscription{}, ErrUnavailable
		}
		return r.Parent.Subscribe(ctx, id, after, limit, capacity)
	}
	if capacity < 1 || capacity > 4096 {
		return host.Subscription{}, ErrInvalidPage
	}
	v, err := r.Inspect(ctx, id, after, limit)
	if err != nil {
		return host.Subscription{}, err
	}
	closed := make(chan host.Event)
	close(closed)
	return host.Subscription{Initial: v, Events: closed, Cancel: func() {}}, nil
}
func (r Remote) receipt(ctx context.Context, action string, q ControlRequest) (host.Receipt, error) {
	if q.ParentID != r.ParentID {
		return host.Receipt{}, ErrUnavailable
	}
	reply, err := r.exchange(ctx, extensionRequest{Action: action, Control: q})
	if err != nil {
		return host.Receipt{}, err
	}
	if reply.Receipt == nil || reply.Receipt.ID != q.InputID {
		return host.Receipt{}, &ExtensionError{Code: "invalid_reply"}
	}
	return *reply.Receipt, nil
}
func (r Remote) SteerChild(ctx context.Context, q ControlRequest) (host.Receipt, error) {
	return r.receipt(ctx, "steer", q)
}
func (r Remote) CancelChild(ctx context.Context, q ControlRequest) (host.Receipt, error) {
	return r.receipt(ctx, "cancel", q)
}
func (r Remote) ApproveChild(ctx context.Context, q ControlRequest) (host.Receipt, error) {
	return r.receipt(ctx, "approve", q)
}
func (r Remote) ReviewChild(ctx context.Context, q ControlRequest) (host.Receipt, error) {
	return r.receipt(ctx, "review", q)
}
func (r Remote) ResumeChild(ctx context.Context, q ControlRequest) error {
	if q.ParentID != r.ParentID {
		return ErrUnavailable
	}
	_, err := r.exchange(ctx, extensionRequest{Action: "resume", Control: q})
	return err
}

var _ Reader = Remote{}
var _ Controls = Remote{}

func (r Remote) analysisRequest(action string, now time.Time, rows []Row) extensionRequest {
	projected := make([]analysisRow, len(rows))
	for i, row := range rows {
		projected[i] = analysisRow{ID: row.ID, Runtime: row.Runtime, LastActivityAt: row.LastActivityAt}
	}
	return extensionRequest{Action: action, ParentID: r.ParentID, Now: now, Rows: projected}
}

// UsageTree reads the ledger rooted at this authenticated Session.
func (r Remote) UsageTree(ctx context.Context, since time.Duration) (subagent.UsageReport, error) {
	reply, err := r.exchange(ctx, extensionRequest{Action: "usage", ParentID: r.ParentID, Since: since.String()})
	if err != nil {
		return subagent.UsageReport{}, err
	}
	if reply.Usage == nil || reply.Usage.Root != r.ParentID {
		return subagent.UsageReport{}, ErrInvalidPage
	}
	return *reply.Usage, nil
}

// Spend reads only the footer's charge totals and rates for this Session tree.
func (r Remote) Spend(ctx context.Context) ([]usage.Spend, error) {
	reply, err := r.exchange(ctx, extensionRequest{Action: "spend", ParentID: r.ParentID})
	if err != nil {
		return nil, err
	}
	if reply.Spend == nil {
		return nil, ErrInvalidPage
	}
	return *reply.Spend, nil
}
