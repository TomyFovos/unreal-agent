//go:build linux || darwin

package main

import (
	"net/http"
	"strings"
	"unicode"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
)

// mobileCommandEntry is one row of GET /commands (3.3).
type mobileCommandEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// mobileCommandsReply is the body of GET /commands (3.3).
type mobileCommandsReply struct {
	Commands []mobileCommandEntry `json:"commands"`
}

// mobileCommandList is the list of 3.3, in order.
func mobileCommandList() []mobileCommandEntry {
	return []mobileCommandEntry{
		{Name: "/stop", Description: "止める（サブエージェント、メインエージェント、両方、セッション）"},
		{Name: "/resume", Description: "止まったセッションを再開する"},
		{Name: "/retry", Description: "送れたか分からない入力を、安全に送り直す"},
		{Name: "/model", Description: "接続先、モデル、推論の深さを選ぶ"},
		{Name: "/model refresh", Description: "ログインし直した接続先を探し直し、モデルの一覧を読み直す"},
		{Name: "/export", Description: "会話や応答を Markdown で共有する"},
		{Name: "/copy", Description: "会話や応答をコピーする"},
		{Name: "/permissions", Description: "権限（読むだけ、確認、Full Access）を選ぶ"},
	}
}

// mobileRoute splits a submitted line into a command or a chat line (4.2). A
// registered command comes back with its leading whitespace removed; a chat
// line comes back unchanged. Like the TUI, a registered command never becomes
// a chat input, even when the bridge cannot run it.
func mobileRoute(line string) (text string, command bool) {
	if text, registered := tui.SubmittedCommand(line); registered {
		return text, true
	}
	// Earlier mobile versions reserved /child-send. A stale client must not
	// forward a message intended for a child into the main conversation.
	trimmed := strings.TrimLeftFunc(line, unicode.IsSpace)
	if rest, ok := strings.CutPrefix(trimmed, "/child-send"); ok && (rest == "" || strings.IndexFunc(rest, unicode.IsSpace) == 0) {
		return trimmed, true
	}
	return line, false
}

// serveCommands answers GET /commands (3.3).
func (b *mobileBridge) serveCommands(w http.ResponseWriter, r *http.Request) {
	mobileReply(w, b.output, http.StatusOK, mobileCommandsReply{Commands: mobileCommandList()})
}
