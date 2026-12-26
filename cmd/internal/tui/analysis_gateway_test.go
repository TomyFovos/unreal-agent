//go:build linux || darwin

package tui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/contextengine"
	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/tool"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

func TestAnalyzeTreeGatewayPreservesViewsAndExport(t *testing.T) {
	// The screen goldens include local clock labels. Start under UTC without
	// mutating time.Local while the Host or HTTP goroutines can read it.
	const marker = "UNREAL_TEST_ANALYSIS_GATEWAY_UTC"
	if os.Getenv(marker) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAnalyzeTreeGatewayPreservesViewsAndExport$")
		cmd.Env = append(os.Environ(), "TZ=UTC", marker+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("analysis screens under UTC: %v\n%s", err, out)
		}
		return
	}
	ctx, dir := t.Context(), t.TempDir()
	fixture := testsession.WriteWorkerTierTree(t, dir)
	store, err := localfile.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	const question = "【要確認】先にどの試験を行いますか？"
	q, err := contextstate.NewEvent("fixture-question", contextstate.QuestionChanged, contextstate.Question{
		ID: "fixture-question", FirstLine: question, Status: contextstate.QuestionOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitStart := fixture.At.Add(3 * time.Minute)
	now := waitStart.Add(time.Minute)
	retry := now.Add(time.Hour)
	pending := permission.Pending{ID: "fixture-pending", Tool: "Bash"}
	appendAnalysisGatewayItem(t, dir, "main", 9, waitStart.Add(-time.Second), sessionstore.ItemContextEvent, q)
	appendAnalysisGatewayItem(t, dir, "main", 10, waitStart, sessionstore.ItemHostRecord, sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostApproval, Approval: &permission.Approval{Request: pending},
	})
	appendAnalysisGatewayItem(t, dir, "main", 11, waitStart.Add(time.Second), sessionstore.ItemHostRecord, sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{Kind: "usage_limit_wait", StartedAt: waitStart, RetryAt: retry},
	})
	child := fixture.Workers["qwen-archived"]
	appendAnalysisGatewayItem(t, dir, child, 5, waitStart, sessionstore.ItemHostRecord, sessionstore.HostRecord{
		Version: 1, Kind: sessionstore.HostActivity, Activity: &llm.ActivityRecord{
			Kind: llm.ActivitySubscriptionUsage, Provider: "claude",
			Subscription: []llm.SubscriptionUsage{{Window: "seven_day", UsedPercent: new(67.0), ResetsAt: retry}},
		},
	})
	if moved, err := store.ArchiveChild(ctx, localfile.ArchiveEntry{ChildID: child, ParentID: fixture.Lead, OperationID: "qwen-archived", Status: operation.StatusCompleted}); err != nil || !moved {
		t.Fatal(moved, err)
	}
	// Keep Host startup and background writes off the immutable analysis fixture.
	liveDir := t.TempDir()
	testsession.WriteWorkerTierTree(t, liveDir)
	h, err := host.New(ctx, host.Config{Directory: liveDir, Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
		return host.Runtime{Builder: contextbuilder.NewBuilder(), LLM: archiveAnalysisModel{}, Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: operation.NewLocalOperationManager(ctx)}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	_, items, _, err := store.ReadSnapshot(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := h.Resume(ctx, host.Options{ID: "main", Configuration: items[0].Data.(sessionstore.HostRecord).Configuration})
	if err != nil {
		t.Fatal(err)
	}
	v, err := owner.InspectBefore(0, 1)
	if err != nil || !v.History.Older {
		t.Fatal("expected a lazy transcript", err)
	}
	m := NewModel(owner.ID)
	if err := m.seedTail(v); err != nil {
		t.Fatal(err)
	}
	// Add live evidence that the terminal, not the Host report, owns.
	m.setPermissions(v.Generation, permission.ModeSnapshot{Revision: v.Permissions.Revision + 1, Pending: []permission.Pending{pending}})
	if !m.progress(host.Event{Generation: v.Generation, Revision: v.Revision + 1, Progress: &host.Progress{Mode: "usage_limit_wait", RetryAt: retry}}) {
		t.Fatal("live retry was not applied")
	}
	m.setCapabilities(map[string]modelcatalog.Capabilities{"claude-code": {ToolBridge: "blocked_by_policy"}})
	m.state.ContextPackage = &contextengine.Diagnostics{CanonicalUnits: 10, Excluded: 2}
	ui := UIState{View: ViewChat, Now: now, Theme: Theme{Plain: true}}
	footer := func() string { return usagePanelText(m.Snapshot(), ui, makeLayout(160, 40)).plain() }
	if strings.Contains(footer(), "週 残り33%") {
		t.Fatal("fixture preloaded the archived child's allowance")
	}

	socketDir, err := os.MkdirTemp("/tmp", "ua-analyze-") // short enough for Unix sockets on Darwin
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(socketDir)
	socket := filepath.Join(socketDir, "host.sock")
	server, err := gateway.StartSessionCommands(ctx, socket, gateway.Config{Host: h, Extension: analysisTestExtension(h, dir)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client := gateway.NewClient(socket)
	defer client.Close()
	screenCalls, exportCalls := 0, 0
	remote := viewer.Remote{ParentID: owner.ID, CallPages: func(ctx context.Context, raw jsontext.Value, consume func(jsontext.Value) error) error {
		var request struct{ Action string }
		if err := json.Unmarshal(raw, &request); err != nil {
			return err
		}
		switch request.Action {
		case "analyze_tree":
			screenCalls++
		case "analyze_export":
			exportCalls++
		}
		return client.ExtensionPages(ctx, raw, consume)
	}}
	// LastActivityAt participates in the projection, the large Label must not go over the wire.
	rows := []viewer.Row{{ID: fixture.Lead, Runtime: viewer.RuntimeRunning, LastActivityAt: now, Label: strings.Repeat("x", 128<<10)}}
	live := m.freezeAnalysisLive() // export is allowed even before the screen finishes
	// Ledger remains an independent read and is never exported. Verify every
	// selected sheet against the reviewed content for both locales.
	for _, view := range analysis.Views[:len(analysis.Views)-1] {
		for _, raw := range []bool{false, true} {
			if raw && view != "Time" {
				continue
			}
			before := screenCalls
			sheet := viewer.AnalysisView{View: view, Raw: raw}
			got, err := m.readAnalysisScreen(ctx, analysisTestScreen(remote.ReadAnalysis), now, rows, nil, sheet)
			if err != nil || screenCalls != before+1 || exportCalls != 0 {
				t.Fatalf("%+v: expected one screen request and no detailed reads: %d %d %v", sheet, screenCalls-before, exportCalls, err)
			}
			if got.Tree == nil || got.Tree.Partial || got.Dashboard == nil {
				t.Fatal("subtree coverage lost", got.Tree, got.Dashboard)
			}
			if len(got.Tree.Sessions) != 0 || len(got.Tree.Tasks) != 0 || len(got.Context) != 0 || len(got.Activities) != 0 {
				t.Fatal("export-only detail was included in the screen response")
			}
			if (!raw || view != "Time") && len(got.Timeline) != 0 || view != "Turns" && len(got.Turns) != 0 ||
				(view != "Time" || raw) && len(got.Dashboard.Wall.Spans) != 0 ||
				view != "Usage" && view != "Agents" && view != "Overview" && len(got.Dashboard.Usage) != 0 ||
				view != "Context" && len(got.Dashboard.Context.Requests) != 0 {
				t.Fatalf("%+v: unrelated screen data was retained", sheet)
			}
			if view == "Agents" && (len(got.Dashboard.Children) != 7 || !slices.ContainsFunc(got.Dashboard.Children, func(c analysis.ChildSignal) bool {
				return c.ID == fixture.Lead && c.LastActivity.Equal(now)
			})) {
				t.Fatal("live child row was not composed with the report")
			}
			if view == "Time" && !raw {
				for _, kind := range []analysis.TimeKind{analysis.TimeLimit, analysis.TimeApproval} {
					if !slices.ContainsFunc(got.Dashboard.Wall.Spans, func(s analysis.TimeSpan) bool { return s.Kind == kind && s.Start.Equal(waitStart) && s.End.IsZero() }) {
						t.Fatalf("live span %d was lost across the gateway: %+v", kind, got.Dashboard.Wall.Spans)
					}
				}
			}
			if view == "Time" && raw && !strings.Contains(analysisText(got, view, 160, raw), question) {
				t.Fatal("private question is missing from the Time screen")
			}
			if view == "Usage" || view == "Agents" {
				got.Ledger = new(subagent.UsageReport)
			}
			for _, width := range []int{80, 160} {
				for _, ja := range []bool{false, true} {
					target := analysisTarget{view: view, width: width, raw: raw, ja: ja}
					want := analysisGatewayGoldenRows[target]
					if digest := analysisGatewayRowsDigest(analysisRows(got, target, ui.Theme)); digest != want {
						t.Fatalf("%+v rows changed over the gateway: sha256 %s, want %s\n%s", target, digest, want, analysisText(got, view, width, raw))
					}
				}
			}
		}
	}
	if !strings.Contains(footer(), "週 残り33%") {
		t.Fatal("archived child's observation did not reach /usage", footer())
	}
	beforeExport := screenCalls
	m.setCapabilities(nil) // changes after export selection cannot enter the file
	m.setPermissions(v.Generation, permission.ModeSnapshot{Revision: v.Permissions.Revision + 2})
	exported, err := live.readExport(ctx, analysisTestRemote(remote.ReadAnalysisExport), now, rows, nil)
	if err != nil || screenCalls != beforeExport || exportCalls != 1 {
		t.Fatal("expected a single additional export request", screenCalls, exportCalls, err)
	}
	if exported.Tree == nil || exported.Tree.Partial || len(exported.Tree.Sessions) != 8 || exported.Dashboard != nil {
		t.Fatal("export did not return just the complete public report", exported.Tree, exported.Dashboard)
	}
	for _, golden := range []struct{ format, digest string }{
		{"json", "6f5e74ba023608d42ddaac42fb6eebf57cb9d25ca7063ce6b4bd43c84936b08c"},
		{"markdown", "8402fcb1564f13751245658d76e4db2bf26adcf0e3584dcf0b6d4f4f92a16dfe"},
	} {
		got, err := analysis.Encode(exported, golden.format)
		if err != nil {
			t.Fatal(err)
		}
		if digest := fmt.Sprintf("%x", sha256.Sum256(got)); digest != golden.digest {
			t.Fatalf("public %s changed: %d bytes, sha256 %s, want %s", golden.format, len(got), digest, golden.digest)
		}
		for _, private := range []string{`"Dashboard":`, `"Ledger":`, `"Question":`, question} {
			if bytes.Contains(got, []byte(private)) {
				t.Fatalf("public %s exposes %q", golden.format, private)
			}
		}
	}
}

func appendAnalysisGatewayItem(t *testing.T, dir string, id session.ID, seq sessionstore.Sequence, at time.Time, kind sessionstore.ItemKind, data any) {
	t.Helper()
	line, err := json.Marshal(struct {
		Type string                           `json:"type"`
		Data struct{ Item sessionstore.Item } `json:"data"`
	}{"item", struct{ Item sessionstore.Item }{sessionstore.Item{Sequence: seq, RecordedAt: at, Kind: kind, Data: data}}})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, string(id)+".session.jsonl"), os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(append(line, '\n'))
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
}

func analysisGatewayRowsDigest(rows []line) string {
	var all strings.Builder
	for _, row := range rows {
		for _, g := range row {
			fmt.Fprintf(&all, "%q/%d/%+v/%s;", g.text, g.width, g.style, g.link.Open())
		}
		all.WriteByte('\n')
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(all.String())))
}

var analysisGatewayGoldenRows = map[analysisTarget]string{
	{view: "Layers", width: 160, ja: true}:                       "23dc808dfee02be4560d660ca516384207aef837939b18b5a2064d4c35c9dcf1",
	{view: "Layers", width: 160}:                                 "07517f726e4225c6c1ba34746d7fa6ca6fafb76acd37e09bcf17971f43fe01c2",
	{view: "Layers", width: 80, ja: true}:                        "23dc808dfee02be4560d660ca516384207aef837939b18b5a2064d4c35c9dcf1",
	{view: "Layers", width: 80}:                                  "07517f726e4225c6c1ba34746d7fa6ca6fafb76acd37e09bcf17971f43fe01c2",
	{view: "Overview", width: 80}:                                "02fafeac86f67cf03659d6c574b0384bace33d4d5f7df6b886f2f75a5282a835",
	{view: "Overview", width: 80, ja: true}:                      "fc85312d9701fd96d66e71a050df841c313408bbeadd228b20991ae69c8fb1d9",
	{view: "Overview", width: 160}:                               "f849793bf4b622cfa97ada1dcedc1a71b2a4cf1c0f64b2ce97985d202b1be1c3",
	{view: "Overview", width: 160, ja: true}:                     "cafbfda76555dd583251b099000f65e671eba06a7b9961c1d34dadf1d89a4d93",
	{view: "Usage", width: 80}:                                   "0dc9dfa53398e692f5ff6da6862690546ea3be1cfaf41bb8f009f670eb18a8d0",
	{view: "Usage", width: 80, ja: true}:                         "3fa991a7aaabd47d9d679779535cbfe59671ae5a1aa7979b747f27e18a0688e7",
	{view: "Usage", width: 160}:                                  "b4bf9ef09c51da7ac1cecea3c89570749243ad2ac97826bd001a02c3cdbfad32",
	{view: "Usage", width: 160, ja: true}:                        "ca7c21cd22bdede0a812b9fdcd3328ec7dd242f9970ddef42d2161c50c0166ec",
	{view: analysis.SubscriptionUsageView, width: 80}:            "e9fd0c06c51ac00ceedd0d2a4dfe706bd7713ff478a1fdfc75d5b152c1829b6c",
	{view: analysis.SubscriptionUsageView, width: 80, ja: true}:  "c3b4fa245380b068a6aa19204075c4a001410875a578a2c6d7cf1d6a9534f0c2",
	{view: analysis.SubscriptionUsageView, width: 160}:           "e9fd0c06c51ac00ceedd0d2a4dfe706bd7713ff478a1fdfc75d5b152c1829b6c",
	{view: analysis.SubscriptionUsageView, width: 160, ja: true}: "c3b4fa245380b068a6aa19204075c4a001410875a578a2c6d7cf1d6a9534f0c2",
	{view: "Context", width: 80}:                                 "5399386f67df19d007bea56845eb5dd75685eaada5d243cf26b65758a4b8e864",
	{view: "Context", width: 80, ja: true}:                       "03f2ad594037b6ef0187a036f46ab6e4c220a8f28d0acef52b332d8e9cba44c5",
	{view: "Context", width: 160}:                                "618c3486ebac1f66899acecd7868f7afa494eb1d35f217850884d7501fd2b1eb",
	{view: "Context", width: 160, ja: true}:                      "f07e275a2d0a4176b85fc6f399e06c729ed5a11a89324c2192f12acfdda2ae30",
	{view: "Agents", width: 80}:                                  "dbfafa4ceaaa96b8b23557bfafece3822f0f63ac4ec06e3971984844a8cebd0d",
	{view: "Agents", width: 80, ja: true}:                        "2c63e83cab7def17de870c4fb4d45f3d46e80078506c1dbdea2b371e97d5f376",
	{view: "Agents", width: 160}:                                 "95d25a8e3896ab06ba420973685273fd8ca1fc16d7b06e86c034ab26d24a7e5d",
	{view: "Agents", width: 160, ja: true}:                       "313006d957da02673eded803cf01f59d888487baa9e333772616cee84a7ec74e",
	{view: "Tools", width: 80}:                                   "3204dea7d97feb1bbdbf2e358c55859d2f5f0515443aa5b37c7f5fd439e29b1f",
	{view: "Tools", width: 80, ja: true}:                         "a4769afe31dec020de77cfc5c1b0d02adf610f1e10e8e4afb744bdf8f9293feb",
	{view: "Tools", width: 160}:                                  "3204dea7d97feb1bbdbf2e358c55859d2f5f0515443aa5b37c7f5fd439e29b1f",
	{view: "Tools", width: 160, ja: true}:                        "a4769afe31dec020de77cfc5c1b0d02adf610f1e10e8e4afb744bdf8f9293feb",
	{view: "Time", width: 80}:                                    "2cab14f1d17bb1efe1aacb49793e4af88f333ec08bdd2de305e48734f0c5638a",
	{view: "Time", width: 80, ja: true}:                          "6ccc619aa59210e6a2c75b57c4e241e8d77d095909b6d7176a9a8b44a2814d9b",
	{view: "Time", width: 80, raw: true}:                         "08d0d353eca9471f408637d713b1c88f73d1cd56fbc251fc31c1ab64ceeaca14",
	{view: "Time", width: 80, raw: true, ja: true}:               "b76cb42789c3a164ea44b0d268b68f82a63ac023d77f4a3236ea510727c9c2d6",
	{view: "Time", width: 160}:                                   "15db190b848c075b3f7ae4f8f86098f90267e5692342249b844524c823ed109c",
	{view: "Time", width: 160, ja: true}:                         "b0346f9692903b55df710ea36d974dd95d49a46592486fad2dd59919798ad520",
	{view: "Time", width: 160, raw: true}:                        "92a071adc4f665792a37b8a811b3cfc466d0d6c6971aa743dd62a3f8e14b4c73",
	{view: "Time", width: 160, raw: true, ja: true}:              "41ef2173f9a6ff5230ee3993c50961baf730f917d1f37fe7468e1691c3767f31",
	{view: "Errors", width: 80}:                                  "f2ba9729e0c83460d0bc8c06d0f97f81283fa48f14e53b8f219195ca0e039c61",
	{view: "Errors", width: 80, ja: true}:                        "19004c9a509c6ee3af887dfa5753bc8a32dd7f372d0b178f3aa46218d289c9a6",
	{view: "Errors", width: 160}:                                 "f2ba9729e0c83460d0bc8c06d0f97f81283fa48f14e53b8f219195ca0e039c61",
	{view: "Errors", width: 160, ja: true}:                       "19004c9a509c6ee3af887dfa5753bc8a32dd7f372d0b178f3aa46218d289c9a6",
	{view: "Turns", width: 80}:                                   "ddeb2f7bc0cf3c055a152b19cb18c9922fa01f9f24dde2e7028cdef470eb4abd",
	{view: "Turns", width: 80, ja: true}:                         "080e666c85e25c95f4c06dc47c726f7f675d08e724fb07e7c1d4fe670c139438",
	{view: "Turns", width: 160}:                                  "a5150f8ad8c598d26ccfeb620c43952df53d1805faa730ea671ef7b3af638c94",
	{view: "Turns", width: 160, ja: true}:                        "6a6b232f1dcc675696fca76538ad02066a9c4ccd1e31053fcae7082e6b5aa6dd",
}
