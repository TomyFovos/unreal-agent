package contextengine

import (
	"fmt"
	"slices"

	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// ForProvider overlays a resolved config using the exact runtime provider ID.
func (c Config) ForProvider(provider string) Config {
	return c.ForRole(provider, "")
}

// ForRole resolves the common, common-role, provider and provider-role policy
// in that order. The common role layer gives every provider the same default
// for a child role; a provider setting or a provider role setting still wins.
func (c Config) ForRole(provider, role string) Config {
	common, route := RouteConfig{}, c.Routes[provider]
	if role != "" {
		common = childRoleDefaults(role).merged(c.Roles[role])
	}
	c.Roles, c.Routes = nil, nil
	c.applyOverrides(common)
	c.applyOverrides(route)
	if role != "" {
		c.applyOverrides(route.Roles[role])
	}
	return c
}

// childRoleDefaults is the provider-neutral policy of a child role. A
// configured Context.Roles entry overrides it field by field.
func childRoleDefaults(role string) RouteConfig {
	if slices.Contains(childRoles, role) {
		return childRoleConfig()
	}
	return RouteConfig{}
}

// merged returns r with every field set in other replacing its own.
func (r RouteConfig) merged(other RouteConfig) RouteConfig {
	replaced(&r.FallbackWindow, other.FallbackWindow)
	replaced(&r.InputBudget, other.InputBudget)
	replaced(&r.ResponseReserve, other.ResponseReserve)
	replaced(&r.ProtocolReserve, other.ProtocolReserve)
	replaced(&r.WindowThresholdTokens, other.WindowThresholdTokens)
	replaced(&r.PostRebuildRatio, other.PostRebuildRatio)
	replaced(&r.L2TargetTokens, other.L2TargetTokens)
	replaced(&r.RecentEventCount, other.RecentEventCount)
	replaced(&r.ChildArtifactWindows, other.ChildArtifactWindows)
	replaced(&r.ToolOutputExcerptChars, other.ToolOutputExcerptChars)
	replaced(&r.CacheRewarmMinutes, other.CacheRewarmMinutes)
	return r
}

func replaced[T int | int64 | float64](value **T, replacement *T) {
	if replacement != nil {
		*value = replacement
	}
}

func (c *Config) applyOverrides(r RouteConfig) {
	override(&c.FallbackWindow, r.FallbackWindow)
	override(&c.InputBudget, r.InputBudget)
	override(&c.ResponseReserve, r.ResponseReserve)
	override(&c.ProtocolReserve, r.ProtocolReserve)
	override(&c.WindowThresholdTokens, r.WindowThresholdTokens)
	override(&c.PostRebuildRatio, r.PostRebuildRatio)
	override(&c.L2TargetTokens, r.L2TargetTokens)
	override(&c.RecentEventCount, r.RecentEventCount)
	override(&c.ChildArtifactWindows, r.ChildArtifactWindows)
	override(&c.ToolOutputExcerptChars, r.ToolOutputExcerptChars)
	override(&c.CacheRewarmMinutes, r.CacheRewarmMinutes)
}

func override[T int | int64 | float64](value, replacement *T) {
	if replacement != nil {
		*value = *replacement
	}
}

// RebuildTarget is the soft target. The model's hard input budget can make
// it smaller than the nominal target used to validate the configured L2 cap.
func (c Config) RebuildTarget(inputBudget int64) int64 {
	return max(1, int64(float64(min(c.WindowThresholdTokens, inputBudget))*c.PostRebuildRatio))
}

func (c Config) validatePolicy() error {
	if c.WindowThresholdTokens <= 0 {
		return fmt.Errorf("WindowThresholdTokens must be positive")
	}
	if !(0 < c.PostRebuildRatio && c.PostRebuildRatio < 1) {
		return fmt.Errorf("PostRebuildRatio must be between 0 and 1 (exclusive)")
	}
	target := c.RebuildTarget(c.WindowThresholdTokens)
	if c.L2TargetTokens < 0 || c.L2TargetTokens > target {
		return fmt.Errorf("L2TargetTokens must be between 0 and the rebuild target (%d)", target)
	}
	if c.ChildArtifactWindows < 0 || c.RecentEventCount < 0 || c.ToolOutputExcerptChars < 0 || c.CacheRewarmMinutes < 0 {
		return &Error{"invalid_configuration"}
	}
	if c.InputBudget <= 0 || c.ResponseReserve < 0 || c.ProtocolReserve < 0 ||
		c.FallbackWindow <= c.ResponseReserve || c.FallbackWindow-c.ResponseReserve <= c.ProtocolReserve {
		return &Error{"invalid_budget"}
	}
	return nil
}

func (c Config) Policies() sessionstore.ContextPolicies {
	return c.PoliciesForRole("")
}

func (c Config) PoliciesForRole(role string) sessionstore.ContextPolicies {
	policies := sessionstore.ContextPolicies{Role: role, Default: c.windowPolicyFor("", role)}
	if len(c.Routes) > 0 {
		policies.Routes = make(map[string]sessionstore.WindowPolicy, len(c.Routes))
		for provider := range c.Routes {
			policies.Routes[provider] = c.windowPolicyFor(provider, role)
		}
	}
	return policies
}

func (c Config) windowPolicyFor(provider, role string) sessionstore.WindowPolicy {
	return c.ForRole(provider, role).windowPolicy()
}

func (c Config) windowPolicy() sessionstore.WindowPolicy {
	return sessionstore.WindowPolicy{
		WindowThresholdTokens: c.WindowThresholdTokens, PostRebuildRatio: c.PostRebuildRatio, L2TargetTokens: c.L2TargetTokens,
		ChildArtifactWindows: max(1, c.ChildArtifactWindows), RecentEventCount: c.RecentEventCount, ToolOutputExcerptChars: c.ToolOutputExcerptChars, CacheRewarmMinutes: c.CacheRewarmMinutes,
		FallbackWindow: c.FallbackWindow, InputBudget: c.InputBudget, ResponseReserve: c.ResponseReserve, ProtocolReserve: c.ProtocolReserve,
	}
}
