package tui

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

func TestRunCopyAllWritesCanonicalConversationToClipboard(t *testing.T) {
	f := conversationFixture("先の返答", "最後の返答 👩🏽‍💻")
	p := copyPicker(nil)
	p.CopyThrough = throughHistory(f)
	want, err := copyPickerText(t.Context(), f, "s", p)
	if err != nil {
		t.Fatal(err)
	}
	keys := make(chan Key, 4)
	out := &screenObserver{}
	done := make(chan error, 1)
	theme := Theme{Plain: true}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { done <- Run(ctx, Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &theme}) }()
	t.Cleanup(func() {
		defer cancel()
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	waitFor(t, func() bool { return strings.Contains(out.text(), "最後の返答") })
	keys <- Key{Text: "/copy all"}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "文字コピーしました") })
	const osc = "\x1b]52;c;"
	_, after, found := strings.Cut(out.rawText(), osc)
	encoded, _, complete := strings.Cut(after, "\x07")
	if !found || !complete {
		t.Fatal("missing complete OSC 52 clipboard write")
	}
	body, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != want || strings.Contains(want, "Exported:") || strings.Contains(want, "Session:") || !strings.Contains(want, "先の返答") || !strings.Contains(want, "最後の返答 👩🏽‍💻") {
		t.Fatalf("/copy all differs from the message picker or exposes metadata: %q", body)
	}
}
