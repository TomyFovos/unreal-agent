// Package native executes the bounded file tools. Translators only encode plans.
package native

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/harness/mutation"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/record"
)

const Version = 1

type Request struct {
	Version      int                `json:"version"`
	Action       string             `json:"action"`
	Path         string             `json:"path"`
	Expected     *mutation.Revision `json:"expected,omitempty"`
	Content      string             `json:"content,omitempty"`
	OldText      string             `json:"old_text,omitempty"`
	NewText      string             `json:"new_text,omitempty"`
	ReplaceAll   bool               `json:"replace_all,omitempty"`
	Pattern      string             `json:"pattern,omitempty"`
	Glob         string             `json:"glob,omitempty"`
	StartLine    int                `json:"start_line,omitempty"`
	Lines        int                `json:"lines,omitempty"`
	Files        []ReadFile         `json:"files,omitempty"`
	ContextLines int                `json:"context_lines,omitempty"`
	Limit        int                `json:"limit,omitempty"`
	MaxBytes     int                `json:"max_bytes,omitempty"`
	Summary      bool               `json:"summary,omitzero"` // display only; execution still captures the original result
}

func (r Request) Validate() error {
	if r.Version != Version {
		return errors.New("unsupported native plan version")
	}
	if (r.Action != "read" || r.Files == nil) && !validPath(r.Path) {
		return errors.New("path is required")
	}
	if r.MaxBytes < 0 || r.Limit < 0 || r.StartLine < 0 || r.Lines < 0 || r.ContextLines < 0 {
		return errors.New("range/output limit out of bounds")
	}
	if r.Files != nil && r.Action != "read" || r.ContextLines != 0 && r.Action != "grep" {
		return errors.New("files applies to read and context_lines applies to grep")
	}
	switch r.Action {
	case "read":
		if r.Files != nil {
			if len(r.Files) == 0 || r.Path != "" || r.StartLine != 0 || r.Lines != 0 {
				return errors.New("specify path with an optional range, or a nonempty files array")
			}
			for _, file := range r.Files {
				if !validPath(file.Path) {
					return errors.New("each file requires a path")
				}
				for _, lines := range file.Ranges {
					if lines.StartLine < 0 || lines.Lines < 0 {
						return errors.New("file range out of bounds")
					}
				}
			}
		}
	case "write", "edit":
		if r.Summary {
			return errors.New("summary applies to read, grep and glob")
		}
		if r.Expected == nil {
			return errors.New("expected revision is required")
		}
		if err := r.Expected.Validate(); err != nil {
			return err
		}
		if r.Action == "edit" && r.OldText == "" {
			return errors.New("old_text must be nonempty")
		}
	case "grep":
		if _, err := regexp.Compile(r.Pattern); err != nil {
			return fmt.Errorf("compile regular expression: %w", err)
		}
	case "glob":
	default:
		return errors.New("unknown native action")
	}
	if r.Glob != "" {
		if _, err := MatchGlob(r.Glob, ""); err != nil {
			return err
		}
	}
	return nil
}

func validPath(path string) bool { return path != "" && strings.IndexByte(path, 0) < 0 }

type Match struct {
	Path   string   `json:"path"`
	Line   int      `json:"line,omitempty"`
	Text   string   `json:"text,omitempty"`
	Before []string `json:"before,omitempty"`
	After  []string `json:"after,omitempty"`
}
type Result struct {
	Denial    *permission.Error  `json:"denial,omitempty"`
	Version   int                `json:"version"`
	Code      string             `json:"code"`
	Reason    mutation.Reason    `json:"reason,omitempty"`
	Path      string             `json:"path,omitempty"`
	Revision  *mutation.Revision `json:"revision,omitempty"`
	Content   string             `json:"content,omitempty"`
	StartLine int                `json:"start_line,omitempty"`
	Binary    bool               `json:"binary,omitempty"`
	Truncated bool               `json:"truncated,omitempty"`
	Matches   []Match            `json:"matches,omitempty"`
	Skipped   int                `json:"skipped,omitempty"`
	Mutation  *mutation.Result   `json:"mutation,omitempty"`
	Files     []ReadFileResult   `json:"files,omitempty"`
	Locator   record.Locator     `json:"locator,omitempty"`
}
type Executor struct{ Files *mutation.Service }

func (e Executor) Execute(ctx context.Context, id string, r Request) Result {
	result := Result{Version: Version, Code: "invalid"}
	if r.Validate() != nil || e.Files == nil {
		result.Reason = mutation.ReasonInvalidRequest
		if r.Expected != nil && r.Expected.Validate() != nil {
			result.Reason = mutation.ReasonInvalidRevision
		}
		return result
	}
	if ctx.Err() != nil {
		result.Code = "canceled"
		return result
	}
	if r.MaxBytes == 0 {
		r.MaxBytes = 16 << 10
	}
	if r.Limit == 0 {
		r.Limit = 200
	}
	if r.Action == "grep" || r.Action == "glob" {
		return e.search(ctx, r)
	}
	if r.Files != nil {
		return e.readBatch(ctx, r)
	}
	result.Path = r.Path
	if r.Action == "edit" {
		return e.edit(ctx, id, r)
	}
	if r.Action == "write" {
		m := e.Files.Execute(ctx, id, mutation.Request{Version: mutation.Version, Changes: []mutation.Change{{Path: r.Path, Expected: *r.Expected, Content: []byte(r.Content)}}})
		result.Code = string(m.Code)
		result.Mutation = &m
		result.Denial = m.Denial
		result.Reason = m.Reason
		return result
	}
	result, text := e.readFile(ctx, r.Path)
	if result.Code == "ok" {
		lines := fileLines{data: text}
		part := lines.readRange(LineRange{StartLine: r.StartLine, Lines: r.Lines}, r.MaxBytes)
		result.StartLine, result.Content, result.Truncated = part.StartLine, part.Content, part.Truncated
	}
	return result
}
func errorCode(ctx context.Context, err error) string {
	if ctx.Err() != nil {
		return "canceled"
	}
	type denial interface{ PermissionDenied() bool }
	var denied denial
	if permission.Failure(err) != nil || errors.As(err, &denied) {
		return "permission_denied"
	}
	return "read_failed"
}
func BoundText(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	text = text[:limit]
	for !utf8.ValidString(text) {
		text = text[:len(text)-1]
	}
	return text, true
}
func MatchGlob(pattern, path string) (bool, error) {
	pattern = filepath.ToSlash(pattern)
	path = filepath.ToSlash(path)
	parts := strings.Split(pattern, "/")
	names := strings.Split(path, "/")
	for _, part := range parts {
		if part != "**" {
			if _, err := filepath.Match(part, ""); err != nil {
				return false, fmt.Errorf("invalid glob: %w", err)
			}
		}
	}
	memo := map[[2]int]bool{}
	known := map[[2]int]bool{}
	var match func(int, int) bool
	match = func(p, n int) (result bool) {
		key := [2]int{p, n}
		if known[key] {
			return memo[key]
		}
		defer func() { known[key] = true; memo[key] = result }()
		if p == len(parts) {
			return n == len(names)
		}
		if parts[p] == "**" {
			return match(p+1, n) || (n < len(names) && match(p, n+1))
		}
		if n == len(names) {
			return false
		}
		ok, _ := filepath.Match(parts[p], names[n])
		return ok && match(p+1, n+1)
	}
	return match(0, 0), nil
}

// search walks a directory for glob, and searches a directory or one file for
// grep: a path that is not a directory names the one file to search.
func (e Executor) search(ctx context.Context, r Request) Result {
	out := Result{Version: Version, Code: "ok"}
	if r.ContextLines > 0 {
		r.MaxBytes = min(r.MaxBytes, maxFileOutputBytes)
	}
	var regex *regexp.Regexp
	if r.Action == "grep" {
		regex, _ = regexp.Compile(r.Pattern)
	}
	pattern := filepath.ToSlash(r.Glob)
	if pattern == "" {
		pattern = "**"
	}
	type directory struct {
		path, remaining string
	}
	queue := []directory{{r.Path, pattern}}
	bytes := 0
	for len(queue) > 0 {
		if ctx.Err() != nil {
			out.Code = "canceled"
			return out
		}
		dir, remaining := queue[0].path, queue[0].remaining
		queue = queue[1:]
		entries, err := e.Files.ReadDir(ctx, dir)
		if err != nil {
			// grep's path may name one file instead of a directory.
			if r.Action == "grep" && dir == r.Path {
				if full, taken := e.grepFile(ctx, &out, r, regex, &bytes); taken {
					out.Truncated = full
					if full {
						return out
					}
					continue
				}
			}
			out.Code = errorCode(ctx, err)
			out.Denial = permission.Failure(err)
			return out
		}
		// Before the first **, each directory must consume exactly one
		// segment and leave a segment for a file. Once ** is reached any
		// descendant may match, so keep the recursive suffix intact.
		head, tail, more := strings.Cut(remaining, "/")
		for _, entry := range entries {
			if ctx.Err() != nil {
				out.Code = "canceled"
				return out
			}
			if entry.Directory {
				next := remaining
				if head != "**" {
					if !more {
						continue
					}
					if ok, _ := filepath.Match(head, entry.Name); !ok {
						continue
					}
					next = tail
				}
				queue = append(queue, directory{filepath.Join(dir, entry.Name), next})
				continue
			}
			relative := filepath.Join(dir, entry.Name)
			// A single filename pattern (also after **/) needs no path
			// reconstruction or recursive matcher.
			var matches bool
			switch {
			case remaining == "**":
				matches = true
			case !more:
				matches, _ = filepath.Match(head, entry.Name)
			case head == "**" && !strings.Contains(tail, "/"):
				matches, _ = filepath.Match(tail, entry.Name)
			default:
				scope, _ := filepath.Rel(r.Path, relative)
				matches, _ = MatchGlob(pattern, scope)
			}
			if !matches {
				continue
			}
			if r.Action == "glob" {
				if bytes+len(relative) > r.MaxBytes || len(out.Matches) >= r.Limit {
					out.Truncated = true
					return out
				}
				out.Matches = append(out.Matches, Match{Path: relative})
				bytes += len(relative)
				continue
			}
			snap, err := e.Files.Snapshot(ctx, relative)
			if err != nil {
				out.Skipped++
				continue
			}
			if !textFile(snap.Data) {
				out.Skipped++
				continue
			}
			if grepMatches(&out, relative, snap.Data, regex, r, &bytes) {
				out.Truncated = true
				return out
			}
		}
	}
	return out
}

// grepFile searches the one file r.Path may name. taken reports a path the
// search answered as the one file to read, and full a bounded output the
// caller must return as it is. A path that names no file keeps the directory
// error: grep answers a path that does not exist as it answers a directory
// that does not exist, without marking the empty output truncated.
func (e Executor) grepFile(ctx context.Context, out *Result, r Request, regex *regexp.Regexp, bytes *int) (full, taken bool) {
	snap, err := e.Files.Snapshot(ctx, r.Path)
	if err != nil {
		return false, false // not a file: the directory error stands
	}
	if !snap.Revision.Exists {
		return false, false // not a file: the directory error stands
	}
	if !textFile(snap.Data) {
		out.Skipped++
		return false, true
	}
	return grepMatches(out, r.Path, snap.Data, regex, r, bytes), true
}

// grepMatches appends the matches in one file's text, charging its path and
// text to bytes, and reports whether the bounded output is full.
func grepMatches(out *Result, path string, data []byte, regex *regexp.Regexp, r Request, used *int) bool {
	// Only a required literal can rule out the entire file. Anchors, empty
	// lines and all actual regular-expression matches remain line-local.
	if prefix, _ := regex.LiteralPrefix(); prefix != "" && !bytes.Contains(data, []byte(prefix)) {
		return false
	}
	if r.ContextLines > 0 {
		data = bytes.TrimSuffix(data, []byte("\n"))
	}
	lineNo, next := 0, 0
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		lineNo++
		start := next
		next += len(line) + 1
		if !regex.Match(line) {
			continue
		}
		if len(out.Matches) >= r.Limit || *used+len(path) >= r.MaxBytes {
			return true
		}
		remaining := r.MaxBytes - *used - len(path)
		text, truncated := boundBytes(line, remaining)
		match := Match{Path: path, Line: lineNo, Text: text}
		remaining -= len(text)
		if !truncated && r.ContextLines > 0 {
			before, cutBefore := grepContext(data[:start], true, r.ContextLines, &remaining)
			after, cutAfter := grepContext(data[next-1:], false, r.ContextLines, &remaining)
			match.Before, match.After = before, after
			truncated = cutBefore || cutAfter
		}
		out.Matches = append(out.Matches, match)
		*used = r.MaxBytes - remaining
		if truncated {
			return true
		}
	}
	return false
}

// Each side includes its separator adjacent to the match, distinguishing an
// empty neighboring line from the absence of a neighbor.
func grepContext(side []byte, backwards bool, count int, remaining *int) ([]string, bool) {
	var out []string
	truncated := false
	for len(side) > 0 && len(out) < count {
		if *remaining == 0 {
			truncated = true
			break
		}
		var line []byte
		if backwards {
			side = side[:len(side)-1]
			pos := bytes.LastIndexByte(side, '\n') + 1
			line, side = side[pos:], side[:pos]
		} else {
			side = side[1:]
			pos := bytes.IndexByte(side, '\n')
			if pos < 0 {
				pos = len(side)
			}
			line, side = side[:pos], side[pos:]
		}
		text, cut := boundBytes(line, *remaining-1)
		*remaining -= len(text) + 1
		out = append(out, text)
		if cut {
			truncated = true
			break
		}
	}
	if backwards {
		slices.Reverse(out)
	}
	return out, truncated
}
func EncodeResult(result Result) []byte {
	encoded, err := json.Marshal(result)
	if err != nil {
		panic(fmt.Sprintf("encode native result: %v", err))
	}
	return encoded
}

func (e Executor) edit(ctx context.Context, id string, r Request) Result {
	identity, _ := json.Marshal(r)
	m := e.Files.ExecutePrepared(ctx, id, identity, func(ctx context.Context) (mutation.Request, error) {
		fail := func(code string) (mutation.Request, error) {
			reason := mutation.Reason("")
			if code == "stale" {
				reason = mutation.ReasonRevisionConflict
			}
			return mutation.Request{}, mutation.PrepareFailure{Code: mutation.Code(code), Reason: reason}
		}
		snap, err := e.Files.SnapshotForMutation(ctx, r.Path)
		if err != nil {
			return mutation.Request{}, mutation.PrepareFailure{Code: mutation.Code(errorCode(ctx, err)), Denial: permission.Failure(err), Reason: mutation.FailureReason(err)}
		}
		if snap.Revision != *r.Expected {
			return fail("stale")
		}
		if !snap.Revision.Exists {
			return fail("not_found")
		}
		if !utf8.Valid(snap.Data) || strings.IndexByte(string(snap.Data), 0) >= 0 {
			return fail("binary")
		}
		count := strings.Count(string(snap.Data), r.OldText)
		if count == 0 {
			return fail("no_match")
		}
		if count > 1 && !r.ReplaceAll {
			return fail("ambiguous")
		}
		content := strings.ReplaceAll(string(snap.Data), r.OldText, r.NewText)
		return mutation.Request{Version: mutation.Version, Changes: []mutation.Change{{Path: r.Path, Expected: *r.Expected, Content: []byte(content)}}}, nil
	})
	return Result{Version: Version, Code: string(m.Code), Reason: m.Reason, Path: r.Path, Mutation: &m, Denial: m.Denial}
}
