package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func exportFiles(t *testing.T, dir string, count int) []string {
	t.Helper()
	var paths []string
	waitFor(t, func() bool {
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != count {
			return false
		}
		paths = nil
		for _, file := range files {
			if !strings.HasSuffix(file.Name(), ".md") || strings.HasPrefix(file.Name(), ".") {
				return false
			}
			paths = append(paths, filepath.Join(dir, file.Name()))
		}
		return true
	})
	return paths
}

func TestLiveExportLastPickerAndAllNoCanonicalMutationOrScrollReset(t *testing.T) {
	text := "EXPORT FIRST\n" + strings.Repeat("export canonical line\n", 300) + "EXPORT LAST"
	f := conversationFixture("old agent response", text)
	keys := make(chan Key, 16)
	out := &screenObserver{}
	done := make(chan error, 1)
	dir := filepath.Join(t.TempDir(), "exports")
	theme := Theme{Plain: true}
	go func() {
		done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &theme, ExportDirectory: dir})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "EXPORT LAST") })
	keys <- Key{Name: "pageup"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "scrollback:") })
	keys <- Key{Text: "/export last"}
	keys <- Key{Name: "enter"}
	paths := exportFiles(t, dir, 1)
	waitFor(t, func() bool { return strings.Contains(out.text(), "書き出しました") })
	if exportBody(t, paths[0]) != text || !strings.Contains(out.text(), "scrollback:") {
		t.Fatal("export last used clipped text or reset scroll")
	}
	// /export offers its choices first; the third picks a response.
	keys <- Key{Text: "/export"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "会話の書き出し") })
	keys <- Key{Name: "down"}
	keys <- Key{Name: "down"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "応答一覧") })
	keys <- Key{Name: "down"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "› 第1回") })
	keys <- Key{Name: "enter"}
	paths = exportFiles(t, dir, 2)
	waitFor(t, func() bool {
		return strings.Contains(out.text(), "書き出しました") && !strings.Contains(out.text(), "待機を中止")
	})
	var selected bool
	for _, path := range paths {
		selected = selected || exportBody(t, path) == "old agent response"
	}
	if !selected || !strings.Contains(out.text(), "scrollback:") {
		t.Fatal("picker did not export correct canonical response or changed scroll")
	}
	// Esc returns to the export menu, then closes without writing a file.
	// /export offers its choices first; the third picks a response.
	keys <- Key{Text: "/export"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "会話の書き出し") })
	keys <- Key{Name: "down"}
	keys <- Key{Name: "down"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "応答一覧") })
	keys <- Key{Name: "escape"}
	waitFor(t, func() bool {
		return !strings.Contains(out.text(), "応答一覧") && strings.Contains(out.text(), "会話の書き出し") && strings.Contains(out.text(), "› 選択する...")
	})
	keys <- Key{Name: "escape"}
	waitFor(t, func() bool { return !strings.Contains(out.text(), "会話の書き出し") })
	if files, _ := os.ReadDir(dir); len(files) != 2 {
		t.Fatal("Esc exported a response")
	}
	keys <- Key{Text: "/export all"}
	keys <- Key{Name: "enter"}
	paths = exportFiles(t, dir, 3)
	waitFor(t, func() bool {
		return strings.Contains(out.text(), "書き出しました") && !strings.Contains(out.text(), "待機を中止")
	})
	var whole bool
	for _, path := range paths {
		if strings.HasPrefix(filepath.Base(path), "session-") {
			body := exportBody(t, path)
			whole = strings.Contains(body, "old agent response") && strings.Contains(body, text) && strings.Count(body, "### You\n") == 2
		}
	}
	if !whole || !strings.Contains(out.text(), "scrollback:") {
		t.Fatal("all export missing public conversation or changed transcript scroll")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.inputs) != 0 || len(f.view.Operations) != 0 {
		t.Fatal("export submitted a canonical input/operation")
	}
}

type gatedExportSubmit struct {
	*pagedTranscriptClient
	release <-chan struct{}
}

func (f *gatedExportSubmit) Submit(ctx context.Context, id session.ID, generation string, input inbox.Input) (host.Receipt, error) {
	receipt, err := f.pagedTranscriptClient.Submit(ctx, id, generation, input)
	if err != nil {
		return receipt, err
	}
	select {
	case <-f.release:
		return receipt, nil
	case <-ctx.Done():
		return host.Receipt{}, ctx.Err()
	}
}

func TestPastedExportRemovedCopyAndInvalidArguments(t *testing.T) {
	f := conversationFixture("public response")
	release := make(chan struct{})
	client := &gatedExportSubmit{pagedTranscriptClient: f, release: release}
	keys := make(chan Key, 16)
	out := &screenObserver{}
	done := make(chan error, 1)
	dir := filepath.Join(t.TempDir(), "exports")
	theme := Theme{Plain: true}
	go func() {
		done <- Run(t.Context(), Config{Client: client, ID: "s", Keys: keys, Output: out, Theme: &theme, ExportDirectory: dir})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "public response") })
	keys <- Key{Text: "/export last", Paste: true}
	waitFor(t, func() bool { return strings.Contains(out.text(), "pasted:") })
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("paste exported before Enter", err)
	}
	keys <- Key{Name: "enter"}
	paths := exportFiles(t, dir, 1)
	if exportBody(t, paths[0]) != "public response" {
		t.Fatal("pasted export lost the canonical response")
	}
	waitFor(t, func() bool {
		return strings.Contains(out.text(), "書き出しました") && !strings.Contains(out.text(), "待機を中止")
	})
	keys <- Key{Text: "/clipboard last"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.inputs) == 1 })
	// Unknown commands are normal messages. Observe completion rather
	// than interpreting an earlier idle frame as acknowledgement of Submit.
	waitFor(t, func() bool { return strings.Contains(out.text(), "待機を中止") })
	close(release)
	waitFor(t, func() bool { return !strings.Contains(out.text(), "待機を中止") })
	keys <- Key{Text: "/export turn 1"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "usage: /export [last | all | pick]") })
	exportFiles(t, dir, 1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.inputs) != 1 || string(f.inputs[0].Payload) != `"/clipboard last"` {
		t.Fatal("command safety changed")
	}
}

func TestLiveExportPickerArrowScrollTabEscapeAndAnalysisSeparation(t *testing.T) {
	for _, size := range [][2]int{{44, 14}, {60, 20}} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			var texts []string
			for i := range 25 {
				texts = append(texts, fmt.Sprintf("agent-%02d 日本語", i))
			}
			f := conversationFixture(texts...)
			keys := make(chan Key, 16)
			out := &screenObserver{}
			done := make(chan error, 1)
			dir := filepath.Join(t.TempDir(), "exports")
			theme := Theme{Plain: true, ASCII: true}
			analysisExports := make(chan string, 1)
			var detailReads atomic.Int32
			go func() {
				done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &theme, ExportDirectory: dir, Size: func() (int, int) { return size[0], size[1] },
					AnalysisRead: func(ctx context.Context, _ time.Time, _ []viewer.Row, _ viewer.AnalysisView) (analysis.TreeData, error) {
						<-ctx.Done() // confirming Export must not depend on screen data
						return analysis.TreeData{}, ctx.Err()
					},
					AnalysisExportRead: func(_ context.Context, now time.Time, _ []viewer.Row) (analysis.TreeData, error) {
						detailReads.Add(1)
						return analysis.TreeData{Report: analysis.Report{At: now, Tools: analysis.Counts{Calls: 42}}}, nil
					},
					ExportAnalysis: func(_ context.Context, r analysis.Report, format string) (string, error) {
						if r.Tools.Calls != 42 || r.At.IsZero() || r.Dashboard != nil {
							t.Error("export did not use the detailed report")
						}
						analysisExports <- format
						return "statistics-only.md", nil
					}})
			}()
			defer func() {
				keys <- Key{Name: "detach"}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}()
			waitFor(t, func() bool { return strings.Contains(out.text(), "agent-24") })
			// /export offers its choices first; the third picks a response.
			keys <- Key{Text: "/export"}
			keys <- Key{Name: "enter"}
			waitFor(t, func() bool { return strings.Contains(out.text(), "会話の書き出し") })
			keys <- Key{Name: "down"}
			keys <- Key{Name: "down"}
			keys <- Key{Name: "enter"}
			waitFor(t, func() bool { return strings.Contains(out.text(), "応答一覧") })
			for i := 23; i >= 0; i-- {
				keys <- Key{Name: "down"}
				waitFor(t, func() bool { return strings.Contains(out.text(), fmt.Sprintf("* 第%d回 ", i+1)) })
			}
			if !strings.Contains(out.text(), "^ 続き") {
				t.Fatal("picker did not scroll to oldest response")
			}
			keys <- Key{Name: "up"}
			waitFor(t, func() bool { return strings.Contains(out.text(), "* 第2回 ") })
			keys <- Key{Name: "tab"}
			waitFor(t, func() bool { return strings.Contains(out.text(), "* 第1回 ") })
			keys <- Key{Name: "enter"}
			paths := exportFiles(t, dir, 1)
			waitFor(t, func() bool {
				return strings.Contains(out.text(), "書き出しました") && !strings.Contains(out.text(), "待機を中止")
			})
			if exportBody(t, paths[0]) != texts[0] {
				t.Fatal("arrow/Tab selection exported wrong response")
			}
			// Analysis Export remains its own metadata/statistics-only picker.
			keys <- Key{Text: "/analyze"}
			keys <- Key{Name: "enter"}
			waitFor(t, func() bool { return strings.Contains(out.text(), "Analyze") })
			for range len(analysis.Views) - 1 {
				keys <- Key{Name: "down"}
			}
			keys <- Key{Name: "enter"}
			waitFor(t, func() bool {
				return strings.Contains(out.text(), "Research JSON") && strings.Contains(out.text(), "Markdown")
			})
			if detailReads.Load() != 0 {
				t.Fatal("opened detailed analysis before choosing a format")
			}
			keys <- Key{Name: "down"}
			keys <- Key{Name: "enter"}
			waitFor(t, func() bool { return strings.Contains(out.text(), "分析データを書き出しました") })
			if <-analysisExports != "Markdown" || detailReads.Load() != 1 {
				t.Fatal("analysis export path changed")
			}
			if files, _ := os.ReadDir(dir); len(files) != 1 {
				t.Fatal("analysis export invoked conversation exporter")
			}
		})
	}
}

// Tab completes the command; its choices (last, all, pick) come after
// choosing it, so they are not completion candidates.
func TestExportTabCommandCompletion(t *testing.T) {
	u := plainUI()
	var editor Editor
	editor.replace("/ex")
	var complete completion
	complete.resetMenu(&u)
	u.Input = editor.Text()
	if options := menuOptions(idleSnapshot(), u); len(options) != 1 || options[0].Name != "/export" {
		t.Fatal("menu offers export choices", options)
	}
	complete.apply(&editor, idleSnapshot(), &u)
	if editor.Text() != "/export" {
		t.Fatal("Tab completion mismatch", editor.Text())
	}
}

func TestLiveExportReadsCanonicalTailBeyondSubscriptionCursor(t *testing.T) {
	f := conversationFixture("initial canonical response")
	keys := make(chan Key, 8)
	out := &screenObserver{}
	done := make(chan error, 1)
	dir := filepath.Join(t.TempDir(), "exports")
	theme := Theme{Plain: true}
	go func() {
		done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &theme, ExportDirectory: dir})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "initial canonical response") })
	newer := conversationFixture("unused fixture response", "canonical response unseen by transcript")
	f.mu.Lock()
	for _, item := range newer.view.History.Items[3:] {
		item.Sequence = sessionstore.Sequence(len(f.view.History.Items) + 1)
		f.view.History.Items = append(f.view.History.Items, item)
	}
	f.mu.Unlock()
	// Do not deliver a subscription history event. Export must independently
	// discover the Host's newest canonical prefix, rather than using UI After.
	keys <- Key{Text: "/export all"}
	keys <- Key{Name: "enter"}
	paths := exportFiles(t, dir, 1)
	waitFor(t, func() bool { return strings.Contains(out.text(), "書き出しました") })
	body := exportBody(t, paths[0])
	if !strings.Contains(body, "initial canonical response") || !strings.Contains(body, "canonical response unseen by transcript") || strings.Count(body, "### You\n") != 2 {
		t.Fatal("export limited to subscription's loaded range")
	}
	if strings.Contains(out.text(), "canonical response unseen by transcript") {
		t.Fatal("export altered live transcript subscription cursor")
	}
}
