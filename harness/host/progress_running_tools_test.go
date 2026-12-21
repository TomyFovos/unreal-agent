package host

import (
	"context"
	"slices"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/llm"
)

func TestProgressRunningToolsMapping(t *testing.T) {
	s := progressSession()
	sub, err := s.Subscribe(0, 1, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	next := func() Progress {
		t.Helper()
		select {
		case event := <-sub.Events:
			if event.Kind != "progress" || event.Progress == nil {
				t.Fatalf("event = %+v, want progress", event)
			}
			return *event.Progress
		default:
			t.Fatal("no progress broadcast")
			return Progress{}
		}
	}
	a := s.withProgress(modelFunc(func(_ context.Context, _ llm.Request, o llm.RequestOptions) (llm.Response, error) {
		if initial := next(); initial.Mode != "completed_response" {
			t.Fatalf("initial progress = %+v", initial)
		}
		o.Progress(llm.Progress{Attempt: 1, Delta: "plan "})
		if p := next(); p.Mode != "streaming" || p.Text != "plan " || len(p.RunningTools) != 0 {
			t.Fatalf("streaming progress = %+v", p)
		}
		o.Progress(llm.Progress{Attempt: 1, Delta: "\n› run_command echo hi", Phase: llm.PhaseRunningTools, RunningTools: []string{"run_command"}})
		if p := next(); p.Mode != llm.PhaseRunningTools || p.Text != "plan \n› run_command echo hi" || !slices.Equal(p.RunningTools, []string{"run_command"}) {
			t.Fatalf("running progress = %+v", p)
		}
		o.Progress(llm.Progress{Attempt: 1, Phase: llm.PhaseRunningTools, RunningTools: []string{"run_command", "read_file"}})
		if p := next(); p.Mode != llm.PhaseRunningTools || !slices.Equal(p.RunningTools, []string{"run_command", "read_file"}) {
			t.Fatalf("second running progress = %+v", p)
		}
		o.Progress(llm.Progress{Attempt: 1, Phase: llm.PhaseRunningTools, RunningTools: []string{"read_file"}})
		if p := next(); p.Mode != llm.PhaseRunningTools || !slices.Equal(p.RunningTools, []string{"read_file"}) {
			t.Fatalf("remaining running progress = %+v", p)
		}
		o.Progress(llm.Progress{Attempt: 1})
		if p := next(); p.Mode != "streaming" || p.Text != "plan \n› run_command echo hi" || len(p.RunningTools) != 0 {
			t.Fatalf("completion progress = %+v", p)
		}
		o.Progress(llm.Progress{Attempt: 1, Phase: llm.PhaseRunningTools, RunningTools: []string{"Bash"}})
		if p := next(); p.Mode != llm.PhaseRunningTools || !slices.Equal(p.RunningTools, []string{"Bash"}) {
			t.Fatalf("running again = %+v", p)
		}
		o.Progress(llm.Progress{Attempt: 1, Delta: "next"})
		if p := next(); p.Mode != "streaming" || p.Text != "plan \n› run_command echo hi"+"next" || len(p.RunningTools) != 0 {
			t.Fatalf("text clearing running tools = %+v", p)
		}
		return llm.Response{}, nil
	}))
	if _, err := a.Respond(t.Context(), llm.Request{}, llm.RequestOptions{}); err != nil {
		t.Fatal(err)
	}
}
