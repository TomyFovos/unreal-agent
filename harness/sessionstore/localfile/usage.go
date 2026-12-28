package localfile

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/internal/jsonspan"
)

// UsageCursor identifies a committed prefix, including across archival moves.
// A zero cursor reads the entire Session.
type UsageCursor struct {
	appendCursor
	checked    os.FileInfo // includes an inspected, incomplete tail
	checkedErr error
	afterFork  int64
	inArchive  bool // the last read or check resolved the archived record
}

// Archived reports whether the last read or check of c found the record in
// the archive, not at its live path.
func (c UsageCursor) Archived() bool { return c.inArchive }

// UsageRecord is the metadata needed for a ledger. Response output, tool
// results and L2 state are deliberately excluded.
type UsageRecord struct {
	At         time.Time
	Kind       sessionstore.ItemKind
	Turn       session.Turn
	Response   *sessionstore.ModelResponse
	Host       *sessionstore.HostRecord
	Input      *inbox.Input
	Operations []operation.Operation
}

// ReadUsage streams a snapshot of the committed log and never acquires a
// writer lease. reset runs before the first record when the prefix changed.
// The byte count includes log read-ahead and uncommitted bytes, even on error.
func (s *Store) ReadUsage(ctx context.Context, id session.ID, cursor UsageCursor, reset func(), visit func(UsageRecord)) (UsageCursor, int64, error) {
	if err := context.Cause(ctx); err != nil {
		return cursor, 0, err
	}
	if cursor.checked != nil {
		info, archived, err := s.statResolved(id)
		if err != nil {
			return cursor, 0, err
		}
		if sameUsageFile(cursor.checked, info) {
			cursor.inArchive = archived
			return cursor, 0, cursor.checkedErr
		}
	}
	f, err := s.OpenRecord(id)
	if err != nil {
		return cursor, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return cursor, 0, err
	}
	archived := f.Name() != s.sessionPath(id)
	if cursor.checked != nil && sameUsageFile(cursor.checked, info) {
		cursor.inArchive = archived
		return cursor, 0, cursor.checkedErr
	}
	// Growth can include a previous torn tail; keep the committed prefix as
	// long as it was not truncated or replaced (even if only the tail shrank).
	prefix := cursor.appendCursor
	if cursor.checked != nil && !((appendCursor{file: cursor.checked}).matches(info)) {
		prefix = appendCursor{}
	}
	var bytesRead int64
	afterFork := cursor.afterFork
	next, err := readCommittedFile(ctx, id, f, info, prefix, func() {
		afterFork = 0
		if reset != nil {
			reset()
		}
	}, nil, func(line []byte, offset int64) error {
		return usageVisitor(id, line, offset, true, func(row UsageRecord) {
			if row.Kind == sessionstore.ItemFork {
				afterFork = offset + int64(len(line))
			}
			visit(row)
		})
	}, &bytesRead)
	result := UsageCursor{appendCursor: next, afterFork: afterFork, inArchive: archived}
	var malformed committedContentError
	if err == nil || errors.As(err, &malformed) {
		result.checked, result.checkedErr = info, err
	}
	return result, bytesRead, err
}

func sameUsageFile(old, current os.FileInfo) bool {
	return old.Size() == current.Size() && (appendCursor{file: old}).matches(current)
}

// Stat the record without opening it. Like OpenRecord, follow a live record
// that moved to the archive while we were resolving its path. archived
// reports that the archive resolved it.
func (s *Store) statResolved(id session.ID) (info os.FileInfo, archived bool, err error) {
	path, info, err := s.statRecordPath(id)
	if errors.Is(err, os.ErrNotExist) && path != "" && path != s.sessionPath(id) {
		info, err = os.Stat(path + ".cold.json")
	}
	return info, path != "" && path != s.sessionPath(id), err
}

// UsageCurrent checks a cached projection without opening or decompressing its
// record. Only a successful read of the same committed prefix is reusable.
func (s *Store) UsageCurrent(id session.ID, cursor UsageCursor) bool {
	if cursor.checked == nil || cursor.checkedErr != nil {
		return false
	}
	info, _, err := s.statResolved(id)
	return err == nil && sameUsageFile(cursor.checked, info)
}

// ReplayUsage reads only the already projected, committed prefix. A later
// append is not part of this snapshot; an archival rename is harmless.
func (s *Store) ReplayUsage(ctx context.Context, id session.ID, cursor UsageCursor, visit func(UsageRecord)) (int64, error) {
	f, err := s.OpenRecord(id)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !cursor.matches(info) {
		return 0, fmt.Errorf("Session %q usage prefix changed", id)
	}
	offset, bytesRead := cursor.afterFork, int64(0)
	input := countedLogReader{Reader: io.NewSectionReader(f, offset, cursor.offset-offset), bytesRead: &bytesRead}
	for line, err := range committedLines(input) {
		if err != nil {
			return bytesRead, err
		}
		if err := context.Cause(ctx); err != nil {
			return bytesRead, err
		}
		if offset != 0 { // ReadUsage has verified the header of this inode.
			if err := usageVisitor(id, line, offset, false, visit); err != nil {
				return bytesRead, err
			}
		}
		offset += int64(len(line))
	}
	if offset != cursor.offset {
		return bytesRead, io.ErrUnexpectedEOF
	}
	return bytesRead, nil
}

func usageVisitor(id session.ID, line []byte, offset int64, topology bool, visit func(UsageRecord)) error {
	if err := projectUsageRecord(line, visit, topology); err != nil {
		return committedContentError{fmt.Errorf("Session %q usage record at byte %d: %w", id, offset, err)}
	}
	return nil
}

func projectUsageRecord(line []byte, visit func(UsageRecord), topology bool) error {
	// The writer puts Kind before Data and writes canonical records with no
	// whitespace. Avoid parsing large prompt/output records without evidence
	// for this projection. Other layouts use the typed decoder below.
	const itemPrefix = `{"type":"item","data":{"Item":{"Sequence":`
	const opPrefix = `{"type":"operation","data":{"Operation":`
	const startTool = `"SubagentStart"`
	if bytes.HasPrefix(line, []byte(opPrefix)) && (!topology || !bytes.Contains(line, []byte(startTool)) &&
		!bytes.Contains(line, []byte(`"subagent"`))) {
		return nil
	}
	if bytes.HasPrefix(line, []byte(itemPrefix)) {
		prefix := line[:min(len(line), 180)]
		switch {
		case bytes.Contains(prefix, []byte(`,"Kind":"tool_call_status","Data":`)):
			if !topology || !bytes.Contains(line, []byte(startTool)) && !bytes.Contains(line, []byte(`"subagent"`)) {
				return nil
			}
		case bytes.Contains(prefix, []byte(`,"Kind":"context_state_event","Data":`)):
			return nil
		}
	}

	var row struct {
		Type recordType `json:"type"`
		Data struct {
			Item struct {
				RecordedAt time.Time
				Kind       sessionstore.ItemKind
				Data       jsonspan.Span
			}
			Operation  jsonspan.Span
			Operations []jsonspan.Span
		} `json:"data"`
	}
	if err := json.Unmarshal(line, &row); err != nil {
		return err
	}
	i := row.Data.Item
	out := UsageRecord{At: i.RecordedAt, Kind: i.Kind}
	switch row.Type {
	case recordOperation:
		row.Data.Operations = append(row.Data.Operations, row.Data.Operation)
	case recordItem:
		data := i.Data.Value(line)
		switch i.Kind {
		case sessionstore.ItemTurn:
			var turn struct{ ID, ToolContinuation session.TurnID }
			if err := json.Unmarshal(data, &turn); err != nil {
				return err
			}
			out.Turn.ID, out.Turn.ToolContinuation = turn.ID, turn.ToolContinuation
		case sessionstore.ItemModelResponse:
			var rr struct {
				TurnID       session.TurnID
				AdapterError bool
				Response     struct {
					ID, Provider, Model string
					Stop                llm.StopReason
					Usage               llm.Usage
					Failure             *llm.Failure
				}
			}
			if err := json.Unmarshal(data, &rr); err != nil {
				return err
			}
			r := rr.Response
			out.Response = &sessionstore.ModelResponse{TurnID: rr.TurnID, AdapterError: rr.AdapterError,
				Response: llm.Response{ID: r.ID, Provider: r.Provider, Model: r.Model, Stop: r.Stop, Usage: r.Usage, Failure: r.Failure}}
		case sessionstore.ItemHostRecord:
			// The payloads of window and provider conversation records can
			// contain large snapshots. Read only the fields used here.
			var h struct {
				Kind          string
				Activity      *llm.ActivityRecord
				Configuration jsontext.Value
				Selection     *sessionstore.RuntimeSelection
				Reply         *struct {
					InputID inbox.ID
					Model   string
					Usage   *llm.Usage
				}
			}
			if err := json.Unmarshal(data, &h); err != nil {
				return err
			}
			if h.Kind == sessionstore.HostReply && h.Reply != nil && h.Reply.Usage != nil {
				// Omit reply text, timing and routing metadata from the ledger.
				out.Host = &sessionstore.HostRecord{Kind: h.Kind, Reply: &sessionstore.Reply{
					InputID: h.Reply.InputID, Model: h.Reply.Model, Usage: h.Reply.Usage,
				}}
			} else if h.Kind == "configuration" || h.Activity != nil || h.Selection != nil {
				out.Host = &sessionstore.HostRecord{Kind: h.Kind, Activity: h.Activity, Configuration: h.Configuration, Selection: h.Selection}
			}
		case sessionstore.ItemInput:
			if !topology || !bytes.Contains(data, []byte(`"budget-notice:`)) && !bytes.Contains(data, []byte(`"dispatch_operation"`)) {
				return nil
			}
			var input inbox.Input
			if err := json.Unmarshal(data, &input); err != nil {
				return err
			}
			out.Input = &input
		case sessionstore.ItemFork, sessionstore.ItemToolCallStatus:
		default:
			return nil
		}
	default:
		return fmt.Errorf("unexpected record type %q", row.Type)
	}
	if !topology {
		visit(out)
		return nil
	}
	for _, location := range row.Data.Operations {
		data := location.Value(line)
		if !bytes.Contains(data, []byte(`"SubagentStart"`)) && !bytes.Contains(data, []byte(`"subagent"`)) {
			continue
		}
		var op operation.Operation
		if err := json.Unmarshal(data, &op); err != nil {
			return err
		}
		if op.ToolName == "SubagentStart" || op.Type == operation.TypeRemoteJob {
			out.Operations = append(out.Operations, op)
		}
	}
	visit(out)
	return nil
}
