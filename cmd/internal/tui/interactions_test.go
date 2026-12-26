package tui

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/rivo/uniseg"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// A small VT screen observer lets event-loop tests assert what remains visible,
// rather than treating old output bytes as the current screen. SGR and cursor
// visibility do not alter cells. CSI H/K implement the terminal's public rules.
type screenObserver struct {
	mu    sync.Mutex
	cells [40][512]string // include right-aligned fields up to the maximum layout width
	x, y  int
	raw   bytes.Buffer
}

func (s *screenObserver) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.raw.Write(p)
	data := string(p)
	for len(data) > 0 {
		if strings.HasPrefix(data, "\x1b[") {
			end := 2
			for end < len(data) && (data[end] < 0x40 || data[end] > 0x7e) {
				end++
			}
			if end >= len(data) {
				break
			}
			args, op := data[2:end], data[end]
			data = data[end+1:]
			switch op {
			case 'H':
				parts := strings.Split(args, ";")
				row, col := 1, 1
				if len(parts) > 0 && parts[0] != "" {
					row, _ = strconv.Atoi(parts[0])
				}
				if len(parts) > 1 {
					col, _ = strconv.Atoi(parts[1])
				}
				s.y = max(0, min(len(s.cells)-1, row-1))
				s.x = max(0, min(len(s.cells[s.y])-1, col-1))
			case 'K':
				clear(s.cells[s.y][s.x:])
			}
			continue
		}
		if strings.HasPrefix(data, "\x1b]") {
			// OSC (for example the clipboard): skip through BEL or ST.
			if end := strings.IndexAny(data, "\x07"); end >= 0 {
				data = data[end+1:]
			} else if end := strings.Index(data, "\x1b\\"); end >= 0 {
				data = data[end+2:]
			} else {
				break
			}
			continue
		}
		if strings.HasPrefix(data, "\x1b") {
			data = data[min(2, len(data)):] // other escapes carry no text
			continue
		}
		end := strings.IndexByte(data, 27)
		if end < 0 {
			end = len(data)
		}
		g := uniseg.NewGraphemes(data[:end])
		for g.Next() {
			if s.x < len(s.cells[s.y]) && s.x+g.Width() <= len(s.cells[s.y]) {
				s.cells[s.y][s.x] = g.Str()
				for n := 1; n < g.Width(); n++ {
					s.cells[s.y][s.x+n] = "\x00" // continuation cell, not a blank
				}
				s.x += g.Width()
			}
		}
		data = data[end:]
	}
	return len(p), nil
}
func (s *screenObserver) cursorX() int { s.mu.Lock(); defer s.mu.Unlock(); return s.x }
func (s *screenObserver) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var lines []string
	for i := range s.cells {
		var b strings.Builder
		for _, c := range s.cells[i][:] {
			if c == "\x00" {
				continue
			}
			if c == "" {
				b.WriteByte(' ')
			} else {
				b.WriteString(c)
			}
		}
		lines = append(lines, strings.TrimRight(b.String(), " "))
	}
	return strings.Join(lines, "\n")
}
func (s *screenObserver) rawText() string { s.mu.Lock(); defer s.mu.Unlock(); return s.raw.String() }

func TestLiveRunHelpCompletionScrollAndPastedUnknownCommand(t *testing.T) {
	f := newFake()
	f.view.History.Items = []host.HistoryItem{{Sequence: 1, Kind: sessionstore.ItemModelResponse, Data: sessionstore.ModelResponse{Response: llm.Response{Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Text: strings.Repeat("canonical line\n", 60) + "LATEST"}}}}}}}
	keys := make(chan Key, 64)
	out := &screenObserver{}
	done := make(chan error, 1)
	theme := Theme{Plain: true}
	go func() { done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &theme}) }()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "LATEST") })
	keys <- Key{Name: "pageup"}
	waitFor(t, func() bool {
		return strings.Contains(out.text(), "scrollback") && !strings.Contains(out.text(), "LATEST")
	})
	keys <- Key{Name: "pagedown"}
	waitFor(t, func() bool {
		return strings.Contains(out.text(), "LATEST") && !strings.Contains(out.text(), "scrollback")
	})
	keys <- Key{Text: "/help"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool {
		return strings.Contains(out.text(), "help") && strings.Contains(out.text(), "入力欄で / を押して検索")
	})
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return !strings.Contains(out.text(), "入力欄で / を押して検索") })
	f.mu.Lock()
	if len(f.inputs) != 0 {
		t.Fatal("closing help submitted input")
	}
	f.mu.Unlock()
	keys <- Key{Text: "/mo"}
	keys <- Key{Name: "tab"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "[ cmd ] › /model") && out.cursorX() == 16 })
	// Clear the completed command with existing editing keys, then feed fragmented paste.
	for i := 0; i < len("/model"); i++ {
		keys <- Key{Name: "backspace"}
	}
	var decoder Decoder
	for _, b := range []byte("\x1b[200~/something-unknown\n猫\x1b[201~") {
		for _, key := range decoder.Feed([]byte{b}) {
			keys <- key
		}
	}
	waitFor(t, func() bool { return strings.Contains(out.text(), "pasted: Enter submits") })
	if strings.Contains(out.text(), "[ cmd ] ›") {
		t.Fatal("pasted slash acquired command mode")
	}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.inputs) == 1 })
	f.mu.Lock()
	input := f.inputs[0]
	f.mu.Unlock()
	var value string
	if input.Kind != inbox.InputExternal || json.Unmarshal(input.Payload, &value) != nil || value != "/something-unknown\n猫" {
		t.Fatalf("unknown pasted command changed: %+v", input)
	}
}

type waitingClient struct {
	*fakeClient
	entered chan struct{}
}

func (c *waitingClient) Submit(ctx context.Context, _ session.ID, _ string, input inbox.Input) (host.Receipt, error) {
	c.mu.Lock()
	c.inputs = append(c.inputs, input)
	c.mu.Unlock()
	select {
	case c.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return host.Receipt{}, ctx.Err()
}
func TestLiveRunPendingCancelWaitingAndPersistentRetry(t *testing.T) {
	f := &waitingClient{fakeClient: newFake(), entered: make(chan struct{}, 2)}
	keys := make(chan Key, 16)
	out := &screenObserver{}
	done := make(chan error, 1)
	theme := Theme{Plain: true}
	go func() { done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &theme}) }()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}()
	waitFor(t, func() bool { return strings.Contains(out.text(), "入力待ち") })
	keys <- Key{Text: "outbox message"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool {
		return strings.Contains(out.text(), "送信中  outbox message") && strings.Contains(out.text(), "Ctrl+C 待機を中止")
	})
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "処理結果を待っています。") })
	keys <- Key{Name: "cancel"}
	waitFor(t, func() bool {
		return strings.Contains(out.text(), "待機を中止しました。") && !strings.Contains(out.text(), "^C stop session") && !strings.Contains(out.text(), "Ctrl+C 待機を中止")
	})
	f.mu.Lock()
	if len(f.inputs) != 1 || f.inputs[0].Kind != inbox.InputExternal {
		t.Fatal("cancel waiting stopped session")
	}
	first := f.inputs[0].ID
	f.mu.Unlock()
	keys <- Key{Text: "/retry"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.inputs) == 2 })
	f.mu.Lock()
	if f.inputs[1].ID != first {
		t.Fatal("canceled request retry changed ID")
	}
	f.mu.Unlock()
}

func TestLiveWarningsAndProviderHintsStayOutsideHistory(t *testing.T) {
	s, u := idleSnapshot(), childUI(5)
	u.Sheet = helpSheet(u.Theme, false)
	u.Input = strings.Repeat("line\n", 8)
	u.Cursor = len(u.Input)
	u.Notification = Notification{Kind: "error", Text: strings.Repeat("not confirmed: details ", 20), Hint: "/retry resends it with the same input ID"}
	s.Entries = []Entry{{Role: "error", Text: "credential file rejected", Code: "external_reauth_required"}, {Role: "error", Text: "writer is already owned", Code: "writer_owned"}}
	for _, size := range [][2]int{{80, 24}, {60, 20}, {44, 14}, {120, 30}} {
		f := RenderFrame(s, u, size[0], size[1])
		bounds(t, f, size[0], size[1])
		text := frameText(f)
		if !strings.Contains(text, "/retry resends") {
			t.Fatal("sheet hid retry: " + text)
		}
	}
	u.Sheet = nil
	u.Notification = Notification{}
	u.Input = ""
	u.Cursor = 0
	u.Viewer = viewer.PanelSnapshot{}
	text := frameText(RenderFrame(s, u, 100, 30))
	if !strings.Contains(text, "codex login") || !strings.Contains(text, "別の画面で使用中") || strings.Count(text, "✗") != 2 {
		t.Fatal("provider hints missing: " + text)
	}
}

func TestScreenObserverPreservesWideGraphemes(t *testing.T) {
	var screen screenObserver
	text := "◆ メイン 猫👩🏽‍💻é"
	if _, err := screen.Write([]byte("\x1b[1;1H" + text)); err != nil {
		t.Fatal(err)
	}
	if got := strings.SplitN(screen.text(), "\n", 2)[0]; got != text {
		t.Fatalf("visible wide text = %q, want %q", got, text)
	}
	if screen.cursorX() != uniseg.StringWidth(text) {
		t.Fatal("wide text changed terminal cursor width")
	}
}
