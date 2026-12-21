//go:build linux || darwin

package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestMobileCommandsI5Unregistered checks that a command name the bridge does
// not know is chat (3.1, 4.2, I5).
func TestMobileCommandsI5Unregistered(t *testing.T) {
	for _, line := range []string{"/xxx", "/childx", "/stops", "/"} {
		text, command := mobileRoute(line)
		if command {
			t.Errorf("mobileRoute(%q) = %q, command, want chat", line, text)
		}
		if text != line {
			t.Errorf("mobileRoute(%q) text = %q, want the line unchanged", line, text)
		}
	}
}

// TestMobileCommandsI6LeadingSpace checks that leading whitespace is removed
// for a command and kept for chat (4.2, I6).
func TestMobileCommandsI6LeadingSpace(t *testing.T) {
	tests := []struct {
		line    string
		text    string
		command bool
	}{
		{" /stop main", "/stop main", true},
		{"\n\t /stop", "/stop", true},
		{"  hello", "  hello", false},
		{" /stop foo", "/stop foo", true},
		{"\t/model refresh", "/model refresh", true},
	}
	for _, test := range tests {
		text, command := mobileRoute(test.line)
		if text != test.text || command != test.command {
			t.Errorf("mobileRoute(%q) = (%q, %v), want (%q, %v)", test.line, text, command, test.text, test.command)
		}
	}
}

// TestMobileCommandsI27List checks GET /commands returns the list of 3.3 in
// order (I27).
func TestMobileCommandsI27List(t *testing.T) {
	bridge := newMobileBridge(t.TempDir(), io.Discard)
	t.Cleanup(bridge.close)
	server := httptest.NewServer(bridge)
	t.Cleanup(server.Close)

	response, err := http.Get(server.URL + "/commands")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /commands = %d, want 200", response.StatusCode)
	}
	var reply mobileCommandsReply
	if err := json.UnmarshalDecode(jsontext.NewDecoder(response.Body), &reply); err != nil {
		t.Fatal(err)
	}
	want := []string{"/stop", "/resume", "/retry", "/model", "/model refresh", "/export", "/copy", "/permissions"}
	if len(reply.Commands) != len(want) {
		t.Fatalf("GET /commands = %d commands, want %d", len(reply.Commands), len(want))
	}
	for i, name := range want {
		if reply.Commands[i].Name != name {
			t.Errorf("commands[%d].name = %q, want %q", i, reply.Commands[i].Name, name)
		}
		if reply.Commands[i].Description == "" {
			t.Errorf("commands[%d] (%s) has no description", i, name)
		}
	}
}
