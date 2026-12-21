//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// mobileExportReply is the body of GET /sessions/{id}/export (8.1).
type mobileExportReply struct {
	Text string `json:"text"`
}

// mobileStartExport runs /export with its argument and returns its part (7.3).
func mobileStartExport(ctx context.Context, view *mobileView, arg string) any {
	switch arg {
	case "":
		// 6.4: the choices run one command line each, as if typed.
		labels := []string{"最新の応答", "会話全体", "応答を選ぶ…"}
		lines := []string{"/export last", "/export all", "/export pick"}
		return mobileStartPicker(ctx, view, mobileNewCommandPicker("Markdown で共有", labels, lines, 0))
	case "last":
		text, err := mobileLastResponseText(ctx, view)
		return mobileShareOf(text, err, "最新の応答")
	case "all":
		text, err := mobileConversationText(ctx, view)
		return mobileShareOf(text, err, "会話全体")
	case "pick":
		return mobileExportPicker(ctx, view)
	}
	return mobileNotice(mobileLevelWarning, "使い方: /export [last | all | pick]", false)
}

// mobileStartCopy runs /copy with its argument and returns its part (7.4).
func mobileStartCopy(ctx context.Context, view *mobileView, arg string) any {
	switch arg {
	case "":
		// 6.4: /copy lists only the two texts, not the messages.
		labels := []string{"最新の応答", "会話全体"}
		lines := []string{"/copy last", "/copy all"}
		return mobileStartPicker(ctx, view, mobileNewCommandPicker("コピー", labels, lines, 0))
	case "last":
		text, err := mobileLastResponseText(ctx, view)
		return mobileClipboardOf(text, err)
	case "all":
		text, err := mobileConversationText(ctx, view)
		return mobileClipboardOf(text, err)
	}
	return mobileNotice(mobileLevelWarning, "使い方: /copy [all | last]", false)
}

// mobileLastResponseText builds the latest response of the history the view
// holds (7.3, 7.4). The end of the history is the snapshot's After.
func mobileLastResponseText(ctx context.Context, view *mobileView) (string, error) {
	return tui.LastResponseText(ctx, view.reader, view.name, view.take().After)
}

// mobileConversationText builds the whole conversation of the history the view
// holds (7.3, 7.4).
func mobileConversationText(ctx context.Context, view *mobileView) (string, error) {
	return tui.ConversationText(ctx, view.reader, view.name, view.take().After)
}

// mobileShareOf returns the share part of a built text, or the notice of 8.3.
func mobileShareOf(text string, err error, title string) any {
	if err != nil {
		return mobileExportNotice(err)
	}
	return mobileShareReply{Kind: mobilePartShare, Title: title, Text: text}
}

// mobileClipboardOf returns the clipboard part of a built text, or the notice
// of 8.3 (7.4).
func mobileClipboardOf(text string, err error) any {
	if err != nil {
		return mobileExportNotice(err)
	}
	return mobileClipboardReply{Kind: mobilePartClipboard, Text: text}
}

// mobileExportNotice is the notice of a text that could not be built (8.3).
func mobileExportNotice(err error) any {
	return mobileNotice(mobileLevelWarning, mobileExportFailureText(err), false)
}

// mobileExportFailureText is the wording of 8.3 for one failed build.
func mobileExportFailureText(err error) string {
	var failure *tui.ExportError
	if errors.As(err, &failure) {
		switch failure.Code {
		case "no_conversation", "no_responses":
			return "共有できる会話がありません"
		case "response_not_exportable", "response_unavailable":
			return "この応答は共有もコピーもできません"
		case "history_unavailable":
			return "履歴を読めませんでした。もう一度試してください"
		}
	}
	return "共有の本文を作れませんでした"
}

// mobileExportPicker opens the response picker of 7.3.
func mobileExportPicker(ctx context.Context, view *mobileView) any {
	choices, err := tui.ResponseChoices(ctx, view.reader, view.name, view.take().After)
	if err != nil {
		return mobileExportNotice(err)
	}
	state := &mobilePickerState{
		kind:  mobilePickerExport,
		title: "応答を選ぶ",
		// 8.2: the choice rereads the picked response by its position.
		data: choices,
	}
	for _, choice := range choices {
		state.options = append(state.options, mobileExportChoiceLabel(choice))
	}
	if len(choices) == 0 {
		state.hint = "共有できる応答がありません"
	}
	return mobileStartPicker(ctx, view, state)
}

// mobileExportChoiceLabel is one choice of the response picker, in the rule of
// the TUI's responseExportPicker (7.3, picker.go:38-51).
func mobileExportChoiceLabel(choice tui.ResponseChoice) string {
	return mobileExportChoiceTitle(choice) + "  " + choice.Preview
}

// mobileExportChoiceTitle names one response: its turn, or its position when
// the turn is unknown (7.3, picker.go:38-51).
func mobileExportChoiceTitle(choice tui.ResponseChoice) string {
	if choice.TurnNumber == 0 {
		return fmt.Sprintf("応答 %d（ターン不明）", choice.Sequence)
	}
	return fmt.Sprintf("ターン %d", choice.TurnNumber)
}

// mobilePickExport runs one choice of the response picker (7.3).
func mobilePickExport(ctx context.Context, view *mobileView, state *mobilePickerState, choice int) any {
	choices := state.data.([]tui.ResponseChoice)
	selected := choices[choice]
	// 8.2: the end of the history is the response itself, so the latest
	// response up to that position is the picked one.
	text, err := tui.LastResponseText(ctx, view.reader, view.name, selected.Sequence)
	return mobileShareOf(text, err, mobileExportChoiceTitle(selected))
}

// mobileExportText builds the text of one part for the long press of 8.1. Only
// the message of a person and the message of an agent have a text.
func mobileExportText(ctx context.Context, view *mobileView, partID string) (string, error) {
	if partID == "" {
		return "", mobileFail("invalid_part", nil)
	}
	parts, _, _ := view.state()
	for _, part := range parts {
		if part.ID != partID {
			continue
		}
		if part.Kind != mobileKindMessage {
			// 8.1: a part with no text of its own, such as tools or the
			// status.
			return "", mobileFail("not_exportable", nil)
		}
		_, sequence, _, ok := mobileHistoryKey(part.ID)
		if !ok {
			return "", mobileFail("invalid_part", nil)
		}
		var data mobileMessageData
		if err := json.Unmarshal(part.Data, &data); err != nil {
			return "", mobileFail("invalid_part", err)
		}
		switch data.Role {
		case "you":
			// 8.1: the text of that input, part 0 of its position.
			choices := []tui.MessageChoice{{Sequence: sessionstore.Sequence(sequence), Part: 0}}
			return tui.CopyMessagesText(ctx, view.reader, view.name, choices)
		case "agent":
			// 8.2: every message of the response that holds this message.
			return tui.LastResponseText(ctx, view.reader, view.name, sessionstore.Sequence(sequence))
		}
		// 8.1: the message of a host, a tool or a peer is not exportable.
		return "", mobileFail("not_exportable", nil)
	}
	return "", mobileFail("invalid_part", nil)
}

// serveExport answers GET /sessions/{id}/export (8.1).
func (b *mobileBridge) serveExport(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では GET だけを使えます"})
		return
	}
	view := b.view(id)
	if view == nil {
		b.fail(w, r, mobileFail("not_open", nil))
		return
	}
	text, err := mobileExportText(r.Context(), view, r.URL.Query().Get("part"))
	if err != nil {
		var failure *mobileFailure
		if errors.As(err, &failure) {
			b.fail(w, r, err)
			return
		}
		// 8.1: a text that cannot be built is not exportable. The body keeps
		// the wording of the error table, so the phone shows what to do next.
		b.fail(w, r, mobileFail("not_exportable", err))
		return
	}
	mobileReply(w, b.output, http.StatusOK, mobileExportReply{Text: text})
}
