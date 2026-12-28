package gateway

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/authflow"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

type Client struct {
	http          *http.Client
	transport     *http.Transport
	decoderMemory atomic.Pointer[decoderMemory]
}

func NewClient(socket string) *Client {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	return &Client{http: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, transport: transport}
}
func (c *Client) Close() error { c.transport.CloseIdleConnections(); return nil }

func (c *Client) ContextCommand(ctx context.Context, id session.ID, generation, inputID string, command contextstate.Command) (contextstate.Result, error) {
	f, err := c.call(ctx, "context", request{ID: id, Generation: generation, ContextInputID: inputID, Context: &command})
	if err != nil {
		return contextstate.Result{}, err
	}
	if f.Context == nil {
		return contextstate.Result{}, errors.New("gateway: missing context result")
	}
	return *f.Context, nil
}

func (c *Client) Version(ctx context.Context, id session.ID) (host.ObservationVersion, error) {
	f, err := c.call(ctx, "version", request{ID: id})
	if err != nil {
		return host.ObservationVersion{}, err
	}
	if f.Version == nil {
		return host.ObservationVersion{}, errors.New("gateway: missing observation version")
	}
	return *f.Version, nil
}

// Operation returns the latest checkpoint owned by id, or fs.ErrNotExist.
func (c *Client) Operation(ctx context.Context, id session.ID, oid operation.ID) (operation.Operation, error) {
	f, err := c.call(ctx, "operation", request{ID: id, OperationID: oid})
	if err != nil {
		return operation.Operation{}, err
	}
	if f.Operation == nil {
		return operation.Operation{}, errors.New("gateway: missing operation")
	}
	return *f.Operation, nil
}

func (c *Client) connect(ctx context.Context, path string, q request) (*http.Response, *trackedDecoder, error) {
	body, err := json.Marshal(q)
	if err != nil {
		return nil, nil, err
	}
	defer clear(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/v1/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	response, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, &Error{Code: "disconnected"}
	}
	if response.StatusCode != 200 {
		response.Body.Close()
		return nil, nil, &Error{Code: "transport_failed", Reason: httpStatus(response)}
	}
	scanner := c.newDecoder(response.Body, path == "subscribe")
	return response, scanner, nil
}
func next(scanner *trackedDecoder) (frame, error) {
	var f frame
	value, err := scanner.ReadValue()
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(value, &f); err != nil {
		return f, fmt.Errorf("decode gateway frame: %w", err)
	}
	if f.Error != "" {
		return f, &Error{Code: f.Error, Reason: SafeReason(f.Reason)}
	}
	return f, nil
}
func (c *Client) call(ctx context.Context, path string, q request) (frame, error) {
	response, scanner, err := c.connect(ctx, path, q)
	if err != nil {
		return frame{}, err
	}
	defer response.Body.Close()
	defer scanner.release()
	return next(scanner)
}
func (c *Client) Open(ctx context.Context, mode host.Mode, id session.ID) (host.View, error) {
	f, e := c.call(ctx, "open", request{ID: id, Mode: mode})
	if e == nil && f.View == nil {
		e = errors.New("gateway: missing view")
	}
	if e != nil {
		return host.View{}, e
	}
	return *f.View, nil
}
func (c *Client) Inspect(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int) (host.View, error) {
	f, e := c.call(ctx, "inspect", request{ID: id, After: after, Limit: limit})
	if e == nil && f.View == nil {
		e = errors.New("gateway: missing view")
	}
	if e != nil {
		return host.View{}, e
	}
	return *f.View, nil
}

// ObserveSession registers one read-only attachment until cancel or ctx ends.
// It is separate from Subscribe, whose terminal frame still ends that stream.
func (c *Client) ObserveSession(ctx context.Context, id session.ID) (func(), error) {
	_, release, err := c.ObserveSessionContext(ctx, id)
	return release, err
}

// ObserveSessionContext also exposes the lifetime of the attachment to this
// Host. The dedicated observe-session stream survives subscription gaps, a
// stopped Session and /resume. It ends when the Host retires or the attachment
// is released. A new Host at the same socket needs a fresh viewer.
func (c *Client) ObserveSessionContext(ctx context.Context, id session.ID) (context.Context, func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	response, decoder, err := c.connect(ctx, "observe-session", request{ID: id})
	if err != nil {
		cancel()
		return nil, nil, err
	}
	_, err = next(decoder)
	decoder.release()
	if err != nil {
		cancel()
		response.Body.Close()
		var e *Error
		if errors.As(err, &e) && e.Code == "unknown_method" {
			return nil, nil, errors.ErrUnsupported
		}
		return nil, nil, err
	}
	closeStream := sync.OnceFunc(func() { cancel(); response.Body.Close() })
	go func() {
		defer closeStream()
		_, _ = io.Copy(io.Discard, response.Body)
	}()
	return ctx, closeStream, nil
}

func (c *Client) ObservePages(ctx context.Context, id session.ID, recent int, consume func(host.View) error) error {
	response, scanner, err := c.connect(ctx, "observation", request{ID: id, Limit: recent})
	if err != nil {
		return err
	}
	defer response.Body.Close()
	defer scanner.release()
	for {
		f, err := next(scanner)
		if err != nil {
			var gatewayErr *Error
			if errors.As(err, &gatewayErr) && gatewayErr.Code == "unknown_method" {
				return errors.ErrUnsupported
			}
			return err
		}
		if f.View == nil {
			return errors.New("gateway: missing observation page")
		}
		if err := consume(*f.View); err != nil || !f.View.History.More {
			return err
		}
	}
}

// InspectBefore reads a predecessor window without moving a subscription cursor.
func (c *Client) InspectBefore(ctx context.Context, id session.ID, before sessionstore.Sequence, limit int) (host.View, error) {
	f, err := c.call(ctx, "history-before", request{ID: id, Before: before, Limit: limit})
	if err != nil {
		return host.View{}, err
	}
	if f.View == nil {
		return host.View{}, errors.New("gateway: missing view")
	}
	return *f.View, nil
}
func (c *Client) Submit(ctx context.Context, id session.ID, generation string, input inbox.Input) (host.Receipt, error) {
	f, e := c.call(ctx, "submit", request{ID: id, Generation: generation, Input: input})
	if e == nil && f.Receipt == nil {
		e = errors.New("gateway: missing receipt")
	}
	if e != nil {
		return host.Receipt{}, e
	}
	return *f.Receipt, nil
}
func (c *Client) Stop(ctx context.Context, id session.ID, generation string, mode inbox.ControlMode, reason string) (host.Receipt, error) {
	if mode != inbox.StopHard && mode != inbox.StopWhenIdle {
		return host.Receipt{}, errors.New("gateway: invalid stop mode")
	}
	payload, _ := json.Marshal(inbox.ControlMessage{Mode: mode, Reason: reason})
	return c.Submit(ctx, id, generation, inbox.Input{ID: inbox.ID(uuid.New().String()), Kind: inbox.InputControl, Payload: payload})
}
func (c *Client) Subscribe(ctx context.Context, id session.ID, after sessionstore.Sequence, limit, capacity int) (host.Subscription, error) {
	child, cancel := context.WithCancel(ctx)
	response, scanner, err := c.connect(child, "subscribe", request{ID: id, After: after, Limit: limit, Capacity: capacity})
	if err != nil {
		cancel()
		return host.Subscription{}, err
	}
	first, err := next(scanner)
	if err != nil || first.View == nil {
		scanner.release()
		response.Body.Close()
		cancel()
		if err == nil {
			err = errors.New("gateway: missing initial view")
		}
		return host.Subscription{}, err
	}
	events := make(chan host.Event, max(1, capacity))
	var once sync.Once
	closeStream := func() { once.Do(func() { cancel(); response.Body.Close() }) }
	go func(generation string, running bool) {
		defer close(events)
		defer scanner.release()
		defer closeStream()
		for {
			f, e := next(scanner)
			if e != nil {
				if child.Err() == nil && running {
					select {
					case events <- host.Event{Generation: generation, Kind: "disconnected"}:
					case <-child.Done():
					}
				}
				return
			}
			if f.Event == nil {
				return
			}
			if f.Event.Kind == "stopped" {
				running = false
			}
			select {
			case events <- *f.Event:
			case <-child.Done():
				return
			}
		}
	}(first.View.Generation, first.View.Running)
	return host.Subscription{Initial: *first.View, Events: events, Cancel: closeStream}, nil
}
func (c *Client) Methods(ctx context.Context) ([]authflow.Support, error) {
	f, e := c.call(ctx, "auth/methods", request{})
	return f.Methods, e
}
func (c *Client) Login(ctx context.Context, reference credential.Reference, secret credential.Secret) (credential.Metadata, error) {
	f, e := c.call(ctx, "auth/login", request{Reference: reference, Secret: secret.Reveal()})
	if e != nil {
		return credential.Metadata{}, e
	}
	if f.Metadata == nil {
		return credential.Metadata{}, errors.New("gateway: missing metadata")
	}
	return *f.Metadata, nil
}
func (c *Client) Logout(ctx context.Context, reference credential.Reference) error {
	_, e := c.call(ctx, "auth/logout", request{Reference: reference})
	return e
}
func (c *Client) ListCredentials(ctx context.Context) ([]credential.Metadata, error) {
	f, e := c.call(ctx, "auth/list", request{})
	return f.Entries, e
}

func (c *Client) connectExtension(ctx context.Context, value jsontext.Value) (*http.Response, error) {
	if !value.IsValid() {
		return nil, &Error{Code: "invalid_extension_request"}
	}
	body := value.Clone()
	defer clear(body)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/v1/extension", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	response, err := c.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &Error{Code: "disconnected"}
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, &Error{Code: "extension_failed", Reason: httpStatus(response)}
	}
	return response, nil
}

// httpStatus names a refused request's status, such as a path the socket does
// not serve (404), without the server's text.
func httpStatus(response *http.Response) string {
	return "HTTP " + strconv.Itoa(response.StatusCode)
}

// Extension carries one JSON value to the owner-installed extension.
// That extension defines its own typed protocol; this transport neither reads
// Session files nor grants access to arbitrary child owners.
func (c *Client) Extension(ctx context.Context, value jsontext.Value) (jsontext.Value, error) {
	response, err := c.connectExtension(ctx, value)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	result, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, &Error{Code: "invalid_extension_frame"}
	}
	if !jsontext.Value(result).IsValid() {
		return nil, &Error{Code: "invalid_extension_frame"}
	}
	return result, nil
}

// ExtensionPages consumes the JSON values of one extension response in order.
// Each value is valid only during consume. The extension protocol determines
// whether the sequence read before EOF is a complete reply.
func (c *Client) ExtensionPages(ctx context.Context, value jsontext.Value, consume func(jsontext.Value) error) error {
	response, err := c.connectExtension(ctx, value)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	decoder := c.newDecoder(response.Body, false)
	defer decoder.release()
	for {
		page, err := decoder.ReadValue()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &Error{Code: "invalid_extension_frame"}
		}
		if err := consume(page); err != nil {
			return err
		}
	}
}
