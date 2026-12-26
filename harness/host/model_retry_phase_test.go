package host

import (
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/session"
)

func TestChildRetryPhaseOnlyUntilFirstToken(t *testing.T) {
	s := &Session{}
	for _, tc := range []struct {
		p    Progress
		want ModelPhase
	}{
		{Progress{Mode: "streaming", Attempt: 1}, ModelRequesting},
		{Progress{Mode: "streaming", Attempt: 2}, ModelRetrying},
		{Progress{Mode: "streaming", Attempt: 2, Text: "done"}, ModelStreaming},
		{Progress{Mode: "streaming", Attempt: 2, Done: true}, ""},
		{Progress{Mode: "usage_limit_wait", Attempt: 3}, ""},
	} {
		s.SetChildModelProgress("child", ModelProgress{Phase: tc.p.modelPhase()})
		if got := s.ChildModelProgress([]session.ID{"child"}).Phase; got != tc.want {
			t.Fatalf("phase %q want %q", got, tc.want)
		}
	}
}
