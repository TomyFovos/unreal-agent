package tui

import (
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// Wrapping canonical text is expensive compared to painting the visible rows.
// This terminal's entry cache expires with its bounded entry window. Markdown
// analysis survives layout changes; input is never part of the body cache.
type bodyKey struct {
	role, text, peer, kind, code string
	clipped, unsafeLinks         bool
}
type cachedBody struct {
	capacityBytes  int64
	markdown       markdownDocument
	rows           []bodyLine
	seen           uint64
	plain, noColor bool
	laidOut        bool
}
type draftKey struct {
	text                  string
	width                 int
	plain, noColor, ascii bool
	clipped, unsafeLinks  bool
}
type cachedDraft struct {
	key  draftKey
	rows []bodyLine
}
type bodyCache struct {
	measureMemory              bool
	bodyChipCardBytes          int64
	width                      int
	ascii                      bool
	frame                      uint64
	entries                    map[bodyKey]cachedBody
	draft                      cachedDraft
	chips                      map[chipKey]cachedChips
	projection                 projectionKey
	index                      *renderIndex
	conversation               conversationCache
	work                       *workCardIndex
	workKey                    projectionKey
	workSecond                 int64
	names                      map[string]string
	routeMarks                 map[string]string
	cards                      []workCard
	beads                      []workBead
	rendered                   frameCache
	headerLine, statisticsLine cachedRegionLine
	attention                  cachedAttention
	cardRows                   map[session.ID]cachedCardRows
	cardFrame                  uint64
}

type regionLineKey struct {
	alias, mark string
	badge       string
	projection  projectionKey
	view        ViewMode
	width       int
	theme       Theme
	clock       frameClock
}
type cachedRegionLine struct {
	key   regionLineKey
	value line
	valid bool
}
type cachedAttention struct {
	review, question bool
	key              regionLineKey
	approval         bool
	rows             []line
	valid            bool
}

func (c *bodyCache) header(s Snapshot, u UIState, l layout) line {
	k := regionLineKey{projection: renderProjection(s, u), width: l.width, theme: u.Theme, view: u.View.effective(l.width + 1)}
	if u.Review != nil {
		k.badge = u.Review.Badge
	}
	if s.Selection != nil {
		k.alias = modelAlias(u.displayNames, s.Selection.Model)
		k.mark = u.displayRouteMarks[s.Selection.Provider]
	}
	// A normal header has no clock. Only connection transitions and
	// compaction animate independently of the session snapshot.
	if !s.Connected || s.Progress != nil && s.Progress.Mode == "compacting" {
		k.clock = renderClock(u)
	}
	if !c.headerLine.valid || !k.projection.reusable() || c.headerLine.key != k {
		c.headerLine = cachedRegionLine{key: k, value: header(s, u, l), valid: true}
	}
	return c.headerLine.value
}

func (c *bodyCache) statistics(s Snapshot, u UIState, l layout) line {
	k := regionLineKey{projection: renderProjection(s, u), width: l.width, theme: u.Theme}
	if !c.statisticsLine.valid || !k.projection.reusable() || c.statisticsLine.key != k {
		c.statisticsLine = cachedRegionLine{key: k, value: statisticsBar(s, u, l), valid: true}
	}
	return c.statisticsLine.value
}

func (c *bodyCache) attentionRows(s Snapshot, u UIState, l layout) []line {
	k := regionLineKey{projection: renderProjection(s, u), width: l.width, theme: u.Theme}
	approval := u.Picker != nil && (u.Picker.Kind == "permissions" || u.Picker.Kind == "permission-once")
	review := u.Review != nil
	if !c.attention.valid || !k.projection.reusable() || c.attention.key != k || c.attention.approval != approval || c.attention.review != review || c.attention.question != s.QuestionsSupported {
		c.attention = cachedAttention{key: k, approval: approval, review: review, question: s.QuestionsSupported, rows: attentionBand(s, u, l), valid: true}
	}
	return c.attention.rows
}

type cachedCardRows struct {
	capacityBytes int64
	seen          uint64
	card          workCard
	width         int
	theme         Theme
	alternate     bool
	rows          []line
}

func cardRows(c workCard, width int, u UIState, alternate bool) []line {
	if c.face == 0 && c.main && ((u.View == ViewSplit && c.foreground) || strings.HasPrefix(c.now, "会話を圧縮中")) {
		c.now = u.Theme.spinner(u.Now.UnixMilli()) + " " + c.now
	}
	if c.face == 0 && c.modelPhase != "" {
		phase := "考え中"
		if c.modelPhase == host.ModelStreaming {
			phase = "生成中"
		}
		if c.now != "" {
			phase += " / " + c.now
		}
		c.now = u.Theme.spinner(u.Now.UnixMilli()) + " " + phase
	}
	if u.cache == nil {
		return workCardRows(c, width, u.Theme, alternate)
	}
	cache := u.cache
	if cache.cardRows == nil {
		cache.cardRows = make(map[session.ID]cachedCardRows)
	}
	value, ok := cache.cardRows[c.id]
	if !ok || value.card != c || value.width != width || value.theme != u.Theme || value.alternate != alternate {
		previousBytes := value.capacityBytes
		value = cachedCardRows{card: c, width: width, theme: u.Theme, alternate: alternate, rows: workCardRows(c, width, u.Theme, alternate)}
		if cache.measureMemory {
			value.capacityBytes = cardRowBytes(value.rows)
			cache.bodyChipCardBytes += value.capacityBytes - previousBytes
		}
	}
	value.seen = cache.cardFrame
	cache.cardRows[c.id] = value
	return value.rows
}

func (c *bodyCache) pruneCardRows() {
	for id, row := range c.cardRows {
		if row.seen != c.cardFrame {
			c.bodyChipCardBytes -= row.capacityBytes
			delete(c.cardRows, id)
		}
	}
	if len(c.cardRows) == 0 {
		c.cardRows = nil
	}
}

func (c *bodyCache) releaseWorkCards() {
	c.work, c.cards, c.beads = nil, nil, nil
}

// Drop the old projection, not just its validity bit. Timed chip patches,
// work-card sources and the composer frame can still refer to its backing.
func (c *bodyCache) releaseConversation() {
	for _, value := range c.entries {
		c.bodyChipCardBytes -= value.capacityBytes
	}
	for _, value := range c.chips {
		c.bodyChipCardBytes -= value.capacityBytes
	}
	c.entries, c.chips = nil, nil
	c.draft = cachedDraft{}
	c.conversation = conversationCache{}
	c.rendered = frameCache{}
	c.index = nil
	c.releaseWorkCards()
}

// latestVisibleSequence finds the first page needed by the tail viewport,
// even when the conversation is currently scrolled to a different range.
func (c *bodyCache) latestVisibleSequence(room int) sessionstore.Sequence {
	v := &c.conversation
	rows := v.rows
	if room <= 0 || len(rows) == 0 || v.transcript != nil {
		return 0
	}
	start := max(0, len(rows)-room)
	var first sessionstore.Sequence
	i := sort.Search(len(v.entryRanges), func(i int) bool { return v.entryRanges[i].end > start })
	if i < len(v.entryRanges) && v.entryRanges[i].id.ordinal != -1 {
		first = v.entryRanges[i].id.sequence
	}
	for _, row := range rows[start:] {
		if seq := row.historyBoundary; seq != 0 && (first == 0 || seq < first) {
			first = seq
		}
	}
	return first
}

type projectionKey struct {
	id              session.ID
	generation      string
	version, viewer uint64
}

func renderProjection(s Snapshot, u UIState) projectionKey {
	return projectionKey{s.ID, s.Generation, s.Version, u.Viewer.Version}
}

func (k projectionKey) reusable() bool { return k.version != 0 && k.viewer != 0 }

func (k projectionKey) sameRoot(other projectionKey) bool {
	return k.id == other.id && k.generation == other.generation && k.version == other.version
}

// This index is built once per data update and shared by all receipts/cards.
// In particular, a tool chip must not sort the entire child list on its own.
type renderIndex struct {
	children   []viewer.Row
	marks      map[session.ID]string
	operations map[operation.ID]operation.Operation
	reasons    map[operation.ID]string
}

func (c *bodyCache) prepare(s Snapshot, u UIState) *renderIndex {
	k := renderProjection(s, u)
	if c.index != nil && k.reusable() && c.projection == k {
		return c.index
	}
	u.index = nil
	rows := children(u, s)
	index := &renderIndex{children: rows, marks: childMarks(rows), operations: make(map[operation.ID]operation.Operation, len(s.Operations)), reasons: make(map[operation.ID]string)}
	for _, op := range s.Operations {
		index.operations[op.ID] = op
	}
	// The index above owns the current child projection. Do not let a
	// cached card index from another view or selection hold the old Rows.
	if c.workKey != k {
		c.releaseWorkCards()
	}
	c.projection, c.index = k, index
	return index
}

type conversationCache struct {
	key         projectionKey
	width       int
	theme       Theme
	transcript  *transcriptPage
	loading     bool
	details     bool
	hiddenWork  bool
	opened      *workDisclosure
	second      int64
	reportMarks map[session.ID]string
	workTitles  map[session.ID]string
	rows        []displayRow
	valid       bool
	patches     []chipPatch
	entryRanges []scrollEntryRange
}

type chipPatch struct {
	workDetails bool
	timed       bool
	start, end  int
	entry       Entry
	rangeIndex  int
}

type chipKey struct {
	body     bodyKey
	sequence uint64
	calls    int
	details  bool
}
type resolvedReceipt struct {
	state   visualState
	receipt Receipt
	elapsed viewer.Duration
}
type cachedChips struct {
	capacityBytes int64
	resolved      []resolvedReceipt
	width         int
	theme         Theme
	viewer        uint64
	connected     bool
	rows          []bodyLine
	seen          uint64
}

func (c *bodyCache) chipRows(e Entry, s Snapshot, u UIState, l layout) ([]bodyLine, bool) {
	k := chipKey{body: bodyKey{e.Role, e.Text, e.PeerID, e.PeerKind, e.Code, e.Clipped, e.UnsafeLinks}, sequence: uint64(e.Sequence), calls: len(e.Calls), details: u.ToolDetails}
	resolved := make([]resolvedReceipt, len(e.Calls))
	timed, spawn := false, false
	for i, raw := range e.Calls {
		r, d := currentReceipt(raw, s, u)
		resolved[i] = resolvedReceipt{toolVisualState(r, s), r, d}
		timed = timed || s.Connected && !terminalStatus(r.Status)
		spawn = spawn || r.Name == "SubagentStart"
	}
	version := uint64(0)
	if spawn {
		version = u.Viewer.Version
	}
	if c.chips == nil {
		c.chips = make(map[chipKey]cachedChips)
	}
	value, ok := c.chips[k]
	if !ok || spawn && u.Viewer.Version == 0 || value.width != l.text || value.theme != u.Theme || value.viewer != version || value.connected != s.Connected || !reflect.DeepEqual(value.resolved, resolved) {
		previousBytes := value.capacityBytes
		value = cachedChips{resolved: resolved, width: l.text, theme: u.Theme, viewer: version, connected: s.Connected, rows: toolChips(e, s, u, l)}
		if c.measureMemory {
			value.capacityBytes = bodyRowBytes(value.rows) + sliceBytes(value.resolved)
			c.bodyChipCardBytes += value.capacityBytes - previousBytes
		}
	}
	value.seen = c.frame
	c.chips[k] = value
	return value.rows, timed
}

func (v *conversationCache) reportsMatch(s Snapshot, u UIState) bool {
	if len(v.reportMarks) == 0 {
		return true
	}
	marks := marksFor(u, s)
	for id, previous := range v.reportMarks {
		if marks[id] != previous {
			return false
		}
	}
	return true
}

// A viewer update can change dispatch labels, states and elapsed times even
// for a completed receipt. Preserve all other rows, including the live draft.
func (c *bodyCache) refreshChips(s Snapshot, u UIState, l layout, viewerChanged bool) {
	v := &c.conversation
	for i := range v.patches {
		p := &v.patches[i]
		if !viewerChanged && !p.timed {
			continue
		}
		chipUI := u
		chipUI.ToolDetails = u.ToolDetails || p.workDetails
		chips, timed := c.chipRows(p.entry, s, chipUI, l)
		p.timed = timed
		if delta := len(chips) - (p.end - p.start); delta != 0 {
			v.rows = slices.Replace(v.rows, p.start, p.end, make([]displayRow, len(chips))...)
			p.end += delta
			for j := i + 1; j < len(v.patches); j++ {
				v.patches[j].start += delta
				v.patches[j].end += delta
			}
			v.entryRanges[p.rangeIndex].end += delta
			for j := p.rangeIndex + 1; j < len(v.entryRanges); j++ {
				v.entryRanges[j].start += delta
				v.entryRanges[j].end += delta
			}
		}
		for j, chip := range chips {
			v.rows[p.start+j] = displayRow{content: chip.text}
		}
	}
}

func (c *bodyCache) conversationRows(s Snapshot, u UIState, l layout) []displayRow {
	k, second := renderProjection(s, u), u.Now.Unix()
	v := &c.conversation
	// Only dispatch chips and folded report badges depend on the viewer.
	// All other conversation changes still require a new root projection.
	viewerChanged := k.viewer != v.key.viewer
	if v.valid && k.reusable() && v.key.reusable() && v.key.sameRoot(k) &&
		v.width == l.text && v.theme == u.Theme && v.transcript == u.Transcript &&
		v.loading == u.HistoryLoading && !v.workChanged(u) && (!viewerChanged || v.reportsMatch(s, u)) {
		if viewerChanged && len(v.workTitles) > 0 {
			v.refreshWorkTitles(s, u, l)
		}
		if viewerChanged || v.second != second {
			c.refreshChips(s, u, l, viewerChanged)
			v.key, v.second = k, second
		}
		return v.rows
	}
	c.begin(l.text, u.Theme.ASCII)
	defer c.end()
	next := conversationCache{key: k, width: l.text, theme: u.Theme, transcript: u.Transcript, loading: u.HistoryLoading, details: u.ToolDetails, hiddenWork: u.splitConfig.HideWorkHistory, opened: u.opened, second: second, valid: true}
	u.collect = &next
	next.rows = conversation(s, u, l)
	*v = next
	return v.rows
}

type frameCache struct {
	key                             projectionKey
	ui                              UIState
	width, height                   int
	clock                           frameClock
	frame                           Frame
	inputStart, inputRows, overflow int
	valid                           bool
}

// Only the composer changes during ordinary typing. Other editor modes use
// the normal layout, whose content regions are cached independently.
func composerCacheUI(u UIState) (UIState, bool) {
	if u.cardUI.selected != "" || u.Review != nil && u.Review.Open || u.Picker != nil || u.Sheet != nil || u.Transcript != nil || len(u.MenuOptions) != 0 || strings.HasPrefix(u.Input, "/") {
		return UIState{}, false
	}
	u.Input, u.Cursor, u.Now = "", 0, time.Time{}
	u.Viewer, u.Parent, u.cache, u.index, u.collect = viewer.PanelSnapshot{}, nil, nil, nil, nil
	return u, true
}

type frameClock struct{ second, tick int64 }

func renderClock(u UIState) frameClock {
	clock := frameClock{second: u.Now.Unix()}
	if !u.Theme.Still {
		clock.tick = u.Now.UnixMilli() / 120
	}
	return clock
}

func (c *bodyCache) inputFrame(s Snapshot, u UIState, width, height int) (Frame, bool) {
	v := &c.rendered
	key := renderProjection(s, u)
	ui, ok := composerCacheUI(u)
	if !ok || !key.reusable() || !v.valid || key != v.key || width != v.width || height != v.height || renderClock(u) != v.clock || !reflect.DeepEqual(ui, v.ui) {
		return Frame{}, false
	}
	l := makeLayout(width, height)
	if height < 16 {
		return Frame{}, false
	}
	input, cy, cx, overflow, _ := composer(s, u, l)
	if len(input) != v.inputRows || overflow != v.overflow {
		return Frame{}, false
	}
	f := v.frame
	f.Lines = append([]string(nil), f.Lines...)
	for i, row := range input {
		f.Lines[v.inputStart+i] = row.clip(l.width).paint(u.Theme)
	}
	f.CursorY, f.CursorX = v.inputStart+cy, max(0, cx)
	return f, true
}

func (c *bodyCache) rememberFrame(s Snapshot, u UIState, width, height int, f Frame, start, inputRows, overflow int) {
	ui, ok := composerCacheUI(u)
	// Remember the displayed text, not the caller's mutable review pointer.
	// A changed count must invalidate both the header and its click target.
	if ok && ui.Review != nil && ui.Review != emptyReview {
		ui.Review = &reviewView{Badge: ui.Review.Badge}
	}
	c.rendered = frameCache{key: renderProjection(s, u), ui: ui, width: width, height: height, clock: renderClock(u), frame: f, inputStart: start, inputRows: inputRows, overflow: overflow, valid: ok && height >= 16}
}

func (c *bodyCache) begin(width int, ascii bool) {
	if c.entries == nil {
		c.entries = map[bodyKey]cachedBody{}
	}
	if c.width != width || c.ascii != ascii {
		for key, value := range c.entries {
			c.bodyChipCardBytes -= value.capacityBytes
			value.rows, value.laidOut, value.capacityBytes = nil, false, 0
			c.entries[key] = value
		}
		c.width, c.ascii = width, ascii
	}
	c.frame++
}
func (c *bodyCache) get(e Entry, width int, t Theme) []bodyLine {
	k := bodyKey{e.Role, e.Text, e.PeerID, e.PeerKind, e.Code, e.Clipped, e.UnsafeLinks}
	value, ok := c.entries[k]
	updated := false
	if e.Role == "agent" {
		if !ok {
			value.markdown = parseMarkdownEntry(e)
		}
		if !value.laidOut || value.plain != t.Plain || value.noColor != t.NoColor {
			value.rows = value.markdown.layout(width, t, e.Clipped)
			updated = true
			value.plain, value.noColor = t.Plain, t.NoColor
		}
	} else if !value.laidOut {
		value.rows = entryBody(e, width, t)
		updated = true
	}
	if c.measureMemory && updated {
		capacity := bodyRowBytes(value.rows)
		c.bodyChipCardBytes += capacity - value.capacityBytes
		value.capacityBytes = capacity
	}
	value.laidOut = true
	value.seen = c.frame
	c.entries[k] = value
	return value.rows
}
func (c *bodyCache) draftRows(e Entry, width int, t Theme) []bodyLine {
	k := draftKey{text: e.Text, width: width, plain: t.Plain, noColor: t.NoColor, ascii: t.ASCII, clipped: e.Clipped, unsafeLinks: e.UnsafeLinks}
	if c.draft.key != k {
		c.draft = cachedDraft{key: k, rows: entryBody(e, width, t)}
	}
	return c.draft.rows
}
func (c *bodyCache) end() {
	for key, value := range c.entries {
		if value.seen != c.frame {
			c.bodyChipCardBytes -= value.capacityBytes
			delete(c.entries, key)
		}
	}
	for key, value := range c.chips {
		if value.seen != c.frame {
			c.bodyChipCardBytes -= value.capacityBytes
			delete(c.chips, key)
		}
	}
}

func mapsClone(m map[string]string) map[string]string { return maps.Clone(m) }
func mapsEqual(a, b map[string]string) bool           { return maps.Equal(a, b) }

func (c *bodyCache) workCards(s Snapshot, u UIState) ([]workCard, []workBead) {
	k := renderProjection(s, u)
	if c.work == nil || !k.reusable() || c.workKey != k || !mapsEqual(c.names, u.displayNames) || !mapsEqual(c.routeMarks, u.displayRouteMarks) {
		c.work = newWorkCardIndex(s, u.Viewer, u.Now, u.displayNames, u.displayRouteMarks)
		c.names = mapsClone(u.displayNames)
		c.routeMarks = mapsClone(u.displayRouteMarks)
		c.workKey, c.workSecond = k, u.Now.Unix()
		c.cards, c.beads = c.work.cards, c.work.beads
	} else if c.workSecond != u.Now.Unix() {
		c.cards, c.beads = c.work.snapshot(u.Now)
		c.workSecond = u.Now.Unix()
	}
	return c.cards, c.beads
}
