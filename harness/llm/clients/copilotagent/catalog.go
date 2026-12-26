package copilotagent

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
)

// Account is the login the CLI reports. Unreal never reads the CLI's
// credential files or tokens, and does not log the login.
type Account struct {
	Authenticated bool
	AuthType      string // user, gh-cli, env, token, ...
	Login         string
	Host          string
}

// Discover reads the login and the selectable models from the CLI. It starts
// no session and makes no model request.
func Discover(ctx context.Context, binary string, environ func() []string) (modelcatalog.Catalog, Account, error) {
	if environ == nil {
		environ = os.Environ
	}
	dir, err := os.MkdirTemp("", "unreal-copilot-catalog-")
	if err != nil {
		return modelcatalog.Catalog{}, Account{}, err
	}
	defer os.RemoveAll(dir)
	p, err := start(ctx, launch{binary: binary, dir: dir, env: environment(environ())})
	if err != nil {
		return modelcatalog.Catalog{}, Account{}, err
	}
	defer p.close()
	account, err := readAccount(ctx, p)
	if err != nil {
		return modelcatalog.Catalog{}, account, err
	}
	var list modelList
	if err := p.call(ctx, methodModelsList, nil, &list); err != nil {
		return modelcatalog.Catalog{}, account, rpcFailure(ctx, err, "catalog_unavailable")
	}
	return catalog(list, time.Now()), account, nil
}

// readAccount asks auth.getStatus and fails with external_reauth_required when
// nobody is signed in.
func readAccount(ctx context.Context, p *process) (Account, error) {
	var status authStatus
	if err := p.call(ctx, methodAuthStatus, nil, &status); err != nil {
		return Account{}, rpcFailure(ctx, err, "auth_status_unavailable")
	}
	account := Account{Authenticated: status.IsAuthenticated, AuthType: status.AuthType, Login: status.Login, Host: status.Host}
	if !account.Authenticated {
		// statusMessage names the login when signed in, so it is read only here.
		return account, &Error{Code: "external_reauth_required", Message: notSignedIn(status.StatusMessage)}
	}
	return account, nil
}

func notSignedIn(reason string) string {
	if reason = strings.TrimRight(strings.TrimSpace(reason), "."); reason == "" {
		reason = "Not authenticated"
	}
	return clip(reason, 200) + ": run `copilot login`, then /model refresh"
}

// rpcFailure turns a failed call into an Error. Without a login the CLI
// answers models.list and account.getQuota with -32603 "Request models.list
// failed with message: Not authenticated. Please authenticate first."
func rpcFailure(ctx context.Context, err error, code string) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	var failure *rpcError
	if errors.As(err, &failure) {
		if strings.Contains(failure.Message, "Not authenticated") {
			return &Error{Code: "external_reauth_required", Message: notSignedIn("")}
		}
		return &Error{Code: code, Message: clip(failure.Message, 500)}
	}
	var known *Error
	if errors.As(err, &known) {
		return known
	}
	return &Error{Code: code, Message: err.Error()}
}

// checkSessionModel keeps an empty model and the synthetic auto model and its
// fusion alias out of session.create and session.resume, so a selection that
// reached the route despite the catalog (a recorded one, or a caller of the
// package) sends no conversation and reports a closed error instead. Tier ids
// are only known from a models.list, so they are refused by the catalog's
// selection rule, not here. Comparisons ignore case.
func checkSessionModel(id string) error {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "":
		return &Error{Code: "invalid_model", Message: "no model was selected for the Copilot CLI"}
	case "auto", "fusion":
		return &Error{Code: "invalid_model", Message: fmt.Sprintf("%q is not a concrete model: choose a model from the Copilot CLI's models.list", id)}
	}
	return nil
}

// selectableModels is the one rule for which models.list entries /model offers
// and settings accept: concrete chat models only. It drops the synthetic auto
// model and its fusion alias, every auto tier id (Copilot Fusion included),
// entries without capabilities.type "chat" or a family (the synthetic auto
// has empty capabilities), models whose policy is disabled (a model without a
// policy stays), and utility models. ID comparisons ignore case.
func selectableModels(list modelList) []listedModel {
	excluded := map[string]bool{"auto": true, "fusion": true}
	// Only the tiers are read, so another auto field of an unexpected shape
	// cannot hide them.
	var auto struct {
		Tiers []jsontext.Value `json:"tiers"`
	}
	if len(list.Auto) > 0 && decodeJSON(list.Auto, &auto) != nil {
		auto.Tiers = nil
	}
	for _, raw := range auto.Tiers {
		var tier autoTier
		if decodeJSON(raw, &tier) == nil && tier.ID != "" {
			excluded[strings.ToLower(tier.ID)] = true
		}
	}
	var out []listedModel
	seen := map[string]bool{}
	for _, raw := range list.Models {
		var m listedModel
		if decodeJSON(raw, &m) != nil {
			continue
		}
		id := strings.ToLower(m.ID)
		switch {
		case m.ID == "" || excluded[id] || seen[id]:
		case m.Capabilities.Type != "chat" || m.Capabilities.Family == "":
		case m.Policy != nil && m.Policy.State == "disabled":
		case m.Utility:
		default:
			seen[id] = true
			out = append(out, m)
		}
	}
	return out
}

// promptLimit is where the CLI starts to summarize the conversation by itself.
// Unreal asks for no context tier, so its sessions run in the default one.
func promptLimit(info listedModel) int64 {
	limit := info.Capabilities.Limits.MaxPromptTokens
	if prices := info.Billing.TokenPrices; prices != nil && prices.MaxPromptTokens > 0 && (limit <= 0 || prices.MaxPromptTokens < limit) {
		limit = prices.MaxPromptTokens
	}
	return max(0, limit)
}

// catalog maps the selectable models to Unreal's catalog. Efforts are the
// model's own values that Unreal knows; the default is the model's when it
// is one of them.
func catalog(list modelList, now time.Time) modelcatalog.Catalog {
	c := modelcatalog.Catalog{Source: "Copilot CLI models.list", Available: true, Authoritative: true, FetchedAt: now}
	for _, info := range selectableModels(list) {
		m := modelcatalog.Model{ID: info.ID, Name: info.Name, ContextWindow: promptLimit(info)}
		if m.Name == "" {
			m.Name = m.ID
		}
		for _, level := range info.SupportedReasoningEfforts {
			if e := llm.ReasoningEffort(level); e.Valid() && e != llm.ReasoningEffortUltra && !slices.Contains(m.Efforts, e) {
				m.Efforts = append(m.Efforts, e)
			}
		}
		switch e := llm.ReasoningEffort(info.DefaultReasoningEffort); {
		case len(m.Efforts) == 0:
			no := false
			m.SupportsEffort = &no
		case slices.Contains(m.Efforts, e):
			m.DefaultEffort = e
		case slices.Contains(m.Efforts, llm.ReasoningEffortHigh):
			m.DefaultEffort = llm.ReasoningEffortHigh
		default:
			m.DefaultEffort = m.Efforts[0]
		}
		c.Models = append(c.Models, m)
	}
	if len(c.Models) == 0 {
		c.Available, c.Problem = false, "Copilot CLI listed no selectable models"
	}
	return c
}

// windowMonth is the footer's month window for this route. Copilot counts its
// premium requests there; the chat and completion allowances are not shown at
// all, and neither is the synthetic auto model or its Fusion alias.
const windowMonth = "monthly"

// readQuota asks account.getQuota for the account's allowance window.
func readQuota(ctx context.Context, p *process) ([]llm.SubscriptionUsage, error) {
	var quota quotaResult
	if err := p.call(ctx, methodQuota, nil, &quota); err != nil {
		return nil, rpcFailure(ctx, err, "quota_unavailable")
	}
	return monthlyAllowance(quota.QuotaSnapshots), nil
}

// monthlyAllowance maps quota snapshots (account.getQuota, or the
// quotaSnapshots of assistant.usage) to the footer's month window: the
// premium_interactions allowance only. Used is 100 minus remainingPercentage,
// clamped to 0–100; ResetsAt is resetDate. An unlimited entitlement has Status
// "unlimited" and no percentage: its remainingPercentage stays 100 however
// much is used. A seat that may go past an exhausted allowance says
// "overage_allowed", and only once nothing is left. No snapshot, or one
// without a percentage, reset date or unlimited mark, yields no window: the
// caller records the month as unreadable instead.
func monthlyAllowance(snapshots map[string]quotaSnapshot) []llm.SubscriptionUsage {
	s, ok := snapshots["premium_interactions"]
	if !ok {
		return nil
	}
	u := llm.SubscriptionUsage{Window: windowMonth}
	if reset, err := time.Parse(time.RFC3339Nano, s.ResetDate); err == nil {
		u.ResetsAt = reset.UTC()
	}
	switch {
	case s.IsUnlimitedEntitlement:
		u.Status = llm.SubscriptionUnlimited
	case s.RemainingPercentage != nil:
		u.UsedPercent = new(min(100, max(0, 100-*s.RemainingPercentage)))
		if s.OverageAllowedWithExhaustedQuota && *u.UsedPercent >= 100 {
			u.Status = llm.SubscriptionOverageAllowed
		}
	}
	if u.Status == "" && u.UsedPercent == nil && u.ResetsAt.IsZero() {
		return nil
	}
	return []llm.SubscriptionUsage{u}
}
