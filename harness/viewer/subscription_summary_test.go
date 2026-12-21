package viewer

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

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/operation"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/internal/testsession"
)

// Each subscription summary version's fingerprint of the stored and
// projected types, and the digest of the footer fixture's summaries. When
// either changes, increment subscriptionSummaryVersion and add its row; keep
// the earlier rows. Replace the current row only when the fixture changed.
var subscriptionSummaryVersions = map[int]struct{ types, summaries string }{
	1: {"41cb7a2101574ea9f4f582b32fdb951e11755e44b13001d8605ff515da382dc6", "91ab8e823efd43dd16912e9ff34c2b4a0763cdcfeaaa3ac34c155e6afebf78d2"},
	2: {"ace76d4294ec6811018954eb1563c907297b7223b000608a5d9aed5c842bf0b9", "a259d080547209a115f2ca4d55a101c88bccc436a888f3d6daa24afa91fe1638"},
	3: {"17f6522cebb93fb1309411168df6aaf3a003fb973fa9bfd2ccce56a7c33bbb36", "1c29b9b86276c3221d13863687a388ef5f10417d84c2556aa6f56932ccb6a2fd"},
}

type footerSubscription struct {
	dir   string
	store *localfile.Store
	f     testsession.FooterUsageFixture
}

func newFooterSubscription(t *testing.T) footerSubscription {
	t.Helper()
	dir := t.TempDir()
	f := testsession.WriteFooterUsageTree(t, dir)
	store, err := localfile.New(dir)
	must(t, err)
	return footerSubscription{dir: dir, store: store, f: f}
}

// tree projects the root's descendants. Its first change set is the root's
// latest RemoteJobs, as WatchDescendantSubscriptionUsage first passes them.
func (s footerSubscription) tree(t *testing.T, owner *host.Host) *subscriptionTree {
	t.Helper()
	ops := make(map[operation.ID]operation.Operation)
	var cursor localfile.SubscriptionCursor
	_, _, err := s.store.ReadSubscription(t.Context(), s.f.Root, &cursor, func() { clear(ops) }, func(sessionstore.Item) {},
		func(op operation.Operation) { ops[op.ID] = op })
	must(t, err)
	initial := true
	return &subscriptionTree{parent: s.f.Root, store: s.store, metrics: owner.ChildReadCacheMetrics(), byID: make(map[session.ID]*subscriptionNode),
		changes: func() (bool, []operation.Operation) {
			if !initial {
				return false, nil
			}
			initial = false
			return true, slices.Collect(maps.Values(ops))
		}}
}

// read returns the merged observations and the children in the order that
// the projection visited them.
func (s footerSubscription) read(t *testing.T, tree *subscriptionTree) (string, []session.ID) {
	t.Helper()
	latest, err := tree.read(t.Context())
	must(t, err)
	data, err := json.Marshal(latest, json.Deterministic(true))
	must(t, err)
	var order []session.ID
	for _, n := range tree.checked {
		order = append(order, n.id)
	}
	return string(data), order
}

// fresh reads as the first footer watch of a newly started Host.
func (s footerSubscription) fresh(t *testing.T) (string, []session.ID, host.ChildReadModeMemorySnapshot) {
	t.Helper()
	var owner host.Host
	tree := s.tree(t, &owner)
	defer tree.release()
	latest, order := s.read(t, tree)
	return latest, order, owner.MemorySnapshot().ChildReadCache.Subscription
}

func (s footerSubscription) recordPath(t *testing.T, handle string) string {
	t.Helper()
	path, err := s.store.ResolveSessionPath(s.f.Children[handle])
	must(t, err)
	return path
}

func (s footerSubscription) summaryPath(t *testing.T, handle string) string {
	t.Helper()
	return filepath.Join(filepath.Dir(s.recordPath(t, handle)), string(s.f.Children[handle])+".subscription.json")
}

func (s footerSubscription) recordSize(t *testing.T, handles ...string) uint64 {
	t.Helper()
	var size uint64
	for _, handle := range handles {
		info, err := os.Stat(s.recordPath(t, handle))
		must(t, err)
		size += uint64(info.Size())
	}
	return size
}

// readBytes is what reading the records counts, including the second view
// of each record's prefix that finds a fork boundary.
func (s footerSubscription) readBytes(t *testing.T, handles ...string) uint64 {
	t.Helper()
	var total uint64
	for _, handle := range handles {
		var cursor localfile.SubscriptionCursor
		read, _, err := s.store.ReadSubscription(t.Context(), s.f.Children[handle], &cursor, func() {}, func(sessionstore.Item) {}, func(operation.Operation) {})
		must(t, err)
		total += uint64(read)
	}
	return total
}

func (s footerSubscription) summarized(t *testing.T) []string {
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

func (s footerSubscription) summary(t *testing.T, handle string) subscriptionSummary {
	t.Helper()
	data, err := os.ReadFile(s.summaryPath(t, handle))
	must(t, err)
	summary, err := decodeSubscriptionSummary(data, s.f.Children[handle])
	must(t, err)
	return summary
}

func (s footerSubscription) records(t *testing.T) map[string][32]byte {
	t.Helper()
	return testsession.FileDigests(t, func(name string) bool {
		return !strings.HasSuffix(name, ".spend.json") && !strings.HasSuffix(name, ".subscription.json")
	}, s.dir, s.dir+"-archive")
}

func checkSameSubscription(t *testing.T, label, want, got string, wantOrder, gotOrder []session.ID) {
	t.Helper()
	if got != want || !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("%s differs:\nwant %s %v\n got %s %v", label, want, wantOrder, got, gotOrder)
	}
}

func TestSubscriptionSummaryProjectsArchivedChildrenWithoutReadingThem(t *testing.T) {
	s := newFooterSubscription(t)
	want, order, counts := s.fresh(t)
	if counts.SummaryReads != 0 || counts.SummaryWrites != 0 || len(order) != 6 {
		t.Fatalf("live tree: %+v, order %v", counts, order)
	}
	if _, err := os.Stat(s.dir + "-archive"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("live tree left summaries: %v", err)
	}
	// The grandchild's window is reached only through the lead's starts.
	for _, window := range []string{`"Window":"seven_day_opus","Status":"allowed","UsedPercent":10`, `"Window":"seven_day","Status":"allowed","UsedPercent":55`} {
		if !strings.Contains(want, window) {
			t.Fatalf("fixture observations have no %s: %s", window, want)
		}
	}

	testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
	for _, handle := range testsession.FooterArchived {
		path := filepath.Join(filepath.Dir(s.recordPath(t, handle)), string(s.f.Children[handle])+".analysis.json")
		must(t, os.WriteFile(path, []byte(`{"fixture":"analysis"}`), 0o600))
	}
	records := s.records(t)
	got, gotOrder, counts := s.fresh(t)
	checkSameSubscription(t, "first Host after archiving", want, got, order, gotOrder)
	if counts.SummaryReads != 0 || counts.SummaryWrites != 4 {
		t.Fatalf("first Host after archiving: %+v", counts)
	}
	// Not the live child or the child whose archive is pending.
	if got := s.summarized(t); !slices.Equal(got, testsession.FooterArchived) {
		t.Fatalf("summarized %v, want %v", got, testsession.FooterArchived)
	}
	for _, handle := range testsession.FooterArchived {
		if end := s.summary(t, handle).End; uint64(end.Size) != s.recordSize(t, handle) {
			t.Fatalf("%s summary identifies %+v", handle, end)
		}
	}

	got, gotOrder, counts = s.fresh(t)
	checkSameSubscription(t, "Host with summaries", want, got, order, gotOrder)
	if read := s.readBytes(t, "live", "pending"); counts.SummaryReads != 4 || counts.SummaryWrites != 0 || counts.ReadBytes != read {
		t.Fatalf("Host with summaries: %+v, want 4 summary reads and %d record bytes", counts, read)
	}
	// The sidecar's host.child_read_cache.subscription names.
	if data, err := json.Marshal(counts); err != nil || !strings.Contains(string(data), `"summary_reads":4,"summary_writes":0`) {
		t.Fatalf("sidecar subscription: %s %v", data, err)
	}
	if after := s.records(t); !reflect.DeepEqual(after, records) {
		t.Fatal("watching subscriptions changed a record or another reader's file")
	}
	for _, handle := range testsession.FooterArchived {
		testsession.ScrambleRecord(t, s.recordPath(t, handle))
	}
	var owner host.Host
	tree := s.tree(t, &owner)
	defer tree.release()
	got, gotOrder = s.read(t, tree)
	checkSameSubscription(t, "Host with summaries of scrambled records", want, got, order, gotOrder)
	// The next scan checks the sealed records without reading them.
	before := owner.MemorySnapshot().ChildReadCache.Subscription
	got, gotOrder = s.read(t, tree)
	checkSameSubscription(t, "next scan", want, got, order, gotOrder)
	if after := owner.MemorySnapshot().ChildReadCache.Subscription; after.ReadBytes != before.ReadBytes || after.Hits != before.Hits+6 || after.SummaryReads != 4 {
		t.Fatalf("next scan: before %+v, after %+v", before, after)
	}
}

// growOld appends to old's archived record a window newer than today's.
func (s footerSubscription) growOld(t *testing.T) {
	t.Helper()
	at := time.Date(2026, 12, 6, 23, 50, 0, 0, time.UTC)
	testsession.AppendItem(t, s.recordPath(t, "old"), at, sessionstore.ItemHostRecord, sessionstore.HostRecord{Version: 1, Kind: sessionstore.HostActivity,
		Activity: &llm.ActivityRecord{Kind: llm.ActivitySubscriptionUsage, Provider: "claude", ID: "window", Model: "opus",
			Subscription: []llm.SubscriptionUsage{{Window: "seven_day", Status: "allowed", UsedPercent: new(60.0), ResetsAt: at.Add(5 * time.Hour)}}}})
}

func (s footerSubscription) editSummary(t *testing.T, handle string, edit func([]byte) []byte) {
	t.Helper()
	path := s.summaryPath(t, handle)
	data, err := os.ReadFile(path)
	must(t, err)
	edited := edit(data)
	if bytes.Equal(edited, data) {
		t.Fatalf("summary unchanged: %s", data)
	}
	must(t, os.WriteFile(path, edited, 0o600))
}

// A summary that does not describe the archived record, or that this version
// cannot read, is not used: the record is read and the summary rewritten.
func TestSubscriptionSummaryRebuildsSummariesThatDoNotMatch(t *testing.T) {
	for _, c := range []struct {
		name    string
		change  func(t *testing.T, s footerSubscription)
		changed bool
	}{
		{"grown", func(t *testing.T, s footerSubscription) { s.growOld(t) }, true},
		{"replaced", func(t *testing.T, s footerSubscription) {
			path := s.recordPath(t, "old")
			info, err := os.Stat(path)
			must(t, err)
			must(t, os.Chtimes(path, time.Time{}, info.ModTime().Add(-time.Hour)))
		}, false},
		{"version", func(t *testing.T, s footerSubscription) {
			s.editSummary(t, "old", func(data []byte) []byte {
				return bytes.Replace(data, fmt.Appendf(nil, `{"Version":%d,`, subscriptionSummaryVersion), fmt.Appendf(nil, `{"Version":%d,`, subscriptionSummaryVersion+1), 1)
			})
		}, false},
		{"torn", func(t *testing.T, s footerSubscription) {
			s.editSummary(t, "old", func(data []byte) []byte { return data[:len(data)/2] })
		}, false},
		{"unknown member", func(t *testing.T, s footerSubscription) {
			s.editSummary(t, "old", func(data []byte) []byte {
				return bytes.Replace(data, fmt.Appendf(nil, `{"Version":%d,`, subscriptionSummaryVersion), fmt.Appendf(nil, `{"Version":%d,"Provider":"claude",`, subscriptionSummaryVersion), 1)
			})
		}, false},
		{"another session", func(t *testing.T, s footerSubscription) {
			data, err := os.ReadFile(s.summaryPath(t, "lead"))
			must(t, err)
			must(t, os.WriteFile(s.summaryPath(t, "old"), data, 0o600))
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newFooterSubscription(t)
			want, order, _ := s.fresh(t)
			testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
			var owner host.Host
			serving := s.tree(t, &owner)
			defer serving.release()
			got, gotOrder := s.read(t, serving)
			checkSameSubscription(t, "serving", want, got, order, gotOrder)
			c.change(t, s)
			got, gotOrder, counts := s.fresh(t)
			if c.changed {
				// The serving Host follows the record; the new one must agree.
				if want, _ = s.read(t, serving); !strings.Contains(want, `"UsedPercent":60`) {
					t.Fatalf("grown record: %s", want)
				}
			}
			checkSameSubscription(t, c.name, want, got, order, gotOrder)
			if counts.SummaryReads != 3 || counts.SummaryWrites != 1 {
				t.Fatalf("%s: %+v, want 3 summary reads and old's summary rewritten", c.name, counts)
			}
			info, err := os.Stat(s.recordPath(t, "old"))
			must(t, err)
			if end := s.summary(t, "old").End; end.Size != info.Size() || !end.ModTime.Equal(info.ModTime()) {
				t.Fatalf("%s: rewritten summary identifies %+v", c.name, end)
			}
			got, gotOrder, counts = s.fresh(t)
			checkSameSubscription(t, c.name+", rewritten", want, got, order, gotOrder)
			if counts.SummaryReads != 4 || counts.SummaryWrites != 0 {
				t.Fatalf("%s, rewritten: %+v", c.name, counts)
			}
		})
	}
}

// A Host that projected a child from its summary follows the record when it
// changes later, as the Host that read the record does.
func TestSubscriptionSummaryFollowsARecordThatChangesLater(t *testing.T) {
	s := newFooterSubscription(t)
	testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
	var servingOwner, owner host.Host
	serving := s.tree(t, &servingOwner)
	defer serving.release()
	want, order := s.read(t, serving)
	tree := s.tree(t, &owner)
	defer tree.release()
	got, gotOrder := s.read(t, tree)
	checkSameSubscription(t, "summaries", want, got, order, gotOrder)
	s.growOld(t)
	if want, _ = s.read(t, serving); !strings.Contains(want, `"UsedPercent":60`) {
		t.Fatalf("grown record: %s", want)
	}
	got, gotOrder = s.read(t, tree)
	checkSameSubscription(t, "after the record grew", want, got, order, gotOrder)
	if counts := owner.MemorySnapshot().ChildReadCache.Subscription; counts.SummaryReads != 4 || counts.SummaryWrites != 0 || counts.ReadBytes < s.recordSize(t, "old") {
		t.Fatalf("after the record grew: %+v", counts)
	}
}

func TestSubscriptionSummaryGzipTree(t *testing.T) {
	s := newFooterSubscription(t)
	want, order, _ := s.fresh(t)
	testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
	must(t, s.store.ConvertArchives(t.Context(), true, 0, nil))
	for pass := range 2 {
		got, gotOrder, counts := s.fresh(t)
		checkSameSubscription(t, "gzip", want, got, order, gotOrder)
		if pass == 1 && counts.SummaryReads != uint64(len(testsession.FooterArchived)) {
			t.Fatal("did not resume gzip summaries", counts)
		}
	}
	must(t, s.store.ConvertArchives(t.Context(), false, 0, nil))
	got, gotOrder, _ := s.fresh(t)
	checkSameSubscription(t, "restored", want, got, order, gotOrder)
}

func TestSubscriptionSummaryVersion(t *testing.T) {
	types := fmt.Sprintf("%x", sha256.Sum256([]byte(subscriptionSummaryTypes(t))))
	s := newFooterSubscription(t)
	testsession.ArchiveFooterUsageTree(t, s.store, s.dir, s.f)
	s.fresh(t)
	h := sha256.New()
	for _, handle := range testsession.FooterArchived {
		summary := s.summary(t, handle)
		summary.End = localfile.ArchivedAnalysisEnd{} // the identity of the file, not a derivation
		data, err := encodeSubscriptionSummary(summary)
		must(t, err)
		h.Write(data)
		h.Write([]byte{'\n'})
	}
	summaries := fmt.Sprintf("%x", h.Sum(nil))
	if want, ok := subscriptionSummaryVersions[subscriptionSummaryVersion]; !ok || want.types != types || want.summaries != summaries {
		t.Fatalf("subscription summaries changed at version %d: types %s, summaries %s; recorded %+v.\n"+
			"Increment subscriptionSummaryVersion and add a row when a stored or projected type or a derivation changed.",
			subscriptionSummaryVersion, types, summaries, want)
	}
}

// subscriptionSummaryTypes describes the fields of every type that a summary
// stores, which decide its JSON layout, and of the viewer types that the
// replay projects into. JSON drops unexported fields, so a stored type must
// not have them.
func subscriptionSummaryTypes(t *testing.T) string {
	const module = "github.com/unreallabsai/unreal-agent/"
	local := reflect.TypeFor[subscriptionNode]().PkgPath()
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
	walk(reflect.TypeFor[subscriptionSummary](), true)
	walk(reflect.TypeFor[subscriptionNode](), false)
	return b.String()
}
