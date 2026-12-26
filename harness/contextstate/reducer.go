package contextstate

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/harness/record"
)

// Projection includes replay bookkeeping outside the fourteen-slot State.
// Checkpoints keep event identities so a retry across restore remains idempotent.
type Projection struct {
	State            State                     `json:"state"`
	Applied          map[string]record.Locator `json:"applied,omitempty"`
	SettledChildren  map[string]ChildCount     `json:"settled_children,omitempty"`
	SettledArtifacts map[string]struct{}       `json:"settled_artifacts,omitempty"`
}

// Reduce calculates a detached next state. Apply implements the same transition
// for an exclusively owned replay projection without copying untouched slots.
func Reduce(previous Projection, event Event) (Projection, error) {
	if _, exists := previous.Applied[event.ID]; exists {
		return previous, nil
	}
	data, err := json.Marshal(previous)
	if err != nil {
		return previous, err
	}
	var next Projection
	if err := json.Unmarshal(data, &next); err != nil {
		return previous, err
	}
	if err := next.Apply(event); err != nil {
		return previous, err
	}
	return next, nil
}

func (p *Projection) Apply(e Event) error {
	if _, exists := p.Applied[e.ID]; exists {
		return nil
	}
	if err := e.Validate(); err != nil {
		return err
	}
	if e.Version == Version {
		if err := p.apply(e); err != nil {
			return fmt.Errorf("context event %q (%s): %w", e.ID, e.Kind, err)
		}
	}
	if p.State.Version == 0 {
		p.State.Version = Version
	}
	put(&p.Applied, e.ID, e.Record)
	return nil
}

func (p *Projection) apply(e Event) error {
	s := &p.State
	switch e.Kind {
	case SessionChanged:
		return applyValue(e, func(v Session) {
			v.Evidence = e.evidence(v.Evidence)
			merged := s.Session
			if v.ID != "" {
				merged.ID = v.ID
			}
			if v.Parent != "" {
				merged.Parent = v.Parent
			}
			if !v.Started.IsZero() {
				merged.Started = v.Started
			}
			if v.PermissionMode != "" {
				merged.PermissionMode = v.PermissionMode
			}
			if v.Provider != "" {
				merged.Provider = v.Provider
			}
			if v.Model != "" {
				merged.Model = v.Model
			}
			if v.Effort != "" {
				merged.Effort = v.Effort
			}
			if v.Directory != "" {
				merged.Directory = v.Directory
			}
			if v.RepositoryHEAD != "" {
				merged.RepositoryHEAD = v.RepositoryHEAD
			}
			merged.Evidence = v.Evidence
			s.Session = merged
		})
	case RequestChanged:
		return applyValue(e, func(v Request) { s.updateRequest(e, v) })
	case RuleRecorded:
		return applyValue(e, func(v Rule) {
			v.Evidence = e.evidence(v.Evidence, v.Locator)
			put(&s.Rules, v.ID, v)
		})
	case PlanChanged:
		return applyValue(e, func(v PlanStep) { s.Plan.update(e, v) })
	case DecisionRecorded:
		return applyValue(e, func(v Decision) {
			if v.Locator == "" {
				v.Locator = e.Record
			}
			v.Evidence = e.evidence(v.Evidence, append(slices.Clone(v.Basis), v.Locator)...)
			put(&s.Decisions, v.ID, v)
		})
	case ChildChanged:
		return applyValue(e, func(v ChildUpdate) { p.updateChild(e, v) })
	case ChildReportSeen:
		return applyValue(e, func(handle string) {
			if child, ok := s.Children.Current[handle]; ok {
				child.ReportSeen = true
				child.Evidence = e.evidence(child.Evidence)
				s.Children.Current[handle] = child
			}
			// The parent read the notice, so the row it woke to read goes too.
			if row, ok := s.DoneWhileIdle.Current[handle]; ok {
				delete(s.DoneWhileIdle.Current, handle)
				s.DoneWhileIdle.Processed.add(e.evidence(row.Evidence))
			}
		})
	case IdleDoneAdded:
		return applyValue(e, func(v IdleDone) {
			v.Evidence = e.evidence(v.Evidence, v.Report)
			put(&s.DoneWhileIdle.Current, v.Handle, v)
		})
	case ApprovalChanged:
		return applyValue(e, func(v ApprovalUpdate) {
			if v.AlreadyClosed {
				evidence := e.evidence(v.Evidence, v.Locator)
				s.Approvals.Processed.addSources(evidence)
				s.Waiting.Processed.addSources(evidence)
				return
			}
			s.updateApproval(e, v.Approval, p.endedChild(v.Handle))
		})
	case WaitChanged:
		return applyValue(e, func(v WaitUpdate) {
			v.Evidence = e.evidence(v.Evidence, v.Question)
			handle := v.Handle
			if handle == "" && v.Kind == WaitChildCompletion {
				handle = v.ID
			}
			if !v.Resolved && p.endedChild(handle) {
				s.Waiting.Processed.add(v.Evidence)
				return
			}
			s.updateWait(v.Wait, v.Resolved)
		})
	case QuestionChanged:
		return applyValue(e, func(v Question) { s.updateQuestion(e, v) })
	case ArtifactChanged:
		return applyValue(e, func(v Artifact) { p.updateArtifact(e, v) })
	case IssueChanged:
		return applyValue(e, func(v Issue) {
			v.Evidence = e.evidence(v.Evidence, v.Locator)
			updateCurrent(&s.Issues, v.ID, v, v.Status == IssueClosed, v.Evidence, s.Issues.Current[v.ID].Evidence)
		})
	case RecentChanged:
		return applyValue(e, func(items []RecentEvent) {
			for i := range items {
				items[i].Evidence = e.evidence(items[i].Evidence, items[i].Locator)
			}
			s.RecentEvents = items
		})
	case RecentObserved:
		return applyValue(e, func(v RecentEvent) {
			v.Evidence = e.evidence(v.Evidence, v.Locator)
			s.RecentEvents = append(s.RecentEvents, v)
		})
	case MetricsChanged:
		return applyValue(e, func(v Metrics) {
			v.Evidence = e.evidence(v.Evidence)
			if v.LastBoundary != nil {
				v.LastBoundary.Evidence = e.evidence(v.LastBoundary.Evidence, v.LastBoundary.Locator)
			}
			s.Metrics = v
			p.settleArtifacts(0)
		})
	case BoundaryObserved, WindowRebuilt:
		return applyValue(e, func(v Boundary) {
			v.Evidence = e.evidence(v.Evidence, v.Locator)
			s.Metrics.LastBoundary = &v
			windows := 0
			if e.Kind == WindowRebuilt {
				windows = max(1, v.ChildArtifactWindows)
				count := uint64(1)
				if s.Metrics.Rebuilds != nil {
					count += *s.Metrics.Rebuilds
				}
				s.Metrics.Rebuilds = &count
			}
			p.settleArtifacts(windows)
		})
	}
	return nil
}

func applyValue[T any](e Event, use func(T)) error {
	var value T
	if err := json.Unmarshal(e.Data, &value); err != nil {
		return err
	}
	use(value)
	return nil
}

func put[K comparable, V any](m *map[K]V, key K, value V) {
	if *m == nil {
		*m = make(map[K]V)
	}
	(*m)[key] = value
}

func (e Event) evidence(value Evidence, references ...record.Locator) Evidence {
	sources := append(slices.Clone(value.Sources), e.Sources...)
	sources = append(sources, e.Record)
	sources = append(sources, references...)
	sources = slices.DeleteFunc(sources, func(l record.Locator) bool { return l == "" })
	slices.Sort(sources)
	return Evidence{Sources: slices.Compact(sources)}
}

func (p *Processed) add(evidence ...Evidence) {
	p.Count++
	p.addSources(evidence...)
}

func (p *Processed) addSources(evidence ...Evidence) {
	for _, value := range evidence {
		for _, locator := range value.Sources {
			put(&p.Sources, locator, struct{}{})
		}
	}
}

func updateCurrent[T any](c *Entries[T], key string, value T, done bool, evidence, earlier Evidence) {
	if !done {
		put(&c.Current, key, value)
		return
	}
	delete(c.Current, key)
	c.Processed.add(evidence, earlier)
}

func (s *State) updateRequest(e Event, v Request) {
	if v.Origin == HumanInput && v.Locator == e.Record {
		// Existing checkpoints have no floor. On the first new input with
		// pending questions, retain only those still visible at migration.
		if !v.KeepQuestions {
			s.QuestionFloor = 0
		} else if s.QuestionFloor == 0 {
			s.QuestionFloor = s.LastHumanInput + 1
		}
		v.KeepQuestions = false
		s.LastHumanInput = max(s.LastHumanInput, itemSequence(v.Locator))
	}
	v.Evidence = e.evidence(v.Evidence, append(slices.Clone(v.Aliases), v.Locator, v.Original)...)
	if v.Origin == HumanInput && v.Text != "" {
		line, _, newline := strings.Cut(v.Text, "\n")
		if newline {
			line = strings.TrimSuffix(line, "\r")
		}
		v.FirstLine, v.Chars = line, utf8.RuneCountInString(v.Text)
	}
	if v.Status != RequestActive || v.Origin != HumanInput {
		v.Text = ""
	}
	updateCurrent(&s.Requests, v.ID, v, v.Status == RequestDone, v.Evidence, s.Requests.Current[v.ID].Evidence)
}

func (p *Plan) update(e Event, v PlanStep) {
	v.Evidence = e.evidence(v.Evidence)
	index := slices.IndexFunc(p.Steps, func(step PlanStep) bool { return step.ID == v.ID })
	if v.Status == PlanDone || v.Status == PlanDropped {
		past := Evidence{}
		if index >= 0 {
			past = p.Steps[index].Evidence
			p.Steps = slices.Delete(p.Steps, index, index+1)
		}
		p.Processed.add(past, v.Evidence)
		return
	}
	if index < 0 {
		p.Steps = append(p.Steps, v)
	} else {
		p.Steps[index] = v
	}
	slices.SortFunc(p.Steps, func(a, b PlanStep) int {
		if a.Position != b.Position {
			return cmp.Compare(a.Position, b.Position)
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func (p *Projection) updateChild(e Event, update ChildUpdate) {
	s := &p.State
	v := update.Child
	v.Evidence = e.evidence(v.Evidence, append(slices.Clone(v.UnansweredQuestions), v.LastEvent, v.Report)...)
	if v.Accept == "" {
		v.Accept = AcceptPending
	}
	if update.Reopened {
		if settled, ok := p.SettledChildren[v.Handle]; ok {
			delete(p.SettledChildren, v.Handle)
			delete(s.Children.Settled, v.Handle)
			s.Children.count(settled, -1)
			s.Children.Processed.Count--
		}
		delete(s.Children.Current, v.Handle)
		if row, ok := s.DoneWhileIdle.Current[v.Handle]; ok {
			delete(s.DoneWhileIdle.Current, v.Handle)
			s.DoneWhileIdle.Processed.add(e.evidence(row.Evidence))
		}
	}
	earlier := s.Children.Current[v.Handle]
	done := v.Accept == AcceptAccepted || v.Accept == AcceptRejected || update.CancelRecorded ||
		(v.State == ChildCancelled && (v.EndedBy == EndedByCoordinatorCancel || v.EndedBy == EndedByUserCancel))
	v.ReportSeen = v.ReportSeen || earlier.ReportSeen
	if v.ended() {
		for _, wait := range s.Waiting.Current {
			if wait.Handle == v.Handle || wait.Kind == WaitChildCompletion && wait.ID == v.Handle {
				wait.Evidence = v.Evidence
				s.finishWait(wait)
			}
		}
		for id, approval := range s.Approvals.Current {
			if approval.Handle == v.Handle {
				updateCurrent(&s.Approvals, id, approval, true, v.Evidence, approval.Evidence)
			}
		}
	}
	group := ChildCount{Template: v.Template, Model: v.Model, EndedBy: v.EndedBy}
	if settled, ok := p.SettledChildren[v.Handle]; ok {
		s.Children.rememberChild(s.Children.Settled[v.Handle], v, update.Why, e.Record)
		s.Children.Processed.addSources(v.Evidence)
		if group.EndedBy != "" && group != settled {
			s.Children.count(settled, -1)
			s.Children.count(group, 1)
			p.SettledChildren[v.Handle] = group
		}
		return
	}
	updateCurrent(&s.Children.Entries, v.Handle, v, done, v.Evidence, earlier.Evidence)
	if done {
		s.Children.rememberChild(earlier.summary(), v, update.Why, e.Record)
		if group.Template == "" {
			group.Template = earlier.Template
		}
		if group.Model == "" {
			group.Model = earlier.Model
		}
		if group.EndedBy == "" {
			group.EndedBy = earlier.EndedBy
		}
		put(&p.SettledChildren, v.Handle, group)
		s.Children.count(group, 1)
		p.settleArtifacts(0)
	}
}

func (c *Children) rememberChild(row ChildSummary, v Child, why string, source record.Locator) {
	// A later review can carry only the decision; a later completion can
	// carry only the result. Neither replaces the other or the earlier title.
	if v.ended() || row.State == "" {
		row.State = v.State
	}
	if v.Title != "" && (v.ended() || row.Title == "") {
		row.Title = v.Title
	}
	if v.Assignment.WorkID != "" {
		row.WorkID = v.WorkID
	}
	if v.PurposeID != "" {
		row.PurposeID = v.PurposeID
	}
	if v.Attempt != "" {
		row.Attempt = v.Attempt
	}
	if v.Check != "" {
		row.Check = v.Check
	}
	if v.Report != "" {
		row.Report = v.Report
	}
	if v.Accept == AcceptAccepted || v.Accept == AcceptRejected {
		row.Accept, row.ReviewReason = v.Accept, why
	} else if row.Accept == "" {
		row.Accept = AcceptPending
	}
	if v.ReviewedBy != "" || v.Accept == AcceptAccepted || v.Accept == AcceptRejected {
		row.ReviewedBy = v.ReviewedBy
	}
	if v.LastEvent != "" {
		row.LastEvent = v.LastEvent
	} else if source != "" {
		row.LastEvent = source
	}
	put(&c.Settled, v.Handle, row)
}

func (p *Projection) endedChild(handle string) bool {
	_, settled := p.SettledChildren[handle]
	return settled || p.State.Children.Current[handle].ended()
}

func (c *Children) count(group ChildCount, delta int) {
	i := slices.IndexFunc(c.ByEnding, func(row ChildCount) bool {
		return row.Template == group.Template && row.Model == group.Model && row.EndedBy == group.EndedBy
	})
	if i >= 0 {
		row := &c.ByEnding[i]
		row.Count = uint64(int64(row.Count) + int64(delta))
		if row.Count == 0 {
			c.ByEnding = slices.Delete(c.ByEnding, i, i+1)
		}
		return
	}
	group.Count = 1
	c.ByEnding = append(c.ByEnding, group)
	slices.SortFunc(c.ByEnding, func(a, b ChildCount) int {
		if a.Template != b.Template {
			return cmp.Compare(a.Template, b.Template)
		}
		if a.Model != b.Model {
			return cmp.Compare(a.Model, b.Model)
		}
		return cmp.Compare(a.EndedBy, b.EndedBy)
	})
}

func (s *State) updateApproval(e Event, v Approval, ended bool) {
	v.Evidence = e.evidence(v.Evidence, v.Locator)
	done := v.Decision != "" || ended
	if earlier, ok := s.Approvals.Current[v.ID]; ok && !done {
		s.Approvals.Processed.add(earlier.Evidence)
	}
	updateCurrent(&s.Approvals, v.ID, v, done, v.Evidence, s.Approvals.Current[v.ID].Evidence)
	s.updateWait(Wait{ID: v.ID, Kind: WaitApproval, TS: v.TS, Handle: v.Handle, Evidence: v.Evidence}, done)
}

func (s *State) updateQuestion(e Event, v Question) {
	if v.Locator == "" {
		v.Locator = e.Record
	}
	v.Evidence = e.evidence(v.Evidence, v.Locator, v.Answer)
	done := v.Status == QuestionAnswered
	updateCurrent(&s.QuestionsToUser, v.ID, v, done, v.Evidence, s.QuestionsToUser.Current[v.ID].Evidence)
	s.updateWait(Wait{ID: v.ID, Kind: WaitUserAnswer, TS: v.TS, Question: v.Locator, Evidence: v.Evidence}, done)
}

func waitKey(v Wait) string { return string(v.Kind) + ":" + v.ID }

func (s *State) updateWait(v Wait, done bool) {
	if done {
		s.finishWait(v)
	} else {
		key := waitKey(v)
		if earlier, ok := s.Waiting.Current[key]; ok {
			s.Waiting.Processed.add(earlier.Evidence)
		}
		put(&s.Waiting.Current, key, v)
	}
}

func (s *State) finishWait(v Wait) {
	key := waitKey(v)
	if earlier, exists := s.Waiting.Current[key]; exists {
		updateCurrent(&s.Waiting, key, v, true, v.Evidence, earlier.Evidence)
	}
}

func (p *Projection) updateArtifact(e Event, v Artifact) {
	s := &p.State
	v.Evidence = e.evidence(v.Evidence, v.Locator)
	if earlier, exists := s.Artifacts.Current[v.Path]; exists {
		v.SelfWrite, v.SelfWriteRebuilds = earlier.selfWrite(), earlier.SelfWriteRebuilds
		v.ChildWriters = earlier.ChildWriters
		s.Artifacts.Processed.addSources(earlier.Evidence)
		if v.Note == "" {
			v.Note = earlier.Note
		}
		if v.LastWriter == "" {
			// A file capture adds evidence for a path without writing it.
			earlier.Evidence = e.evidence(earlier.Evidence, v.Locator)
			earlier.Note = v.Note
			s.Artifacts.Current[v.Path] = earlier
			return
		}
	}
	if v.LastWriter == "self" {
		v.SelfWrite = &position{After: v.After, TS: v.TS}
		v.SelfWriteRebuilds = 0
	} else if _, current := s.Children.Current[v.LastWriter]; current && !slices.Contains(v.ChildWriters, v.LastWriter) {
		v.ChildWriters = append(v.ChildWriters, v.LastWriter)
	}
	if !s.activeArtifact(v) {
		p.settleArtifact(v)
		return
	}
	if _, settled := p.SettledArtifacts[v.Path]; settled {
		delete(p.SettledArtifacts, v.Path)
		s.Artifacts.Processed.Count--
	}
	put(&s.Artifacts.Current, v.Path, v)
}

func (p *Projection) settleArtifact(v Artifact) {
	c := &p.State.Artifacts
	delete(c.Current, v.Path)
	if _, settled := p.SettledArtifacts[v.Path]; !settled {
		c.Processed.Count++
		put(&p.SettledArtifacts, v.Path, struct{}{})
	}
	c.Processed.addSources(v.Evidence)
}

// Only a committed WindowRebuilt spends a carry. Summaries and child status
// updates still run normal settlement without advancing the window.
func (p *Projection) settleArtifacts(childWindows int) {
	s := &p.State
	for path, v := range s.Artifacts.Current {
		if childWindows > 0 && s.Session.Parent != "" {
			v.carrySelfWrite(childWindows)
		}
		if !s.activeArtifact(v) {
			p.settleArtifact(v)
			continue
		}
		v.ChildWriters = slices.DeleteFunc(slices.Clone(v.ChildWriters), func(handle string) bool {
			_, current := s.Children.Current[handle]
			return !current
		})
		s.Artifacts.Current[path] = v
	}
}
