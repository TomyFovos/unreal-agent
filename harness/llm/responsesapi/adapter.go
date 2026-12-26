package responsesapi

import (
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/primitives"
)

const remoteSource primitives.SourceID = "llm.responsesapi"

const DefaultMaxAttempts = primitives.DefaultRemoteMaxAttempts

type APIError struct {
	StatusCode int
	Code       string
	Message    string
	Param      string
	Type       string
	ResetAt    time.Time
}

// UsageLimitReset separates an exhausted subscription from transient throttling.
// A zero time means the provider supplied no usable reset hint.
func (err *APIError) UsageLimitReset() (time.Time, bool) {
	return err.ResetAt, err.Code == "usage_limit_reached" || err.Type == "usage_limit_reached"
}

func (err *APIError) Error() string {
	if err.Code != "" {
		return fmt.Sprintf("responses API error %s: %s", err.Code, err.Message)
	}
	if err.StatusCode != 0 {
		return fmt.Sprintf("responses API request failed with status %d: %s", err.StatusCode, err.Message)
	}
	return "responses API request failed: " + err.Message
}

type Exchange struct {
	RequestBody  []byte
	StatusCode   int
	ResponseBody []byte
}

type CacheKeyPlacement struct {
	Header                 string
	UsePromptCacheKeyField bool
}

type Config struct {
	Endpoint          string
	Headers           map[string][]string
	CacheKeyPlacement CacheKeyPlacement
	// Nil uses DefaultMaxAttempts.
	MaxAttempts *int
	// Nil shares MaxAttempts; Codex distinguishes request and stream retries.
	MaxStreamAttempts *int
	// AllowFast enables the request's Fast selection for this route.
	AllowFast bool
	// Trace borrows read-only bodies: request JSON and terminal response JSON or HTTP error.
	Trace func(Exchange)
	// Extensions are provider-specific top-level fields merged into every request
	// body, such as OpenRouter's automatic prompt caching and upstream routing.
	// A key that names a standard Responses API field is rejected per request.
	Extensions map[string]jsontext.Value
	// ClassifyError lets a provider name a failure in its own format, such as
	// an exhausted subscription allowance, before the shared retry policy
	// reads it. It receives the HTTP response headers and may return the
	// failure unchanged. Nil keeps the shared classification.
	ClassifyError  func(failure *APIError, headers http.Header) *APIError
	ObserveHeaders func(context.Context, llm.Model, llm.RequestOptions, http.Header)

	// OnHTTPResponseComplete runs once at the end of Respond if any attempt
	// received an HTTP response and the request was not canceled.
	OnHTTPResponseComplete func(context.Context, llm.Model, llm.RequestOptions)
}

type adapter struct {
	remote            *primitives.RemoteClient
	endpoint          string
	headers           map[string][]string
	trace             func(Exchange)
	cacheKeyPlacement CacheKeyPlacement
	maxAttempts       int
	maxStreamAttempts int
	allowFast         bool
	extensions        map[string]jsontext.Value
	classifyError     func(*APIError, http.Header) *APIError
	observeHeaders    func(context.Context, llm.Model, llm.RequestOptions, http.Header)

	onHTTPResponseComplete func(context.Context, llm.Model, llm.RequestOptions)
}

var _ llm.Adapter = (*adapter)(nil)
var _ llm.Replier = (*adapter)(nil)

func (a *adapter) Reply(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
	return ReplyOnce(ctx, a, req)
}

func NewAdapter(remote *primitives.RemoteClient, config Config) (llm.Adapter, error) {
	if remote == nil {
		return nil, errors.New("remote client must be set")
	}
	if strings.TrimSpace(config.Endpoint) == "" {
		return nil, errors.New("responses API endpoint must be set")
	}
	maxAttempts := DefaultMaxAttempts
	if config.MaxAttempts != nil {
		maxAttempts = *config.MaxAttempts
	}
	if maxAttempts <= 0 {
		return nil, errors.New("max attempts must be positive")
	}
	maxStreamAttempts := maxAttempts
	if config.MaxStreamAttempts != nil {
		maxStreamAttempts = *config.MaxStreamAttempts
	}
	if maxStreamAttempts <= 0 {
		return nil, errors.New("max stream attempts must be positive")
	}
	return &adapter{
		remote:            remote,
		endpoint:          config.Endpoint,
		headers:           config.Headers,
		trace:             config.Trace,
		cacheKeyPlacement: config.CacheKeyPlacement,
		maxAttempts:       maxAttempts,
		maxStreamAttempts: maxStreamAttempts,
		allowFast:         config.AllowFast,
		extensions:        config.Extensions,
		classifyError:     config.ClassifyError,
		observeHeaders:    config.ObserveHeaders,

		onHTTPResponseComplete: config.OnHTTPResponseComplete,
	}, nil
}

func (adapter *adapter) Respond(ctx context.Context, request llm.Request, options llm.RequestOptions) (llm.Response, error) {
	// The coordinator handles failed replies and accounts for their returned
	// usage. Do not retry a fork or publish into the working turn's observers.
	if reply, _ := ctx.Value(replyKey{}).(bool); reply {
		if _, addsTools := adapter.extensions["tools"]; addsTools {
			return llm.Response{}, errors.ErrUnsupported
		}
		fork := *adapter
		fork.maxAttempts, fork.maxStreamAttempts = 1, 1
		fork.trace, fork.observeHeaders, fork.onHTTPResponseComplete = nil, nil, nil
		adapter = &fork
	}
	key := ""
	if options.CacheKey != "" {
		key = fmt.Sprintf("%x", sha256.Sum256([]byte(options.CacheKey)))
	}
	promptCacheKey := ""
	if adapter.cacheKeyPlacement.UsePromptCacheKeyField {
		promptCacheKey = key
	}
	request.Model.Fast = adapter.allowFast && request.Model.Fast
	body, err := requestBody(request, promptCacheKey, adapter.extensions)
	if err != nil {
		return llm.Response{}, diagnosed(err, FailureDiagnostic{Stage: "request_build"})
	}
	ctx = context.WithValue(ctx, progressKey{}, options.Progress)
	var observe func(http.Header)
	observeHeaders := adapter.observeHeaders != nil && options.RecordActivity != nil
	if complete := adapter.onHTTPResponseComplete; complete != nil || observeHeaders {
		receivedHTTP := false
		observe = func(headers http.Header) {
			receivedHTTP = true
			if observeHeaders && len(headers) > 0 {
				adapter.observeHeaders(ctx, request.Model, options, headers)
			}
		}
		if complete != nil {
			defer func() {
				if receivedHTTP && ctx.Err() == nil {
					complete(ctx, request.Model, options)
				}
			}()
		}
	}
	statusCode, responseBody, failure, err := adapter.exchange(ctx, body, key, observe)
	if err != nil {
		return llm.Response{}, err
	}
	if adapter.trace != nil {
		adapter.trace(Exchange{RequestBody: body, StatusCode: statusCode, ResponseBody: responseBody})
	}
	if statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		if failure == nil {
			failure = providerError(statusCode, responseBody)
		}
		failure = adapter.withoutCredentials(failure)
		return llm.Response{}, diagnosed(fmt.Errorf("create response: %w", failure), FailureDiagnostic{Stage: "http_status", Status: statusCode, Retryable: retryableResponseError(failure, primitives.DefaultRemoteRequest("", "", "").RetryPolicy.RetryableStatusCodes)})
	}
	if failure != nil {
		if _, limited := failure.UsageLimitReset(); limited {
			return llm.Response{}, diagnosed(failure, FailureDiagnostic{Stage: "stream_error", Status: statusCode})
		}
	}
	response, err := decodeResponse(responseBody)
	if err == nil && request.PublicHistory {
		markUnreportedCacheCounters(&response.Usage)
	}
	return response, diagnosed(err, FailureDiagnostic{Stage: "response_decode", Status: statusCode, Reason: "invalid_response"})
}

const modelResponseIdleTimeout = 30 * time.Minute
const maxSSEFrameBytes = 256 << 20

func (adapter *adapter) remoteRequest(body []byte, cacheKey string) primitives.RemoteRequest {
	correlationID := primitives.CorrelationID(uuid.New().String())
	request := primitives.DefaultRemoteRequest(remoteSource, correlationID, adapter.endpoint)
	request.Method = http.MethodPost
	request.Body = body
	request.Headers = make(map[string][]string, len(adapter.headers)+1)
	for name, values := range adapter.headers {
		if strings.EqualFold(name, "Accept") {
			continue
		}
		request.Headers[name] = values
	}
	request.Headers["Accept"] = []string{"text/event-stream"}
	if adapter.cacheKeyPlacement.Header != "" && cacheKey != "" {
		request.Headers[adapter.cacheKeyPlacement.Header] = []string{cacheKey}
	}
	// Reasoning can produce multi-minute gaps between events.
	request.ResponseIdleTimeout = modelResponseIdleTimeout
	request.RetryPolicy.MaxAttempts = 1
	request.SSE = &primitives.RemoteSSEOptions{
		MaxFrameSize:   maxSSEFrameBytes,
		FrameDelimiter: primitives.SSEFrameDelimiterStrip,
	}
	return request
}

// withoutCredentials masks the values of the adapter's own request headers in
// a failure message, because a provider may echo them in a 4xx body. Only
// Content-Type and Accept stay readable; any other header, including one a
// gateway configured, may identify the user.
func (adapter *adapter) withoutCredentials(failure *APIError) *APIError {
	if failure == nil || failure.Message == "" {
		return failure
	}
	var values []string
	for name, headerValues := range adapter.headers {
		switch strings.ToLower(name) {
		case "content-type", "accept":
			continue
		}
		for _, value := range headerValues {
			values = append(values, value)
			if _, token, found := strings.Cut(value, " "); found {
				values = append(values, token)
			}
		}
	}
	message := maskValues(failure.Message, values)
	if message == failure.Message {
		return failure
	}
	masked := *failure
	masked.Message = message
	return &masked
}

func providerError(statusCode int, body []byte) *APIError {
	var envelope struct {
		Error struct {
			Code    *string `json:"code"`
			Message string  `json:"message"`
			Param   *string `json:"param"`
			Type    string  `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && (envelope.Error.Message != "" || dereference(envelope.Error.Code) != "" || envelope.Error.Type != "") {
		return &APIError{
			StatusCode: statusCode,
			Code:       dereference(envelope.Error.Code),
			Message:    envelope.Error.Message,
			Param:      dereference(envelope.Error.Param),
			Type:       envelope.Error.Type,
			ResetAt:    usageResetBody(body, time.Now()),
		}
	}

	message := strings.TrimSpace(string(body))
	if message == "" {
		message = http.StatusText(statusCode)
	}
	return &APIError{StatusCode: statusCode, Message: message}
}

func remoteFailureError(ctx context.Context, event primitives.PrimitiveEvent) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	failure, ok := event.Result.(primitives.PrimitiveFailureResult)
	if !ok {
		return errors.New("remote request failed with an invalid result")
	}
	if failure.Denial != nil {
		return failure.Denial
	}
	reason := "unknown"
	switch failure.RemoteKind {
	case primitives.RemoteFailureTimeout, primitives.RemoteFailureConnection, primitives.RemoteFailureTLS:
		reason = string(failure.RemoteKind)
	}
	return diagnosed(errors.New(failure.Error), FailureDiagnostic{Stage: "transport", Reason: reason, Retryable: true})
}

func canceledError(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return context.Canceled
}

func (err *APIError) ContextOverflow() bool {
	return err.Code == "context_length_exceeded" || err.Code == "context_window_exceeded"
}
