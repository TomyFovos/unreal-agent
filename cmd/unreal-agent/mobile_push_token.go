//go:build linux || darwin

package main

import (
	"encoding/json/v2"
	"io"
	"net/http"
)

// mobilePushTokenBodyLimit is the largest body PUT /notifications/push-token
// reads.
const mobilePushTokenBodyLimit = 4 << 10

// servePushToken answers PUT and DELETE /notifications/push-token: the
// phone registers or removes its push token for its own device.
func (b *mobileBridge) servePushToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut && r.Method != http.MethodDelete {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では PUT と DELETE だけを使えます"})
		return
	}
	auth := mobileAuthFor(b.home)
	if g, _ := r.Context().Value(mobileGuardKey{}).(*mobileGuard); g != nil {
		auth = g.auth
	}
	key := mobileRequestDevice(r.Context())
	var token mobilePushToken
	if r.Method == http.MethodPut {
		var err error
		token, err = mobileReadPushToken(r)
		if err != nil {
			b.fail(w, r, err)
			return
		}
	}
	err := auth.mobileUpdateState(func(state *mobileState) error {
		index := -1
		for i, device := range state.Devices {
			if device.ID == key.id && mobileHashEqual(device.TokenHash, key.hash) {
				index = i
				break
			}
		}
		if index < 0 {
			return mobileFail("unauthorized", nil)
		}
		if r.Method == http.MethodDelete {
			state.Devices[index].PushToken = nil
			return nil
		}
		// One app installation is one registration: another device holding
		// the same token loses it, so only the newest holder rings.
		for i := range state.Devices {
			if i == index {
				continue
			}
			if other := state.Devices[i].PushToken; other != nil && other.same(token) {
				state.Devices[i].PushToken = nil
			}
		}
		stored := token
		stored.RegisteredAt = auth.now().UnixMilli()
		state.Devices[index].PushToken = &stored
		return nil
	})
	if err != nil {
		b.fail(w, r, err)
		return
	}
	if b.apns != nil {
		b.apns.syncWatcher()
	}
	// A successful registration has no body.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// mobileReadPushToken reads and checks the body of a registration. Every
// failure is invalid_input with no cause: the body holds a token.
func mobileReadPushToken(r *http.Request) (mobilePushToken, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, mobilePushTokenBodyLimit+1))
	if err != nil || len(data) > mobilePushTokenBodyLimit {
		return mobilePushToken{}, mobileFail("invalid_input", nil)
	}
	var request struct {
		Token       *string `json:"token"`
		Environment *string `json:"environment"`
		BundleID    *string `json:"bundleId"`
	}
	if json.Unmarshal(data, &request) != nil {
		return mobilePushToken{}, mobileFail("invalid_input", nil)
	}
	if request.Token == nil || request.Environment == nil || request.BundleID == nil {
		return mobilePushToken{}, mobileFail("invalid_input", nil)
	}
	token, environment, bundleID := *request.Token, *request.Environment, *request.BundleID
	if !mobilePushTokenHex(token) {
		return mobilePushToken{}, mobileFail("invalid_input", nil)
	}
	if environment != "sandbox" && environment != "production" {
		return mobilePushToken{}, mobileFail("invalid_input", nil)
	}
	if bundleID == "" || !mobilePushBundleIDShape(bundleID) {
		return mobilePushToken{}, mobileFail("invalid_input", nil)
	}
	return mobilePushToken{Token: token, Environment: environment, BundleID: bundleID}, nil
}

// mobilePushTokenHex reports whether token is a non-empty even-length string
// of lowercase hexadecimal digits.
func mobilePushTokenHex(token string) bool {
	if token == "" || len(token)%2 != 0 {
		return false
	}
	for _, character := range token {
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'f') {
			return false
		}
	}
	return true
}

// mobilePushBundleIDShape reports whether bundle is a non-empty bundle ID.
func mobilePushBundleIDShape(bundle string) bool {
	for _, character := range bundle {
		switch {
		case character >= 'A' && character <= 'Z',
			character >= 'a' && character <= 'z',
			character >= '0' && character <= '9',
			character == '.', character == '-':
		default:
			return false
		}
	}
	return true
}
