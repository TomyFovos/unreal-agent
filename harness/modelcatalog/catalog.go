// Package modelcatalog reads nonsecret model metadata owned by external CLIs.
// It never performs inference, decodes credentials, or manufactures model lists.
package modelcatalog

import (
	"encoding/json/v2"
	"errors"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

type Model struct {
	ID, Name           string
	ResolvedModel      string `json:",omitzero"`
	Description        string `json:",omitzero"`
	SupportsEffort     *bool  `json:",omitzero"`
	AdaptiveThinking   *bool  `json:",omitzero"`
	FastMode           *bool  `json:",omitzero"`
	Efforts            []llm.ReasoningEffort
	DefaultEffort      llm.ReasoningEffort
	ContextWindow      int64
	UnsupportedEfforts bool
	// No verified effort metadata: omit the optional request feature rather
	// than claiming support or inventing an effort value.
	EffortUnknown bool `json:",omitzero"`
	// MultiAgentEffort is Codex delegation metadata, unused by Unreal.
	MultiAgentEffort llm.ReasoningEffort `json:",omitzero"`
}

// RequestEffort maps legacy ultra to max, or the model's highest supported
// effort. Normalized legacy selections may already contain max.
func (m Model) RequestEffort(selected llm.ReasoningEffort) llm.ReasoningEffort {
	selected = selected.Normalize()
	if selected != llm.ReasoningEffortMax || len(m.Efforts) == 0 {
		return selected
	}
	for _, effort := range []llm.ReasoningEffort{llm.ReasoningEffortMax, llm.ReasoningEffortXHigh, llm.ReasoningEffortHigh, llm.ReasoningEffortMedium, llm.ReasoningEffortLow} {
		if slices.Contains(m.Efforts, effort) {
			return effort
		}
	}
	return selected
}

type Catalog struct {
	Models        []Model
	Available     bool
	Source        string
	FetchedAt     time.Time
	Problem       string
	ProblemCode   string `json:",omitzero"` // closed, nonsecret catalog failure reason
	Authoritative bool   `json:",omitzero"`
	// Superseded maps each older version's ID to the newest version in the
	// same tier, as recorded by ApplyModelVersions.
	Superseded map[string]string `json:",omitzero"`
}

// Provider namespaces catalogs: model aliases are not globally unique.
type Provider struct {
	ID, Name, Availability string
	Tools                  bool
	Reason                 AvailabilityReason `json:",omitzero"`
	Catalog                Catalog
	ToolBridge             string `json:",omitzero"`
}

// AvailabilityReason is deliberately independent of provider error text.
type AvailabilityReason string

const (
	AuthRequired         AvailabilityReason = "auth_required"
	CLIMissing           AvailabilityReason = "cli_missing_or_unsupported"
	ManagedTrustRequired AvailabilityReason = "managed_trust_required"
	ProxyInvalid         AvailabilityReason = "docker_proxy_invalid"
	CatalogUnavailable   AvailabilityReason = "catalog_unavailable"
	ProviderDisabled     AvailabilityReason = "operator_disabled"
	ProviderCheckFailed  AvailabilityReason = "provider_check_failed"
)

func (r AvailabilityReason) Hint() string { return r.ProviderHint("") }

func (r AvailabilityReason) ProviderHint(id string) string {
	if id == "openai" || id == "claude-api" {
		return "選択した API キーの参照先と 0600 のファイル権限を確認してください（API は別課金）"
	}
	if id == "github-copilot" {
		// The CLI is the login and the model list, so a missing or old CLI
		// closes the route: installing and updating are the operator's fixes.
		switch r {
		case "":
			return ""
		case AuthRequired:
			return "copilot を起動して /login でログインしてください"
		case CLIMissing:
			// A missing CLI and a CLI whose protocol Unreal does not speak
			// share the closed reason; both fixes are named here.
			return "GitHub Copilot CLI をインストールしてから copilot を起動して /login でログインしてください。インストール済みで protocol が合わないときは copilot update を実行してください"
		case CatalogUnavailable:
			return "GitHub Copilot CLI のモデル一覧を読み取れません。CLI の起動・ログイン状態を確認してください"
		case ProviderDisabled:
			return "この接続先は設定で無効になっています"
		default:
			return "GitHub Copilot CLI の起動・ログイン状態を確認してください"
		}
	}
	if strings.HasPrefix(id, "compat-") && r != "" {
		return "/login でこの接続の API キーを再設定し、接続先を確認してください"
	}
	if id == "opencode-go" {
		switch r {
		case "":
			return ""
		case AuthRequired:
			return "/login の手順で API キーを保存し、/model refresh を実行してください"
		case CatalogUnavailable:
			return "モデル一覧を読み取れません。通信を確認し、/model refresh を実行してください"
		case ProviderDisabled:
			return "この接続先は設定で無効になっています"
		default:
			return "保存した API キーと通信を確認してください"
		}
	}
	login := "codex login"
	cli := "Codex CLI"
	if strings.HasPrefix(id, "claude") {
		login, cli = "claude を起動して /login", "Claude Code"
	}
	switch r {
	case "":
		return ""
	case AuthRequired:
		return login + " でログインしてください"
	case CLIMissing:
		return cli + " をインストールしてから " + login + " でログインしてください"
	case CatalogUnavailable:
		return cli + " のモデル一覧を読み取れません。CLI の起動・ログイン状態を確認してください"
	case ProviderDisabled:
		return "この接続先は設定で無効になっています"
	case ProxyInvalid:
		return "Codex の接続を確認してください。/model で別の接続先も選べます"
	case ManagedTrustRequired:
		return "接続先の利用設定を確認してください"
	default:
		return cli + " の起動・ログイン状態を確認してください"
	}
}

// Capabilities describe a live registration, not a canonical permission grant.
type Capabilities struct {
	Tools      bool
	ToolBridge string `json:",omitzero"` // available, blocked_by_policy, disabled, unknown
}

func ProviderName(id string) string {
	switch id {
	case "openai-codex":
		return "ChatGPT（サブスク）"
	case "openai":
		return "OpenAI API（API キー・別課金）"
	case "claude-api":
		return "Claude（API キー・別課金）"
	case "claude-code":
		return "Claude Code"
	case "claude-native":
		return "Claude Native"
	case "claude":
		return "Claude（サブスク）"
	case "opencode-go":
		return "OpenCode Go"
	case "antigravity":
		return "Antigravity CLI"
	default:
		return id
	}
}

// Matches keeps the picker alias separate from its advertised wire identity.
func (m Model) Matches(id string) bool {
	return m.ID == id || m.ResolvedModel != "" && m.ResolvedModel == id
}

func (m Model) AllowsEffort(e llm.ReasoningEffort) bool {
	if e == llm.ReasoningEffortUltra {
		return false
	}
	if m.EffortUnknown {
		return e == ""
	}
	if m.SupportsEffort != nil && !*m.SupportsEffort {
		return e == ""
	}
	for _, supported := range m.Efforts {
		if supported == e {
			return true
		}
	}
	return false
}

func (m Model) AllowsFast(provider string) bool {
	return provider == "openai-codex" && m.FastMode != nil && *m.FastMode
}

// Clone keeps UI-local appends/navigation from mutating the shared read cache.
func (c Catalog) Clone() Catalog {
	c.Models = append([]Model(nil), c.Models...)
	c.Superseded = maps.Clone(c.Superseded)
	for i := range c.Models {
		c.Models[i].Efforts = append([]llm.ReasoningEffort(nil), c.Models[i].Efforts...)
		for _, field := range []**bool{&c.Models[i].SupportsEffort, &c.Models[i].AdaptiveThinking, &c.Models[i].FastMode} {
			if *field != nil {
				v := **field
				*field = &v
			}
		}
	}
	return c
}

func (c Catalog) FindSelection(id string) (Model, error) {
	if m, err := c.Find(id); err == nil {
		return m, nil
	}
	for _, m := range c.Models {
		if m.Matches(id) {
			return m, nil
		}
	}
	return Model{}, errors.New("model is not in the available catalog")
}

// ReadCodexCache reads the CLI's visible models and their reasoning and speed
// capabilities. Identity and instructions are ignored.
func ReadCodexCache(path string) Catalog {
	c := Catalog{Source: path, Problem: "catalog unavailable"}
	fail := func(code string) Catalog {
		return Catalog{Source: path, Problem: "catalog unavailable", ProblemCode: code}
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fail("codex_cache_missing")
	}
	if err != nil || !info.Mode().IsRegular() {
		return fail("codex_cache_unreadable")
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return fail("codex_cache_missing")
	}
	if err != nil {
		return fail("codex_cache_unreadable")
	}
	var raw struct {
		FetchedAt time.Time `json:"fetched_at"`
		Models    []struct {
			ID         string              `json:"slug"`
			Name       string              `json:"display_name"`
			Visibility string              `json:"visibility"`
			Priority   int                 `json:"priority"`
			Default    llm.ReasoningEffort `json:"default_reasoning_level"`
			Levels     []struct {
				Effort llm.ReasoningEffort `json:"effort"`
			} `json:"supported_reasoning_levels"`
			Context      int64               `json:"context_window"`
			MultiAgent   llm.ReasoningEffort `json:"multi_agent_reasoning_effort"`
			ServiceTiers []codexServiceTier  `json:"service_tiers"`
		} `json:"models"`
	}
	if json.Unmarshal(b, &raw) != nil {
		return fail("codex_cache_invalid")
	}
	sort.SliceStable(raw.Models, func(i, j int) bool { return raw.Models[i].Priority < raw.Models[j].Priority })
	seen := map[string]bool{}
	for _, m := range raw.Models {
		if m.Visibility != "list" {
			continue
		}
		if !validID(m.ID) || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		model := Model{ID: m.ID, Name: m.Name, DefaultEffort: m.Default, ContextWindow: max(0, m.Context), FastMode: codexFastMode(m.ServiceTiers)}
		if m.MultiAgent.Valid() {
			model.MultiAgentEffort = m.MultiAgent
		}
		if model.Name == "" {
			model.Name = model.ID
		}
		efforts := map[llm.ReasoningEffort]bool{}
		for _, level := range m.Levels {
			if level.Effort == llm.ReasoningEffortUltra {
				continue
			}
			if !level.Effort.Valid() {
				model.UnsupportedEfforts = true
			}
			// Intersect metadata with efforts the existing harness can encode.
			if level.Effort.Valid() && !efforts[level.Effort] {
				model.Efforts = append(model.Efforts, level.Effort)
				efforts[level.Effort] = true
			}
		}
		model.DefaultEffort = model.RequestEffort(model.DefaultEffort)
		if len(model.Efforts) > 0 {
			c.Models = append(c.Models, model)
		}
	}
	if len(c.Models) == 0 {
		return fail("codex_cache_no_selectable_models")
	}
	c.Available, c.Problem, c.FetchedAt = true, "", raw.FetchedAt
	return c
}
func validID(id string) bool {
	if id == "" || strings.ContainsAny(id, " \t\n\r") {
		return false
	}
	for _, r := range id {
		if r < 33 || r > 126 {
			return false
		}
	}
	return true
}
func (c Catalog) Find(id string) (Model, error) {
	for _, m := range c.Models {
		if m.ID == id {
			return m, nil
		}
	}
	return Model{}, errors.New("model is not in the available catalog")
}
