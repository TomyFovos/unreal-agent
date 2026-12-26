package tui

import (
	"path/filepath"
	"strconv"
	"strings"
)

type draftFiles struct {
	paths   []string
	pending map[string]bool
	failed  bool
}

func (d *draftFiles) receive(msg desktopMessage) {
	switch msg.Type {
	case "uploading":
		if d.pending == nil {
			d.pending = make(map[string]bool)
		}
		d.pending[msg.ID] = true
	case "attached", "transfer-error":
		if !d.pending[msg.ID] {
			return
		}
		delete(d.pending, msg.ID)
		if msg.Type == "attached" && validAttachment(msg.ID, msg.Value) {
			d.paths = append(d.paths, msg.Value)
		} else {
			d.failed = true
		}
	}
}

func (d *draftFiles) summary() string {
	var labels []string
	for _, p := range d.paths {
		labels = append(labels, filepath.Base(p))
	}
	if len(d.pending) > 0 {
		labels = append(labels, "転送中 "+strconv.Itoa(len(d.pending))+"件")
	}
	if len(labels) == 0 {
		return ""
	}
	return "添付  " + strings.Join(labels, "  ")
}
func (d *draftFiles) submit(text string) string {
	if len(d.paths) == 0 {
		return text
	}
	if text != "" {
		text += "\n"
	}
	// Quote each exact path, including spaces, for the main agent. No command
	// parser runs on the generated attachment text.
	text += "添付ファイル"
	for _, p := range d.paths {
		text += "\n" + strconv.Quote(p)
	}
	d.paths = nil
	return text
}

func (d *draftFiles) removeLast() bool {
	if len(d.paths) == 0 {
		return false
	}
	d.paths = d.paths[:len(d.paths)-1]
	return true
}
