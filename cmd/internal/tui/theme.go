package tui

import (
	"strconv"
	"strings"
)

// Theme controls only terminal presentation. Its zero value uses 16 colors.
type Theme struct {
	NoColor, Plain, ASCII, Still, Hyperlinks bool
	Depth                                    ColorDepth
}

type ColorDepth uint8

const (
	Color16 ColorDepth = iota
	Color256
	ColorTrue
)

func EnvironmentTheme(getenv func(string) string) Theme {
	locale := getenv("LC_ALL")
	if locale == "" {
		locale = getenv("LC_CTYPE")
	}
	if locale == "" {
		locale = getenv("LANG")
	}
	locale = strings.ToLower(locale)
	t := Theme{NoColor: getenv("NO_COLOR") != "", Plain: getenv("TERM") == "dumb" || getenv("UNREAL_AGENT_TUI_PLAIN") == "1", ASCII: getenv("UNREAL_AGENT_TUI_ASCII") == "1" || !strings.Contains(strings.ReplaceAll(locale, "-", ""), "utf8"), Still: getenv("UNREAL_AGENT_TUI_NO_ANIMATION") == "1"}
	switch getenv("COLORTERM") {
	case "truecolor", "24bit":
		t.Depth = ColorTrue
	default:
		if strings.Contains(getenv("TERM"), "256color") {
			t.Depth = Color256
		}
	}
	t.Hyperlinks = !t.Plain && hyperlinkTerminal(getenv)
	return t
}

// Conservative capability detection: an unknown terminal gets visible URLs
// without OSC. Multiplexers require passthrough support we do not assume.
func hyperlinkTerminal(getenv func(string) string) bool {
	term := getenv("TERM")
	if term == "" || term == "dumb" || term == "linux" || term == "vt100" ||
		strings.HasPrefix(term, "screen") || strings.HasPrefix(term, "tmux") || getenv("TMUX") != "" || getenv("STY") != "" {
		return false
	}
	switch getenv("TERM_PROGRAM") {
	case "iTerm.app", "WezTerm", "vscode", "ghostty":
		return true
	}
	if term == "xterm-kitty" || term == "foot" || term == "foot-extra" || getenv("WT_SESSION") != "" {
		return true
	}
	vte, err := strconv.Atoi(getenv("VTE_VERSION"))
	return err == nil && vte >= 5000
}

type style struct {
	bold, faint, reverse      bool
	italic, underline, strike bool
	fg, bg                    colorRole
}

type colorRole uint8

const (
	colorNone colorRole = iota
	colorDefault
	bandSession
	bandOK
	bandWarn
	bandBad
	bandNeutral
	chipColor
	chipBad
	cardColor
	cardAltColor
	youBlock
	badgeColor
	stateRun
	stateStall
	stateBad
	stateDone
	stateMain
	stateYou
	dimColor
	dividerColor
	selectionColor
	codeColor
	headerBand
	headerRule
	modalWarn
	modalBase
	modalFocus
	// Ten gray levels for the fractional tick of the cache gauge.
	gaugeEmpty
	gaugeFull = gaugeEmpty + 10
	// Presentation-only bit on foreground roles. Do not enlarge each
	// cached glyph by another machine word to mark a temporary overlay.
	modalDim colorRole = 1 << 7
)

type terminalColor struct {
	rgb           uint32
	indexed, ansi int
}
type roleColors struct{ fg, bg terminalColor }

// Keep separate semantic roles even when they share an ink. In 16-color
// terminals card surfaces inherit the background; compact labels use black.
var (
	lavender     = terminalColor{0xA78BFA, 141, 95}
	textInk      = terminalColor{0xEAEAEA, 255, 97}
	mutedInk     = terminalColor{0x8E8E8E, 245, 37}
	warningInk   = terminalColor{0xFDE047, 221, 93}
	errorInk     = terminalColor{0xF87171, 203, 91}
	labelSurface = terminalColor{0x1F1F1F, 234, 40}
	cardSurface  = terminalColor{0x1F1F1F, 234, 0}

	palette = map[colorRole]roleColors{
		headerBand:   {terminalColor{0xC6C6C6, 251, 37}, terminalColor{0x1E1E1E, 234, 40}},
		headerRule:   {fg: terminalColor{0x666666, 241, 37}},
		modalWarn:    {fg: terminalColor{0xF8C15B, 215, 93}},
		modalBase:    {terminalColor{0xC6C6C6, 251, 37}, terminalColor{0x201F20, 234, 40}},
		modalFocus:   {terminalColor{0xF5F5F5, 255, 97}, terminalColor{0x323135, 236, 100}},
		bandSession:  {lavender, labelSurface},
		bandOK:       {lavender, labelSurface},
		bandWarn:     {warningInk, labelSurface},
		bandBad:      {errorInk, labelSurface},
		bandNeutral:  {mutedInk, labelSurface},
		chipColor:    {textInk, labelSurface},
		chipBad:      {errorInk, labelSurface},
		cardColor:    {bg: cardSurface},
		cardAltColor: {bg: cardSurface},
		youBlock:     {bg: cardSurface},
		badgeColor:   {textInk, terminalColor{0x2E2E2E, 236, 100}},
		stateRun:     {fg: lavender},
		stateStall:   {fg: warningInk},
		stateBad:     {fg: errorInk},
		stateDone:    {fg: textInk},
		stateMain:    {fg: textInk},
		stateYou:     {fg: lavender},
		dimColor:     {fg: terminalColor{0x8E8E8E, 245, 0}},
		dividerColor: {fg: terminalColor{0x2E2E2E, 236, 0}},

		gaugeEmpty:     {fg: terminalColor{0x232323, 235, 90}},
		gaugeEmpty + 1: {fg: terminalColor{0x606060, 241, 37}},
		gaugeEmpty + 2: {fg: terminalColor{0x6A6A6A, 242, 37}},
		gaugeEmpty + 3: {fg: terminalColor{0x747474, 243, 37}},
		gaugeEmpty + 4: {fg: terminalColor{0x7E7E7E, 244, 37}},
		gaugeEmpty + 5: {fg: terminalColor{0x888888, 245, 37}},
		gaugeEmpty + 6: {fg: terminalColor{0x929292, 246, 37}},
		gaugeEmpty + 7: {fg: terminalColor{0x9C9C9C, 247, 37}},
		gaugeEmpty + 8: {fg: terminalColor{0xA6A6A6, 248, 37}},
		gaugeEmpty + 9: {fg: terminalColor{0xB0B0B0, 249, 37}},
		gaugeFull:      {fg: terminalColor{0xBABABA, 250, 37}},
		// The selection uses reverse video, including with NO_COLOR.
		selectionColor: {lavender, terminalColor{0x121212, 233, 40}},
	}
)

func visualStyle(role colorRole) style {
	s := style{fg: role}
	if palette[role].bg != (terminalColor{}) {
		s.bg = role
		if palette[role].fg == (terminalColor{}) {
			s.fg = colorDefault
		}
	}
	return s
}

var (
	normal         = style{}
	meta           = style{faint: true}
	strong         = style{bold: true}
	youStyle       = style{bold: true, fg: stateYou}
	agentStyle     = style{bold: true, fg: stateMain}
	liveStyle      = style{fg: stateMain}
	successStyle   = style{fg: stateDone}
	failureStyle   = style{bold: true, fg: stateBad}
	warningStyle   = style{bold: true, fg: stateStall}
	selectionStyle = style{reverse: true, fg: selectionColor, bg: selectionColor}
)

func (t Theme) sgr(s style) string {
	if t.Plain {
		return ""
	}
	if s.fg&modalDim != 0 {
		s.fg &^= modalDim
		return t.reviewBackdropSGR(s)
	}
	var codes []string
	if s.bold {
		codes = append(codes, "1")
	}
	if s.faint || !t.NoColor && t.Depth == Color16 && (s.fg == dimColor || s.fg == dividerColor) {
		codes = append(codes, "2")
	}
	if s.italic {
		codes = append(codes, "3")
	}
	if s.underline {
		codes = append(codes, "4")
	}
	if s.reverse {
		codes = append(codes, "7")
	}
	if s.strike {
		codes = append(codes, "9")
	}
	if !t.NoColor {
		if code := t.colorSGR(s.fg, false); code != "" {
			codes = append(codes, code)
		}
		if code := t.colorSGR(s.bg, true); code != "" {
			codes = append(codes, code)
		}
	}
	if len(codes) == 0 {
		return ""
	}
	return "\x1b[" + strings.Join(codes, ";") + "m"
}

func (t Theme) colorSGR(role colorRole, background bool) string {
	if role == colorNone {
		return ""
	}
	// Code uses the terminal's cyan foreground regardless of color depth.
	if role == codeColor {
		if background {
			return ""
		}
		return "36"
	}
	base := 38
	color := palette[role].fg
	if background {
		base = 48
		color = palette[role].bg
	}
	if role == colorDefault {
		return strconv.Itoa(base + 1)
	}
	if color == (terminalColor{}) {
		return ""
	}
	switch t.Depth {
	case ColorTrue:
		return strconv.Itoa(base) + ";2;" + strconv.Itoa(int(color.rgb>>16)) + ";" + strconv.Itoa(int(color.rgb>>8&255)) + ";" + strconv.Itoa(int(color.rgb&255))
	case Color256:
		return strconv.Itoa(base) + ";5;" + strconv.Itoa(color.indexed)
	default:
		if color.ansi != 0 {
			return strconv.Itoa(color.ansi)
		}
		return ""
	}
}

// roleLine builds only the requested section, including the visible fallback
// delimiters before the caller measures or clips it. It never pads a row.
func (t Theme) roleLine(text string, role colorRole) line {
	if t.NoColor || t.Plain {
		switch role {
		case bandSession, bandOK, bandWarn, bandBad, bandNeutral, chipColor, chipBad:
			text = "[" + text + "]"
		}
	}
	return textLine(t.chrome(text), visualStyle(role))
}

// chrome is for renderer-owned symbols, never user or tool text.
func (t Theme) chrome(text string) string {
	if !t.ASCII {
		return text
	}
	return strings.NewReplacer("▌", "|", "▁", ".", "▂", ":", "▃", "-", "▅", "=", "▇", "#", "█", "#", "░", "-", "●", "*", "◆", "*", "✓", "+", "✗", "x", "▸", ">").Replace(text)
}
func (t Theme) symbol(unicode, ascii string) string {
	if t.ASCII {
		return ascii
	}
	return unicode
}
func (t Theme) spinner(nowMillis int64) string {
	if t.Still {
		return t.symbol("▸", ">")
	}
	if t.ASCII {
		return []string{"|", "/", "-", "\\"}[(nowMillis/120)%4]
	}
	return []string{"⠁", "⠈", "⠐", "⠠", "⢀", "⡀", "⠄", "⠂"}[(nowMillis/120)%8]
}

func roleStyle(role string) style {
	switch role {
	case "you":
		return youStyle
	case "agent":
		return agentStyle
	case "error":
		return failureStyle
	case "host":
		return meta
	default:
		return strong
	}
}
