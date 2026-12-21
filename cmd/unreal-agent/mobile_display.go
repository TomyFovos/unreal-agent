//go:build linux || darwin

package main

import (
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"unicode"
	"unicode/utf8"
)

// mobileDisplay is the part of display.json the orchestration cards use.
type mobileDisplay struct {
	ModelNames map[string]string
	RouteMarks map[string]string
}

type mobileDisplayConfig struct {
	Version         int
	ModelNames      map[string]string
	WorkPaneColumns int
	ChatColumns     int
	GapColumns      *int
	Auto            string
	RouteMarks      map[string]string
}

const mobileMaxDisplayNameRunes = 32

// mobileLoadDisplay reads the session's display.json fresh. An empty path or
// a missing or invalid file gives an empty display, as the TUI's loadDisplay
// does.
func mobileLoadDisplay(path string) mobileDisplay {
	if path == "" {
		return mobileDisplay{}
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return mobileDisplay{}
	}
	if err != nil {
		return mobileDisplay{}
	}
	var config mobileDisplayConfig
	if err := json.Unmarshal(data, &config, json.RejectUnknownMembers(true)); err != nil {
		return mobileDisplay{}
	}
	if !mobileDisplayValid(config) {
		return mobileDisplay{}
	}
	return mobileDisplay{ModelNames: config.ModelNames, RouteMarks: config.RouteMarks}
}

func mobileDisplayValidName(name string) bool {
	if name == "" || utf8.RuneCountInString(name) > mobileMaxDisplayNameRunes {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func mobileDisplayValid(config mobileDisplayConfig) bool {
	if config.WorkPaneColumns != 0 && (config.WorkPaneColumns < 24 || config.WorkPaneColumns > 200) {
		return false
	}
	if config.ChatColumns != 0 && (config.ChatColumns < 60 || config.ChatColumns > 400) {
		return false
	}
	if config.GapColumns != nil && (*config.GapColumns < 0 || *config.GapColumns > 200) {
		return false
	}
	switch config.Auto {
	case "", "chat", "gap", "work":
	default:
		return false
	}
	hasNew := config.ChatColumns != 0 || config.GapColumns != nil || (config.Auto != "" && config.Auto != "gap") || len(config.RouteMarks) > 0
	switch config.Version {
	case 1:
		if hasNew {
			return false
		}
	case 2:
	default:
		return false
	}
	for model, name := range config.ModelNames {
		if model == "" || !mobileDisplayValidName(name) {
			return false
		}
	}
	for provider, mark := range config.RouteMarks {
		if provider == "" || !mobileDisplayValidName(mark) {
			return false
		}
	}
	return true
}
