//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"

	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/permission"
)

// mobileApprovalLimit is the page the reads of 5.2 ask for. The Host refuses a
// page that is not positive, and these reads are only for the generation and
// the permission state.
const mobileApprovalLimit = 1

// The notices of 5.3. "決定済み" is not an error: the card goes away with the
// stream's remove (5.3).
const (
	mobileApprovalAllowedText = "許可しました"
	mobileApprovalDeniedText  = "拒否しました"
	mobileApprovalDecidedText = "この操作は、すでに決まっています"
	mobileApprovalFailedText  = "承認待ちが更新されました。最新の内容を確認してもう一度選んでください"
	mobileApprovalNotSentText = "承認を送れませんでした。もう一度押してください"
)

// mobileApprovalRequest is the body of POST /sessions/{id}/approvals/{operation}
// (5.1). The pointer tells a missing allow from allow: false.
type mobileApprovalRequest struct {
	Allow      *bool  `json:"allow"`
	Generation string `json:"generation,omitzero"`
	Revision   uint64 `json:"revision,omitzero"`
}

// serveApproval answers POST /sessions/{id}/approvals/{operation} (5.1).
func (b *mobileBridge) serveApproval(w http.ResponseWriter, r *http.Request, id, operation string) {
	if r.Method != http.MethodPost {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では POST だけを使えます"})
		return
	}
	view := b.view(id)
	if view == nil {
		b.fail(w, r, mobileFail("not_open", nil))
		return
	}
	var request mobileApprovalRequest
	if err := json.UnmarshalDecode(jsontext.NewDecoder(r.Body), &request); err != nil {
		b.fail(w, r, mobileFail("invalid_input", err))
		return
	}
	if operation == "" || request.Allow == nil || (request.Generation == "") != (request.Revision == 0) {
		b.fail(w, r, mobileFail("invalid_input", nil))
		return
	}
	mobileReply(w, b.output, http.StatusOK, mobileDecide(r.Context(), view, operation, request))
}

// Legacy clients send just "allow". Their decision can be bound to the
// original card only as long as the card has never been updated. Never infer
// the revision from a fresh Inspect: another device may already have acted.
func mobileOriginalApproval(view *mobileView, operation string) (string, uint64) {
	view.mu.Lock()
	defer view.mu.Unlock()
	// Approval cards follow history. Start at the live end of the display.
	for i := len(view.parts) - 1; i >= 0; i-- {
		part := view.parts[i]
		if mobileHistoryPart(part.Kind) {
			break
		}
		if part.Kind != mobileKindApproval || part.ID != "a."+operation || part.Created != part.Changed {
			continue
		}
		var card mobileApprovalData
		if json.Unmarshal(part.Data, &card) == nil && card.Operation == operation {
			return card.Generation, card.Revision
		}
	}
	return "", 0
}

// mobileDecide applies one decision against the generation and permission
// revision that the user saw. A newer revision requires a new confirmation.
func mobileDecide(ctx context.Context, view *mobileView, operation string, request mobileApprovalRequest) any {
	view.permissionMu.Lock()
	defer view.permissionMu.Unlock()
	if request.Generation == "" {
		request.Generation, request.Revision = mobileOriginalApproval(view, operation)
	}
	current, err := view.permissions.Inspect(ctx, view.name, 0, mobileApprovalLimit)
	if err != nil {
		return mobileNotice(mobileLevelError, mobileApprovalNotSentText, false)
	}
	if !mobileApprovalWaits(current.Permissions, operation) {
		return mobileNotice(mobileLevelInfo, mobileApprovalDecidedText, false)
	}
	stale := mobileNotice(mobileLevelWarning, mobileApprovalFailedText, false)
	if request.Generation == "" || request.Revision == 0 {
		return mobileNotice(mobileLevelWarning, "承認の内容を確認できません。PC の /permissions で確認してください", false)
	}
	if request.Generation != current.Generation || request.Revision != current.Permissions.Revision {
		return stale
	}
	watch, err := mobileOpenWatch(view, request.Generation)
	if err != nil {
		return mobileWatchError(err, mobileApprovalNotSentText)
	}
	if !mobileApprovalWaits(watch.connection.Initial, operation) {
		return mobileNotice(mobileLevelInfo, mobileApprovalDecidedText, false)
	}
	if watch.connection.Initial.Revision != request.Revision {
		return stale
	}
	_, err = watch.connection.Request(ctx, permission.ControlRequest{Action: "decide", Expected: request.Revision, Operation: operation, Allow: *request.Allow})
	switch {
	case err == nil:
		return mobileApprovalText(*request.Allow)
	case !mobileApprovalStale(err):
		return mobileNotice(mobileLevelError, mobileApprovalNotSentText, false)
	}
	// A re-read only distinguishes a completed operation from a stale card.
	latest, err := view.permissions.Inspect(ctx, view.name, 0, mobileApprovalLimit)
	if err == nil && latest.Generation == request.Generation && !mobileApprovalWaits(latest.Permissions, operation) {
		return mobileNotice(mobileLevelInfo, mobileApprovalDecidedText, false)
	}
	return stale
}

// mobileApprovalWaits reports whether the state still waits for the operation.
func mobileApprovalWaits(state permission.ModeSnapshot, operation string) bool {
	for _, pending := range state.Pending {
		if pending.ID == operation {
			return true
		}
	}
	return false
}

// mobileApprovalStale reports whether the Host refused the decide because the
// revision or the key is out of date (5.2 step 4).
func mobileApprovalStale(err error) bool {
	var failure *gateway.Error
	return errors.As(err, &failure) && failure.Code == "stale_permission_control"
}

// mobileApprovalText is the notice of a decision that went through (5.3).
func mobileApprovalText(allow bool) mobileNoticeReply {
	if allow {
		return mobileNotice(mobileLevelInfo, mobileApprovalAllowedText, false)
	}
	return mobileNotice(mobileLevelInfo, mobileApprovalDeniedText, false)
}
