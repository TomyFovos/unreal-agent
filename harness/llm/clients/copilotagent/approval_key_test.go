package copilotagent

import (
	"path/filepath"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/permission"
)

func TestCopilotAmbiguousRequestsStayOneOff(t *testing.T) {
	ctx, controller, key := modeContext(t, permission.Ask)
	a := &approver{dir: t.TempDir()}
	for _, req := range []permissionRequestedData{
		shellRequest("shell", "c1", "go test ./..."),
		{RequestID: "write", PermissionRequest: permissionRequest{Kind: kindWrite, FileName: filepath.Join(a.dir, "one.txt")}},
	} {
		done := make(chan bool, 1)
		go func() {
			ok, _ := a.decide(ctx, req)
			done <- ok
		}()
		p := answerPending(t, controller, key, false)
		if <-done || p.CanRemember {
			t.Fatalf("%s unexpectedly reusable or approved", p.ID)
		}
	}
}
