package host

import (
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/harness/subagent/identity"
)

// A parent has issued an answer, but the child's log has no matching receipt.
// Other activity wakes the archive loop. Use only the original Session APIs so
// identical fixtures exercise the initial check and steady-state retries.
func BenchmarkPerfArchive(b *testing.B) {
	store, err := localfile.New(filepath.Join(b.TempDir(), "sessions"))
	if err != nil {
		b.Fatal(err)
	}
	child := identity.ChildID("parent", "start")
	if _, err := store.CreateWithHostRecords(b.Context(), child, sessionstore.HostRecord{Version: 1, Kind: "configuration", Configuration: []byte("{}")}); err != nil {
		b.Fatal(err)
	}
	// ~1 MiB of prior traffic. None of these messages answers the current question.
	payload, err := json.Marshal(inbox.PeerMessage{Version: 1, Sender: "parent", Target: string(child), Handle: "start", Kind: "message", Text: strings.Repeat("x", 8<<10)})
	if err != nil {
		b.Fatal(err)
	}
	for i := range 128 {
		if err := store.AppendInput(b.Context(), child, inbox.Input{ID: inbox.ID(fmt.Sprintf("send:prior-%d", i)), Kind: inbox.InputPeer, Payload: payload}); err != nil {
			b.Fatal(err)
		}
	}
	fresh := func() *Session {
		s := &Session{ID: "parent", store: store}
		s.childArchive.starts = map[operation.ID]archiveStart{"start": {plan: archivePlan{Action: "start", ParentID: "parent", ChildID: child}, status: operation.StatusCompleted}}
		s.childArchive.pending = map[operation.ID][]operation.ID{"start": {"answer"}}
		s.childReports.ObservePeer(inbox.PeerMessage{Version: 1, Sender: string(child), Target: "parent", Handle: "start", Kind: "ended", Text: "finished"})
		return s
	}
	for _, mode := range []string{"FirstCheck", "Unchanged"} {
		b.Run(mode, func(b *testing.B) {
			s := fresh()
			s.archiveChildren(b.Context())
			b.ReportAllocs()
			for b.Loop() {
				if mode == "FirstCheck" {
					s = fresh()
				}
				if s.archiveChildren(b.Context()) || s.archivedChildren["start"] {
					b.Fatal("pending answer must not authorize archival")
				}
			}
		})
	}
}
