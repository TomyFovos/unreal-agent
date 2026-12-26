// Package provider composes existing LLM adapters without owning an agent loop.
package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/agyagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/copilotagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/openai"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/openaicodex"
	"github.com/unreallabsai/unreal-agent/harness/llm/responsesapi"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

type Client interface {
	llm.Adapter
	Close() error
}
type Model struct {
	ID           string   `json:"id"`
	Family       string   `json:"family"`
	Capabilities []string `json:"capabilities"`
}

// Selection is an immutable-by-copy non-secret resume contract. Catalog must
// explicitly declare models at composition; no model-name guessing/fallback.
type Selection struct {
	Version           int                  `json:"version"`
	Provider          string               `json:"provider"`
	Model             Model                `json:"model"`
	Endpoint          string               `json:"endpoint"`
	Auth              credential.Reference `json:"auth"`
	MaxAttempts       int                  `json:"max_attempts"`
	MaxStreamAttempts int                  `json:"max_stream_attempts,omitzero"`
	Source            string               `json:"source"`
}
type BuildConfig struct {
	Selection    Selection
	Resolver     credential.Resolver
	HTTPClient   *http.Client
	ClaudeAgent  claudeagent.Config
	CopilotAgent copilotagent.Config
	AgyAgent     agyagent.Config
	// RequestEffort resolves a selected effort, including legacy ultra, to the
	// one the backend accepts. It is set for CatalogModels providers.
	RequestEffort func(ctx context.Context, model string, selected llm.ReasoningEffort) llm.ReasoningEffort
	SupportsFast  func(ctx context.Context, model string) bool
}
type Factory func(BuildConfig, credential.Material) (Client, error)
type Descriptor struct {
	ID           string
	Endpoint     string
	AuthMethods  []credential.Method
	Capabilities []string
	Models       []Model
	New          Factory
	// LocalProcess has no HTTP endpoint. ExternalAuth delegates authentication
	// to the installed executable without obtaining credential material.
	LocalProcess bool
	ExternalAuth bool
	// ToolCapability is an explicit runtime opt-in, independent of model names.
	// Static capabilities remain the backwards-compatible default.
	ToolCapability func(BuildConfig) bool
	// FullToolBatch is a transport requirement, not a permission grant.
	FullToolBatch bool
	// IdleMaintenance opts this provider into owner-scheduled idle work.
	IdleMaintenance bool
	// WindowPrompt opts a private conversation into the shared context window.
	WindowPrompt llm.WindowPrompt
	// CatalogModels lets a Session switch to any model in the provider's live
	// catalog, and resolves the selected effort through that catalog.
	CatalogModels bool
}
type Registry struct {
	entries    map[string]Descriptor
	compatible bool
	additions  CompatibleModels
}

// WithModel extends a registered adapter's read-only catalog while retaining
// its factory, authentication contract and capabilities. It registers no new
// provider; the caller must authorize discovery before constructing a request.
func (r *Registry) WithModel(s Selection) (*Registry, error) {
	if err := buildfeatures.CheckProvider(s.Provider); err != nil {
		return nil, err
	}
	d, ok := r.descriptor(s)
	if !ok {
		return nil, &Error{Code: "provider_unregistered"}
	}
	copy := &Registry{compatible: r.compatible, additions: r.additions, entries: make(map[string]Descriptor, len(r.entries))}
	for id, v := range r.entries {
		copy.entries[id] = v
	}
	d.Models = slices.Clone(d.Models)
	for _, m := range d.Models {
		if m.ID == s.Model.ID {
			return r, nil
		}
	}
	d.Models = append(d.Models, s.Model)
	copy.entries[s.Provider] = d
	return copy, nil
}

func New(descriptors ...Descriptor) (*Registry, error) {
	r := &Registry{entries: map[string]Descriptor{}}
	for _, d := range descriptors {
		if buildfeatures.Disabled(d.ID) {
			continue
		}
		if strings.TrimSpace(d.ID) == "" || d.New == nil {
			return nil, &Error{Code: "invalid_provider"}
		}
		if _, ok := r.entries[d.ID]; ok {
			return nil, &Error{Code: "duplicate_provider"}
		}
		seenModels := map[string]bool{}
		for _, m := range d.Models {
			if strings.TrimSpace(m.ID) == "" || seenModels[m.ID] {
				return nil, &Error{Code: "invalid_model_catalog"}
			}
			seenModels[m.ID] = true
			for _, c := range m.Capabilities {
				if !slices.Contains(d.Capabilities, c) {
					return nil, &Error{Code: "invalid_model_capability"}
				}
			}
		}
		d.AuthMethods = slices.Clone(d.AuthMethods)
		d.Capabilities = slices.Clone(d.Capabilities)
		d.Models = cloneModels(d.Models)
		r.entries[d.ID] = d
	}
	return r, nil
}
func cloneModels(ms []Model) []Model {
	out := slices.Clone(ms)
	for i := range out {
		out[i].Capabilities = slices.Clone(out[i].Capabilities)
	}
	return out
}
func (r *Registry) Resolve(s Selection) (Selection, error) {
	if err := buildfeatures.CheckProvider(s.Provider); err != nil {
		return Selection{}, err
	}
	d, ok := r.descriptor(s)
	if !ok {
		return Selection{}, &Error{Code: "unsupported_provider"}
	}
	if s.Version != 1 {
		return Selection{}, &Error{Code: "unsupported_configuration_version"}
	}
	if s.MaxAttempts < 1 {
		return Selection{}, &Error{Code: "invalid_retry_limit"}
	}
	modelIndex := slices.IndexFunc(d.Models, func(m Model) bool { return m.ID == s.Model.ID })
	if modelIndex < 0 {
		return Selection{}, &Error{Code: "unsupported_model"}
	}
	m := d.Models[modelIndex]
	for _, c := range s.Model.Capabilities {
		if !slices.Contains(m.Capabilities, c) || !slices.Contains(d.Capabilities, c) {
			return Selection{}, &Error{Code: "unsupported_capability"}
		}
	}
	if s.Model.Family != "" && s.Model.Family != m.Family {
		return Selection{}, &Error{Code: "incompatible_model_family"}
	}
	s.Model = m
	s.Model.Capabilities = slices.Clone(m.Capabilities)
	if !slices.Contains(d.AuthMethods, s.Auth.Method) {
		return Selection{}, &Error{Code: "unsupported_auth_method"}
	}
	if s.Auth.Method != credential.None {
		if err := s.Auth.Validate(); err != nil {
			return Selection{}, err
		}
		if s.Auth.Provider != s.Provider {
			return Selection{}, &Error{Code: "credential_provider_mismatch"}
		}
	} else if s.Auth.ID != "" || s.Auth.Provider != "" {
		return Selection{}, &Error{Code: "unexpected_credential"}
	}
	if s.Endpoint == "" {
		s.Endpoint = d.Endpoint
	}
	if d.LocalProcess {
		if s.Endpoint != "" {
			return Selection{}, &Error{Code: "invalid_endpoint"}
		}
		// An external-auth CLI route names the login it runs on; Unreal holds
		// no credential material for it.
		if externalAuthIDs := map[string]string{
			claudeagent.ProviderID:  "external-claude-code",
			copilotagent.ProviderID: "external-copilot-cli",
			agyagent.ProviderID:     agyagent.ExternalAuthID,
		}; d.ExternalAuth {
			if id, ok := externalAuthIDs[s.Provider]; !ok || s.Auth.ID != id {
				return Selection{}, &Error{Code: "unsupported_auth_reference"}
			}
		}
		return s, nil
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return Selection{}, &Error{Code: "invalid_endpoint"}
	}
	s.Endpoint = strings.TrimRight(s.Endpoint, "/")
	return s, nil
}
func (r *Registry) CatalogModels(id string) bool {
	return r.entries[id].CatalogModels || r.compatible && IsCompatible(id)
}

func (r *Registry) WindowPrompt(id string) llm.WindowPrompt {
	return r.entries[id].WindowPrompt
}

func (r *Registry) RequiresResolver(s Selection) bool {
	return s.Auth.Method != credential.None && !r.entries[s.Provider].ExternalAuth
}

// SupportsTools reports the adapter's tool capability for runtime composition.
// Model metadata can omit optional capabilities; that does not disable tools on
// an existing tool-capable adapter. Resolve validates model declarations first.
func (r *Registry) SupportsTools(s Selection) bool {
	d, ok := r.descriptor(s)
	return ok && slices.Contains(d.Capabilities, "tools")
}

func (r *Registry) SupportsRuntimeTools(c BuildConfig) bool {
	d, ok := r.descriptor(c.Selection)
	return ok && (r.SupportsTools(c.Selection) || d.ToolCapability != nil && d.ToolCapability(c))
}

func (r *Registry) Build(c BuildConfig) (Client, Selection, error) {
	s, err := r.Resolve(c.Selection)
	if err != nil {
		return nil, Selection{}, err
	}
	if r.RequiresResolver(s) && c.Resolver == nil {
		return nil, Selection{}, &Error{Code: "credential_resolver_required"}
	}
	c.Selection = s
	c.Selection.Model.Capabilities = slices.Clone(s.Model.Capabilities)
	// Credentials never follow redirects, even within the same origin. Embedders
	// may inject a policy transport; copy the client rather than mutating it.
	hc := http.Client{}
	if c.HTTPClient != nil {
		hc = *c.HTTPClient
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.HTTPClient = &hc
	d, _ := r.descriptor(s)
	a := &adapter{config: c, factory: d.New, externalAuth: d.ExternalAuth, fullToolBatch: d.FullToolBatch, idleMaintenance: d.IdleMaintenance}
	if d.LocalProcess {
		a.processes = &processRequests{cancels: make(map[*context.CancelFunc]context.CancelFunc)}
	}
	return a, s, nil
}

type adapter struct {
	config          BuildConfig
	factory         Factory
	externalAuth    bool
	processes       *processRequests
	fullToolBatch   bool
	idleMaintenance bool
}

func (a *adapter) RequiresFullToolBatch() bool { return a.fullToolBatch }

func (a *adapter) Close() error {
	if a.processes != nil {
		a.processes.close()
	}
	return nil
}
func (a *adapter) Respond(ctx context.Context, req llm.Request, opt llm.RequestOptions) (llm.Response, error) {
	if a.processes != nil {
		requestCtx, release, err := a.processes.begin(ctx)
		if err != nil {
			return llm.Response{}, err
		}
		defer release()
		ctx = requestCtx
	}
	client, err := a.requestClient(ctx, req)
	if err != nil {
		return llm.Response{}, normalize(err)
	}
	defer client.Close()
	opt = a.usageOptions(opt)
	response, err := client.Respond(ctx, req, opt)
	if err != nil {
		return llm.Response{}, normalize(err)
	}
	response.Usage.AuthMethod = string(a.config.Selection.Auth.Method)
	// Provider failure messages may echo credential/header/request data. Keep codes
	// from a closed vocabulary at the public adapter boundary.
	if llm.IsContextOverflow(nil, response) {
		response.Failure = &llm.Failure{Code: "context_length_exceeded", Message: "context window exceeded"}
	} else if response.Failure != nil {
		response.Failure = &llm.Failure{Code: "provider_failure", Message: "provider reported a failure"}
	}
	return response, nil
}

func (a *adapter) usageOptions(opt llm.RequestOptions) llm.RequestOptions {
	// Background work belongs to this selected adapter as well as the Host.
	// Switching connections closes it before another connection can take over.
	if start := opt.StartBackground; start != nil && a.processes != nil {
		opt.StartBackground = func(work func(context.Context)) bool {
			selected, release, err := a.processes.begin(context.Background())
			if err != nil {
				return false
			}
			accepted := start(func(owner context.Context) {
				defer release()
				ctx, cancel := context.WithCancel(owner)
				defer cancel()
				stop := context.AfterFunc(selected, cancel)
				defer stop()
				if selected.Err() != nil {
					cancel()
				}
				work(ctx)
			})
			if !accepted {
				release()
			}
			return accepted
		}
	}
	method := string(a.config.Selection.Auth.Method)
	if tools := opt.Tools; tools != nil {
		opt.Tools = func(ctx context.Context, response llm.Response) ([]llm.ToolOutcome, error) {
			response.Usage.AuthMethod = method
			return tools(ctx, response)
		}
	}
	if record := opt.RecordActivity; record != nil {
		opt.RecordActivity = func(ctx context.Context, activity llm.ActivityRecord) error {
			if activity.Provider != "" {
				activity.Provider = a.config.Selection.Provider
			}
			if activity.Usage != nil {
				u := *activity.Usage
				u.AuthMethod = method
				activity.Usage = &u
			}
			return record(ctx, activity)
		}
	}
	return opt
}

func (a *adapter) requestClient(ctx context.Context, req llm.Request) (Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.Model.ID != a.config.Selection.Model.ID {
		return nil, &Error{Code: "model_selection_mismatch"}
	}
	var material credential.Material
	if a.config.Selection.Auth.Method != credential.None && !a.externalAuth {
		var err error
		material, err = a.config.Resolver.Resolve(ctx, a.config.Selection.Auth)
		if err != nil {
			return nil, normalize(err)
		}
	}
	return a.factory(a.config, material)
}

func (a *adapter) Idle(ctx context.Context, req llm.Request, opt llm.RequestOptions) {
	if !a.idleMaintenance {
		slog.Info("cache keep-alive skipped", "session", opt.Identity.SessionID, "provider", a.config.Selection.Provider, "reason", "provider_not_enabled")
		return
	}
	if a.processes != nil {
		requestCtx, release, err := a.processes.begin(ctx)
		if err != nil {
			slog.Info("cache keep-alive skipped", "session", opt.Identity.SessionID, "provider", a.config.Selection.Provider, "reason", "provider_closed")
			return
		}
		defer release()
		ctx = requestCtx
	}
	client, err := a.requestClient(ctx, req)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("provider idle maintenance", "provider", a.config.Selection.Provider, "error", normalize(err))
		}
		return
	}
	defer client.Close()
	if idle, ok := client.(llm.IdleAdapter); ok {
		idle.Idle(ctx, req, a.usageOptions(opt))
	} else {
		slog.Info("cache keep-alive skipped", "session", opt.Identity.SessionID, "provider", a.config.Selection.Provider, "reason", "no_idle_client")
	}
}

var _ llm.Replier = (*adapter)(nil)

// Reply forks the working conversation through the underlying client when it
// can. It is independent of idle maintenance: a provider without keep-alive
// can still answer, and one with it is not required to reply here.
func (a *adapter) Reply(ctx context.Context, req llm.ReplyRequest) (llm.ReplyResult, error) {
	if a.processes != nil {
		requestCtx, release, err := a.processes.begin(ctx)
		if err != nil {
			return llm.ReplyResult{}, err
		}
		defer release()
		ctx = requestCtx
	}
	client, err := a.requestClient(ctx, req.Request)
	if err != nil {
		return llm.ReplyResult{}, normalize(err)
	}
	defer client.Close()
	replier, ok := client.(llm.Replier)
	if !ok {
		return llm.ReplyResult{}, errors.ErrUnsupported
	}
	req.Options = a.usageOptions(req.Options)
	result, err := replier.Reply(ctx, req)
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return llm.ReplyResult{}, err
		}
		return llm.ReplyResult{}, normalize(err)
	}
	// Persist the actual connection even if selection changes before the
	// coordinator commits this reply. Old replies may lack this identity.
	result.Usage.Provider = a.config.Selection.Provider
	result.Usage.AuthMethod = string(a.config.Selection.Auth.Method)
	return result, nil
}

type Error struct {
	Code       string
	Status     int
	Diagnostic *responsesapi.FailureDiagnostic `json:",omitzero"`
	ResetAt    time.Time                       `json:",omitzero"`
}

func (e *Error) UsageLimitReset() (time.Time, bool) {
	return e.ResetAt, e.Diagnostic != nil && e.Diagnostic.Safe().Reason == "usage_limit_reached"
}

// RetryableModelFailure applies to inference only, never execution receipts.
func (e *Error) RetryableModelFailure() bool {
	return e.Diagnostic != nil && e.Diagnostic.Safe().Retryable
}

func (e *Error) Error() string {
	message := "provider: " + e.Code
	if e.Diagnostic != nil {
		d := e.Diagnostic.Safe()
		message += fmt.Sprintf(" stage=%s status=%d reason=%s retryable=%t", d.Stage, d.Status, d.Reason, d.Retryable)
		if d.Type != "" {
			message += " type=" + d.Type
		}
		if d.Message != "" {
			message += fmt.Sprintf(" message=%q", d.Message)
		}
	}
	return message
}
func normalize(err error) error {
	if denied := permission.Failure(err); denied != nil {
		return denied
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var ce *credential.Error
	var agent *claudeagent.Error
	var antigravity *agyagent.Error
	var copilot *copilotagent.Error
	var proxy *openaicodex.SandboxProxyError
	if errors.As(err, &proxy) {
		return &Error{Code: "proxy_unavailable"}
	}
	// Claude Code's and the Copilot CLI's own short reasons, such as a usage
	// limit or a missing login, reach the user (U18, U21).
	if errors.As(err, &agent) {
		return agent
	}
	// The Antigravity CLI's short reason reaches the user the same way.
	if errors.As(err, &antigravity) {
		return antigravity
	}
	if errors.As(err, &copilot) {
		return copilot
	}
	if errors.As(err, &ce) {
		return ce
	}
	var effort *openai.EffortError
	if errors.As(err, &effort) {
		return effort
	}
	var pe *Error
	if errors.As(err, &pe) {
		return pe
	}
	var api *responsesapi.APIError
	diagnostic, known := responsesapi.Diagnose(err)
	var safe *responsesapi.FailureDiagnostic
	if known {
		safe = &diagnostic
	}
	if errors.As(err, &api) {
		code := "remote_failure"
		switch api.StatusCode {
		case 400, 404, 422:
			code = "invalid_request"
		case 401:
			code = "unauthenticated"
		case 403:
			code = "forbidden"
		case 429:
			code = "rate_limited"
		}
		return &Error{Code: code, Status: diagnostic.Status, Diagnostic: safe, ResetAt: api.ResetAt}
	}
	// Keep host identity/recovery failures typed without retaining an arbitrary
	// provider wrapper (which can contain request or credential material). Existing
	// permission, cancellation, authentication and HTTP classifications take priority.
	if errors.Is(err, llm.ErrToolIdentityConflict) {
		return llm.ErrToolIdentityConflict
	}
	if errors.Is(err, llm.ErrToolRecoveryRequired) {
		return llm.ErrToolRecoveryRequired
	}
	return &Error{Code: "request_failed", Status: diagnostic.Status, Diagnostic: safe}
}

func (e *Error) ContextOverflow() bool {
	return e.Diagnostic != nil && (e.Diagnostic.Reason == "context_length_exceeded" || e.Diagnostic.Reason == "context_window_exceeded")
}
