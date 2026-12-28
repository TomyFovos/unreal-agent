//go:build linux || darwin

package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/contextbuilder"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

type reviewFixture struct{ turns atomic.Int32 }

func (m *reviewFixture) Respond(context.Context, llm.Request, llm.RequestOptions) (llm.Response, error) {
	text := "回答を受け取りました"
	switch m.turns.Add(1) {
	case 1:
		text = "【要確認】" + mergeQuestion
	case 2:
		text = "別件の確認が完了しました"
	}
	return llm.Response{Output: []llm.Item{{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: text}}}}, nil
}

// Exercise the real gateway encoding, lazy attach, ordinary chat and a
// targeted reply. A successful Submit must not drop the question ID.
func TestReviewGateway(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	model := &reviewFixture{}
	h, err := host.New(ctx, host.Config{Directory: t.TempDir(), Build: func(ctx context.Context, _ session.ID) (host.Runtime, error) {
		return host.Runtime{Builder: contextbuilder.NewBuilder(), LLM: model, Tools: tool.NewRegistry(tool.StaticTranslators{}), Operations: operation.NewLocalOperationManager(ctx)}, nil
	}})
	must(err)
	defer h.Close()
	owner, err := h.Create(ctx, host.Options{ID: "review", Policy: permission.Unrestricted(), Initial: []inbox.Input{{ID: "prompt", Kind: inbox.InputExternal, Payload: []byte(`"question"`)}}})
	must(err)
	dir := filepath.Join(t.TempDir(), "gw")
	must(os.Mkdir(dir, 0700))
	socket := filepath.Join(dir, "h.sock")
	serve, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- gateway.ListenAndServe(serve, socket, gateway.Config{Host: h}) }()
	defer func() { stop(); must(<-done) }()
	c := gateway.NewClient(socket)
	defer c.Close()
	var latest host.View
	waitFor(t, func() bool {
		latest, err = c.InspectBefore(ctx, owner.ID, 0, 1)
		return err == nil && len(latest.Questions) > 0
	})
	if !latest.QuestionsSupported || len(latest.Questions) != 1 || latest.Questions[0].Text != mergeQuestion {
		t.Fatalf("question on attach: %+v", latest.Questions)
	}
	qid := latest.Questions[0].ID
	keys, output, ended := make(chan Key, 8), &screenObserver{}, make(chan error, 1)
	go func() {
		ended <- Run(ctx, Config{Client: c, ID: owner.ID, Keys: keys, Output: output, Size: func() (int, int) { return 120, 24 }, Theme: &Theme{Plain: true}})
	}()
	defer stopHumanUI(t, keys, ended)
	waitFor(t, func() bool { return strings.Contains(output.text(), "別の回答を入力") })
	keys <- Key{Name: "escape"}
	keys <- Key{Text: "別件です"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(output.text(), "別件の確認が完了しました") })
	latest, err = c.InspectBefore(ctx, owner.ID, 0, 1)
	must(err)
	if len(latest.Questions) != 1 || latest.Questions[0].ID != qid {
		t.Fatal("unrelated chat consumed question")
	}
	keys <- Key{Name: "review"}
	waitFor(t, func() bool { return strings.Contains(output.text(), "別の回答を入力") })
	keys <- Key{Name: "down"}
	keys <- Key{Name: "enter", CtrlEnter: true}
	waitFor(t, func() bool { return strings.Contains(output.text(), "回答を受け取りました") })
	latest, err = c.InspectBefore(ctx, owner.ID, 0, 32)
	must(err)
	if len(latest.Questions) != 0 {
		t.Fatal("answer lost on gateway")
	}
	for _, entry := range latest.History.Items {
		if in, ok := entry.Data.(inbox.Input); ok && in.AnswerTo == qid && strings.Contains(string(in.Payload), "マージしてよい") {
			return
		}
	}
	t.Fatal("targeted reply missing from history")
}
