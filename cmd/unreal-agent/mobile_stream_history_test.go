//go:build linux || darwin

package main

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/inbox"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

// Seed real, complete turns in the canonical store before the wrapper opens
// it. Paging exercises the real Host, gateway, TUI and stream without doing
// a model request and a growing full-history scan for every old message.
func mobileTestSeedStreamHistory(t *testing.T, target mobileTarget) {
	t.Helper()
	ctx, id := t.Context(), session.ID(target.name)
	store, err := localfile.New(filepath.Join(target.dir, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.AcquireWriter(id)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if _, err = store.Create(ctx, id); err != nil {
		t.Fatal(err)
	}
	var previous session.TurnID
	for i := 0; i <= mobileTestPageItems; i++ {
		key := fmt.Sprintf("s12-%d", i)
		input := inbox.Input{ID: inbox.ID(key), Kind: inbox.InputExternal, Payload: []byte(`"s12"`)}
		if err := store.AppendInput(ctx, id, input); err != nil {
			t.Fatal(err)
		}
		turn := session.Turn{ID: session.TurnID(key), PreviousTurnID: previous, Type: session.TurnRegular}
		if err := store.AppendTurn(ctx, id, turn); err != nil {
			t.Fatal(err)
		}
		response := sessionstore.ModelResponse{TurnID: turn.ID, Response: llm.Response{Stop: llm.StopComplete, Output: []llm.Item{
			{Type: llm.ItemMessage, Data: llm.Message{Role: llm.RoleAssistant, Text: key}},
		}}}
		if err := store.AppendModelResponse(ctx, id, response); err != nil {
			t.Fatal(err)
		}
		previous = turn.ID
	}
}
