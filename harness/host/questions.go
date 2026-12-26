package host

import (
	"encoding/json/v2"
	"slices"
	"strings"

	"github.com/unreallabsai/unreal-agent/harness/contextstate"
	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// Question is a pending user question, not authority to run a tool.
// ID is its evidence locator in this Session. Only ID and Text cross the wire.
type Question struct {
	ID, Text string
	pending  inbox.ID
}

func (s *Session) openQuestion(id string) *Question {
	for i := range s.questions {
		if s.questions[i].ID == id {
			return &s.questions[i]
		}
	}
	return nil
}

// Stamp at the storage boundary while holding the Session lock. This is
// writer metadata, like Deferred, never part of client retry identity.
func (s *Session) questionInput(in inbox.Input) inbox.Input {
	in.KeepQuestions = in.Kind == inbox.InputExternal && len(s.questions) != 0
	return in
}

// Fold the same canonical items on append and restore. No fetch of the entire
// transcript is needed on a watch update or when a terminal reattaches.
func (s *Session) observeQuestions(item sessionstore.Item) {
	if s.lifecycle == "child" {
		return
	}
	switch v := item.Data.(type) {
	case sessionstore.Fork:
		s.questions = nil
	case sessionstore.ModelResponse, sessionstore.HostRecord:
		for q, text := range item.UserQuestions(string(s.ID)) {
			if q.Marker {
				s.questions = append(s.questions, Question{ID: q.ID, Text: strings.Clone(text)})
			}
		}
	case inbox.Input:
		if v.Kind == inbox.InputExternal {
			s.questions = slices.DeleteFunc(s.questions, func(q Question) bool {
				return q.ID == v.AnswerTo || (!v.KeepQuestions && v.AnswerTo == "")
			})
		}
	case contextstate.Event:
		if v.Version == contextstate.Version && v.Kind == contextstate.QuestionChanged {
			var q contextstate.Question
			if json.Unmarshal(v.Data, &q) == nil && q.Status == contextstate.QuestionAnswered {
				s.questions = slices.DeleteFunc(s.questions, func(open Question) bool { return open.ID == q.ID })
			}
		}
	}
}
