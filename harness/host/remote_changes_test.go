package host

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/operation"
)

func TestRemoteChangesIndependentReadersWrapAndReset(t *testing.T) {
	s := &Session{}
	read := func(after uint64, full bool, want ...operation.ID) uint64 {
		t.Helper()
		reset := false
		got := map[operation.ID]int{}
		rev, err := s.SyncRemoteOperations(after, func() { reset = true }, func(op operation.Operation) { got[op.ID]++ })
		expected := map[operation.ID]int{}
		for _, id := range want {
			expected[id]++
		}
		if err != nil || rev == 0 || reset != full || !reflect.DeepEqual(expected, got) {
			t.Fatalf("after=%d revision=%d reset=%v want reset=%v, got %v want %v err=%v", after, rev, reset, full, got, expected, err)
		}
		return rev
	}
	record := func(id operation.ID, typ operation.Type) {
		s.setOperation(operation.Operation{ID: id, Type: typ, Status: operation.StatusAwaiting})
	}
	cold := read(0, true)
	record("local", operation.TypeValue)
	if read(cold, false) != cold {
		t.Fatal("local operation invalidated child identity")
	}
	record("a", operation.TypeRemoteJob)
	record("a", operation.TypeRemoteJob)
	first := read(cold, false, "a")
	record("b", operation.TypeRemoteJob)
	read(cold, false, "a", "b")
	second := read(first, false, "b")
	for range remoteWindow {
		record("a", operation.TypeRemoteJob)
	}
	current := read(second, false, "a")
	read(first, true, "a", "b")
	record("a", operation.TypeValue)
	read(current, true, "b")
	s.remoteLog.reset()
	clear(s.remoteOperations)
	read(current, true)
	for i := range remoteWindow + 7 {
		record(operation.ID(fmt.Sprint(i)), operation.TypeRemoteJob)
	}
	current = readAllRemote(t, s, remoteWindow+7)
	record("updated", operation.TypeRemoteJob)
	read(current, false, "updated")
}

func readAllRemote(t *testing.T, s *Session, want int) uint64 {
	t.Helper()
	count := 0
	rev, err := s.SyncRemoteOperations(0, func() { count = 0 }, func(operation.Operation) { count++ })
	if err != nil || count != want {
		t.Fatalf("got %d expected %d: %v", count, want, err)
	}
	return rev
}
