package host

import (
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

func appendAnswerReceipt(t *testing.T, store *localfile.Store, child session.ID, id inbox.ID, msg inbox.PeerMessage) {
	t.Helper()
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendInput(t.Context(), child, inbox.Input{ID: id, Kind: inbox.InputPeer, Payload: data}); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveReceiptIndexFollowsCommittedMessages(t *testing.T) {
	store, child := childArchiveFixture(t, operation.StatusCompleted, true, true, false)
	msg := inbox.PeerMessage{Version: 1, Sender: "parent", Target: string(child), Handle: "start", Kind: "message", Text: "reply"}
	for _, field := range []string{"sender", "target", "handle", "kind"} {
		other := msg
		switch field {
		case "sender":
			other.Sender = "another-parent"
		case "target":
			other.Target = "another-child"
		case "handle":
			other.Handle = "another-handle"
		case "kind":
			other.Kind = "progress"
		}
		appendAnswerReceipt(t, store, child, inbox.ID("send:"+field), other)
	}
	appendAnswerReceipt(t, store, child, "send:older", msg)
	var r answerReceipts
	refresh := func() int64 {
		t.Helper()
		if err := r.refresh(t.Context(), store, child, "parent", "start"); err != nil {
			t.Fatal(err)
		}
		return r.cursor.LastReadBytes()
	}
	initial := refresh()
	if len(r.ids) != 1 || !r.ids["send:older"] || initial == 0 {
		t.Fatalf("receipt index included an unrelated message: %v", r.ids)
	}
	if n := refresh(); n != 0 {
		t.Fatalf("unchanged record reread %d bytes", n)
	}
	path, err := store.ResolveSessionPath(child)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	appendAnswerReceipt(t, store, child, "send:current", msg)
	if n := refresh(); !r.ids["send:current"] || n <= 0 || n >= initial {
		t.Fatalf("unexpected receipt after append, bytes=%d ids=%v", n, r.ids)
	}
	if err = os.WriteFile(path+".replacement", before, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path+".replacement", path); err != nil {
		t.Fatal(err)
	}
	if n := refresh(); n == 0 || len(r.ids) != 1 || !r.ids["send:older"] {
		t.Fatalf("stale receipt survived replacement, bytes=%d ids=%v", n, r.ids)
	}
}

func TestArchiveRechecksParentAfterReceiptRead(t *testing.T) {
	for _, change := range []string{"new_question", "new_attempt"} {
		t.Run(change, func(t *testing.T) {
			store, child := childArchiveFixture(t, operation.StatusCompleted, true, true, false)
			msg := inbox.PeerMessage{Version: 1, Sender: "parent", Target: string(child), Handle: "start", Kind: "message", Text: "reply"}
			appendAnswerReceipt(t, store, child, "send:old", msg)
			s := &Session{ID: "parent", store: store}
			s.childReports.ObservePeer(inbox.PeerMessage{Kind: "ended", Handle: "start", ReportIncluded: true})
			s.childArchive.starts = map[operation.ID]archiveStart{"start": {plan: archivePlan{ParentID: "parent", ChildID: child}, status: operation.StatusCompleted}}
			s.childArchive.pending = map[operation.ID][]operation.ID{"start": {"old"}}
			s.archivedChildren = make(map[operation.ID]bool)
			check := func(read func() error) (bool, error) {
				return s.checkArchiveReceipt(func() error {
					if err := read(); err != nil {
						return err
					}
					if !s.mu.TryLock() {
						t.Fatal("receipt read blocked parent")
					}
					defer s.mu.Unlock()
					if change == "new_question" {
						s.lastItem++
						s.childArchive.pending["start"] = []operation.ID{"new"}
					} else {
						s.operationRevision++
						delete(s.childArchive.starts, "start")
					}
					return nil
				})
			}
			s.mu.Lock()
			retry, settled, err := s.childArchive.archiveSettledChildren(t.Context(), store, s.ID, &s.childReports, s.archivedChildren, check)
			s.mu.Unlock()
			if !retry || len(settled) > 0 || err != nil {
				t.Fatalf("stale answer check: retry=%t settled=%v err=%v", retry, settled, err)
			}
			s.archiveChildren(t.Context())
			if _, err := store.ArchiveIndex(child); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("old answer permitted archival", err)
			}
			if change == "new_question" {
				appendAnswerReceipt(t, store, child, "send:new", msg)
				s.archiveChildren(t.Context())
				if !s.archivedChildren["start"] || s.childArchive.receipts["start"] != nil {
					t.Fatal("new answer did not settle and release the receipt index")
				}
			}
		})
	}
}
