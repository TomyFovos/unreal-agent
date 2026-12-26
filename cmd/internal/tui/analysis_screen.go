package tui

import (
	"context"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

type analysisTarget struct {
	options analysisOptions
	layers  layerSelection
	view    string
	width   int
	ja, raw bool
}

type analysisScreen struct {
	bundle  bundleSelector
	options analysisOptions
	layers  layerSelection
	ctx     context.Context
	cancel  context.CancelFunc
	picker  *Picker
	view    string
	offset  int
	ja, raw bool

	report        *analysis.Report
	rendered      analysisTarget
	rows          []line
	problem       string
	loadingLedger bool

	selection              uint64
	cancelRead             context.CancelFunc
	version, viewerVersion uint64
	nextRead, refreshAt    time.Time

	// Keep a single observation across picker visits. Only short rendered
	// pages survive navigation, never a collection of report payloads.
	asOf, expires time.Time
	subscriptions llm.SubscriptionObservations
	saved         map[analysisTarget][]line
	theme         Theme
}

type analysisUpdate struct {
	screen        *analysisScreen
	selection     uint64
	report        *analysis.Report
	target        analysisTarget
	rows          []line
	refreshAt     time.Time
	err           error
	loadingLedger bool
}

func openAnalysis(ctx context.Context) *analysisScreen {
	ctx, cancel := context.WithCancel(ctx)
	return &analysisScreen{ctx: ctx, cancel: cancel, picker: analyzePicker(""), ja: analysisJapanese(os.Getenv)}
}

func (p *analysisScreen) clearSheet() {
	if p.cancelRead != nil {
		p.cancelRead()
		p.cancelRead = nil
	}
	p.selection++
	p.report, p.rows, p.problem = nil, nil, ""
	p.loadingLedger = false
	p.rendered = analysisTarget{}
	p.nextRead, p.refreshAt = time.Time{}, time.Time{}
}

func (p *analysisScreen) changed(s Snapshot, v viewer.PanelSnapshot) bool {
	// Subscription observations can advance without a change to live rows.
	return p.version != s.Version || p.viewerVersion != v.Version ||
		!reflect.DeepEqual(p.subscriptions, v.SubscriptionUsage)
}

func (p *analysisScreen) hasSheet() bool {
	return p.report != nil || len(p.rows) != 0
}

func (p *analysisScreen) request(readReport func(context.Context, time.Time, viewer.PanelSnapshot, viewer.AnalysisView) (analysis.Report, error), readUsage func(context.Context, time.Duration, viewer.AnalysisView) (subagent.UsageReport, error), s Snapshot, v viewer.PanelSnapshot, theme Theme, now time.Time, width int, updates chan<- analysisUpdate) {
	if p.picker != nil || p.view == "" {
		return
	}
	target := analysisTarget{options: p.options, layers: p.layers, view: p.view, width: width, ja: p.ja, raw: p.raw}
	if p.rendered != target {
		p.rendered, p.rows = analysisTarget{}, nil
	}
	if p.theme != theme {
		p.theme, p.saved = theme, nil
	}
	if p.cancelRead != nil {
		return
	}
	expired := !p.refreshAt.IsZero() && !now.Before(p.refreshAt)
	changed := p.changed(s, v)
	if !p.hasSheet() && !changed && now.Before(p.expires) {
		if rows := p.saved[target]; len(rows) != 0 {
			p.rendered, p.rows, p.refreshAt = target, rows, p.expires
			return
		}
	}
	read := !now.Before(p.nextRead) && (!p.hasSheet() || changed || expired)
	render := p.report != nil && p.rendered != target
	if !read && !render {
		return
	}
	ctx, cancel := context.WithCancel(p.ctx)
	p.cancelRead = cancel
	report, selection := p.report, p.selection
	if read {
		if changed || expired || !now.Before(p.expires) {
			p.asOf, p.expires, p.saved = now, time.Time{}, nil
			p.subscriptions = v.SubscriptionUsage.Clone()
		}
		p.version, p.viewerVersion = s.Version, v.Version
		p.nextRead = now.Add(time.Second)
	}
	asOf := p.asOf
	go func() {
		view := viewer.AnalysisView{View: target.view, Raw: target.raw}
		result := analysisUpdate{screen: p, selection: selection, target: target}
		if read {
			r, err := readReport(ctx, asOf, v, view)
			if err == nil && view.View == "Overview" {
				var live analysis.Dashboard
				if r.Dashboard != nil {
					live = *r.Dashboard
				}
				live.Slots = liveSlots(s, v.Rows)
				live.Questions = len(s.Questions)
				if !s.QuestionsSupported {
					live.Questions = len(s.Attention)
				}
				r.Dashboard = &live
			}
			result.err = err
			if err == nil && ctx.Err() == nil {
				for _, w := range r.SubscriptionUsage {
					if w.ResetsAt.After(asOf) && (result.refreshAt.IsZero() || w.ResetsAt.Before(result.refreshAt)) {
						result.refreshAt = w.ResetsAt
					}
				}
				if view.View != "Overview" && view.View != analysis.SubscriptionUsageView {
					r.SubscriptionUsage = nil
				}
				if readUsage != nil && view.View == "Agents" {
					// A cold ledger can outlast the sheet by seconds. Give a
					// quick read one frame, otherwise show the available data.
					done := make(chan *subagent.UsageReport, 1)
					go func() {
						ledger, err := readUsage(ctx, time.Hour, view)
						if err != nil {
							done <- nil
							return
						}
						done <- &ledger
					}()
					select {
					case r.Ledger = <-done:
					case <-ctx.Done():
						return
					case <-time.After(150 * time.Millisecond):
						preview := result
						preview.loadingLedger = true
						initial := r
						if view.View == "Agents" {
							// Reserve the budget column before its data arrives.
							initial.Ledger = &subagent.UsageReport{}
						}
						preview.rows = analysisRows(initial, target, theme)
						select {
						case updates <- preview:
						case <-ctx.Done():
							return
						}
						select {
						case r.Ledger = <-done:
						case <-ctx.Done():
							return
						}
					}
				}
				report, result.report = &r, &r
			}
		}
		if ctx.Err() != nil {
			return
		}
		if report != nil {
			result.rows = analysisRows(*report, target, theme)
		}
		if ctx.Err() != nil {
			return
		}
		select {
		case updates <- result:
		case <-ctx.Done():
		}
	}()
}

func (p *analysisScreen) accept(result analysisUpdate, now time.Time, width int) {
	if result.selection != p.selection {
		return
	}
	p.loadingLedger = result.loadingLedger
	if result.loadingLedger {
		if result.target.width == width && !p.hasSheet() {
			p.rendered, p.rows = result.target, result.rows
		}
		return
	}
	p.cancelRead()
	p.cancelRead = nil
	if result.err != nil {
		p.saved, p.expires = nil, time.Time{}
		p.problem = safeDiagnostic(result.err.Error())
		p.refreshAt = now.Add(analysis.ScreenLifetime)
		// A picker hit holds only rendered rows. A failed refresh must
		// not replace those rows with an empty result.
		return
	}
	if result.report != nil {
		p.problem = ""
		if p.expires.IsZero() {
			p.expires = p.asOf.Add(analysis.ScreenLifetime)
		}
		if !result.refreshAt.IsZero() && result.refreshAt.Before(p.expires) {
			p.expires = result.refreshAt
		}
		p.refreshAt, p.report = p.expires, result.report
	}
	if result.target.width == width {
		p.rendered, p.rows = result.target, result.rows
		// Layers needs the live report for interval selection. Raw events
		// can include question text. Neither belongs in the picker cache.
		if !p.raw && p.view != "Layers" && len(p.rows) <= 512 &&
			(p.view != "Agents" || p.report != nil && p.report.Ledger != nil) {
			if p.saved == nil {
				p.saved = make(map[analysisTarget][]line)
			}
			for k := range p.saved {
				if k.width != width || k.view == result.target.view {
					delete(p.saved, k)
				}
			}
			p.saved[result.target] = p.rows
		}
	}
}

func (m *Model) readAnalysisScreen(ctx context.Context, read func(context.Context, time.Time, []viewer.Row, viewer.AnalysisView) (analysis.TreeData, error), now time.Time, rows []viewer.Row, observations llm.SubscriptionObservations, view viewer.AnalysisView) (analysis.Report, error) {
	data, err := read(ctx, now, rows, view)
	if err != nil {
		return analysis.Report{}, err
	}
	r := data.Report
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return analysis.Report{}, err
	}
	latest := slices.Clone(m.state.SubscriptionUsage)
	latest.Merge(data.Subscription)
	if !reflect.DeepEqual(latest, m.state.SubscriptionUsage) {
		m.state.SubscriptionUsage = latest
		m.state.Version++
	}
	live := m.analysisLive()
	if view.View != "Context" {
		live.contextPackage = nil
	}
	if view.View != "Errors" {
		live.diagnostics, live.failure = nil, analysis.Event{}
	}
	if view.View != "Time" && view.View != "Overview" {
		live.pending, live.running, live.waiting = nil, false, false
	}
	live.apply(&r, observations)
	// apply serves Export as well. Keep only live additions read by this sheet.
	r.Elapsed, r.Errors, r.Usage, r.Resync = viewer.Duration{}, analysis.Errors{}, viewer.Usage{}, false
	if view.View != "Overview" {
		r.UsageRetryAt = time.Time{}
	}
	if view.View != "Time" || !view.Raw {
		r.Timeline = nil
	}
	if d := r.Dashboard; d != nil && view.View != "Overview" {
		d.Approval = false
		if view.View != "Time" || view.Raw {
			d.State = ""
		}
	}
	return r, nil
}

func renderAnalysisScreen(u UIState, l layout, view ViewMode) Frame {
	f := Frame{Width: l.width, Height: l.height, View: view}
	p := u.analysis
	if l.height == 0 {
		return f
	}
	var rows []line
	labels := analysisPainter{theme: u.Theme, ja: p.ja}
	arrows := u.Theme.symbol("↑↓", "Up/Down")
	footer := ""
	if p.picker != nil {
		l.text = max(1, l.width-2)
		picker := *p.picker
		picker.keys = labels.tr("Esc close   Enter open", "Esc 閉じる   Enter 開く")
		if picker.Kind == "analyze" && p.ja {
			picker.Title = "分析"
			picker.Options = make([]string, len(p.picker.Options))
			for i, v := range p.picker.Options {
				picker.Options[i] = analysisViewName(v, true)
			}
		}
		if picker.Kind == "export" {
			picker.Title = analysisQuestion("Export", p.ja)
			picker.Hint = labels.tr("Metadata and statistics only", "メタデータと統計")
			picker.keys = labels.tr("Esc back   Enter export", "Esc 戻る   Enter 書き出す")
			if picker.Selection == 4 {
				picker.keys = labels.tr("Esc back   Enter next", advanceKeys)
			}
			picker.Options = []string{
				labels.tr("JSON · complete statistics", "JSON  統計の詳細"),
				labels.tr("Markdown · for reading", "Markdown  閲覧用の要約"),
				labels.tr("Research JSON · comparison records", "Research JSON  比較用の記録"),
				labels.tr("CSV · spreadsheet (sum execution rows only)", "CSV  表計算用（集計は execution 行のみ）"),
				labels.tr("Bundle · scoped comparison ZIP", "分析一式  範囲を指定してZIPに保存"),
			}
			picker.Footer = []string{labels.tr("Single files may include identifiers, model names and timestamps.", "単独出力には会話IDや接続先、モデル名、時刻を含む場合があります。")}

		}
		if picker.Kind == "bundle-scope" {
			picker.keys = labels.tr("Esc back   Enter next", advanceKeys)
		}
		if picker.Kind == "bundle-confirm" {
			picker.keys = labels.tr("Esc back   Enter save", confirmKeys)
		}
		rows, f.PickerOffset = pickerRows(&picker, u, l, max(1, l.height-1))
	} else {
		heading := analysisQuestion(p.view, p.ja)
		if p.loadingLedger {
			heading = labels.tr("Reading usage…  ", "利用量を集計中…  ") + heading
		}
		// Session age is live viewer data, not part of the cached charts.
		titleRow := textLine(heading, strong)
		if p.view == "Overview" && u.Parent != nil && u.Parent.Elapsed.Known {
			age := coarseDuration(u.Parent.Elapsed.Value)
			elapsed := textLine(labels.tr("Session age ", "開始から ")+age, meta)
			if titleRow.width()+2+elapsed.width() > l.width {
				titleRow = textLine(analysisViewName(p.view, p.ja), strong)
			}
			if titleRow.width()+1+elapsed.width() > l.width {
				elapsed = textLine(age, meta)
			}
			titleRow = joined(titleRow, textLine(strings.Repeat(" ", max(1, l.width-titleRow.width()-elapsed.width())), normal), elapsed)
		}
		rows = append(rows, titleRow)
		title := labels.tr("Analysis", "分析") + u.Theme.symbol(" · ", " / ") + analysisViewName(p.view, p.ja)
		footer = title + "   " + labels.tr("Esc/Enter views", "Esc/Enter 一覧")
		switch p.view {
		case "Context", "Agents":
			footer = labels.tr("Esc views   [ ] focus   D details", "Esc 一覧   [ ] 対象変更   D 詳細")
		case "Usage", "Tools", "Errors", analysis.SubscriptionUsageView:
			footer = labels.tr("Esc views   D details", "Esc 一覧   D 詳細")
		case "Time":
			footer = labels.tr("Esc views   [ ] range   I idle   D details", "Esc 一覧   [ ] 期間   I 休止   D 詳細")
		case "Turns":
			footer = labels.tr("Esc views   S sort   D details", "Esc 一覧   S 並べ替え   D 詳細")
		}
		if p.view == "Layers" {
			footer = labels.tr("[ ] interval   0 live   G group   W work   Esc views", "[ ] 区間   0 現在   G 構成別   W 仕事   Esc 一覧")
		}
		if p.view == "Time" {
			if p.raw {
				footer += labels.tr("   E time", "   E 時間")
			} else {
				footer += labels.tr("   E events", "   E イベント")
			}
		}
		footer += "   " + arrows + "/PgUp/PgDn"
		if p.rendered.view == p.view && p.rendered.width == l.width && p.rendered.raw == p.raw && p.rendered.options == p.options {
			f.SheetHeight = max(0, l.height-2)
			f.SheetOffset = min(p.offset, max(0, len(p.rows)-max(1, f.SheetHeight)))
			rows = append(rows, p.rows[f.SheetOffset:min(len(p.rows), f.SheetOffset+f.SheetHeight)]...)
		}
	}
	if p.problem != "" && len(rows) < l.height-1 {
		rows = append(rows, textLine(p.problem, warningStyle))
	} else if (p.picker == nil && len(rows) <= 1) && len(rows) < l.height-1 {
		rows = append(rows, textLine(labels.tr("Reading analysis…", "分析を読み込み中…"), meta))
	}
	for _, row := range rows[:min(len(rows), l.height)] {
		f.Lines = append(f.Lines, row.clip(l.width).paint(u.Theme))
	}
	if l.height > 1 {
		for len(f.Lines) < l.height-1 {
			f.Lines = append(f.Lines, "")
		}
		f.Lines = append(f.Lines, textLine(footer, meta).clip(l.width).paint(u.Theme))
	}
	f.CursorY = len(f.Lines) - 1
	return f
}

func (p *analysisScreen) key(key Key, frame Frame) (export string, close bool) {
	if key.Paste {
		return "", false
	}
	if p.picker != nil {
		switch key.Name {
		case "escape":
			if p.picker.back != nil {
				p.picker = p.picker.back
				return "", false
			}
			if p.picker.Kind != "export" {
				return "", true
			}
			p.picker = analyzePicker("Export")
		case "up":
			p.picker.move(-1)
		case "down", "tab":
			p.picker.move(1)
		case "pageup":
			p.picker.move(-max(1, frame.Height-3))
		case "pagedown":
			p.picker.move(max(1, frame.Height-3))
		case "enter":
			option := p.picker.Options[p.picker.Selection]
			switch p.picker.Kind {
			case "bundle-scope":
				p.confirmBundle()
				return "", false
			case "bundle-confirm":
				p.bundle.selected = p.bundle.confirmed
				return "Bundle", false
			}
			if p.picker.Kind == "export" {
				if option == "Bundle" {
					p.chooseBundle()
					return "", false
				}
				return option, false
			}
			if option == "Export" {
				p.picker = &Picker{Kind: "export", Title: "Export · metadata/statistics only", Options: []string{"JSON", "Markdown", "Research JSON", "CSV", "Bundle"}}
			} else {
				p.clearSheet()
				p.options = analysisOptions{}
				p.layers = layerSelection{}
				p.view, p.picker, p.offset, p.raw = option, nil, 0, false
			}
		}
		return "", false
	}
	if key.Name == "escape" || key.Name == "enter" {
		p.rememberSelection()
		p.clearSheet()
		p.picker, p.view = analyzePicker(p.view), ""
		return "", false
	}
	if p.view == "Layers" && p.layerKey(key) {
		return "", false
	}
	if p.view == "Time" && (key.Text == "e" || key.Text == "E") {
		p.clearSheet()
		p.raw, p.offset = !p.raw, 0
		return "", false
	}
	switch strings.ToLower(key.Text) {
	case "d":
		if p.view != "Overview" && p.view != "Layers" {
			p.options.detail = !p.options.detail
			p.offset = 0
		}
	case "s":
		if p.view == "Turns" {
			p.options.sort = (p.options.sort + 1) % 4
			p.offset = 0
		}
	case "i":
		if p.view == "Time" {
			p.options.hideIdle = !p.options.hideIdle
			p.offset = 0
		}
	case "[", "]":
		if p.view == "Context" || p.view == "Agents" || p.view == "Time" {
			step := 1
			if key.Text == "[" {
				step = -1
			}
			p.options.focus += step
			p.offset = 0
		}
	}
	step := max(1, frame.SheetHeight)
	delta := map[string]int{"up": -1, "down": 1, "pageup": -step, "pagedown": step, "wheelup": -3, "wheeldown": 3}[key.Name]
	p.offset = max(0, p.offset+delta)
	return "", false
}
