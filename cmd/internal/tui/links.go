package tui

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
)

var webURLPattern = regexp.MustCompile("(?i)https?://[^\\s\\pZ<>\"`" + terminaltext.BareURLStops + "]+")

// webTextLine only annotates already visible text. Paths remain visible in
// plain/unsupported terminals, and insertion/selection never performs an action.
func webTextLine(text string, s style) line {
	l := textLine(text, s)
	if terminaltext.Clean(text) != text || !strings.Contains(strings.ToLower(text), "http") {
		return l
	}
	text = strings.ReplaceAll(text, "\t", "    ")
	glyphIndex, position := 0, 0
	for _, match := range webURLPattern.FindAllStringIndex(text, -1) {
		start, end := match[0], match[1]
		if start > 0 {
			if !webBoundary(text[:start]) {
				continue
			}
		}
		for end > start {
			r, n := utf8.DecodeLastRuneInString(text[start:end])
			if strings.ContainsRune(".,!?;", r) ||
				r == ')' && strings.Count(text[start:end], ")") > strings.Count(text[start:end], "(") ||
				r == ']' && strings.Count(text[start:end], "]") > strings.Count(text[start:end], "[") {
				end -= n
			} else {
				break
			}
		}
		target, ok := terminaltext.ParseURL(text[start:end])
		if !ok {
			continue
		}
		for glyphIndex < len(l) && position < start {
			position += len(l[glyphIndex].text)
			glyphIndex++
		}
		for glyphIndex < len(l) && position < end {
			next := position + len(l[glyphIndex].text)
			if next <= end {
				l[glyphIndex].link = target
			}
			position = next
			glyphIndex++
		}
	}
	return l
}

func webBoundary(prefix string) bool {
	r, _ := utf8.DecodeLastRuneInString(prefix)
	return terminaltext.WebBoundary(r)
}

// Hit ranges use one-based terminal coordinates and an exclusive right edge.
// They belong to the rendered frame, never to a mutable history/cache entry.
type linkHit struct {
	y, left, right int
	target         terminaltext.URL
}

func (f *Frame) recordLinks(y int, row line) {
	x := f.ConversationX + 1
	for _, g := range row {
		if x > f.ConversationX+f.ConversationWidth {
			break
		}
		next := x + g.width
		if g.width > 0 && !g.link.IsZero() && next <= f.ConversationX+f.ConversationWidth+1 {
			n := len(f.links)
			if n > 0 && f.links[n-1].y == y && f.links[n-1].right == x && f.links[n-1].target == g.link {
				f.links[n-1].right = next
			} else {
				f.links = append(f.links, linkHit{y, x, next, g.link})
			}
		}
		x = next
	}
}

func (u UIState) linkClick(f Frame, key Key) string {
	if key.Name != "workclick" || key.Paste || f.View == ViewOrchestration || f.HideCursor || u.Picker != nil || u.Sheet != nil || u.analysis != nil || u.Secret || len(u.MenuOptions) != 0 {
		return ""
	}
	for _, hit := range f.links {
		if hit.y == key.MouseY && key.MouseX >= hit.left && key.MouseX < hit.right {
			return hit.target.Target()
		}
	}
	return ""
}

func clearLinks(l line) {
	for i := range l {
		l[i].link = terminaltext.URL{}
	}
}
