package tui

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"uuid"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

// reviewView contains only the data needed for one frame. The event loop
// owns the editor and keeps it separate from the ordinary message draft.
type reviewView struct {
	Badge             string
	Open, List        bool
	Title, Body       string
	Options           []string
	Selection, Offset int
	Input             *Editor
	page              *reviewPage
}

// Reuse the empty view on idle frames so the input cache stays hot.
var emptyReview = &reviewView{}

type questionDraft struct {
	question       host.Question
	body           string
	choices        []string
	input          Editor
	choice, offset int
	sent, live     bool
}

type reviewItem struct {
	question  *questionDraft
	operation permission.Pending
}

type reviewState struct {
	generation string
	lostFocus  bool // consume a stray Enter after remote dismissal
	drafts     map[string]*questionDraft
	items      []reviewItem
	list       bool
	index      int
	active     *questionDraft
	page       reviewPage
	// Returning from an execution prompt must not drop a settings menu.
	previous      *Picker
	previousSheet *Sheet
	positions     map[permission.Pending]int
}

func (r *reviewState) clear() {
	for _, d := range r.drafts {
		d.input.Clear()
	}
	*r = reviewState{}
}

func (r *reviewState) close() {
	r.active = nil
	r.page = reviewPage{}
	r.list = false
}

func (r *reviewState) open() bool { return r.active != nil || r.list }

// Scope is part of the key. A new target always starts at "allow once".
func (r *reviewState) rememberPermission(p *Picker) {
	if p == nil || p.Kind != "permission-once" || p.permissionSelection == nil {
		return
	}
	op := p.permissionSelection.operation
	if p.Selection == 0 {
		delete(r.positions, op)
		return
	}
	if r.positions == nil {
		r.positions = make(map[permission.Pending]int)
	}
	r.positions[op] = p.Selection
}

func (r *reviewState) approval(s Snapshot, op permission.Pending) *Picker {
	p := operationPermissionConfirmation(s, op)
	p.Selection = r.positions[op]
	return p
}

func (r *reviewState) choose(i int, s Snapshot, u *UIState) {
	if i < 0 || i >= len(r.items) {
		return
	}
	item := r.items[i]
	r.index = i
	r.close()
	if item.question != nil {
		r.active = item.question
		return
	}
	// Always use the current control snapshot, never the list row as authority.
	if slices.Contains(s.Permissions.Pending, item.operation) && s.Running && !s.Permissions.Stopped {
		r.previous, r.previousSheet = u.Picker, u.Sheet
		// File completion owns its picker. It cancels the search when
		// interrupted and rebuilds from the unchanged draft on return.
		if r.previous != nil && r.previous.Kind == "file" {
			r.previous = nil
		}
		u.Sheet = nil
		u.Picker = r.approval(s, item.operation)
	}
}

func (r *reviewState) reopen(s Snapshot, u *UIState) {
	if len(r.items) > 1 {
		r.list = true
		r.index = min(r.index, len(r.items)-1)
		return
	}
	r.choose(0, s, u)
}

// Closing a question does not answer it. Keep its editor until the Host
// confirms this particular ID has left the outstanding set.
func (r *reviewState) sync(s Snapshot, u *UIState, idle bool) {
	if r.generation != s.Generation {
		lost := r.open()
		r.clear()
		r.lostFocus = lost
		r.generation = s.Generation
	}
	if (r.previous != nil || r.previousSheet != nil) && u.Picker == nil {
		u.Sheet, r.previousSheet = r.previousSheet, nil
		u.Picker, r.previous = r.previous, nil
		idle = false
	}
	u.Review = nil
	for op := range r.positions {
		if !s.Permissions.Enabled || s.Permissions.Stopped || !slices.Contains(s.Permissions.Pending, op) {
			delete(r.positions, op)
		}
	}
	if len(s.Questions) == 0 && len(s.Permissions.Pending) == 0 && len(r.items) == 0 && len(r.drafts) == 0 {
		if s.QuestionsSupported {
			u.Review = emptyReview
		}
		return
	}
	wasEmpty := len(r.items) == 0
	items := make([]reviewItem, 0, len(s.Questions)+len(s.Permissions.Pending))
	// Mark live IDs once instead of scanning every question for every draft.
	for _, q := range s.Questions {
		if q.ID == "" || q.Text == "" {
			continue
		}
		if r.drafts == nil {
			r.drafts = make(map[string]*questionDraft)
		}
		d := r.drafts[q.ID]
		if d != nil && d.question.Text != q.Text {
			if r.active == d {
				r.lostFocus = true
				r.close()
			}
			d.input.Clear()
			d = nil
			idle = false
		}
		if d == nil {
			body, choices := questionOptions(SafeText(q.Text))
			if len(choices) > 0 {
				choices = append(choices, "別の回答を入力")
			}
			d = &questionDraft{question: q, body: body, choices: choices}
			r.drafts[q.ID] = d
		}
		d.live = true
		if !d.sent {
			items = append(items, reviewItem{question: d})
		}
	}
	for id, d := range r.drafts {
		if !d.live {
			if r.active == d {
				r.lostFocus = true
				r.close()
				idle = false
			}
			d.input.Clear()
			delete(r.drafts, id)
		}
		d.live = false
	}
	questions := len(items)
	if s.Permissions.Enabled && !s.Permissions.Stopped {
		for _, op := range s.Permissions.Pending {
			items = append(items, reviewItem{operation: op})
		}
	}
	if !r.list && !slices.Equal(r.items, items) {
		r.index = 0
	} else if r.list && !slices.Equal(r.items, items) {
		// A changed row must never inherit an Enter meant for its predecessor.
		old := r.items[r.index]
		if i := slices.Index(items, old); i >= 0 {
			r.index = i
		} else {
			r.lostFocus = true
			r.close()
			idle = false
		}
	}
	r.items = items
	if !s.Running {
		r.close()
		return
	}
	// Only the first arrival in an empty queue can take focus. Closing
	// one request must not immediately put a different one under Enter.
	if wasEmpty && len(items) > 0 && idle && !r.lostFocus && !r.open() && s.Connected {
		if questions == 0 {
			r.choose(0, s, u)
		} else {
			r.reopen(s, u)
		}
	}
	view := &reviewView{}
	u.Review = view
	if len(items) == 0 {
		return
	}
	kind := "! 要確認"
	if questions == 0 {
		kind = "? 承認待ち"
	} else if questions < len(items) {
		kind = "! 確認待ち"
	}
	view.Badge = fmt.Sprintf("%s %d件  F8", kind, len(items))
	if r.list {
		view.Open, view.List, view.Selection = true, true, r.index
		view.Title = fmt.Sprintf("確認待ち %d件", len(items))
		for _, item := range items {
			label := ""
			if d := item.question; d != nil {
				label = "要確認   " + firstLine(d.body)
			} else {
				label = "操作の承認   " + SafeText(item.operation.Tool) + "  " + firstLine(item.operation.Scope)
			}
			view.Options = append(view.Options, label)
		}
	} else if d := r.active; d != nil {
		view.Open = true
		view.Title, view.Body = "!  要確認", d.body
		view.page = &r.page
		view.Options, view.Selection, view.Offset = d.choices, d.choice, d.offset
		if d.free() {
			view.Input = &d.input
		}
	}
}

func (d *questionDraft) free() bool { return len(d.choices) == 0 || d.choice == len(d.choices)-1 }

func (d *questionDraft) answer() *inbox.Input {
	var text string
	if d.free() {
		text = d.input.Expanded()
	} else {
		text = strings.TrimSpace(strings.TrimSuffix(d.choices[d.choice], "（推奨）"))
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}
	// Quote the question so a short answer still has context when several
	// decisions are pending. Never route the answer into slash commands.
	payload, _ := json.Marshal(fmt.Sprintf("質問（引用） %q への回答\n%s", firstLine(d.body), text))
	return &inbox.Input{ID: inbox.ID(uuid.New().String()), Kind: inbox.InputExternal, AnswerTo: d.question.ID, Payload: payload}
}

// Only the modal owns keys while open. Neither a mouse press nor closing
// a modal can grant a permission, submit a response or activate a link.
func (r *reviewState) key(s Snapshot, u *UIState, f Frame, k Key) (bool, *inbox.Input) {
	// A question can disappear while Enter is in transit. Do not
	// submit the ordinary draft or accept the menu underneath it.
	if r.lostFocus {
		r.lostFocus = false
		if k.Name == "enter" && !k.Paste {
			return true, nil
		}
	}
	kind, index := "", 0
	if k.Name == "workclick" && !k.Paste && f.ReviewHit != nil {
		kind, index = f.ReviewHit(k.MouseX, k.MouseY)
	}
	toggle := !k.Paste && (k.Name == "review" || kind == "badge")
	if !r.open() && !toggle {
		return false, nil
	}
	if r.generation != s.Generation || !s.Running || u.Busy || !s.Connected {
		if k.Name == "escape" || toggle {
			r.close()
		}
		return true, nil
	}
	if toggle {
		if r.open() {
			r.close()
		} else if u.Picker != nil && u.Picker.Kind == "permission-once" {
			r.rememberPermission(u.Picker)
			u.Picker = u.Picker.back
		} else if u.Picker == nil || u.Picker.permissionSelection == nil {
			r.reopen(s, u)
		}
		return true, nil
	}
	if !k.Paste && (k.Name == "escape" || kind == "outside" || kind == "close") {
		r.close()
		return true, nil
	}
	d := r.active
	if d != nil && !slices.ContainsFunc(s.Questions, func(q host.Question) bool { return q.ID == d.question.ID && q.Text == d.question.Text }) {
		r.close()
		return true, nil
	}
	if k.Paste {
		if d != nil && d.free() {
			k.Text = strings.ReplaceAll(strings.ReplaceAll(k.Text, "\r\n", "\n"), "\r", "\n")
			d.input.Apply(k)
		}
		return true, nil
	}
	if d != nil && (k.Name == "pageup" || k.Name == "pagedown" || k.Name == "wheelup" || k.Name == "wheeldown") {
		step := max(1, f.ReviewBodyHeight)
		if k.Name == "wheelup" || k.Name == "wheeldown" {
			step = min(step, 3)
		}
		if k.Name == "pageup" || k.Name == "wheelup" {
			step = -step
		}
		d.offset = min(f.ReviewMaxOffset, max(0, min(d.offset, f.ReviewMaxOffset)+step))
		return true, nil
	}
	selection, count := &r.index, len(r.items)
	if d != nil {
		selection, count = &d.choice, len(d.choices)
	}
	switch k.Name {
	case "workclick":
		if kind == "option" && index >= 0 && index < count {
			*selection = index
			if r.list {
				r.choose(index, s, u)
			}
		}
	case "up":
		*selection = max(0, *selection-1)
	case "down", "tab":
		*selection = max(0, min(count-1, *selection+1))
	case "enter":
		if r.list {
			r.choose(r.index, s, u)
			return true, nil
		}
		if !k.CtrlEnter {
			if d.free() {
				d.input.Apply(Key{Text: "\n"})
			}
			return true, nil
		}
		if in := d.answer(); in != nil {
			r.close()
			return true, in
		}
	default:
		if d != nil && d.free() {
			d.input.Apply(k)
		}
	}
	return true, nil
}
