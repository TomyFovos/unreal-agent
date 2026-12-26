package markdown

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
)

// InlineKind is the meaning of a span within one line of Markdown.
type InlineKind uint8

const (
	InlineText InlineKind = iota
	InlineEmphasis
	InlineStrong
	InlineStrongEmphasis
	InlineStrike
	InlineCode
	InlineLink
	InlineImage
	InlineAutoLink
)

// Inline stores visible Text for text, code and autolinks. Container spans
// have Children instead. Target is the destination text, not a terminal URL;
// the renderer still needs terminaltext.ParseURL before emitting OSC 8.
// Marker records the original backtick run for code.
type Inline struct {
	Kind     InlineKind
	Text     string
	Target   string
	Marker   string
	Children []Inline
}

// Each supported delimiter has its own stack top. Closing one discards the
// intervening unmatched candidates without rescanning or dropping their text.
type inlineDelimiter uint8

const (
	inlineStar inlineDelimiter = iota
	inlineDoubleStar
	inlineTripleStar
	inlineUnderscore
	inlineDoubleUnderscore
	inlineTripleUnderscore
	inlineTildes
	inlineBracket
	inlineDelimiterCount
)

type inlineOpener struct {
	delimiter inlineDelimiter
	node      int
	previous  int // 1-based stack position; 0 means none
	image     bool
}

type inlineParser struct {
	line         string
	start        int // start of pending literal text
	nodes        []Inline
	openers      []inlineOpener
	top          [inlineDelimiterCount]int
	ticks        map[int][]int // backtick run length -> raw positions
	destinations destinationIndex
	preview      *previewLine
	ticksAt      int  // Preview indexes only up to the next requested matching run.
	lastOpen     bool // Preview counterpart of the most recent node being an opener.
}

// parseInline expects a single line of already cleaned display text.
func parseInline(line string) []Inline {
	return scanInline(line, false)
}

// Unsupported indented code stays literal, but still recognizes bare URLs in
// prose for compatibility. In particular, do not link inside backticks.
func scanInline(line string, literal bool) []Inline {
	p := inlineParser{line: line}
	for i := 0; i < len(line); {
		i = p.step(i, literal)
	}
	p.literal(len(line))
	return mergeInlineText(p.nodes)
}

// step consumes one token (or a byte of ordinary text) with the same inline
// recognition for the full body and for a width-limited Preview.
func (p *inlineParser) step(i int, literal bool) int {
	line := p.line
	switch c := line[i]; c {
	case '\\':
		if i+1 < len(line) && asciiPunctuation(line[i+1]) {
			if !literal {
				p.emit(i, i+2, Inline{Kind: InlineText, Text: line[i+1 : i+2]})
			}
			return i + 2
		}
	case '`':
		end := inlineRunEnd(line, i)
		if close := p.codeEnd(i, end); close >= 0 {
			if !literal {
				p.emit(i, close+end-i, Inline{Kind: InlineCode, Text: line[end:close], Marker: line[i:end]})
			}
			return close + end - i
		}
		return end
	case '*', '_', '~':
		if literal {
			break
		}
		end := inlineRunEnd(line, i)
		if delimiter, kind, ok := emphasisDelimiter(c, end-i); ok {
			before, _ := utf8.DecodeLastRuneInString(line[:i])
			after, _ := utf8.DecodeRuneInString(line[end:])
			closed := i > 0 && !unicode.IsSpace(before) && (c != '_' || !asciiAlnum(after)) &&
				p.closeEmphasis(delimiter, kind, i, end)
			if !closed && end < len(line) && !unicode.IsSpace(after) && (c != '_' || !asciiAlnum(before)) {
				p.open(delimiter, i, end)
			}
		}
		return end
	case '!', '[':
		if !literal && (c == '[' || i+1 < len(line) && line[i+1] == '[') {
			end := i + 1
			if c == '!' {
				end++
			}
			p.open(inlineBracket, i, end)
			return end
		}
	case ']':
		if top := p.top[inlineBracket]; top != 0 {
			if i+1 < len(line) && line[i+1] == '(' {
				if end := p.destinationEnd(i + 1); end > 0 {
					kind := InlineLink
					if p.openers[top-1].image {
						kind = InlineImage
					}
					target := ""
					if p.preview == nil {
						target = unescapeInlineTarget(line[i+2 : end])
					}
					p.close(top, i, end+1, kind, target)
					return end + 1
				}
			}
			p.top[inlineBracket] = p.openers[top-1].previous
			if p.preview != nil {
				p.preview.resolve(p.openers[top-1].node)
			}
		}
	case '<':
		if end := inlineAngleEnd(line, i); end > 0 {
			if text := line[i+1 : end-1]; p.preview == nil && !literal && webSchemeLen(text) != 0 {
				if _, ok := terminaltext.ParseURL(text); ok {
					p.emit(i, end, Inline{Kind: InlineAutoLink, Text: text, Target: text})
				}
			}
			return end
		}
	case 'h', 'H':
		if scheme := webSchemeLen(line[i:]); scheme != 0 && p.webBoundary(i) {
			if end, escaped := p.bareURLEnd(i, scheme); end > i {
				text := line[i:end]
				if p.preview == nil && !escaped {
					if _, ok := terminaltext.ParseURL(text); ok {
						p.emit(i, end, Inline{Kind: InlineAutoLink, Text: text, Target: text})
					}
				}
				// Leave invalid candidates literal rather than rescanning their interior.
				return end
			}
		}
	}
	if p.preview != nil && line[i] >= utf8.RuneSelf {
		_, n := utf8.DecodeRuneInString(line[i:])
		return i + n
	}
	return i + 1
}

func (p *inlineParser) literal(end int) {
	if p.start < end {
		p.nodes = append(p.nodes, Inline{Kind: InlineText, Text: p.line[p.start:end]})
	}
}

func (p *inlineParser) emit(start, end int, node Inline) {
	if p.preview != nil {
		switch node.Kind {
		case InlineText: // An escape emits its second byte.
			p.preview.remove(start, start+1)
		case InlineCode:
			p.preview.remove(start, start+len(node.Marker))
			p.preview.remove(end-len(node.Marker), end)
		}
		p.start, p.lastOpen = end, false
		return
	}
	p.literal(start)
	p.nodes = append(p.nodes, node)
	p.start = end
}

func (p *inlineParser) open(delimiter inlineDelimiter, start, end int) {
	marker := p.line[start:end]
	node := 0
	if p.preview == nil {
		p.emit(start, end, Inline{Kind: InlineText, Text: marker})
		node = len(p.nodes) - 1
	} else {
		node = p.preview.open(start, end)
		p.start, p.lastOpen = end, true
	}
	p.openers = append(p.openers, inlineOpener{delimiter, node, p.top[delimiter], marker == "!["})
	p.top[delimiter] = len(p.openers)
}

func (p *inlineParser) close(top, start, end int, kind InlineKind, target string) {
	if p.preview != nil {
		n := p.openers[top-1].node
		p.preview.close(n, start, end, kind == InlineImage)
		p.start, p.lastOpen = end, false
	} else {
		p.literal(start)
		n := p.openers[top-1].node
		var children []Inline
		if n+1 < len(p.nodes) {
			children = mergeInlineText(append([]Inline(nil), p.nodes[n+1:]...))
		}
		p.nodes[n] = Inline{Kind: kind, Children: children, Target: target}
		clear(p.nodes[n+1:])
		p.nodes = p.nodes[:n+1]
		p.start = end
	}
	for i := len(p.openers); i >= top; i-- {
		o := p.openers[i-1]
		if p.preview != nil && i != top {
			p.preview.resolve(o.node)
		}
		if p.top[o.delimiter] == i {
			p.top[o.delimiter] = o.previous
		}
	}
	p.openers = p.openers[:top-1]
}

func (p *inlineParser) closeEmphasis(delimiter inlineDelimiter, kind InlineKind, start, end int) bool {
	top := p.top[delimiter]
	if kind == InlineStrongEmphasis {
		// A triple run can close one triple span, or two nested spans.
		// Prefer the innermost match and consume the closer in source order.
		single, double := p.top[delimiter-2], p.top[delimiter-1]
		if single != 0 && double != 0 && max(single, double) > top {
			if single > double {
				p.close(single, start, start+1, InlineEmphasis, "")
				p.close(double, start+1, end, InlineStrong, "")
			} else {
				p.close(double, start, start+2, InlineStrong, "")
				p.close(single, start+2, end, InlineEmphasis, "")
			}
			return true
		}
	}
	if top == 0 {
		return false
	}
	p.close(top, start, end, kind, "")
	return true
}

// Merge adjacent literal chunks once, including escapes and unclosed markers.
func mergeInlineText(nodes []Inline) []Inline {
	out := nodes[:0]
	for i := 0; i < len(nodes); {
		node := nodes[i]
		i++
		if node.Kind == InlineText && i < len(nodes) && nodes[i].Kind == InlineText {
			var text strings.Builder
			text.WriteString(node.Text)
			for i < len(nodes) && nodes[i].Kind == InlineText {
				text.WriteString(nodes[i].Text)
				i++
			}
			node.Text = text.String()
		}
		out = append(out, node)
	}
	clear(nodes[len(out):])
	return out
}

func emphasisDelimiter(c byte, n int) (inlineDelimiter, InlineKind, bool) {
	if c == '~' && n == 2 {
		return inlineTildes, InlineStrike, true
	}
	if c == '~' || n > 3 {
		return 0, 0, false
	}
	base := inlineStar
	if c == '_' {
		base = inlineUnderscore
	}
	return base + inlineDelimiter(n-1), InlineEmphasis + InlineKind(n-1), true
}

func inlineRunEnd(s string, i int) int {
	c := s[i]
	i++
	for i < len(s) && s[i] == c {
		i++
	}
	return i
}

func asciiPunctuation(c byte) bool {
	return '!' <= c && c <= '/' || ':' <= c && c <= '@' || '[' <= c && c <= '`' || '{' <= c && c <= '~'
}

func asciiAlnum(r rune) bool {
	return '0' <= r && r <= '9' || asciiLetter(r)
}

func asciiLetter(r rune) bool { return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' }

func (p *inlineParser) codeEnd(start, end int) int {
	n := end - start
	if p.ticks == nil {
		p.ticks = make(map[int][]int)
		p.ticksAt = end
	}
	positions := p.ticks[n]
	// The parser never moves backward. Forget runs it has already passed.
	for len(positions) != 0 && positions[0] < end {
		positions = positions[1:]
	}
	p.ticks[n] = positions
	for p.ticksAt = max(end, p.ticksAt); p.ticksAt < len(p.line) && (p.preview == nil || len(p.ticks[n]) == 0); {
		rest := p.line[p.ticksAt:]
		i := strings.IndexAny(rest, "`\n")
		if i < 0 || rest[i] == '\n' {
			if i < 0 {
				i = len(rest)
			}
			p.ticksAt += i
			break
		}
		i += p.ticksAt
		j := inlineRunEnd(p.line, i)
		p.ticks[j-i] = append(p.ticks[j-i], i)
		p.ticksAt = j
	}
	if positions := p.ticks[n]; len(positions) != 0 {
		return positions[0]
	}
	return -1
}

// Index balanced destinations once, lazily. An unmatched or complex candidate
// (for example a destination with a title) stays text, without repeated searches
// to the end of the line through unmatched or nested parentheses.
func (p *inlineParser) destinationEnd(start int) int {
	return p.destinations.end(p.line, start, p.preview != nil)
}

type destinationIndex struct {
	ends        map[int]int // opening parenthesis -> its closing parenthesis
	at, invalid int
	stack       []int
}

func (d *destinationIndex) end(line string, start int, preview bool) int {
	if d.ends == nil {
		d.ends = make(map[int]int)
		d.at, d.invalid = start, -1
	}
	// The body indexes the entire line once. The preview stops looking as
	// soon as this destination has been decided, and resumes only on demand.
	for d.at < len(line) && line[d.at] != '\n' && (!preview || d.ends[start] == 0 && start > d.invalid) {
		i := d.at
		d.at++
		switch line[i] {
		case '\\':
			if i+1 < len(line) && asciiPunctuation(line[i+1]) {
				d.at++
			}
		case '(':
			d.stack = append(d.stack, i)
		case ')':
			if n := len(d.stack); n > 0 {
				open := d.stack[n-1]
				d.stack = d.stack[:n-1]
				if open > d.invalid && line[open-1] == ']' {
					d.ends[open] = i
				}
			}
		case '<', '>', '"':
			d.invalid = i
		default:
			r, size := utf8.DecodeRuneInString(line[i:])
			if unicode.IsSpace(r) {
				d.invalid = i
			}
			d.at = i + size
		}
	}
	return d.ends[start]
}

func unescapeInlineTarget(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var text strings.Builder
	start := 0
	for i := 0; i+1 < len(s); i++ {
		if s[i] == '\\' && asciiPunctuation(s[i+1]) {
			text.WriteString(s[start:i])
			start = i + 1
			i++
		}
	}
	text.WriteString(s[start:])
	return text.String()
}

// Distinguish angle autolinks from literal tags. Outside quoted attributes, a
// following '<' starts its own candidate rather than extending a malformed tag.
func inlineAngleEnd(s string, i int) int {
	start := i + 1
	if webSchemeLen(s[start:]) != 0 {
		if n := strings.IndexAny(s[start:], "<>\n"); n >= 0 && s[start+n] == '>' {
			return start + n + 1
		}
		return 0
	}
	name := start
	if name < len(s) && s[name] == '/' {
		name++
	}
	if name == len(s) || !asciiLetter(rune(s[name])) {
		return 0
	}
	for name++; name < len(s) && (asciiAlnum(rune(s[name])) || s[name] == '-' || s[name] == ':'); name++ {
	}
	if name == len(s) || !strings.ContainsRune(" \t/>", rune(s[name])) {
		return 0
	}
	for j := name; j < len(s); j++ {
		switch c := s[j]; c {
		case '<', '\n':
			return 0
		case '>':
			return j + 1
		case '\'', '"':
			for j++; j < len(s) && s[j] != c && s[j] != '\n'; j++ {
			}
			if j == len(s) || s[j] == '\n' {
				return 0
			}
		}
	}
	return 0
}

func webSchemeLen(s string) int {
	for _, scheme := range [...]string{"https://", "http://"} {
		if len(s) >= len(scheme) && strings.EqualFold(s[:len(scheme)], scheme) {
			return len(scheme)
		}
	}
	return 0
}

func (p *inlineParser) webBoundary(i int) bool {
	if i == 0 {
		return true
	}
	if p.start == i {
		if p.preview != nil && p.lastOpen {
			return true
		}
		if n := len(p.openers); p.preview == nil && n > 0 && p.openers[n-1].node == len(p.nodes)-1 && p.nodes[len(p.nodes)-1].Kind == InlineText {
			return true // a Markdown opener has no visible glyph of its own
		}
	}
	r, _ := utf8.DecodeLastRuneInString(p.line[:i])
	return terminaltext.WebBoundary(r)
}

func (p *inlineParser) bareURLEnd(start, scheme int) (end int, escaped bool) {
	s := p.line
	end = start + scheme
	parens, brackets := 0, 0
scan:
	for end < len(s) {
		r, n := utf8.DecodeRuneInString(s[end:])
		if unicode.IsSpace(r) || strings.ContainsRune("<>\"`"+terminaltext.BareURLStops, r) {
			break
		}
		if r == '\\' {
			// Backslash is not valid in a terminal URL. Stop here so the
			// regular escape rule, not URL detection, interprets it.
			escaped = true
			break
		}
		switch r {
		case '(':
			parens++
		case ')':
			parens--
		case '[':
			brackets++
		case ']':
			// A URL used as a link label must not consume its closing bracket.
			if p.top[inlineBracket] != 0 && brackets == 0 {
				break scan
			}
			brackets--
		}
		end += n
	}
	for end > start+scheme {
		r, n := utf8.DecodeLastRuneInString(s[start:end])
		switch {
		case strings.ContainsRune(".,!?;", r):
		case r == ')' && parens < 0:
			parens++
		case r == ']' && brackets < 0:
			brackets++
		default:
			return p.trimURLMarkup(start+scheme, end), escaped
		}
		end -= n
	}
	return end, escaped
}

func (p *inlineParser) trimURLMarkup(start, end int) int {
	// Reserve only delimiter runs at a URL's edge for already-open emphasis.
	// Asterisks, underscores and tildes elsewhere can be valid URL characters.
	for end > start {
		c := p.line[end-1]
		if c != '*' && c != '_' && c != '~' {
			break
		}
		i := end - 1
		for i > start && p.line[i-1] == c {
			i--
		}
		delimiter, kind, ok := emphasisDelimiter(c, end-i)
		if !ok || i == start {
			break
		}
		if p.top[delimiter] == 0 && (kind != InlineStrongEmphasis || p.top[delimiter-1] == 0 || p.top[delimiter-2] == 0) {
			break
		}
		after, _ := utf8.DecodeRuneInString(p.line[end:])
		if c == '_' && asciiAlnum(after) {
			break
		}
		end = i
	}
	return end
}
