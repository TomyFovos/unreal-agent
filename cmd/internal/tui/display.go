package tui

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// displayConfig is the contents of display.json: short user-facing names
// for model IDs, plus the Split layout widths (chat / gap / work). It
// follows subagent-model.json's conventions (Go field-name JSON, whole-file
// write), but an unreadable file is never fatal: the cards fall back to raw
// model IDs and a save refuses to overwrite the user's hand edits.
//
// Version 1 is the historical file shape {Version, ModelNames,
// WorkPaneColumns} only. Version 2 adds ChatColumns, GapColumns, Auto and
// RouteMarks. A file is written as Version 1 while none of the new fields
// is set, so a 160526d-era binary reads it unchanged (and rejects Version 2
// files without touching them, because its version check fails).
type displayConfig struct {
	Version         int
	ModelNames      map[string]string
	WorkPaneColumns int
	ChatColumns     int               // 0 = unset (default share)
	GapColumns      *int              // nil = unset (default share); a pointer so 0 is a real setting
	Auto            string            // "" = gap; otherwise "chat", "gap" or "work"
	RouteMarks      map[string]string // provider ID -> mark shown before the card model name
	HideWorkHistory bool              `json:",omitzero"` // only the chat background rows, not the work pane
}

const maxDisplayNameRunes = 32

// Column ranges a user may set for each Split part. WorkPaneColumns and
// ChatColumns additionally accept 0 ("unset"); GapColumns is a pointer so
// unset (nil) differs from an explicit 0. Any other value makes the whole
// file invalid (the same treatment as a negative value).
const minWorkPaneColumns = 24
const maxWorkPaneColumns = 200
const minChatColumns = 60
const maxChatColumns = 400
const minGapColumns = 0
const maxGapColumns = 200

// splitSeparatorColumns is the fixed furniture between the three Split
// parts and outside them (3 beside the rail, 2 beside the text): it belongs
// to none of chat/gap/work, so screen = chat + gap + work + 5.
const splitSeparatorColumns = 5

func validWorkPaneColumns(w int) bool {
	return w == 0 || w >= minWorkPaneColumns && w <= maxWorkPaneColumns
}

func validChatColumns(w int) bool {
	return w == 0 || w >= minChatColumns && w <= maxChatColumns
}

func validGapColumns(w *int) bool {
	return w == nil || *w >= minGapColumns && *w <= maxGapColumns
}

// autoPart is the part that absorbs the leftover columns: "gap" unless the
// file says otherwise.
func (c displayConfig) autoPart() string {
	switch c.Auto {
	case "chat", "work":
		return c.Auto
	default:
		return "gap"
	}
}

// displayVersion is the on-disk version for a config: Version 1 while none
// of the new fields carries a setting, Version 2 once any does (a non-empty
// RouteMarks counts, like the Split fields did).
func displayVersion(c displayConfig) int {
	if c.ChatColumns == 0 && c.GapColumns == nil && (c.Auto == "" || c.Auto == "gap") && len(c.RouteMarks) == 0 && !c.HideWorkHistory {
		return 1
	}
	return 2
}

func splitVersion(c displayConfig) int { return displayVersion(c) }

// splitPartRange is the user-settable column range of a Split part.
func splitPartRange(kind string) (int, int) {
	switch kind {
	case "chat":
		return minChatColumns, maxChatColumns
	case "gap":
		return minGapColumns, maxGapColumns
	default:
		return minWorkPaneColumns, maxWorkPaneColumns
	}
}

func clampSplitPart(kind string, v int) int {
	lo, hi := splitPartRange(kind)
	return min(max(v, lo), hi)
}

// defaultSplitWidths is the unset Split layout for a screen: work takes
// 3/10 of the screen (at least 24), gap 1/10, and chat everything else
// including the 5 separator columns. On a narrow screen gap shrinks to 0
// before chat is allowed to drop below 60; below that the layout is shown
// as-is (chat stays at least 1).
func defaultSplitWidths(screen int) (chat, gap, work int) {
	screen = max(0, screen)
	work = max(minWorkPaneColumns, screen*3/10)
	if screen >= 119 {
		work = max(49, work)
	}
	gap = screen / 10
	chat = screen - splitSeparatorColumns - gap - work
	if chat < minChatColumns {
		take := min(gap, minChatColumns-chat)
		gap -= take
		chat += take
	}
	if chat < 1 {
		chat = 1
	}
	return chat, gap, work
}

// resolveSplitWidths turns a displayConfig into the actual chat/gap/work
// columns for a screen of the given width. A part that is neither set nor
// auto takes its default share; the auto part takes whatever is left. When
// the settings do not fit, gap is displayed as 0 first and chat is then
// shrunk (never below 60) to make room; if it still does not fit, the
// default layout is shown and fallback is true (the settings are kept).
func resolveSplitWidths(screen int, c displayConfig) (chat, gap, work int, fallback bool) {
	dChat, dGap, dWork := defaultSplitWidths(screen)
	if c.ChatColumns == 0 && c.GapColumns == nil && c.WorkPaneColumns == 0 {
		return dChat, dGap, dWork, false
	}
	rest := screen - splitSeparatorColumns
	// Unset parts take the default layout's own values (not the shares),
	// so an all-unset config resolves exactly to the default layout.
	cv, gv, wv := dChat, dGap, dWork
	if c.ChatColumns != 0 {
		cv = c.ChatColumns
	}
	if c.GapColumns != nil {
		gv = *c.GapColumns
	}
	if c.WorkPaneColumns != 0 {
		wv = c.WorkPaneColumns
	}
	auto := c.autoPart()
	var autoVal int
	switch auto {
	case "chat":
		autoVal = rest - gv - wv
		chat, gap, work = autoVal, gv, wv
	case "work":
		autoVal = rest - cv - gv
		chat, gap, work = cv, gv, autoVal
	default:
		autoVal = rest - cv - wv
		chat, gap, work = cv, autoVal, wv
	}
	fits := autoVal >= 0 && chat >= minChatColumns && work >= minWorkPaneColumns && gap >= 0
	if fits {
		return chat, gap, work, false
	}
	// Make room: zero the gap first, then shrink chat toward its 60 floor.
	if auto != "gap" && gap > 0 {
		autoVal += gap
		gap = 0
	}
	if auto != "chat" && chat > minChatColumns {
		need := 0
		switch auto {
		case "gap":
			need = -autoVal
		case "work":
			need = minWorkPaneColumns - autoVal
		}
		if need > 0 {
			take := min(chat-minChatColumns, need)
			chat -= take
			autoVal += take
		}
	}
	switch auto {
	case "chat":
		chat = autoVal
	case "work":
		work = autoVal
	default:
		gap = autoVal
	}
	if autoVal >= 0 && chat >= minChatColumns && work >= minWorkPaneColumns && gap >= 0 {
		return chat, gap, work, false
	}
	return dChat, dGap, dWork, true
}

// numericSplitConfig fixes one part at value columns. When that part was
// the auto one, the auto role moves on: to gap, or to chat when the gap
// itself was fixed (the gap is the default auto, so it cannot stay).
func numericSplitConfig(c displayConfig, kind string, value int) displayConfig {
	next := c.clone()
	switch kind {
	case "chat":
		next.ChatColumns = value
	case "gap":
		v := value
		next.GapColumns = &v
	case "work":
		next.WorkPaneColumns = value
	}
	if next.autoPart() == kind {
		if kind == "gap" {
			next.Auto = "chat"
		} else {
			next.Auto = ""
		}
	}
	next.Version = splitVersion(next)
	return next
}

func (c displayConfig) clone() displayConfig {
	next := c
	next.ModelNames = maps.Clone(c.ModelNames)
	next.RouteMarks = maps.Clone(c.RouteMarks)
	if c.GapColumns != nil {
		v := *c.GapColumns
		next.GapColumns = &v
	}
	return next
}

// displayState is the loaded display.json, or empty settings when the file
// is absent or invalid. invalid describes why the file was rejected, so
// /display can show it and a save can refuse to clobber it.
type displayState struct {
	config  displayConfig
	invalid string
}

func validDisplayName(name string) bool {
	if name == "" || utf8.RuneCountInString(name) > maxDisplayNameRunes {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func (c displayConfig) valid() bool {
	if !validWorkPaneColumns(c.WorkPaneColumns) || !validChatColumns(c.ChatColumns) || !validGapColumns(c.GapColumns) {
		return false
	}
	switch c.Auto {
	case "", "chat", "gap", "work":
	default:
		return false
	}
	hasNew := c.ChatColumns != 0 || c.GapColumns != nil || (c.Auto != "" && c.Auto != "gap") || len(c.RouteMarks) > 0 || c.HideWorkHistory
	switch c.Version {
	case 1:
		// The historical shape: none of the new fields may carry a setting.
		if hasNew {
			return false
		}
	case 2:
		// Version 2 accepts any combination above.
	default:
		return false
	}
	for model, name := range c.ModelNames {
		if model == "" || !validDisplayName(name) {
			return false
		}
	}
	for provider, mark := range c.RouteMarks {
		if provider == "" || !validDisplayName(mark) {
			return false
		}
	}
	return true
}

func loadDisplay(path string) displayState {
	if path == "" {
		return displayState{}
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return displayState{}
	}
	if err != nil {
		return displayState{invalid: err.Error()}
	}
	var c displayConfig
	if err := json.Unmarshal(data, &c, json.RejectUnknownMembers(true)); err != nil {
		return displayState{invalid: "invalid JSON: " + err.Error()}
	}
	if !c.valid() {
		return displayState{invalid: "invalid display settings"}
	}
	if c.ModelNames == nil {
		c.ModelNames = map[string]string{}
	}
	if c.RouteMarks == nil {
		c.RouteMarks = map[string]string{}
	}
	return displayState{config: c}
}

// name is the configured short name for a model ID, or "" when none is set.
func (d displayState) name(model string) string {
	return modelAlias(d.config.ModelNames, model)
}

// routeMark is the configured mark for a provider ID, or "" when none is set.
func (d displayState) routeMark(provider string) string {
	return d.config.RouteMarks[provider]
}

// saveDisplay writes the whole config to a temp file in the same directory,
// chmod 0600, then renames it over path (the subagent-model write shape).
func saveDisplay(path string, c displayConfig) error {
	c.Version = displayVersion(c)
	if c.ModelNames == nil {
		c.ModelNames = map[string]string{}
	}
	if c.RouteMarks == nil {
		c.RouteMarks = map[string]string{}
	}
	var data []byte
	var err error
	if c.Version == 1 {
		// Keep the historical shape byte for byte: a 160526d binary must
		// read this file (it rejects unknown members), so marshal only the
		// three original members.
		type configV1 struct {
			Version         int
			ModelNames      map[string]string
			WorkPaneColumns int
		}
		data, err = json.Marshal(configV1{c.Version, c.ModelNames, c.WorkPaneColumns})
	} else {
		data, err = json.Marshal(c)
	}
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".display-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// lines lists the model names and, for the Split layout, each part's
// setting, the columns it occupies on a screen of the given width, which
// part is auto, and whether the settings could not fit and the default
// layout is shown instead. Screen width 0 omits the live profile.
func (d displayState) lines(path string, screen int) []string {
	if path == "" {
		path = "(memory only)"
	}
	lines := []string{"display: " + path}
	if d.invalid != "" {
		lines = append(lines, "invalid: "+d.invalid)
		return lines
	}
	if len(d.config.ModelNames) == 0 {
		lines = append(lines, "(no model names set)")
	} else {
		models := slices.Sorted(maps.Keys(d.config.ModelNames))
		for _, model := range models {
			lines = append(lines, fmt.Sprintf("%s = %s", model, d.config.ModelNames[model]))
		}
	}
	if len(d.config.RouteMarks) == 0 {
		lines = append(lines, "(no route marks set)")
	} else {
		providers := slices.Sorted(maps.Keys(d.config.RouteMarks))
		for _, provider := range providers {
			lines = append(lines, fmt.Sprintf("route %s = %s", provider, d.config.RouteMarks[provider]))
		}
	}
	c := d.config
	auto := c.autoPart()
	setting := func(kind string) string {
		if kind == auto {
			return "auto"
		}
		switch kind {
		case "chat":
			if c.ChatColumns != 0 {
				return fmt.Sprint(c.ChatColumns)
			}
		case "gap":
			if c.GapColumns != nil {
				return fmt.Sprint(*c.GapColumns)
			}
		case "work":
			if c.WorkPaneColumns != 0 {
				return fmt.Sprint(c.WorkPaneColumns)
			}
		}
		return "default"
	}
	lines = append(lines, "chat = "+setting("chat"), "gap = "+setting("gap"), "work = "+setting("work"))
	width := "default"
	if c.WorkPaneColumns != 0 {
		width = fmt.Sprint(c.WorkPaneColumns)
	}
	lines = append(lines, "width = "+width)
	lines = append(lines, "auto = "+auto)
	if screen > 0 {
		chat, gap, work, fallback := resolveSplitWidths(screen, c)
		lines = append(lines, fmt.Sprintf("now (%d columns): chat=%d gap=%d work=%d", screen, chat, gap, work))
		if fallback {
			lines = append(lines, "settings do not fit this screen; showing the default layout")
		}
	}
	return lines
}

// setModelName applies /display name and persists the result. The in-hand
// settings are updated even when no file can be written, so the change
// lasts for this run; an invalid file on disk is never overwritten.
func (d *displayState) setModelName(path, model, name string) (string, error) {
	if d.invalid != "" {
		return "", fmt.Errorf("display.json が読めないので保存しません: %s", d.invalid)
	}
	next := d.config.clone()
	if next.ModelNames == nil {
		next.ModelNames = map[string]string{}
	}
	model = modelDisplayID(model)
	for key := range next.ModelNames {
		if modelDisplayID(key) == model {
			delete(next.ModelNames, key)
		}
	}
	if name != "" {
		next.ModelNames[model] = name
	}
	next.Version = splitVersion(next)
	d.config = next
	if path == "" {
		return "保存先が無いので保存しません", nil
	}
	if err := saveDisplay(path, next); err != nil {
		return "", err
	}
	return saveOK(model, name), nil
}

// persistSplitConfig swaps in next, then writes it unless there is no file.
// returns is the message to show the user.
func (d *displayState) persistSplitConfig(path string, next displayConfig) (string, error) {
	if d.invalid != "" {
		return "", fmt.Errorf("display.json が読めないので保存しません: %s", d.invalid)
	}
	next.Version = splitVersion(next)
	d.config = next
	if path == "" {
		return "保存先が無いので保存しません", nil
	}
	if err := saveDisplay(path, next); err != nil {
		return "", err
	}
	return "", nil
}

func splitSetMessage(kind string) string {
	switch kind {
	case "work":
		return "display width set: %d"
	default:
		return "display " + kind + " set: %d"
	}
}

// setSplitColumns fixes one part (chat/gap/work) at value columns and
// persists the result, with the same rules as setModelName.
func (d *displayState) setSplitColumns(path, kind string, value int) (string, error) {
	if d.invalid != "" {
		return "", fmt.Errorf("display.json が読めないので保存しません: %s", d.invalid)
	}
	next := numericSplitConfig(d.config, kind, value)
	returned, err := d.persistSplitConfig(path, next)
	if err != nil {
		return "", err
	}
	return firstNonEmpty(returned, fmt.Sprintf(splitSetMessage(kind), value)), nil
}

// setWorkPaneColumns applies /display width and persists the result. It is
// the work part under its historical name: 0 clears the setting (default).
func (d *displayState) setWorkPaneColumns(path string, columns int) (string, error) {
	if d.invalid != "" {
		return "", fmt.Errorf("display.json が読めないので保存しません: %s", d.invalid)
	}
	if columns == 0 {
		if _, err := d.setSplitDefault(path, "work"); err != nil {
			return "", err
		}
		return "display width set: default", nil
	}
	return d.setSplitColumns(path, "work", columns)
}

// setSplitDefault clears one part's number back to the default share (chat
// and work only — gap has no default verb). The auto role does not move.
func (d *displayState) setSplitDefault(path, kind string) (string, error) {
	if d.invalid != "" {
		return "", fmt.Errorf("display.json が読めないので保存しません: %s", d.invalid)
	}
	next := d.config.clone()
	switch kind {
	case "chat":
		next.ChatColumns = 0
	case "work":
		next.WorkPaneColumns = 0
	}
	returned, err := d.persistSplitConfig(path, next)
	if err != nil {
		return "", err
	}
	return firstNonEmpty(returned, "display "+kind+" set: default"), nil
}

// setSplitAuto makes kind the auto part. The part that held auto is fixed
// at its current actual columns so the screen does not move; when the
// current view is not Split those columns come from the default layout at
// the screen width.
func (d *displayState) setSplitAuto(path, kind string, screen int, split bool) (string, error) {
	if d.invalid != "" {
		return "", fmt.Errorf("display.json が読めないので保存しません: %s", d.invalid)
	}
	next := d.config.clone()
	if next.autoPart() != kind {
		var cw, gw, ww int
		if split {
			cw, gw, ww, _ = resolveSplitWidths(screen, next)
		} else {
			cw, gw, ww = defaultSplitWidths(screen)
		}
		old := next.autoPart()
		switch old {
		case "chat":
			next.ChatColumns = clampSplitPart("chat", cw)
		case "gap":
			v := clampSplitPart("gap", gw)
			next.GapColumns = &v
		case "work":
			next.WorkPaneColumns = clampSplitPart("work", ww)
		}
	}
	next.Auto = kind
	returned, err := d.persistSplitConfig(path, next)
	if err != nil {
		return "", err
	}
	return firstNonEmpty(returned, "display auto set: "+kind), nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func saveOK(model, name string) string {
	if name == "" {
		return "display name cleared for " + model
	}
	return "display name set: " + model + " = " + name
}

// setRouteMark applies /display route and persists the result, mirroring
// setModelName: the in-hand settings are updated even without a file, and
// an invalid file on disk is never overwritten.
func (d *displayState) setRouteMark(path, provider, mark string) (string, error) {
	if d.invalid != "" {
		return "", fmt.Errorf("display.json が読めないので保存しません: %s", d.invalid)
	}
	next := d.config.clone()
	if next.RouteMarks == nil {
		next.RouteMarks = map[string]string{}
	}
	if mark == "" {
		delete(next.RouteMarks, provider)
	} else {
		next.RouteMarks[provider] = mark
	}
	next.Version = displayVersion(next)
	d.config = next
	if path == "" {
		return "保存先が無いので保存しません", nil
	}
	if err := saveDisplay(path, next); err != nil {
		return "", err
	}
	return saveRouteOK(provider, mark), nil
}

func saveRouteOK(provider, mark string) string {
	if mark == "" {
		return "display route cleared for " + provider
	}
	return "display route set: " + provider + " = " + mark
}

// displayRouteErr validates the MARK word of /display route PROVIDER MARK:
// the same one-word, at-most-32-runes, no-control rule as a display name.
func displayRouteErr(mark string) string {
	if !validDisplayName(mark) {
		return "display route mark must be one word of at most 32 characters with no control characters"
	}
	if strings.ContainsFunc(mark, unicode.IsSpace) {
		return "display route mark must be one word (no spaces)"
	}
	return ""
}

// displayNameErr validates the NAME word of /display name MODEL NAME.
func displayNameErr(name string) string {
	if !validDisplayName(name) {
		return "display name must be one word of at most 32 characters with no control characters"
	}
	// Fields already split on whitespace, so a space here means the
	// command carried more than one word for NAME.
	if strings.ContainsFunc(name, unicode.IsSpace) {
		return "display name must be one word (no spaces)"
	}
	return ""
}
