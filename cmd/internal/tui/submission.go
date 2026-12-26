package tui

import (
	"context"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// A retry resumes this exact request, including its generation and input
// IDs. Only /stop main+sub has two steps (interrupt, then cancel children).
type submission struct {
	legacyReply bool
	generation  string
	inputs      []inbox.Input
	next        int
}

func (b submission) submit(ctx context.Context, client Client, id session.ID) commandResult {
	for ; b.next < len(b.inputs); b.next++ {
		in := b.inputs[b.next]
		if b.legacyReply {
			// Retain the locator locally for retry and dismissal. Older Hosts
			// understand only the quoted reply as ordinary external input.
			in.AnswerTo = ""
		}
		_, err := client.Submit(ctx, id, b.generation, in)
		if err == nil {
			continue
		}
		result := commandResult{err: err}
		status := "受付不可"
		if viewer.SubmissionUncertain(err) {
			result.retry = &b
			status = "受付未確認"
		}
		if len(b.inputs) == 2 {
			if b.next == 0 {
				result.stopStatus = "メイン中断は" + status + "、子の停止は未送信です。"
			} else {
				result.stopStatus = "メイン中断は受付済み、子の停止は" + status + "です。"
			}
		}
		return result
	}
	if len(b.inputs) == 2 {
		return commandResult{text: "メインの中断と子の停止を受け付けました。"}
	}
	return commandResult{}
}
