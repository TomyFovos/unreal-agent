package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/claudeagent"
	"github.com/unreallabsai/unreal-agent/harness/llm/clients/opencodego"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

type modelRequest struct {
	FallbackRevision *uint64        `json:",omitzero"`
	PurposeID        string         `json:",omitzero"`
	InspectAll       bool           `json:",omitzero"`
	PlannedCount     int            `json:",omitzero"`
	WorkID           string         `json:",omitzero"`
	PurposeSettings  *purposeConfig `json:",omitzero"`
	PurposeDefaults  bool           `json:",omitzero"`
	Action           string
	Handle           operation.ID `json:",omitzero"`
	ID               session.ID
	Generation       string
	Expected         uint64
	Selection        sessionstore.RuntimeSelection
	Refresh          bool                     `json:",omitzero"`
	Provider         string                   `json:",omitzero"`
	Role             string                   `json:",omitzero"`
	FastOnly         bool                     `json:",omitzero"`
	AllSessions      bool                     `json:",omitzero"`
	InputID          inbox.ID                 `json:",omitzero"`
	Template, Task   string                   `json:",omitzero"`
	Brief            subagent.BriefFields     `json:",omitzero"`
	ChildRuntime     *subagent.RuntimeRequest `json:",omitzero"`
	HostBinding      *launcherHostBinding     `json:",omitzero"`
	Progress         bool                     `json:",omitzero"`
	// ModelVersions is the requested value for action model.versions:
	// "" shows the current value; "latest"/"all" writes it.
	ModelVersions string `json:",omitzero"`
}
type modelReply struct {
	MayTryCandidate bool                    `json:",omitzero"`
	ChildPurposes   string                  `json:",omitzero"`
	ChildProviders  string                  `json:",omitzero"`
	PurposeSettings *purposeConfig          `json:",omitzero"`
	Children        []childState            `json:",omitzero"`
	Catalog         *modelcatalog.Catalog   `json:",omitzero"`
	Providers       []modelcatalog.Provider `json:",omitzero"`
	Error           string                  `json:",omitzero"`
	Hint            string                  `json:",omitzero"`
	// ModelVersions and its file details answer action model.versions.
	ModelVersions        string                               `json:",omitzero"`
	ModelVersionsPath    string                               `json:",omitzero"`
	ModelVersionsProblem string                               `json:",omitzero"`
	Receipt              *host.Receipt                        `json:",omitzero"`
	Capabilities         map[string]modelcatalog.Capabilities `json:",omitzero"`
	// SubagentModel is subagent model's choice; Pending means it applies once the
	// Host starts again, because this one has no sub-agents.
	SubagentModel *sessionstore.RuntimeSelection           `json:",omitzero"`
	SubagentRoles map[string]sessionstore.RuntimeSelection `json:",omitzero"`
	Pending       bool                                     `json:",omitzero"`
}
type modelUI struct {
	apiReads   map[string]func(context.Context, bool) (modelcatalog.Catalog, error)
	rediscover func(context.Context) error
	supported  []modelcatalog.Provider
	binding    *launcherHostBinding
	owner      *host.Host
	// claudeAgent reads the Claude route's catalog (U21).
	claudeAgent *claudeCatalog
	// copilotAgent reads the Copilot CLI route's catalog (U21, U32).
	copilotAgent *copilotCatalog
	// agyAgent reads the Antigravity CLI's catalog from `agy models`.
	agyAgent  *agyCatalog
	codexRead func(context.Context, bool) (modelcatalog.Catalog, error)
	next      http.Handler
	runtime   agentrunner.RuntimeConfig
	templates map[string]subagent.Template
	policy    *permission.Policy

	// openCodeGo reads the OpenCode Go model list when its key was stored.
	openCodeGo    *openCodeGoCatalog
	subagentModel subagentModelScope
	childLayer    string
	connections   connectionDirectory
}

func (h modelUI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	defer clear(body)
	var peek struct{ Action string }
	if err != nil || json.Unmarshal(body, &peek) != nil {
		http.Error(w, "invalid local request", 400)
		return
	}
	childAction := peek.Action == "child.start" || peek.Action == "child.send-parent" || peek.Action == "child.continue" || peek.Action == "child.list" || peek.Action == "child.purposes" || peek.Action == "child.providers"
	if h.childLayer != "" && !childAction {
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.next.ServeHTTP(w, r)
		return
	}
	if peek.Action != "launcher.check" && peek.Action != "runtime.health" && peek.Action != "model.catalog" && peek.Action != "model.select" && peek.Action != "model.providers" && peek.Action != "model.purposes" && peek.Action != "model.versions" && !childAction && peek.Action != "subagent.providers" && peek.Action != "subagent.select" {
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.next.ServeHTTP(w, r)
		return
	}
	var q modelRequest
	out := modelReply{}
	if json.Unmarshal(body, &q, json.RejectUnknownMembers(true)) != nil {
		out.Error = "invalid_request"
	} else if peek.Action == "launcher.check" {
		if q.HostBinding == nil || h.binding == nil || *q.HostBinding != *h.binding {
			out.Error = "host_configuration_mismatch"
		}
	} else if peek.Action == "model.versions" {
		h.modelVersions(q, &out)
	} else if peek.Action == "runtime.health" {
		out.Capabilities = make(map[string]modelcatalog.Capabilities)
		for id, c := range h.runtime.Capabilities {
			if buildfeatures.Disabled(id) {
				continue
			}
			out.Capabilities[id] = c
		}
		ids := append([]string{h.runtime.Identity.Provider.Provider}, h.runtime.Discovered.IDs()...)
		for id := range h.runtime.Backends {
			ids = append(ids, id)
		}
		for _, id := range ids {
			if buildfeatures.Disabled(id) {
				continue
			}
			out.Capabilities[id] = modelcatalog.Capabilities{Tools: h.runtime.ProviderSupportsTools(id)}
		}
	} else {
		s, e := h.owner.Attach(q.ID)
		if e != nil {
			out.Error = "session_unavailable"
		} else {
			if peek.Action == "child.continue" {
				receipt, err := subagent.ContinueChild(r.Context(), s, subagent.ControlRequest{ParentID: q.ID, ParentGeneration: q.Generation, OperationID: q.Handle, ChildID: subagent.ChildID(q.ID, q.Handle), Text: q.Task, InputID: q.InputID})
				if err != nil {
					out.Error, out.Hint = "child_continue_failed", err.Error()
				} else {
					out.Receipt = &receipt
				}
				h.writeReply(w, out)
				return
			}
			if peek.Action == "model.purposes" {
				h.purposeSettings(r.Context(), s, q, &out)
				h.writeReply(w, out)
				return
			}
			if peek.Action == "child.providers" {
				out.ChildProviders = h.runtime.DescribeChildProviders()
				h.writeReply(w, out)
				return
			}
			if peek.Action == "child.purposes" {
				out.ChildPurposes, e = h.runtime.ChildPurposes.InspectPurposes(r.Context(), s.ID, h.templates, q.InspectAll, q.PlannedCount)
				if e != nil {
					out.Error, out.Hint = "purposes_unavailable", e.Error()
				}
				h.writeReply(w, out)
				return
			}
			if peek.Action == "child.list" {
				latest := map[operation.ID]childState{}
				if q.Handle != "" {
					id, _ := s.ChildAttempt(q.Handle)
					if op, ok := s.Operation(id); ok {
						if child, ok := decodeChildState(s.ID, op); ok && child.Handle == q.Handle {
							latest[q.Handle] = child
						}
					}
				} else {
					s.VisitRemoteOperations(func(op operation.Operation) {
						if child, ok := decodeChildState(s.ID, op); ok && latest[child.Handle].Rework <= child.Rework {
							latest[child.Handle] = child
						}
					})
				}
				for _, child := range latest {
					if child.Rework != 0 {
						start, _ := s.Operation(child.Handle)
						base, ok := decodeChildState(s.ID, start)
						if !ok {
							continue
						}
						child.inherit(base)
					}
					out.Children = append(out.Children, child)
				}
				slices.SortFunc(out.Children, func(a, b childState) int { return strings.Compare(string(a.Handle), string(b.Handle)) })
				h.writeReply(w, out)
				return
			}
			if peek.Action == "child.start" {
				h.startChild(r.Context(), s, q, &out)
				h.writeReply(w, out)
				return
			}
			if peek.Action == "child.send-parent" {
				h.sendToParent(r.Context(), s, q, &out)
				h.writeReply(w, out)
				return
			}
			if peek.Action == "subagent.providers" || peek.Action == "subagent.select" {
				h.subagentChoice(r.Context(), s, q, &out)
				h.writeReply(w, out)
				return
			}
			if q.Refresh && h.rediscover != nil {
				if err := h.rediscover(r.Context()); err != nil {
					out.Error = "provider_check_failed"
					h.writeReply(w, out)
					return
				}
			}
			active, _ := s.RuntimeSelection()
			if peek.Action == "model.providers" {
				out.Providers = h.providers(r.Context())
				h.writeReply(w, out)
				return
			}
			id := q.Provider
			if id == "" && active != nil {
				id = active.Provider
			}
			if peek.Action == "model.select" {
				id = q.Selection.Provider
				if id == "" && active != nil {
					id = active.Provider
				}
			}
			if h.connections.missingProfile(id) {
				out.Error, out.Hint = "provider_unavailable", "接続先が削除されました。/model を開き直してください"
				h.writeReply(w, out)
				return
			}
			// A route that is being looked for beside the Host is about to
			// become usable: a selection naming it waits for that search's end
			// (or for this request's cancellation) instead of being refused on
			// a state that is only half read (U21).
			if err := h.runtime.AwaitDiscovery(r.Context(), id); err != nil {
				out.Error = "provider_unavailable"
				h.writeReply(w, out)
				return
			}
			if buildfeatures.Disabled(id) {
				out.Error, out.Hint = buildfeatures.OpenCodeGoDisabledCode, buildfeatures.OpenCodeGoDisabledMessage
				h.writeReply(w, out)
				return
			}
			if peek.Action == "model.catalog" && id == loginProvider {
				out.Catalog = &modelcatalog.Catalog{Problem: loginInstructions}
				h.writeReply(w, out)
				return
			}
			if q.Refresh && peek.Action == "model.catalog" && id == claudeagent.ProviderID {
				_, _ = h.catalog(r.Context(), id, true)
			}
			if len(h.supported) > 0 {
				available := false
				if peek.Action == "model.catalog" && (q.Refresh || provider.IsCompatible(id)) {
					// A named API connection can read its local catalog without
					// checking unrelated providers or opening another CLI.
					_, registered := h.runtime.ProviderRuntime(id)
					available = registered == nil && h.runtime.CheckProvider(r.Context(), id) == nil
				} else {
					for _, p := range h.providers(r.Context()) {
						if p.ID == id && p.Availability == "available" {
							available = true
						}
					}
				}
				if !available {
					if peek.Action == "model.select" && r.Context().Err() == nil {
						_, missing := h.runtime.ProviderRuntime(id)
						out.MayTryCandidate = missing != nil || unavailableChildProvider(h.runtime.CheckProvider(r.Context(), id))
					}
					out.Error = "provider_unavailable"
					h.writeReply(w, out)
					return
				}
			}
			c, e := h.catalog(r.Context(), id, q.Refresh && peek.Action == "model.catalog")
			if e != nil {
				c = modelcatalog.Catalog{Problem: "catalog discovery unavailable"}
			}

			if peek.Action == "model.catalog" {
				out.Catalog = &c
			} else {
				m, e := c.Find(q.Selection.Model)
				if e != nil && !c.Authoritative && active != nil && id == active.Provider && active.Model == q.Selection.Model && active.Effort == q.Selection.Effort {
					m = modelcatalog.Model{ID: active.Model, Name: active.Name, Efforts: []llm.ReasoningEffort{active.Effort}, ContextWindow: active.ContextWindow}
					e = nil
				}
				if q.Selection.Fast && !m.AllowsFast(id) {
					out.MayTryCandidate = c.Authoritative && c.Available
					out.Error, out.Hint = llm.ActivityFastUnsupported, "fast unsupported for "+viewer.SafeText(q.Selection.Model)
				} else if active == nil || e != nil || !m.AllowsEffort(q.Selection.Effort) {
					out.Error = "selection_unavailable"
					out.MayTryCandidate = active != nil && c.Authoritative && c.Available
				} else {
					choice := q.Selection
					choice.Provider, choice.Model, choice.Name, choice.ContextWindow = id, m.ID, viewer.SafeText(m.Name), m.ContextWindow
					if h.runtime.Providers != nil {
						var bindErr error
						choice, bindErr = h.runtime.BindSelection(choice)
						if bindErr != nil {
							out.Error = "provider_unavailable"
						}
					}
					if out.Error != "" {
						h.writeReply(w, out)
						return
					}
					selectModel := func() error { return s.SelectRuntime(r.Context(), q.Generation, q.Expected, choice) }
					if q.FallbackRevision != nil {
						e = h.subagentModel.withMainGrant(s.ID, *q.FallbackRevision, choice, selectModel)
					} else {
						e = selectModel()
					}
					if e != nil {
						switch {
						case errors.Is(e, host.ErrConflict):
							out.Error = "selection_changed; reopen /model"
						case errors.Is(e, localfile.ErrWriterOwned):
							out.Error = "writer_owned"
						case errors.Is(e, host.ErrStopped):
							out.Error = "session_stopped"
						case errors.Is(e, host.ErrStaleGeneration):
							out.Error = "stale_generation"
						default:
							out.Error = "selection_failed"
						}
					}
				}
			}
		}
	}
	h.writeReply(w, out)
}

// modelVersions answers /model versions: empty shows the current value,
// "latest"/"all" writes it (an unreadable file is never overwritten).
func (h modelUI) modelVersions(q modelRequest, out *modelReply) {
	filter := h.runtime.ModelVersionsFilter()
	state, err := func() (agentrunner.ModelVersionsState, error) {
		if q.ModelVersions == "" {
			return filter.State(), nil
		}
		return filter.Set(q.ModelVersions)
	}()
	out.ModelVersions, out.ModelVersionsPath, out.ModelVersionsProblem = state.Models, state.Path, state.Problem
	if err != nil {
		out.Error, out.Hint = "model_versions_unwritable", err.Error()
	}
}

// childModelVersionFilter builds the filter a child process reads the same
// file with; an empty path keeps the shared latest-mode filter.
func childModelVersionFilter(path string) *agentrunner.ModelVersionFilter {
	if path == "" {
		return nil
	}
	return agentrunner.NewModelVersionFilter(absolutePath(path))
}

func (h modelUI) startChild(ctx context.Context, s *host.Session, q modelRequest, out *modelReply) {
	templates := h.templates
	// A start takes the settings of its own template's role, whoever starts it.
	role := subagent.RoleGroup(q.Template)
	if h.childLayer == "" && h.subagentModel.defaultFile != "" && len(templates) == 0 && slices.Contains(subagentRoleGroups, role) {
		chosen, err := h.subagentModel.read(ctx, s.ID)
		if err != nil {
			out.Error = "subagent_model_unreadable"
			return
		}
		id := chosen.choice(role).Provider
		if id == "" {
			id = builtinGPTProvider(s)
		}
		if buildfeatures.Disabled(id) {
			out.Error, out.Hint = buildfeatures.OpenCodeGoDisabledCode, buildfeatures.OpenCodeGoChildDisabledMessage
		} else if !subagentRoleAvailable(ctx, h.runtime, id) {
			out.Error = "provider_unavailable"
			_, err := h.runtime.ProviderRuntime(id)
			out.Hint = childProviderHint(id, err != nil, modelcatalog.AuthRequired)
		} else {
			out.Error, out.Hint = "invalid_template", "restart the Host to enable built-in child templates"
		}
		return
	}
	// The resolver bounds the start by the Session's own capability;
	// the gateway's read-only baseline would only narrow that, and the
	// child then follows the Session's mode itself.
	options := subagent.StartOptions{PurposeID: q.PurposeID, WorkID: q.WorkID, Purposes: h.runtime.ChildPurposes}
	receipt, e := subagent.StartChildWithOptions(ctx, s, q.Generation, q.InputID, q.Template, q.Task, q.Brief, templates, q.ChildRuntime, h.runtime.ResolveChildRuntime, options, true)
	if e != nil {
		out.Error = "child_start_failed"
		var re *subagent.RuntimeError
		if errors.As(e, &re) {
			out.Error = re.Code
			out.Hint = re.Hint
		}
	} else {
		out.Receipt = &receipt
	}
}

func (h modelUI) sendToParent(ctx context.Context, s *host.Session, q modelRequest, out *modelReply) {
	if h.childLayer == "" || q.InputID == "" {
		out.Error = "invalid_request"
		return
	}
	spec, err := subagent.NewSpec(subagent.Plan{Version: 1, Action: "parent", ParentID: s.ID, Text: q.Task, Progress: q.Progress})
	if err == nil {
		receipt, e := s.SubmitOperation(ctx, q.Generation, q.InputID, operation.ID(q.InputID), "SendParent", spec)
		if e == nil {
			out.Receipt = &receipt
			return
		}
		err = e
	}
	out.Error, out.Hint = "send_parent_failed", err.Error()
}

// subagentChoice reads or saves role settings through the owning Host/Session.
func (h modelUI) subagentChoice(ctx context.Context, owner *host.Session, q modelRequest, out *modelReply) {
	if h.subagentModel.defaultFile == "" {
		out.Error = "subagent_model_unavailable"
		return
	}
	role := q.Role
	if role == "" {
		role = "all"
	}
	if role != "all" && !slices.Contains(subagentRoleGroups, role) {
		out.Error, out.Hint = "invalid_role", "use lead, worker, collector or all"
		return
	}
	if q.Generation != "" && q.Generation != owner.Generation {
		out.Error = "stale_generation"
		return
	}
	var chosen subagentModel
	var err error
	save := q.Action == "subagent.select"
	if save {
		chosen, err = h.subagentModel.update(owner.ID, q.AllSessions, func(model *subagentModel) bool {
			return h.setSubagentChoice(ctx, q, role, model, out)
		})
		if out.Error != "" {
			return
		}
		if err != nil && !errors.Is(err, errReadSubagentModels) {
			out.Error = "subagent_model_unwritable"
			return
		}
		out.Pending = len(h.templates) == 0
	} else {
		chosen, err = h.subagentModel.read(ctx, owner.ID)
	}
	if err != nil {
		out.Error = "subagent_model_unreadable"
		return
	}
	out.Providers = h.subagentProviders(ctx)
	if out.SubagentModel == nil {
		current := chosen.choice("lead")
		out.SubagentModel = &sessionstore.RuntimeSelection{Version: 1, Provider: current.Provider, Model: current.Model, Effort: current.Effort, Fast: current.Fast}
		if out.SubagentModel.Provider == "" {
			out.SubagentModel.Provider = "openai-codex"
		}
	}
	out.SubagentRoles = make(map[string]sessionstore.RuntimeSelection)
	for _, group := range subagentRoleGroups {
		choice := chosen.choice(group)
		if choice.Provider == "" {
			choice.Provider = "openai-codex"
		}
		out.SubagentRoles[group] = sessionstore.RuntimeSelection{Version: 1, Provider: choice.Provider, Model: choice.Model, Effort: choice.Effort, Fast: choice.Fast}
		if role != "all" && role != group {
			continue
		}
		kind := "subagent_model_show"
		if save {
			kind = "subagent_model_set"
		}
		if err := owner.RecordActivity(ctx, llm.ActivityRecord{Kind: kind, StartedAt: time.Now().UTC(), Template: group, Provider: choice.Provider, Model: choice.Model, Effort: string(choice.Effort)}); err != nil {
			out.Error = "subagent_model_record_failed"
			return
		}
	}
}

func (h modelUI) setSubagentChoice(ctx context.Context, q modelRequest, role string, chosen *subagentModel, out *modelReply) bool {
	selection := q.Selection
	if q.FastOnly {
		for _, group := range subagentRoleGroups {
			if role != "all" && role != group {
				continue
			}
			choice := chosen.choice(group)
			if selection.Fast {
				if choice.Model == "" {
					out.Error, out.Hint = "invalid_model", fmt.Sprintf("set --provider and --model for %s to enable fast", group)
					return false
				}
				if _, ok := h.validateSubagentChoice(ctx, subagentModelChoice{Provider: choice.Provider, Model: choice.Model, Fast: true}, out); !ok {
					return false
				}
			}
			if choice.Fast != selection.Fast {
				choice.Fast = selection.Fast
				chosen.setRole(group, choice)
			}
		}
		return true
	}
	choice := subagentModelChoice{Provider: selection.Provider, Model: selection.Model, Effort: selection.Effort, Fast: selection.Fast}
	model, ok := h.validateSubagentChoice(ctx, choice, out)
	if !ok {
		return false
	}
	out.SubagentModel = &sessionstore.RuntimeSelection{Version: 1, Provider: choice.Provider, Model: choice.Model, Name: viewer.SafeText(model.Name), Effort: choice.Effort, Fast: choice.Fast}
	if role == "all" {
		legacy := subagentModel{Version: 1, Provider: choice.Provider, Model: choice.Model}
		if choice.Effort == "" && !choice.Fast && legacy.valid() {
			*chosen = legacy
			return true
		}
		*chosen = subagentModel{Version: 2, Roles: &subagentRoleModels{}}
		for _, group := range subagentRoleGroups {
			chosen.setRole(group, choice)
		}
	} else {
		chosen.setRole(role, choice)
	}
	return true
}

func (h modelUI) validateSubagentChoice(ctx context.Context, selection subagentModelChoice, out *modelReply) (modelcatalog.Model, bool) {
	if buildfeatures.Disabled(selection.Provider) {
		out.Error, out.Hint = buildfeatures.OpenCodeGoDisabledCode, buildfeatures.OpenCodeGoChildDisabledMessage
		return modelcatalog.Model{}, false
	}
	// A role setting for a route the Host is still looking for waits for that
	// search's end, so saving it binds the model list the search reads (U21).
	if err := h.runtime.AwaitDiscovery(ctx, selection.Provider); err != nil {
		out.Error, out.Hint = "provider_unavailable", viewer.SafeText(selection.Provider)+" の接続先を確認中です。少し待ってから再試行してください。"
		return modelcatalog.Model{}, false
	}
	if _, err := h.runtime.ProviderRuntime(selection.Provider); err != nil || h.runtime.CheckProvider(ctx, selection.Provider) != nil {
		out.Error, out.Hint = "provider_unavailable", viewer.SafeText(selection.Provider)+" · "+childProviderHint(selection.Provider, err != nil, modelcatalog.AuthRequired)
		return modelcatalog.Model{}, false
	}
	catalog, err := h.catalog(ctx, selection.Provider, false)
	if err != nil || !catalog.Available {
		out.Error, out.Hint = "provider_unavailable", childProviderHint(selection.Provider, false, modelcatalog.CatalogUnavailable)
		return modelcatalog.Model{}, false
	}
	model, err := catalog.FindSelection(selection.Model)
	if err != nil {
		out.Error, out.Hint = "invalid_model", fmt.Sprintf("model %q is not in %s's catalog", selection.Model, selection.Provider)
		return modelcatalog.Model{}, false
	}
	if selection.Fast && !model.AllowsFast(selection.Provider) {
		out.Error, out.Hint = llm.ActivityFastUnsupported, "fast unsupported for "+viewer.SafeText(selection.Model)
		return modelcatalog.Model{}, false
	}
	if selection.Effort != "" && !model.AllowsEffort(selection.Effort) {
		out.Error, out.Hint = "unsupported_effort", fmt.Sprintf("model %q does not offer effort %q; offered: %v", selection.Model, selection.Effort, model.Efforts)
		if model.EffortUnknown && provider.IsCompatible(selection.Provider) {
			out.Hint = omitChildEffort
		}
		return modelcatalog.Model{}, false
	}
	return model, true
}

// subagentProviders includes registered API connections only as explicit choices.
func (h modelUI) subagentProviders(ctx context.Context) []modelcatalog.Provider {
	all := h.providers(ctx)
	var out []modelcatalog.Provider
	for _, id := range []string{"openai-codex", opencodego.ProviderID, claudeagent.ProviderID} {
		if buildfeatures.Disabled(id) {
			continue
		}
		if i := slices.IndexFunc(all, func(p modelcatalog.Provider) bool { return p.ID == id }); i >= 0 {
			out = append(out, all[i])
		} else if id != claudeagent.ProviderID {
			out = append(out, modelcatalog.Provider{ID: id, Name: modelcatalog.ProviderName(id), Availability: "unavailable", Reason: modelcatalog.AuthRequired})
		}
	}
	for _, p := range all {
		if !slices.ContainsFunc(out, func(existing modelcatalog.Provider) bool { return existing.ID == p.ID }) {
			out = append(out, p)
		}
	}
	return out
}

func (h modelUI) writeReply(w http.ResponseWriter, out modelReply) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	encoded, e := json.Marshal(out)
	if e != nil {
		encoded = []byte(`{"Error":"invalid_reply"}`)
	}
	gateway.ObserveExtensionFrame(int64(len(encoded)))
	w.Write(encoded)
}
func modelExchange(ctx context.Context, call viewer.ExtensionCall, q modelRequest) (modelReply, error) {
	b, e := json.Marshal(q)
	if e != nil {
		return modelReply{}, e
	}
	raw, e := call(ctx, b)
	if e != nil {
		return modelReply{}, e
	}
	var out modelReply
	if json.Unmarshal(raw, &out, json.RejectUnknownMembers(true)) != nil {
		return out, errors.New("invalid model selection reply")
	}
	if out.Error != "" {
		if out.Hint != "" {
			return out, errors.New(out.Error + ": " + out.Hint)
		}
		return out, errors.New(out.Error)
	}
	return out, nil
}
func codexModelCache(auth string) string {
	if auth == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(auth), "models_cache.json")
}
