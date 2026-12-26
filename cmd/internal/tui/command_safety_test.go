package tui

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// Let each key, redraw and mock transport finish without wall-clock sleeps.
func commandSession(t *testing.T, cfg Config) (*screenObserver, func(...Key)) {
	t.Helper()
	out, keys, done := &screenObserver{}, make(chan Key, 8), make(chan error, 1)
	cfg.Keys, cfg.Output, cfg.ID, cfg.Theme = keys, out, "s", &Theme{Plain: true}
	cfg.Size = func() (int, int) { return 132, 40 }
	go func() { done <- Run(context.Background(), cfg) }()
	synctest.Wait()
	t.Cleanup(func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return out, func(ks ...Key) {
		for _, k := range ks {
			keys <- k
			synctest.Wait()
		}
	}
}

func TestCommandPanelsOwnInput(t *testing.T) {
	titles := map[string]string{"/stop": "メインの作業を中断", "/resume": "操作をやめる", "/detach": "操作をやめる",
		"/model": "モデル一覧を取得できません", "/permissions": "Permissions", "/usage": "/analyze", "/copy": "クリップボードにコピー",
		"/export": "最新の応答", "/view": "Orchestration", "/help": "入力欄で / を押して検索"}
	for cmd, title := range titles {
		t.Run(cmd, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := conversationFixture("response")
				out, key := commandSession(t, Config{Client: c})
				key(Key{Text: cmd}, Key{Name: "enter"})
				if !strings.Contains(out.text(), title) {
					t.Fatalf("panel not open: %s", out.text())
				}
				key(Key{Text: "hidden"}, Key{Text: "draft", Paste: true}, Key{Name: "escape"}, Key{Text: "next"}, Key{Name: "enter"})
				if len(c.inputs) != 1 || string(c.inputs[0].Payload) != `"next"` {
					t.Fatalf("unexpected chat input %v", c.inputs)
				}
			})
		})
	}
}

func TestSessionCommandsUseOneConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out, key := commandSession(t, Config{Client: newFake()})
		for _, cmd := range []string{"/resume", "/detach"} {
			for _, k := range []Key{{Text: cmd}, {Text: cmd, Paste: true}, {Text: " " + cmd + " "}} {
				key(k, Key{Name: "enter"})
				if !strings.Contains(out.text(), "操作をやめる") {
					t.Fatalf("no confirmation for %v", k)
				}
				key(Key{Name: "escape"})
			}
		}
		for _, cmd := range []string{"/resume extra", "/detach wrong", "/retry extra", "/model versions all extra", "/model versions bogus"} {
			key(Key{Text: cmd}, Key{Name: "enter"})
			if !strings.Contains(out.text(), "usage: "+strings.Fields(cmd)[0]) {
				t.Errorf("bad usage for %s: %s", cmd, out.text())
			}
		}
	})
}

type stopTestClient struct {
	*fakeClient
	failAt int
}

func (c *stopTestClient) Submit(ctx context.Context, id session.ID, g string, input inbox.Input) (host.Receipt, error) {
	c.failSubmit = len(c.inputs) == 0 || len(c.inputs) == c.failAt
	return c.fakeClient.Submit(ctx, id, g, input)
}
func (c *stopTestClient) Open(context.Context, host.Mode, session.ID) (host.View, error) {
	return host.View{}, &gateway.Error{Code: "writer_owned"}
}

func TestPartialStopRetriesOnlyRemainingRequests(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		synctest.Test(t, func(t *testing.T) {
			c := &stopTestClient{newFake(), failAt}
			out, key := commandSession(t, Config{Client: c})
			send := func(x string) { key(Key{Text: x}, Key{Name: "enter"}) }
			send("earlier message")
			send("/stop main+sub")
			want := "子の停止は未送信"
			if failAt == 2 {
				want = "メイン中断は受付済み"
			}
			if !strings.Contains(out.text(), want) {
				t.Fatal(out.text())
			}
			send("/retry")
			if len(c.inputs) != 4 || c.inputs[failAt].ID != c.inputs[failAt+1].ID || c.inputs[3].ID == c.inputs[0].ID {
				t.Fatalf("retried another request: %v", c.inputs)
			}
			var last inbox.ControlMessage
			if err := json.Unmarshal(c.inputs[3].Payload, &last); err != nil || last.Mode != inbox.CancelChildren {
				t.Fatalf("last request %v %v", last, err)
			}
			send("/retry")
			if len(c.inputs) != 4 {
				t.Fatal("retried acknowledged request")
			}
			send("/resume")
			key(Key{Name: "enter"})
			if !strings.Contains(out.text(), "この会話は使用中のため、再開できませんでした。") || strings.Contains(out.text(), "別の画面") {
				t.Fatal(out.text())
			}
		})
	}
}

func TestChildMenuFollowsSessionIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rows := []viewer.Row{{ID: "s"}, {ID: "alpha", ParentID: "s"}, {ID: "beta", ParentID: "s"}, {ID: "gamma", ParentID: "s"}}
		updated := make(chan struct{}, 1)
		var got string
		out, key := commandSession(t, Config{Client: newFake(), Updates: updated,
			Viewer:  func(time.Time) viewer.PanelSnapshot { return viewer.PanelSnapshot{Rows: rows, Selected: "s"} },
			Command: func(_ context.Context, l string) (string, bool) { got = l; return "ok", true }})
		key(Key{Text: "/child "}, Key{Name: "down"}, Key{Name: "down"})
		rows = []viewer.Row{rows[0], rows[2], rows[3]}
		updated <- struct{}{}
		synctest.Wait()
		key(Key{Name: "enter"})
		if got != "/child beta" {
			t.Fatalf("followed row instead of ID: %q", got)
		}
		got = ""
		key(Key{Text: "/child "}, Key{Name: "down"})
		rows = []viewer.Row{rows[0], rows[2]}
		updated <- struct{}{}
		synctest.Wait()
		key(Key{Name: "enter"}, Key{Name: "enter"})
		if got != "" || !strings.Contains(out.text(), "選び直して") {
			t.Fatalf("selected another child: %q %s", got, out.text())
		}
		key(Key{Name: "down"}, Key{Name: "enter"})
		if got != "/child gamma" {
			t.Fatal(got)
		}
	})
}

func TestRefusedInputsAreNotUncertain(t *testing.T) {
	for _, err := range []error{host.ErrConflict, host.ErrStopped, &gateway.Error{Code: "stale_generation"}} {
		if viewer.SubmissionUncertain(err) {
			t.Errorf("retry suggested for %v", err)
		}
	}
	if !viewer.SubmissionUncertain(errors.New("transport lost")) {
		t.Fatal("lost retry")
	}
}
