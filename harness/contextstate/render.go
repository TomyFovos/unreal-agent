package contextstate

import (
	"maps"
	"slices"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/record"
)

// After is the item sequence of an observation or the preceding item
// sequence for an operation checkpoint. Legacy checkpoints can lack a time.
type position struct {
	After uint64
	TS    time.Time
}

func itemSequence(loc record.Locator) uint64 {
	addr, _ := loc.Address()
	return addr.Sequence
}

func (p position) since(start position) bool {
	if p.After != 0 && start.After != 0 {
		return p.After >= start.After
	}
	return !p.TS.IsZero() && !start.TS.IsZero() && !p.TS.Before(start.TS)
}

func (s State) activeRequest() (position, bool) {
	var start position
	var found bool
	var latestHuman position
	for _, req := range s.Requests.Current {
		if req.Origin != HumanInput {
			continue
		}
		next := position{After: itemSequence(req.Locator), TS: req.TS}
		later := next.After > start.After || next.After == start.After && next.TS.After(start.TS)
		if req.Status == RequestActive && (!found || later) {
			start, found = next, true
		}
		if req.Status == "" && next.After != 0 && next.After == s.LastHumanInput {
			latestHuman = next
		}
	}
	if !found && latestHuman.After != 0 {
		return latestHuman, true
	}
	return start, found
}

func (c Child) ended() bool {
	return c.State == ChildFinished || c.State == ChildFailed || c.State == ChildCancelled
}

func (v Artifact) selfWrite() *position {
	// Old projections can have only LastWriter. Once the carry has expired
	// a live co-writer can still hold the row; don't revive the old self write.
	if v.SelfWrite == nil && v.LastWriter == "self" && v.SelfWriteRebuilds == 0 {
		return &position{After: v.After, TS: v.TS}
	}
	return v.SelfWrite
}

func (v *Artifact) carrySelfWrite(limit int) {
	write := v.selfWrite()
	if write == nil {
		return
	}
	if v.SelfWriteRebuilds >= limit {
		v.SelfWrite = nil
		return
	}
	v.SelfWrite = write
	v.SelfWriteRebuilds++
}

func (s State) activeArtifact(v Artifact) bool {
	if write := v.selfWrite(); write != nil {
		if s.Session.Parent != "" {
			return true
		}
		boundary := s.Metrics.LastBoundary
		if boundary == nil || write.since(position{After: itemSequence(boundary.Locator), TS: boundary.TS}) {
			return true
		}
	}
	if _, current := s.Children.Current[v.LastWriter]; current {
		return true
	}
	return slices.ContainsFunc(v.ChildWriters, func(handle string) bool {
		_, current := s.Children.Current[handle]
		return current
	})
}

// Render projects the current state for StateShow. The replay state still
// holds the evidence and lets an explicit review or answer link an older record.
func (s State) Render(recentLimit int) State {
	return s.render(recentLimit, 0)
}

func (s State) render(recentLimit, childWindows int) State {
	forWindow := childWindows > 0
	if b := s.Metrics.LastBoundary; b != nil && b.ChildArtifactWindows != 0 {
		shown := *b
		shown.ChildArtifactWindows = 0
		s.Metrics.LastBoundary = &shown
	}
	start, active := s.activeRequest()
	s.Children.Current = maps.Clone(s.Children.Current)
	s.Children.ByEnding = slices.Clone(s.Children.ByEnding)
	for handle, child := range s.Children.Current {
		if child.ended() && child.ReportSeen && (!active || !(position{After: child.EndedAfter, TS: child.Ended}).since(start)) {
			delete(s.Children.Current, handle)
			s.Children.Processed.Count++
			s.Children.count(ChildCount{Template: child.Template, Model: child.Model, EndedBy: child.EndedBy}, 1)
			continue
		}
		child.EndedAfter, child.ReportSeen = 0, false
		s.Children.Current[handle] = child
	}

	s.Artifacts.Current = maps.Clone(s.Artifacts.Current)
	for path, artifact := range s.Artifacts.Current {
		if forWindow && s.Session.Parent != "" {
			artifact.carrySelfWrite(childWindows)
		}
		if !s.activeArtifact(artifact) {
			delete(s.Artifacts.Current, path)
			s.Artifacts.Processed.Count++
			continue
		}
		artifact.After, artifact.SelfWrite, artifact.ChildWriters = 0, nil, nil
		artifact.SelfWriteRebuilds = 0
		s.Artifacts.Current[path] = artifact
	}

	s.Children.Settled = nil

	s.QuestionsToUser.Current = maps.Clone(s.QuestionsToUser.Current)
	floor := s.QuestionFloor
	if floor == 0 {
		floor = s.LastHumanInput + 1
	}
	for id, question := range s.QuestionsToUser.Current {
		if question.Status != QuestionOpen || !question.Marker || itemSequence(question.Locator) < floor {
			delete(s.QuestionsToUser.Current, id)
			s.QuestionsToUser.Processed.Count++
			continue
		}
		question.Marker = false
		s.QuestionsToUser.Current[id] = question
	}
	s.Waiting.Current = maps.Clone(s.Waiting.Current)
	for key, wait := range s.Waiting.Current {
		if wait.Kind == WaitUserAnswer {
			if _, open := s.QuestionsToUser.Current[wait.ID]; !open {
				delete(s.Waiting.Current, key)
				s.Waiting.Processed.Count++
			}
		}
	}
	s.LastHumanInput, s.QuestionFloor = 0, 0

	var recent []RecentEvent
	if recentLimit > 0 {
		events := s.RecentEvents
		if forWindow {
			recent = compactPermissionRouted(events, recentLimit)
		} else {
			recent = slices.Clone(events[max(0, len(events)-recentLimit):])
		}
	} else {
		if boundary := s.Metrics.LastBoundary; boundary != nil {
			start = position{After: itemSequence(boundary.Locator), TS: boundary.TS}
			active = true
		}
		if active {
			for _, event := range s.RecentEvents {
				after := event.After
				if after == 0 {
					after = itemSequence(event.Locator)
				}
				if (position{After: after, TS: event.TS}).since(start) {
					recent = append(recent, event)
				}
			}
		}
		if forWindow {
			recent = compactPermissionRouted(recent, 0)
		}
	}
	for i := range recent {
		recent[i].After = 0
	}
	s.RecentEvents = recent

	if s.Session.ID != "" {
		for slot, processed := range s.ProcessedSlots() {
			if processed.Count > 0 {
				processed.Locator = record.Address{Session: s.Session.ID, Kind: record.ContextIndex, Section: slot}.Locator()
			}
			processed.Sources = nil
		}
	}
	return s
}

// compactPermissionRouted keeps only the latest automatic permission event per
// tool, handle and rule. Model-facing L2 uses it so routine permissions do not
// crowd out other recent events.
func compactPermissionRouted(events []RecentEvent, limit int) []RecentEvent {
	type key struct{ line, handle, rule string }
	seen := make(map[key]struct{})
	var result []RecentEvent
	// A bounded view only needs the suffix containing its last limit entries.
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.Kind == "permission_routed" {
			k := key{ev.FirstLine, ev.Handle, ev.RuleID}
			if _, exists := seen[k]; exists {
				continue
			}
			seen[k] = struct{}{}
		}
		result = append(result, ev)
		if len(result) == limit {
			break
		}
	}
	slices.Reverse(result)
	return result
}

// RenderWindow adds historical report rows for the model's L2 selection.
func (s State) RenderWindow(recentLimit int) State {
	return s.RenderWindowWithRetention(recentLimit, 0)
}

// RenderWindowWithRetention previews the next window. Only a successful
// WindowRebuilt will commit this carry to replay. Zero defaults to one.
func (s State) RenderWindowWithRetention(recentLimit, childArtifactWindows int) State {
	window := s.render(recentLimit, max(1, childArtifactWindows))
	// Add rows after rendering so they don't make historical artifacts current.
	for handle, child := range s.Children.Current {
		if _, kept := window.Children.Current[handle]; !kept {
			window.Children.Current[handle] = child.summary().child(handle)
		}
	}
	for handle, summary := range s.Children.Settled {
		if child := summary.child(handle); child.ended() {
			put(&window.Children.Current, handle, child)
		}
	}
	return window
}

// ProcessedSlots supplies the counts and evidence for the L3 indexes.
func (s *State) ProcessedSlots() map[string]*Processed {
	return map[string]*Processed{
		"requests": &s.Requests.Processed, "plan": &s.Plan.Processed,
		"children": &s.Children.Processed, "artifacts": &s.Artifacts.Processed,
		"approvals": &s.Approvals.Processed, "waiting": &s.Waiting.Processed,
		"questions_to_user": &s.QuestionsToUser.Processed, "issues": &s.Issues.Processed,
		"done_while_idle": &s.DoneWhileIdle.Processed,
	}
}
