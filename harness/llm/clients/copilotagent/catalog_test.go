package copilotagent

import (
	"encoding/json/v2"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
)

// notAuthenticated is how the CLI answers models.list and account.getQuota
// without a login (2026-12-05 records).
func notAuthenticated(method string) *rpcError {
	return &rpcError{Code: codeInternalError, Message: "Request " + method + " failed with message: Not authenticated. Please authenticate first."}
}

func init() {
	fakeScenarios["catalog"] = func(f *fakeCLI) int {
		if !f.handshake(protocolVersion) {
			return f.failf("no connect")
		}
		return f.serve(map[string]any{methodAuthStatus: fakeJSON("auth.json"), methodModelsList: fakeJSON("models.json"), methodQuota: fakeJSON("quota.json")})
	}
	fakeScenarios["signed_out"] = func(f *fakeCLI) int {
		if !f.handshake(protocolVersion) {
			return f.failf("no connect")
		}
		return f.serve(map[string]any{
			methodAuthStatus: map[string]any{"isAuthenticated": false, "statusMessage": "Not authenticated"},
			methodModelsList: notAuthenticated(methodModelsList),
			methodQuota:      notAuthenticated(methodQuota),
		})
	}
	// The status still says signed in, but the token no longer works.
	fakeScenarios["token_rejected"] = func(f *fakeCLI) int {
		if !f.handshake(protocolVersion) {
			return f.failf("no connect")
		}
		return f.serve(map[string]any{methodAuthStatus: fakeJSON("auth.json"), methodModelsList: notAuthenticated(methodModelsList), methodQuota: notAuthenticated(methodQuota)})
	}
	fakeScenarios["models_failed"] = func(f *fakeCLI) int {
		if !f.handshake(protocolVersion) {
			return f.failf("no connect")
		}
		return f.serve(map[string]any{
			methodAuthStatus: fakeJSON("auth.json"),
			methodModelsList: &rpcError{Code: codeInternalError, Message: "Request models.list failed with message: Service Unavailable"},
		})
	}
}

// discoverFake runs Discover against the fake CLI with the test's
// environment plus env, as the Host would pass it.
func discoverFake(t *testing.T, scenario string, env ...string) (modelcatalog.Catalog, Account, fakeFiles, error) {
	t.Helper()
	l, files := fakeLaunch(t, scenario)
	all := append(os.Environ(), fakeScenarioEnv+"="+scenario, fakeRecordEnv+"="+files.record, fakeLogEnv+"="+files.log)
	all = append(all, env...)
	catalog, account, err := Discover(t.Context(), l.binary, func() []string { return all })
	return catalog, account, files, err
}

func TestSelectableModels(t *testing.T) {
	t.Parallel()
	const tiers = `[{"id":"balance","type":"auto"},{"id":"HydraFusion","type":"fusion"},{"id":"hydrafusion-max","type":"fusion"},"not a tier",{"displayName":"no id"}]`
	for _, tc := range []struct {
		name, model string
		listed      bool
	}{
		{"concrete chat model", `{"id":"gpt-6.2-sol","capabilities":{"type":"chat","family":"gpt-6.2-sol"},"policy":{"state":"enabled"}}`, true},
		{"no policy", `{"id":"grok-4.7","capabilities":{"type":"chat","family":"grok-4.7"}}`, true},
		{"policy neither enabled nor disabled", `{"id":"m-unconfigured","capabilities":{"type":"chat","family":"f"},"policy":{"state":"unconfigured"}}`, true},
		{"utility false", `{"id":"m-main","capabilities":{"type":"chat","family":"f"},"utility":false}`, true},
		{"synthetic auto", `{"id":"auto","name":"Auto","capabilities":{},"billing":{}}`, false},
		{"auto with chat capabilities", `{"id":"auto","capabilities":{"type":"chat","family":"auto"}}`, false},
		{"auto in capitals", `{"id":"AUTO","capabilities":{"type":"chat","family":"auto"}}`, false},
		{"fusion alias", `{"id":"fusion","capabilities":{"type":"chat","family":"fusion"}}`, false},
		{"fusion alias, mixed case", `{"id":"Fusion","capabilities":{"type":"chat","family":"fusion"}}`, false},
		{"auto tier id", `{"id":"balance","capabilities":{"type":"chat","family":"balance"}}`, false},
		{"fusion tier id, other case", `{"id":"hydrafusion","capabilities":{"type":"chat","family":"x"}}`, false},
		{"fusion max tier id, capitals", `{"id":"HYDRAFUSION-MAX","capabilities":{"type":"chat","family":"x"}}`, false},
		{"empty capabilities", `{"id":"m-empty","capabilities":{}}`, false},
		{"no capabilities", `{"id":"m-none"}`, false},
		{"embeddings", `{"id":"text-embedding-test","capabilities":{"type":"embeddings","family":"text-embedding-test"}}`, false},
		{"no family", `{"id":"m-nofamily","capabilities":{"type":"chat"}}`, false},
		{"policy disabled", `{"id":"m-disabled","capabilities":{"type":"chat","family":"f"},"policy":{"state":"disabled"}}`, false},
		{"utility", `{"id":"m-utility","capabilities":{"type":"chat","family":"f"},"utility":true}`, false},
		{"no id", `{"capabilities":{"type":"chat","family":"f"}}`, false},
		{"not an object", `"gpt-6.2-sol"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var list modelList
			if err := decodeJSON([]byte(`{"models":[`+tc.model+`],"auto":{"defaultTier":"balance","tiers":`+tiers+`}}`), &list); err != nil {
				t.Fatal(err)
			}
			if got := selectableModels(list); (len(got) == 1) != tc.listed || len(got) > 1 {
				t.Fatalf("listed %+v, want listed=%v", got, tc.listed)
			}
		})
	}
}

func TestSelectableModelsSkipOnlyTheOddEntries(t *testing.T) {
	t.Parallel()
	ids := func(raw string) []string {
		t.Helper()
		var list modelList
		if err := decodeJSON([]byte(raw), &list); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range selectableModels(list) {
			out = append(out, m.ID)
		}
		return out
	}
	const a, b = `{"id":"model-a","capabilities":{"type":"chat","family":"a"}}`, `{"id":"model-b","capabilities":{"type":"chat","family":"b"}}`
	// An entry of an unexpected shape hides nothing else; a repeated ID is
	// listed once.
	if got := ids(`{"models":[` + a + `,{"id":7},` + strings.ToUpper(a) + `,` + b + `]}`); !slices.Equal(got, []string{"model-a", "model-b"}) {
		t.Fatalf("models = %q", got)
	}
	// An auto object of another shape still leaves the fixed exclusions.
	if got := ids(`{"models":[` + a + `,{"id":"auto","capabilities":{"type":"chat","family":"auto"}}],"auto":"fusion"}`); !slices.Equal(got, []string{"model-a"}) {
		t.Fatalf("models with an odd auto = %q", got)
	}
	// Another auto field of an unexpected shape does not hide the tiers.
	if got := ids(`{"models":[` + a + `,{"id":"balance","capabilities":{"type":"chat","family":"x"}}],"auto":{"defaultTier":7,"tiers":[{"id":"balance"}]}}`); !slices.Equal(got, []string{"model-a"}) {
		t.Fatalf("models with an odd defaultTier = %q", got)
	}
}

func TestCatalogFromTheRecordedModelList(t *testing.T) {
	t.Parallel()
	var list modelList
	if err := decodeJSON(fakeJSON("models.json"), &list); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	c := catalog(list, now)
	if !c.Available || !c.Authoritative || c.Problem != "" || c.Source != "Copilot CLI models.list" || !c.FetchedAt.Equal(now) {
		t.Fatalf("catalog = %+v", c)
	}
	var got []string
	for _, m := range c.Models {
		got = append(got, m.ID)
	}
	// Not auto (empty capabilities) and not the embeddings model.
	if want := []string{"claude-sonnet-5.5", "claude-haiku-4.5", "gpt-6.2-sol", "gpt-6-luna", "mai-code-2-flash", "grok-4.7"}; !slices.Equal(got, want) {
		t.Fatalf("models = %q, want %q", got, want)
	}
	all := []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortMedium, llm.ReasoningEffortHigh, llm.ReasoningEffortXHigh, llm.ReasoningEffortMax}
	sonnet := c.Models[0]
	if sonnet.Name != "Claude Sonnet 5.5" || sonnet.ContextWindow != 200000 || !slices.Equal(sonnet.Efforts, all) || sonnet.DefaultEffort != llm.ReasoningEffortMedium || sonnet.SupportsEffort != nil {
		t.Fatalf("sonnet = %+v", sonnet)
	}
	if haiku := c.Models[1]; haiku.SupportsEffort == nil || *haiku.SupportsEffort || len(haiku.Efforts) != 0 || haiku.DefaultEffort != "" || haiku.ContextWindow != 136000 {
		t.Fatalf("a model without efforts = %+v", haiku)
	}
	// Sessions run in the default context tier; a model without tiers has one limit.
	if sol, mai := c.Models[2].ContextWindow, c.Models[4].ContextWindow; sol != 272000 || mai != 922000 {
		t.Fatalf("prompt limits = %d and %d, want 272000 and 922000", sol, mai)
	}
	// "none" is not an Unreal effort.
	if luna := c.Models[3]; !slices.Equal(luna.Efforts, all) || luna.DefaultEffort != llm.ReasoningEffortMedium {
		t.Fatalf("luna = %+v", luna)
	}
	if grok := c.Models[5]; !slices.Equal(grok.Efforts, all[:4]) || grok.DefaultEffort != llm.ReasoningEffortHigh {
		t.Fatalf("grok = %+v", grok)
	}
}

func TestCatalogEffortsAndDefaults(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, model   string
		efforts       []llm.ReasoningEffort
		defaultEffort llm.ReasoningEffort
	}{
		{"legacy ultra and unknown values are dropped", `"supportedReasoningEfforts":["minimal","low","ultra","max","max"],"defaultReasoningEffort":"low"`, []llm.ReasoningEffort{"low", "max"}, "low"},
		{"default outside the list falls back to high", `"supportedReasoningEfforts":["low","high"],"defaultReasoningEffort":"none"`, []llm.ReasoningEffort{"low", "high"}, "high"},
		{"no high falls back to the first", `"supportedReasoningEfforts":["medium","xhigh"]`, []llm.ReasoningEffort{"medium", "xhigh"}, "medium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var list modelList
			if err := decodeJSON([]byte(`{"models":[{"id":"m","capabilities":{"type":"chat","family":"m"},`+tc.model+`}]}`), &list); err != nil {
				t.Fatal(err)
			}
			c := catalog(list, time.Time{})
			if len(c.Models) != 1 {
				t.Fatalf("models = %+v", c.Models)
			}
			m := c.Models[0]
			if !slices.Equal(m.Efforts, tc.efforts) || m.DefaultEffort != tc.defaultEffort || m.SupportsEffort != nil || m.Name != "m" {
				t.Fatalf("model = %+v", m)
			}
		})
	}
	if c := catalog(modelList{}, time.Time{}); c.Available || c.Problem == "" || len(c.Models) != 0 {
		t.Fatalf("an empty list = %+v", c)
	}
}

func TestDiscoverReadsTheAccountAndModelsWithoutASession(t *testing.T) {
	t.Parallel()
	catalog, account, files, err := discoverFake(t, "catalog", "COPILOT_MODEL=auto", "UNREAL_AGENT_SOCKET=/tmp/host.sock", "GH_TOKEN=test")
	if err != nil {
		t.Fatal(err)
	}
	if account != (Account{Authenticated: true, AuthType: "user", Login: "test-login", Host: "https://github.com"}) {
		t.Fatalf("account = %+v", account)
	}
	if !catalog.Available || len(catalog.Models) != 6 || catalog.Models[0].ID != "claude-sonnet-5.5" {
		t.Fatalf("catalog = %+v", catalog)
	}
	if got := files.readLog(t); !slices.Equal(got, []string{methodConnect, methodAuthStatus, methodModelsList, methodShutdown, "eof"}) {
		t.Fatalf("the CLI saw %q", got)
	}
	record := files.readRecord(t)
	if !slices.Equal(record.Args, launchArgs) || slices.Contains(record.Env, "COPILOT_MODEL") || slices.Contains(record.Env, "UNREAL_AGENT_SOCKET") || !slices.Contains(record.Env, "GH_TOKEN") {
		t.Fatalf("record = %+v", record)
	}
}

func TestDiscoverAsksForALogin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		scenario      string
		authenticated bool
		log           []string
	}{
		{"signed_out", false, []string{methodConnect, methodAuthStatus, methodShutdown, "eof"}},
		{"token_rejected", true, []string{methodConnect, methodAuthStatus, methodModelsList, methodShutdown, "eof"}},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			t.Parallel()
			catalog, account, files, err := discoverFake(t, tc.scenario)
			var failure *Error
			var reauth *credential.Error
			if !errors.As(err, &failure) || failure.Code != "external_reauth_required" || failure.Message != "Not authenticated: run `copilot login`, then /model refresh" ||
				!errors.As(err, &reauth) || reauth.Code != "external_reauth_required" {
				t.Fatalf("err = %v", err)
			}
			if account.Authenticated != tc.authenticated || len(catalog.Models) != 0 {
				t.Fatalf("account %+v catalog %+v", account, catalog)
			}
			if got := files.readLog(t); !slices.Equal(got, tc.log) {
				t.Fatalf("the CLI saw %q", got)
			}
		})
	}
}

func TestDiscoverReportsAModelListFailure(t *testing.T) {
	t.Parallel()
	_, account, _, err := discoverFake(t, "models_failed")
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "catalog_unavailable" || failure.Message != "Request models.list failed with message: Service Unavailable" {
		t.Fatalf("err = %v", err)
	}
	var reauth *credential.Error
	if errors.As(err, &reauth) || !account.Authenticated {
		t.Fatalf("a model list failure asked for a login or lost the account: %v %+v", err, account)
	}
}

func TestDiscoverReportsAMissingCLI(t *testing.T) {
	t.Parallel()
	_, _, err := Discover(t.Context(), "/nonexistent/copilot", nil)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "cli_missing" {
		t.Fatalf("err = %v", err)
	}
}

func TestReadQuotaFromTheCLI(t *testing.T) {
	t.Parallel()
	p, _ := startFake(t, "catalog")
	usage, err := readQuota(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	reset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	want := []llm.SubscriptionUsage{{Window: "monthly", Status: llm.SubscriptionUnlimited, ResetsAt: reset}}
	if !equalUsage(usage, want) {
		t.Fatalf("usage = %s", describeUsage(usage))
	}
	signedOut, _ := startFake(t, "signed_out")
	var failure *Error
	if _, err := readQuota(t.Context(), signedOut); !errors.As(err, &failure) || failure.Code != "external_reauth_required" {
		t.Fatalf("signed out: %v", err)
	}
}

// The footer's month is the premium_interactions allowance alone: chat and
// completions never appear, an unlimited seat has no percentage, and a seat
// that may go past an exhausted allowance says so only when nothing is left.
func TestMonthlyAllowance(t *testing.T) {
	t.Parallel()
	decode := func(text string) map[string]quotaSnapshot {
		t.Helper()
		var snapshots map[string]quotaSnapshot
		if err := decodeJSON([]byte(text), &snapshots); err != nil {
			t.Fatal(err)
		}
		return snapshots
	}
	reset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		quota string
		want  []llm.SubscriptionUsage
	}{
		{
			name: "37 percent left with a reset date, chat and completions left out",
			quota: `{
				"premium_interactions": {"isUnlimitedEntitlement": false, "remainingPercentage": 37.5, "resetDate": "2027-01-01T00:00:00.000Z"},
				"chat": {"isUnlimitedEntitlement": false, "remainingPercentage": 0},
				"completions": {"isUnlimitedEntitlement": false, "remainingPercentage": 120}
			}`,
			want: []llm.SubscriptionUsage{{Window: "monthly", UsedPercent: new(62.5), ResetsAt: reset}},
		},
		{
			name:  "an unlimited seat has no percentage",
			quota: `{"premium_interactions": {"isUnlimitedEntitlement": true, "remainingPercentage": 100, "resetDate": "2027-01-01T00:00:00.000Z"}}`,
			want:  []llm.SubscriptionUsage{{Window: "monthly", Status: llm.SubscriptionUnlimited, ResetsAt: reset}},
		},
		{
			name:  "used up and the seat may go past the allowance",
			quota: `{"premium_interactions": {"remainingPercentage": 0, "overageAllowedWithExhaustedQuota": true, "resetDate": "2027-01-01T00:00:00.000Z"}}`,
			want:  []llm.SubscriptionUsage{{Window: "monthly", UsedPercent: new(100.0), Status: llm.SubscriptionOverageAllowed, ResetsAt: reset}},
		},
		{
			name:  "used up without overage",
			quota: `{"premium_interactions": {"remainingPercentage": 0, "overageAllowedWithExhaustedQuota": false, "resetDate": "2027-01-01T00:00:00.000Z"}}`,
			want:  []llm.SubscriptionUsage{{Window: "monthly", UsedPercent: new(100.0), ResetsAt: reset}},
		},
		{
			name:  "overage allowed is not marked while something is left",
			quota: `{"premium_interactions": {"remainingPercentage": 12, "overageAllowedWithExhaustedQuota": true, "resetDate": "2027-01-01T00:00:00.000Z"}}`,
			want:  []llm.SubscriptionUsage{{Window: "monthly", UsedPercent: new(88.0), ResetsAt: reset}},
		},
		{
			name:  "a percentage is clamped to 0-100",
			quota: `{"premium_interactions": {"remainingPercentage": -5, "resetDate": "not a date"}}`,
			want:  []llm.SubscriptionUsage{{Window: "monthly", UsedPercent: new(100.0)}},
		},
		{
			name:  "no premium_interactions snapshot says nothing",
			quota: `{"chat": {"isUnlimitedEntitlement": true, "remainingPercentage": 100}}`,
			want:  nil,
		},
		{
			name:  "a snapshot with no percentage, reset or unlimited mark says nothing",
			quota: `{"premium_interactions": {"resetDate": "not a date"}}`,
			want:  nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := monthlyAllowance(decode(tc.quota))
			if !equalUsage(got, tc.want) {
				t.Fatalf("usage = %s\nwant %s", describeUsage(got), describeUsage(tc.want))
			}
		})
	}
	if got := monthlyAllowance(nil); got != nil {
		t.Fatalf("no snapshots = %s", describeUsage(got))
	}
}

func equalUsage(a, b []llm.SubscriptionUsage) bool {
	return slices.EqualFunc(a, b, func(x, y llm.SubscriptionUsage) bool {
		return x.Window == y.Window && x.Status == y.Status && x.ResetsAt.Equal(y.ResetsAt) && x.WindowMinutes == nil && y.WindowMinutes == nil &&
			(x.UsedPercent == nil) == (y.UsedPercent == nil) && (x.UsedPercent == nil || *x.UsedPercent == *y.UsedPercent)
	})
}

func describeUsage(usage []llm.SubscriptionUsage) string {
	data, _ := json.Marshal(usage)
	return string(data)
}
