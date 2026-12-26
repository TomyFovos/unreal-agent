package subagent_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	sub "github.com/unreallabsai/unreal-agent/harness/subagent"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

// Each spend summary version's fingerprint of the stored and projected
// types, and the digest of the footer fixture's summaries. When either
// changes, increment spendSummaryVersion and add its row; keep the earlier
// rows. Replace the current row only when the fixture itself changed.
var spendSummaryVersions = map[int]struct{ types, summaries string }{
	1: {"a94149688073ef49578dea9b992ed13960b9b1e84c36c0652c3906d32662f700", "b5b3618208be08f2620635533d4ae768d9262b1a46a95affbd12e415bf3f96d4"},
	2: {"fec6ad15c86825cc0f296e70def3feab7304d80069ab7bbb4e9121d3ea42d4df", "1873a328303a515317cd4b81899a552f2b8c0ce32f81bb7c1af62784bdb09fa4"},
	3: {"2d35ef57d59197c783501e84b457e1e6daae0d326fe0cf3463af202675c7df83", "795633719e07cf2f7bcb35de10e9f5c2de8a5fe6ad95911fc74682eb18c5811d"},
	4: {"24c67622a35199885dcd6fc77a64cc64b7cf2f5788d65c3c34451aab9c028305", "ac2ca506343b43337715884043c95c24792dca54a5a4b7cccf76579e7b085c2d"},
	5: {"24c67622a35199885dcd6fc77a64cc64b7cf2f5788d65c3c34451aab9c028305", "1f3955da18cc4491258e43f84de7148f92fcea7d3023b3b1dce671bc3db316b0"},
}

type footerSpend struct {
	dir   string
	store *localfile.Store
	f     testsession.FooterUsageFixture
}

func newFooterSpend(t *testing.T) footerSpend {
	t.Helper()
	dir := t.TempDir()
	f := testsession.WriteFooterUsageTree(t, dir)
	store, err := localfile.New(dir)
	checkSpend(t, err)
	return footerSpend{dir: dir, store: store, f: f}
}

func checkSpend(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (s footerSpend) read(t *testing.T, r *sub.UsageReader, now time.Time) string {
	t.Helper()
	spend, err := r.ReadSpend(t.Context(), s.f.Root, now)
	checkSpend(t, err)
	data, err := json.Marshal(spend, json.Deterministic(true))
	checkSpend(t, err)
	return string(data)
}

// fresh reads the spend as the first footer poll of a newly started Host.
func (s footerSpend) fresh(t *testing.T, now time.Time) (string, sub.UsageMemoryStats) {
	t.Helper()
	r, err := sub.OpenUsageReader(s.dir)
	checkSpend(t, err)
	return s.read(t, r, now), r.MemorySnapshot()
}

func (s footerSpend) id(handle string) session.ID {
	if handle == "main" {
		return s.f.Root
	}
	return s.f.Children[handle]
}

func (s footerSpend) recordPath(t *testing.T, handle string) string {
	t.Helper()
	path, err := s.store.ResolveSessionPath(s.id(handle))
	checkSpend(t, err)
	return path
}

func (s footerSpend) summaryPath(t *testing.T, handle string) string {
	t.Helper()
	return filepath.Join(filepath.Dir(s.recordPath(t, handle)), string(s.id(handle))+".spend.json")
}

func (s footerSpend) recordSize(t *testing.T, handles ...string) int64 {
	t.Helper()
	var size int64
	for _, handle := range handles {
		info, err := os.Stat(s.recordPath(t, handle))
		checkSpend(t, err)
		size += info.Size()
	}
	return size
}

// summarized lists the children with a spend summary beside their records.
func (s footerSpend) summarized(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, handle := range slices.Sorted(maps.Keys(s.f.Children)) {
		if _, err := os.Stat(s.summaryPath(t, handle)); err == nil {
			out = append(out, handle)
		} else if !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	return out
}

func (s footerSpend) summaryEnd(t *testing.T, handle string) localfile.ArchivedAnalysisEnd {
	t.Helper()
	data, err := os.ReadFile(s.summaryPath(t, handle))
	checkSpend(t, err)
	end, err := sub.SpendSummaryEnd(data, s.id(handle))
	checkSpend(t, err)
	return end
}

// records digests every file but the footer's summaries.
func (s footerSpend) records(t *testing.T) map[string][32]byte {
	t.Helper()
	return testsession.FileDigests(t, func(name string) bool {
		return !strings.HasSuffix(name, ".spend.json") && !strings.HasSuffix(name, ".subscription.json")
	}, s.dir, s.dir+"-archive")
}

// The /analyze summary beside an archived record belongs to another reader.
func (s footerSpend) keepAnalysis(t *testing.T) {
	t.Helper()
	for _, handle := range testsession.FooterArchived {
		path := filepath.Join(filepath.Dir(s.recordPath(t, handle)), string(s.id(handle))+".analysis.json")
		checkSpend(t, os.WriteFile(path, []byte(`{"fixture":"analysis"}`), 0o600))
	}
}

func checkSameSpend(t *testing.T, label, want, got string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s spend differs:\nwant %s\n got %s", label, want, got)
	}
}

func TestSpendSummaryProjectsArchivedChildrenWithoutReadingThem(t *testing.T) {
	s := newFooterSpend(t)
	now := s.f.Now
	want, counts := s.fresh(t, now)
	if counts.SummaryReads != 0 || counts.SummaryWrites != 0 {
		t.Fatalf("live tree: %+v", counts)
	}
	if _, err := os.Stat(s.dir + "-archive"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("live tree left summaries: %v", err)
	}
	// Old's EUR and worker's GBP rows exist only because their charges are
	// known; only today's and the root's charges fall on Now's day.
	for _, row := range []string{`{"Provider":"metered","Currency":"EUR",`, `{"Provider":"other","Currency":"GBP","Today":0,`, `{"Provider":"metered","Currency":"USD","Today":0.75,"Hourly":`} {
		if !strings.Contains(want, row) {
			t.Fatalf("fixture spend has no %s: %s", row, want)
		}
	}

	testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
	s.keepAnalysis(t)
	records := s.records(t)
	got, counts := s.fresh(t, now)
	checkSameSpend(t, "first Host after archiving", want, got)
	if counts.SummaryReads != 0 || counts.SummaryWrites != 4 {
		t.Fatalf("first Host after archiving: %+v", counts)
	}
	// Not the root, the live child, or the child whose archive is pending.
	if got := s.summarized(t); !slices.Equal(got, testsession.FooterArchived) {
		t.Fatalf("summarized %v, want %v", got, testsession.FooterArchived)
	}
	for _, handle := range testsession.FooterArchived {
		if end := s.summaryEnd(t, handle); end.Size != s.recordSize(t, handle) {
			t.Fatalf("%s summary identifies %+v", handle, end)
		}
	}

	// Today's samples are in the current windows; the others' are not.
	got, counts = s.fresh(t, now)
	checkSameSpend(t, "Host with summaries", want, got)
	if read := s.recordSize(t, "main", "live", "today", "pending"); counts.SummaryReads != 3 || counts.SummaryWrites != 0 || counts.BytesRead.Report != read {
		t.Fatalf("Host with summaries: %+v, want 3 summary reads and %d record bytes", counts, read)
	}
	// The sidecar's host.usage names.
	if data, err := json.Marshal(counts); err != nil || !strings.Contains(string(data), `"summary_reads":3,"summary_writes":0`) {
		t.Fatalf("sidecar usage: %s %v", data, err)
	}
	if after := s.records(t); !reflect.DeepEqual(after, records) {
		t.Fatal("reading spend changed a record or another reader's file")
	}
	for _, handle := range []string{"old", "lead", "worker"} {
		testsession.ScrambleRecord(t, s.recordPath(t, handle))
	}
	r, err := sub.OpenUsageReader(s.dir)
	checkSpend(t, err)
	checkSameSpend(t, "Host with summaries of scrambled records", want, s.read(t, r, now))
	// A later poll of the same Host checks the sealed records without
	// reading them.
	before := r.MemorySnapshot()
	s.read(t, r, now.Add(15*time.Second))
	if after := r.MemorySnapshot(); after.BytesRead != before.BytesRead || after.SummaryReads != 3 {
		t.Fatalf("second poll: before %+v, after %+v", before, after)
	}
}

func TestSpendSummaryGzipTree(t *testing.T) {
	s := newFooterSpend(t)
	want, _ := s.fresh(t, s.f.Now)
	testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
	for _, compress := range []bool{true, false} {
		checkSpend(t, s.store.ConvertArchives(t.Context(), compress, 0, nil))
		got, cold := s.fresh(t, s.f.Now)
		checkSameSpend(t, "converted", want, got)
		if cold.SummaryWrites != 4 {
			t.Fatal("summary rebuild", cold)
		}
		got, warm := s.fresh(t, s.f.Now)
		checkSameSpend(t, "restart", want, got)
		if warm.SummaryReads != 3 || warm.SummaryWrites != 0 {
			t.Fatal("summary reuse", warm)
		}
	}
}

// A summary serves only a child whose samples all precede the cutoff of the
// poll's clock, in any order of clocks.
func TestSpendSummaryFollowsTheCutoff(t *testing.T) {
	s := newFooterSpend(t)
	now := s.f.Now
	clocks := []time.Time{now, now.Add(48 * time.Hour), now.Add(-24 * time.Hour), now.Add(-48 * time.Hour),
		time.Date(2026, 12, 7, 9, 0, 0, 0, time.FixedZone("JST", 9*3600))}
	want := make([]string, len(clocks))
	for i, clock := range clocks {
		want[i], _ = s.fresh(t, clock)
	}
	testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
	s.fresh(t, now)
	// today's last sample precedes the cutoff two days later; old, lead and
	// worker are sampled after the cutoff two days earlier.
	reads := []int64{3, 4, 3, 0, 3}
	for i, clock := range clocks {
		got, counts := s.fresh(t, clock)
		checkSameSpend(t, clock.String(), want[i], got)
		if counts.SummaryReads != reads[i] || counts.SummaryWrites != 0 {
			t.Fatalf("%s: %+v, want %d summary reads", clock, counts, reads[i])
		}
	}
	r, err := sub.OpenUsageReader(s.dir)
	checkSpend(t, err)
	for _, i := range []int{0, 3, 1, 0, 4} {
		checkSameSpend(t, "one Host at "+clocks[i].String(), want[i], s.read(t, r, clocks[i]))
	}
}

// A child projected from its summary serves spend only. Any other read of
// the same Host replays the record and gets what a new reader gets.
func TestSpendSummaryDoesNotReachOtherReads(t *testing.T) {
	s := newFooterSpend(t)
	now := s.f.Now
	want, _ := s.fresh(t, now)
	testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
	s.fresh(t, now)
	r, err := sub.OpenUsageReader(s.dir)
	checkSpend(t, err)
	checkSameSpend(t, "summaries", want, s.read(t, r, now))
	if counts := r.MemorySnapshot(); counts.SummaryReads != 3 {
		t.Fatalf("summaries: %+v", counts)
	}
	report, err := r.Read(t.Context(), s.f.Root, now, time.Hour)
	checkSpend(t, err)
	other, err := sub.OpenUsageReader(s.dir)
	checkSpend(t, err)
	expected, err := other.Read(t.Context(), s.f.Root, now, time.Hour)
	checkSpend(t, err)
	a, err := json.Marshal(report, json.Deterministic(true))
	checkSpend(t, err)
	b, err := json.Marshal(expected, json.Deterministic(true))
	checkSpend(t, err)
	if !bytes.Equal(a, b) {
		t.Fatalf("report after summaries:\n got %s\nwant %s", a, b)
	}
	checkSameSpend(t, "after the report", want, s.read(t, r, now))
	if counts := r.MemorySnapshot(); counts.SummaryReads != 3 || counts.SummaryWrites != 0 {
		t.Fatalf("after the report: %+v", counts)
	}
}

// A summary that does not describe the archived record, or that this version
// cannot read, is not used: the record is read and the summary rewritten.
func TestSpendSummaryRebuildsSummariesThatDoNotMatch(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(t *testing.T, s footerSpend)
		// whether the change makes a difference to spend
		changed bool
	}{
		{"grown", growOld, true},
		{"replaced", func(t *testing.T, s footerSpend) {
			path := s.recordPath(t, "old")
			info, err := os.Stat(path)
			checkSpend(t, err)
			checkSpend(t, os.Chtimes(path, time.Time{}, info.ModTime().Add(-time.Hour)))
		}, false},
		{"previous version", func(t *testing.T, s footerSpend) {
			editSummary(t, s, "old", func(data []byte) []byte {
				return bytes.Replace(data, fmt.Appendf(nil, `{"Version":%d,`, sub.SpendSummaryVersion), fmt.Appendf(nil, `{"Version":%d,`, sub.SpendSummaryVersion-1), 1)
			})
		}, false},
		{"version", func(t *testing.T, s footerSpend) {
			editSummary(t, s, "old", func(data []byte) []byte {
				return bytes.Replace(data, fmt.Appendf(nil, `{"Version":%d,`, sub.SpendSummaryVersion), fmt.Appendf(nil, `{"Version":%d,`, sub.SpendSummaryVersion+1), 1)
			})
		}, false},
		{"torn", func(t *testing.T, s footerSpend) {
			editSummary(t, s, "old", func(data []byte) []byte { return data[:len(data)/2] })
		}, false},
		{"unknown member", func(t *testing.T, s footerSpend) {
			editSummary(t, s, "old", func(data []byte) []byte {
				return bytes.Replace(data, []byte(`{"Version":`), []byte(`{"Samples":[],"Version":`), 1)
			})
		}, false},
		{"another session", func(t *testing.T, s footerSpend) {
			data, err := os.ReadFile(s.summaryPath(t, "lead"))
			checkSpend(t, err)
			checkSpend(t, os.WriteFile(s.summaryPath(t, "old"), data, 0o600))
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newFooterSpend(t)
			now := s.f.Now
			want, _ := s.fresh(t, now)
			testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
			serving, err := sub.OpenUsageReader(s.dir)
			checkSpend(t, err)
			checkSameSpend(t, "serving", want, s.read(t, serving, now))
			c.change(t, s)
			got, counts := s.fresh(t, now)
			if c.changed {
				// The serving Host follows the record; the new one must agree.
				if want = s.read(t, serving, now); !strings.Contains(want, `"CHF"`) {
					t.Fatalf("grown record: %s", want)
				}
			}
			checkSameSpend(t, c.name, want, got)
			if counts.SummaryReads != 2 || counts.SummaryWrites != 1 {
				t.Fatalf("%s: %+v, want 2 summary reads and old's summary rewritten", c.name, counts)
			}
			info, err := os.Stat(s.recordPath(t, "old"))
			checkSpend(t, err)
			if end := s.summaryEnd(t, "old"); end.Size != info.Size() || !end.ModTime.Equal(info.ModTime()) {
				t.Fatalf("%s: rewritten summary identifies %+v", c.name, end)
			}
			got, counts = s.fresh(t, now)
			checkSameSpend(t, c.name+", rewritten", want, got)
			if counts.SummaryReads != 3 || counts.SummaryWrites != 0 {
				t.Fatalf("%s, rewritten: %+v", c.name, counts)
			}
		})
	}
}

// growOld appends to old's archived record a charge in a new currency that
// still precedes Now's spend cutoff.
func growOld(t *testing.T, s footerSpend) {
	t.Helper()
	testsession.AppendItem(t, s.recordPath(t, "old"), time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC), sessionstore.ItemModelResponse,
		sessionstore.ModelResponse{TurnID: "chf", Response: llm.Response{ID: "chf", Provider: "metered", Model: "fixture", Stop: llm.StopComplete,
			Usage: llm.Usage{InputTokens: 1, OutputTokens: 1, Charge: &llm.Charge{Currency: "CHF", BillingSource: "plan", Charged: new(0.1), List: new(0.1)}}}})
}

// A Host that projected a child from its summary follows the record when it
// changes later, as the Host that read the record does.
func TestSpendSummaryFollowsARecordThatChangesLater(t *testing.T) {
	s := newFooterSpend(t)
	now := s.f.Now
	testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
	serving, err := sub.OpenUsageReader(s.dir)
	checkSpend(t, err)
	want := s.read(t, serving, now)
	r, err := sub.OpenUsageReader(s.dir)
	checkSpend(t, err)
	checkSameSpend(t, "summaries", want, s.read(t, r, now))
	growOld(t, s)
	if want = s.read(t, serving, now); !strings.Contains(want, `"CHF"`) {
		t.Fatalf("grown record: %s", want)
	}
	checkSameSpend(t, "after the record grew", want, s.read(t, r, now))
	if counts := r.MemorySnapshot(); counts.SummaryReads != 3 || counts.SummaryWrites != 0 || counts.BytesRead.Report < s.recordSize(t, "old") {
		t.Fatalf("after the record grew: %+v", counts)
	}
}

func editSummary(t *testing.T, s footerSpend, handle string, edit func([]byte) []byte) {
	t.Helper()
	path := s.summaryPath(t, handle)
	data, err := os.ReadFile(path)
	checkSpend(t, err)
	edited := edit(data)
	if bytes.Equal(edited, data) {
		t.Fatalf("summary unchanged: %s", data)
	}
	checkSpend(t, os.WriteFile(path, edited, 0o600))
}

func TestSpendSummaryVersion(t *testing.T) {
	types := fmt.Sprintf("%x", sha256.Sum256([]byte(spendSummaryTypes(t))))
	s := newFooterSpend(t)
	testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
	s.fresh(t, s.f.Now)
	h := sha256.New()
	for _, handle := range testsession.FooterArchived {
		data, err := os.ReadFile(s.summaryPath(t, handle))
		checkSpend(t, err)
		canonical, err := sub.CanonicalSpendSummary(data, s.id(handle))
		checkSpend(t, err)
		h.Write(canonical)
		h.Write([]byte{'\n'})
	}
	summaries := fmt.Sprintf("%x", h.Sum(nil))
	if want, ok := spendSummaryVersions[sub.SpendSummaryVersion]; !ok || want.types != types || want.summaries != summaries {
		t.Fatalf("spend summaries changed at version %d: types %s, summaries %s; recorded %+v.\n"+
			"Increment spendSummaryVersion and add a row when a stored or projected type or a derivation changed.", sub.SpendSummaryVersion, types, summaries, want)
	}
}

// spendSummaryTypes describes the fields of every type that a summary
// stores, which decide its JSON layout, and of the subagent types that the
// replay projects into. JSON drops unexported fields, so a stored type must
// not have them.
func spendSummaryTypes(t *testing.T) string {
	const module = "github.com/unreallabsai/unreal-agent/"
	stored, projected := sub.SpendSummaryTypes[0], sub.SpendSummaryTypes[1]
	local := projected.PkgPath()
	var b strings.Builder
	seen := make(map[reflect.Type]bool)
	var walk func(reflect.Type, bool)
	walk = func(typ reflect.Type, stored bool) {
		switch typ.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(typ.Elem(), stored)
			return
		case reflect.Map:
			walk(typ.Key(), stored)
			walk(typ.Elem(), stored)
			return
		case reflect.Struct:
		default:
			return
		}
		pkg := typ.PkgPath()
		if typ.Name() != "" && !strings.HasPrefix(pkg, module) || !stored && pkg != local || seen[typ] {
			return
		}
		seen[typ] = true
		fmt.Fprintf(&b, "%s %s {\n", pkg, typ)
		for i := range typ.NumField() {
			f := typ.Field(i)
			fmt.Fprintf(&b, "\t%s %s %q\n", f.Name, f.Type, f.Tag)
			if stored && !f.IsExported() {
				t.Errorf("summary type %s stores unexported field %s", typ, f.Name)
			}
			walk(f.Type, stored)
		}
		b.WriteString("}\n")
	}
	walk(stored, true)
	walk(projected, false)
	return b.String()
}
