//go:build linux || darwin

package main

import (
	"testing"

	"github.com/unreallabsai/unreal-agent/cmd/internal/agentrunner"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/tool"
)

// TestRecordToolsSurviveEveryMode pins that the claude_code and antigravity_cli
// record-only names stay permitted under every permission mode, the Read Only
// baseline included, while ordinary tools still follow the baseline.
func TestRecordToolsSurviveEveryMode(t *testing.T) {
	baseline, err := permission.New(agentrunner.WithCLIRecords(permission.Config{Tools: []string{tool.ReadName, tool.GrepName, tool.GlobName}}))
	if err != nil {
		t.Fatal(err)
	}
	defer baseline.Close()
	maximum, err := permission.New(agentrunner.WithCLIRecords(permission.Config{Tools: append(tool.StaticNames(), tool.BashName), ProcessMode: permission.ProcessUnrestricted, FilesystemUnrestricted: true, NetworkUnrestricted: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer maximum.Close()
	controller := permission.NewController(t.Context(), baseline, maximum, 0)
	defer controller.Close()
	key, release := controller.AcquireControl()
	defer release()
	for _, mode := range []permission.Mode{permission.ReadOnly, permission.Ask, permission.FullAccess} {
		t.Run(mode.Label(), func(t *testing.T) {
			if err := controller.SetMode(key, controller.Snapshot().Revision, mode); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{tool.ClaudeCodeName, tool.AntigravityCLIName} {
				permit := <-controller.Request(permission.WithController(t.Context(), controller), permission.Request{ID: "record-" + string(mode) + "-" + name, Tool: name})
				if permit.Denial != nil {
					permit.Release()
					t.Fatalf("%s denied in %s: %v", name, mode.Label(), permit.Denial)
				}
				grant := permission.FromContext(permit.Context)
				toolErr := grant.CheckTool(name)
				var bashErr error
				if mode != permission.FullAccess {
					bashErr = grant.CheckTool(tool.BashName)
				}
				permit.Release()
				if toolErr != nil {
					t.Fatalf("%s missing from the %s grant: %v", name, mode.Label(), toolErr)
				}
				if mode != permission.FullAccess && bashErr == nil {
					t.Fatalf("Bash escaped the %s baseline", mode.Label())
				}
			}
		})
	}
}
