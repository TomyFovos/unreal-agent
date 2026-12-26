package tui

import (
	"regexp"
	"strings"
	"testing"
)

var loremRun = regexp.MustCompile(`lorem( lorem)*`)

// Chat keeps an 84-column reading measure with a separate two-cell gutter.
// Narrow terminals use the available space. Split follows its own settings.
func TestChatViewCentersReadingColumn(t *testing.T) {
	widest := func(view ViewMode, width int) int {
		s, u := orchestrationFixture()
		s.Progress = nil
		s.Entries = []Entry{{Role: "agent", Text: strings.Repeat("lorem ", 120)}}
		u.View = view
		f := RenderFrame(s, u, width, 48)
		most := 0
		for _, row := range f.Lines {
			for _, run := range loremRun.FindAllString(row, -1) {
				most = max(most, len(run))
			}
		}
		return most
	}
	if got := widest(ViewChat, 200); got != 83 {
		t.Fatalf("Chat at 200 columns wraps at %d columns", got)
	}
	if got := widest(ViewChat, 80); got != 77 {
		t.Fatalf("Chat at 80 columns overflows to %d columns", got)
	}
	// The new default gives Split chat 116 of 199 at width 200, so the
	// widest run can reach ~116 (was capped at 100 before).
	if got := widest(ViewSplit, 200); got > 120 || got < 108 {
		t.Fatalf("Split at 200 columns lost its reading width: %d columns", got)
	}
}
