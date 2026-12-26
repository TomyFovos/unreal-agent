package tui

import (
	"encoding/json/v2"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDesktopAttachmentsMatchOnlyVerifiedDraft(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	one, two := strings.Repeat("12", 16), strings.Repeat("bb", 16)
	path := filepath.Join(DropDirectory(), one, "資料 1.zip")
	var d draftFiles
	send := func(kind, id, path string) { d.receive(desktopMessage{Type: kind, ID: id, Value: path}) }
	send("attached", one, path)
	if d.summary() != "" {
		t.Fatal("unsolicited attachment")
	}
	send("uploading", one, "")
	send("uploading", two, "")
	send("attached", one, path)
	send("attached", one, path)
	send("attached", two, path)
	if len(d.paths) != 1 || !d.failed || len(d.pending) != 0 || !strings.Contains(d.summary(), "資料 1.zip") {
		t.Fatal(d)
	}
	for _, p := range []string{path + "/..", path + "\n", filepath.Join(DropDirectory(), "資料 1.zip"), path + "/other.txt"} {
		if validAttachment(one, p) {
			t.Fatal(p)
		}
	}
	if got := d.submit("確認"); got != "確認\n添付ファイル\n\""+path+"\"" || d.summary() != "" {
		t.Fatal(got)
	}
	send("uploading", one, "")
	send("transfer-error", one, "")
	if len(d.pending) != 0 || !d.failed {
		t.Fatal(d)
	}
	send("uploading", one, "")
	send("attached", one, path)
	if !d.removeLast() || d.removeLast() || d.submit("確認") != "確認" {
		t.Fatal(d)
	}
}

func TestDesktopSaveOnlySelectedWorkspaceFile(t *testing.T) {
	c := &desktopClient{out: make(chan desktopMessage, 1)}
	if !pairedDesktop.CompareAndSwap(nil, c) {
		t.Fatal("unexpected desktop")
	}
	defer pairedDesktop.CompareAndSwap(c, nil)
	var editor Editor
	editor.replace("保存 @資料 後で")
	editor.cursor = len("保存 @資料")
	f := newFileCompletion(t.Context())
	f.workspace = t.TempDir()
	f.mention, _ = mentionAt(editor.Text(), editor.cursor)
	f.picker = &Picker{Options: []string{"docs/資料 1.zip", "../bad"}, Selection: 1}
	u := &UIState{Picker: f.picker}
	save := func() {
		if !f.key(Key{Name: "file-save"}, u, &editor, 80, 24) {
			t.Fatal("save not handled")
		}
	}
	save()
	if len(c.out) != 0 || u.Picker == nil {
		t.Fatal("selected unsafe path")
	}
	f.picker.Selection = 0
	save()
	if u.Picker != nil || editor.Text() != "保存  後で" || editor.cursor != len("保存 ") || len(c.out) != 1 {
		t.Fatal(editor.Text(), editor.cursor)
	}
	if m := <-c.out; m.Type != "download" || m.Root != f.workspace || m.Value != "docs/資料 1.zip" {
		t.Fatal(m)
	}
}

func TestDesktopDraftRoundTrip(t *testing.T) {
	dir, err := os.MkdirTemp("", "ua-draft-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dir)
	path := filepath.Join(dir, "channel")
	server, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: path})
	if err != nil {
		t.Skip("Unix socket unavailable", err)
	}
	defer server.Close()
	t.Setenv("UNREAL_DESKTOP_SOCKET", path)
	t.Setenv("HOME", t.TempDir())
	f := newFake()
	keys, out, done := make(chan Key, 16), &screenObserver{}, make(chan error, 1)
	go func() {
		done <- Run(t.Context(), Config{Client: f, ID: "s", Keys: keys, Output: out, Theme: &Theme{Plain: true}, Size: func() (int, int) { return 130, 30 }})
	}()
	defer func() {
		keys <- Key{Name: "detach"}
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	server.SetDeadline(time.Now().Add(4 * time.Second))
	conn, err := server.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	id := strings.Repeat("de", 16)
	attachment := filepath.Join(DropDirectory(), id, "添付 1.zip")
	emit := func(kind, value string) {
		wire, err := json.Marshal(desktopMessage{Type: kind, ID: id, Value: value})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(append(wire, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	keys <- Key{Text: "添付を確認"}
	emit("uploading", "")
	waitFor(t, func() bool { return strings.Contains(out.text(), "転送中 1件") })
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { return strings.Contains(out.text(), "完了後に送信") })
	emit("attached", attachment)
	waitFor(t, func() bool { return strings.Contains(out.text(), "添付 1.zip") })
	f.mu.Lock()
	submitted := len(f.inputs)
	f.mu.Unlock()
	if submitted != 0 {
		t.Fatal("automatic submission")
	}
	keys <- Key{Name: "enter"}
	waitFor(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.inputs) == 1 })
	f.mu.Lock()
	payload := f.inputs[0].Payload
	f.mu.Unlock()
	var text string
	if json.Unmarshal(payload, &text) != nil || text != "添付を確認\n添付ファイル\n\""+attachment+"\"" {
		t.Fatalf("incorrect message %q", payload)
	}
}
