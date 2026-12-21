package contextengine

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestContextPolicyResolvesProviderOverrides(t *testing.T) {
	var config Config
	raw := []byte(`{"RecentEventCount":8,"Routes":{
		"claude":{"WindowThresholdTokens":16001,"PostRebuildRatio":0.6,"RecentEventCount":0,"InputBudget":10001},
		"opencode-go":{"L2TargetTokens":3500},"openai-codex":{"WindowThresholdTokens":180000}}}`)
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	config, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	common := config.ForProvider("unconfigured")
	if common.WindowThresholdTokens != 200_000 || common.PostRebuildRatio != 0.5 || common.L2TargetTokens != 5000 ||
		common.RecentEventCount != 8 || common.RebuildTarget(99_999) != 49_999 {
		t.Fatalf("common policy = %+v", common)
	}
	claude := config.ForProvider("claude")
	if claude.WindowThresholdTokens != 16_001 || claude.PostRebuildRatio != 0.6 || claude.L2TargetTokens != 5000 ||
		claude.RecentEventCount != 0 || claude.InputBudget != 10_001 || claude.RebuildTarget(claude.InputBudget) != 6_000 {
		t.Fatalf("Claude policy = %+v", claude)
	}
	policies := config.Policies()
	if policies.ForProvider("claude") != claude.windowPolicy() || policies.ForProvider("opencode-go").L2TargetTokens != 3500 ||
		policies.ForProvider("openai-codex").WindowThresholdTokens != 180_000 || policies.ForProvider("other") != common.windowPolicy() {
		t.Fatalf("recorded policies = %+v", policies)
	}
}

func TestContextPolicyValidation(t *testing.T) {
	for _, test := range []struct{ raw, field string }{
		{`{"WindowThresholdTokens":0}`, "WindowThresholdTokens"},
		{`{"WindowThresholdTokens":-1}`, "WindowThresholdTokens"},
		{`{"PostRebuildRatio":0}`, "PostRebuildRatio"},
		{`{"PostRebuildRatio":-0.1}`, "PostRebuildRatio"},
		{`{"PostRebuildRatio":1}`, "PostRebuildRatio"},
		{`{"L2TargetTokens":100001}`, "L2TargetTokens"},
		{`{"Routes":{"claude":{"WindowThresholdTokens":0}}}`, `Routes["claude"]: WindowThresholdTokens`},
		{`{"Routes":{"claude":{"PostRebuildRatio":0}}}`, `Routes["claude"]: PostRebuildRatio`},
		{`{"Routes":{"claude":{"PostRebuildRatio":1}}}`, `Routes["claude"]: PostRebuildRatio`},
		{`{"Routes":{"claude":{"WindowThresholdTokens":9999}}}`, `Routes["claude"]: L2TargetTokens`},
		{`{"Routes":{"claude":{"Roles":{"lead":{"WindowThresholdTokens":9999}}}}}`, `Routes["claude"].Roles["lead"]: L2TargetTokens`},
		{`{"Routes":{"claude":{"Roles":{"lead":{"InputBudget":0}}}}}`, `Routes["claude"].Roles["lead"]: context: invalid_budget`},
	} {
		var cfg Config
		err := json.Unmarshal([]byte(test.raw), &cfg)
		if err == nil {
			_, err = cfg.Resolve()
		}
		if err == nil || !strings.Contains(err.Error(), test.field) {
			t.Errorf("%s accepted or returned the wrong error: %v", test.raw, err)
		}
	}
	cfg := Config{Routes: map[string]RouteConfig{"claude": {WindowThresholdTokens: new(int64(10_001)), L2TargetTokens: new(int64(5_000))}}}
	if _, err := cfg.Resolve(); err != nil {
		t.Fatal("L2 equal to the rounded target should be valid", err)
	}
}

func TestContextPolicyResolvesChildRoleOverrides(t *testing.T) {
	var config Config
	raw := []byte(`{"RecentEventCount":7,"Routes":{"opencode-go":{"PostRebuildRatio":0.6,"InputBudget":100000,"Roles":{
		"lead":{"WindowThresholdTokens":40000,"L2TargetTokens":2000,"RecentEventCount":0},
		"worker":{"ToolOutputExcerptChars":100}}}}}`)
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	config, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	lead := config.ForRole("opencode-go", "lead")
	if lead.WindowThresholdTokens != 40_000 || lead.PostRebuildRatio != 0.6 || lead.L2TargetTokens != 2000 ||
		lead.InputBudget != 100_000 || lead.RecentEventCount != 0 {
		t.Fatalf("lead policy = %+v", lead)
	}
	worker := config.ForRole("opencode-go", "worker")
	// The provider sets only the ratio and budget, so the worker keeps the
	// provider-neutral child W while the provider ratio wins over it.
	if worker.WindowThresholdTokens != ChildRoleThresholdTokens || worker.PostRebuildRatio != 0.6 || worker.L2TargetTokens != 5000 ||
		worker.RecentEventCount != 7 || worker.ToolOutputExcerptChars != 100 {
		t.Fatalf("worker policy = %+v", worker)
	}
	provider := config.ForProvider("opencode-go")
	if provider.WindowThresholdTokens != 200_000 || provider.PostRebuildRatio != 0.6 {
		t.Fatalf("main policy = %+v", provider)
	}
	// A role the provider does not name keeps the provider-neutral child
	// default; the provider's ratio and the lead override do not leak into it.
	for _, test := range []struct {
		route string
		ratio float64
	}{{"opencode-go", 0.6}, {"claude", ChildRoleRebuildRatio}} {
		collector := config.ForRole(test.route, "collector")
		if collector.WindowThresholdTokens != ChildRoleThresholdTokens || collector.PostRebuildRatio != test.ratio {
			t.Fatalf("collector policy for %s = %+v", test.route, collector)
		}
	}
	if claude := config.ForRole("claude", "lead"); claude.WindowThresholdTokens != ChildRoleThresholdTokens ||
		claude.PostRebuildRatio != ChildRoleRebuildRatio {
		t.Fatalf("the provider role override leaked into claude: %+v", claude)
	}
	snapshot := config.PoliciesForRole("lead")
	if snapshot.Role != "lead" || snapshot.ForProvider("opencode-go") != lead.windowPolicy() {
		t.Fatalf("recorded policy = %+v", snapshot)
	}
}

// A child role gets the same rebuild size from every provider: about 50,000
// reported tokens right after a rebuild and another 170,000 before the next
// one. The main Session keeps the common 200,000 with a 0.5 ratio.
func TestContextPolicyGivesEveryProviderTheChildRoleDefault(t *testing.T) {
	var config Config
	if err := json.Unmarshal([]byte(`{}`), &config); err != nil {
		t.Fatal(err)
	}
	config, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	providers := []string{"claude", "claude-api", "openai-codex", "opencode-go", "unconfigured"}
	for _, provider := range providers {
		main := config.ForRole(provider, "")
		if main.WindowThresholdTokens != 200_000 || main.PostRebuildRatio != 0.5 || main.RebuildTarget(main.WindowThresholdTokens) != 100_000 {
			t.Fatalf("main policy for %s = %+v", provider, main)
		}
		for _, role := range []string{"lead", "worker", "collector"} {
			child := config.ForRole(provider, role)
			if child.WindowThresholdTokens != 170_000 || child.RebuildTarget(child.WindowThresholdTokens) != 50_000 ||
				child.PostRebuildRatio >= 0.5 || child.L2TargetTokens != 5_000 {
				t.Fatalf("%s policy for %s = %+v", role, provider, child)
			}
		}
	}
	// The recorded policy uses the same resolution.
	for _, role := range []string{"lead", "worker", "collector"} {
		snapshot := config.PoliciesForRole(role)
		if snapshot.Role != role || snapshot.Default.WindowThresholdTokens != 170_000 ||
			snapshot.Default.PostRebuildRatio != ChildRoleRebuildRatio {
			t.Fatalf("recorded %s policy = %+v", role, snapshot)
		}
	}
}

// A context role setting reaches every provider, and a provider setting or a
// provider role setting still wins over it.
func TestContextPolicyResolvesCommonRoleBeforeProvider(t *testing.T) {
	var config Config
	raw := []byte(`{"Roles":{"lead":{"WindowThresholdTokens":150000,"L2TargetTokens":3000}},"Routes":{
		"opencode-go":{"PostRebuildRatio":0.4},
		"claude":{"WindowThresholdTokens":180000,"Roles":{"worker":{"WindowThresholdTokens":120000,"PostRebuildRatio":0.3}}}}}`)
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	config, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	lead := config.ForRole("unconfigured", "lead")
	if lead.WindowThresholdTokens != 150_000 || lead.L2TargetTokens != 3_000 || lead.PostRebuildRatio != ChildRoleRebuildRatio {
		t.Fatalf("common role for an unconfigured provider = %+v", lead)
	}
	if goLead := config.ForRole("opencode-go", "lead"); goLead.WindowThresholdTokens != 150_000 || goLead.PostRebuildRatio != 0.4 {
		t.Fatalf("provider settings did not win over the common role: %+v", goLead)
	}
	worker := config.ForRole("claude", "worker")
	if worker.WindowThresholdTokens != 120_000 || worker.PostRebuildRatio != 0.3 || worker.L2TargetTokens != 5_000 {
		t.Fatalf("provider role settings did not win over the common role: %+v", worker)
	}
	// The main Session and an unnamed role get no common-role setting.
	if main := config.ForProvider("unconfigured"); main.WindowThresholdTokens != 200_000 {
		t.Fatalf("the common role leaked into the main policy: %+v", main)
	}
	if other := config.ForRole("unconfigured", "reviewer"); other.WindowThresholdTokens != 200_000 {
		t.Fatalf("a named role without defaults or settings changed the policy: %+v", other)
	}
}

func TestContextConfigFileKeepsLastValidPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime.json")
	file, err := NewConfigFile(path, Config{})
	if err != nil {
		t.Fatal(err)
	}
	write := func(raw string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"Runtime":{"irrelevant":"startup policy"},"Context":{"Routes":{"claude":{"WindowThresholdTokens":180000,"PostRebuildRatio":0.6}}}}`)
	before := file.Current().Policies().ForProvider("claude")
	if before.WindowThresholdTokens != 180_000 || before.PostRebuildRatio != 0.6 {
		t.Fatalf("valid change was not loaded: %+v", before)
	}
	for _, raw := range []string{`{"Context":`, `{"Context":{"Routes":{"claude":{"PostRebuildRatio":1}}}}`} {
		write(raw)
		if got := file.Current().Policies().ForProvider("claude"); got != before {
			t.Fatalf("invalid edit replaced the live policy: %+v", got)
		}
	}
	write(`{"Runtime":{"irrelevant":"startup policy"}}`)
	if got := file.Current().Policies().ForProvider("claude"); got.WindowThresholdTokens != 200_000 || got.PostRebuildRatio != 0.5 {
		t.Fatalf("removing the override did not restore defaults: %+v", got)
	}
}

func TestChildArtifactWindowPolicy(t *testing.T) {
	var config Config
	if err := json.Unmarshal([]byte(`{"ChildArtifactWindows":3,"Roles":{"lead":{"ChildArtifactWindows":2}},"Routes":{"claude":{"ChildArtifactWindows":4,"Roles":{"lead":{"ChildArtifactWindows":0}}}}}`), &config); err != nil {
		t.Fatal(err)
	}
	config, err := config.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		provider, role string
		want           int
	}{
		{"other", "", 3}, {"other", "lead", 2}, {"claude", "", 4}, {"claude", "lead", 1},
	} {
		p := config.PoliciesForRole(tc.role).ForProvider(tc.provider)
		if p.ChildArtifactWindows != tc.want {
			t.Errorf("%+v: recorded %d", tc, p.ChildArtifactWindows)
		}
	}
	for _, s := range []string{`{"ChildArtifactWindows":-1}`, `{"Roles":{"lead":{"ChildArtifactWindows":-1}}}`, `{"Routes":{"claude":{"ChildArtifactWindows":-1}}}`} {
		var bad Config
		if err := json.Unmarshal([]byte(s), &bad); err != nil {
			t.Fatal(err)
		}
		if _, err := bad.Resolve(); err == nil {
			t.Errorf("accepted invalid policy %s", s)
		}
	}
}
