package tui

import (
	"io"
	"strconv"
	"strings"
)

// The terminal tab shows "[N]<Session>". OSC 0 sets the window title and the
// icon name, which some terminals show on the tab instead. XTWINOPS 22 and 23
// with 0 save and restore both on the terminal's title stack.
const (
	titleStart = "\x1b]0;"
	titleEnd   = "\x07"
	titlePush  = "\x1b[22;0t"
	titlePop   = "\x1b[23;0t"
)

// terminalTitle writes the tab title only when its text changes, and gives the
// terminal its own title back when the TUI leaves.
type terminalTitle struct {
	key  projectionKey
	sent string // the title written last; empty before the first
}

// windowTitle counts the main agent and every working child or grandchild,
// the working children the header and the child dock count.
func windowTitle(s Snapshot, u UIState) string {
	return "[" + strconv.Itoa(1+countChildren(s, u, true)) + "]" + strings.Join(strings.Fields(SafeText(string(s.ID))), " ")
}

func (t *terminalTitle) update(w io.Writer, s Snapshot, u UIState) error {
	// Every child's state is unknown while disconnected; keep the last count
	// rather than showing the main agent alone until the Session is read again.
	if !s.Connected {
		return nil
	}
	k := renderProjection(s, u)
	if k.reusable() && k == t.key {
		return nil
	}
	t.key = k
	u.index = nil
	if c := u.cache; c != nil && c.index != nil && k.reusable() && c.projection == k {
		u.index = c.index // the children this frame already projected
	}
	title := windowTitle(s, u)
	if title == t.sent {
		return nil
	}
	sequence := titleStart + title + titleEnd
	if t.sent == "" {
		sequence = titlePush + sequence
	}
	if _, err := io.WriteString(w, sequence); err != nil {
		return err
	}
	t.sent = title
	return nil
}

// restore writes only after a title was written. Terminals with a title stack
// (xterm, tmux, kitty, Ghostty and others) pop the title saved before ours.
// Windows Terminal has no stack and ignores the pop; the empty title before
// it returns the tab to the terminal's own title.
func (t *terminalTitle) restore(w io.Writer) error {
	if t == nil || t.sent == "" {
		return nil
	}
	if _, err := io.WriteString(w, titleStart+titleEnd+titlePop); err != nil {
		return err
	}
	t.key, t.sent = projectionKey{}, ""
	return nil
}
