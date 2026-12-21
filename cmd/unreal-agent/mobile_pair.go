//go:build linux || darwin

package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
)

// mobilePairBodyLimit is the largest body POST /pair reads (7.1).
const mobilePairBodyLimit = 4 << 10

// mobilePairNameLimit is the longest device name POST /pair accepts (7.1).
const mobilePairNameLimit = 64

// mobilePairDefaultName is the device name of a request without one (7.1).
const mobilePairDefaultName = "iPhone"

// mobilePairRequest is the body of POST /pair (7.1). A member the request
// leaves out is nil, so that a missing code is told from a wrong one.
type mobilePairRequest struct {
	Code *string `json:"code"`
	Name *string `json:"name"`
}

// mobilePairDevice is the device of a successful POST /pair (7.2).
type mobilePairDevice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// mobilePairReply is the body of a successful POST /pair (7.2). It is the one
// place a token is written (5.1).
type mobilePairReply struct {
	Token  string           `json:"token"`
	Device mobilePairDevice `json:"device"`
}

// mobileServePair answers POST /pair (7章). The bridge's guard sends the route
// here before it checks a token (8.1).
func mobileServePair(w http.ResponseWriter, r *http.Request, auth mobileAuth, output io.Writer) {
	if r.Method != http.MethodPost {
		mobileReply(w, output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では POST だけを使えます"})
		return
	}
	code, name, err := mobileReadPairRequest(r)
	if err != nil {
		mobilePairFail(w, output, err)
		return
	}
	now := auth.now()
	var token string
	var device mobileDevice
	// Reading the waiting code, using it up and adding the device stay in one
	// lock, so that one code pairs one device even when requests race (7.2).
	err = auth.mobileUpdateState(func(state *mobileState) error {
		pairing := state.Pairing
		if pairing == nil {
			return mobileFail("pair_failed", errors.New("no pairing code is waiting"))
		}
		if !now.Before(pairing.ExpiresAt) {
			state.Pairing = nil
			return mobileFail("pair_failed", errors.New("the waiting pairing code has expired"))
		}
		if !mobileHashEqual(mobilePairHash(code), pairing.CodeHash) {
			return mobileFail("pair_failed", errors.New("the code is not the waiting one"))
		}
		// The code is used up from here on, even when the device cannot be
		// stored (7.2 の 3 と 4).
		state.Pairing = nil
		newToken, err := auth.mobileToken()
		if err != nil {
			return err
		}
		id, err := auth.mobileDeviceID(state.Devices)
		if err != nil {
			return err
		}
		token = newToken
		device = mobileDevice{ID: id, Name: name, TokenHash: mobileTokenHash(newToken), PairedAt: mobileTimestamp(now)}
		state.Devices = append(state.Devices, device)
		return nil
	})
	if err != nil {
		mobilePairFail(w, output, mobilePairUpdateFailure(err))
		return
	}
	fmt.Fprintf(output, "mobile: paired device %s (%s)\n", device.ID, tui.SafeText(device.Name))
	mobileReply(w, output, http.StatusOK, mobilePairReply{Token: token, Device: mobilePairDevice{ID: device.ID, Name: device.Name}})
}

// mobileReadPairRequest reads the body of POST /pair (7.1). A body that cannot
// be read, one over the limit and one that is not JSON are invalid_input, as
// are a missing or wrongly typed code and a wrongly typed name. A code that
// 4.2 cannot read is pair_failed (7.2 の 1); mobilePairName cleans the name.
func mobileReadPairRequest(r *http.Request) (code, name string, err error) {
	data, readErr := io.ReadAll(io.LimitReader(r.Body, mobilePairBodyLimit+1))
	if readErr != nil || len(data) > mobilePairBodyLimit {
		return "", "", mobileFail("invalid_input", nil)
	}
	var request mobilePairRequest
	if err = json.Unmarshal(data, &request); err != nil {
		// The cause is left out: an encoding error may quote the body, and
		// the code of the request must not reach the output (T13).
		return "", "", mobileFail("invalid_input", nil)
	}
	if request.Code == nil {
		return "", "", mobileFail("invalid_input", nil)
	}
	normalized, ok := mobileNormalizePairCode(*request.Code)
	if !ok {
		return "", "", mobileFail("pair_failed", nil)
	}
	name = mobilePairDefaultName
	if request.Name != nil {
		if name, ok = mobilePairName(*request.Name); !ok {
			return "", "", mobileFail("invalid_input", nil)
		}
	}
	return normalized, name, nil
}

// mobilePairName cleans a device name (7.1): the surrounding space and the
// control characters go, an empty name becomes iPhone, and a name over the
// limit is refused.
func mobilePairName(raw string) (string, bool) {
	name := strings.Map(func(character rune) rune {
		if unicode.IsControl(character) {
			return -1
		}
		return character
	}, strings.TrimSpace(raw))
	if utf8.RuneCountInString(name) > mobilePairNameLimit {
		return "", false
	}
	if name == "" {
		return mobilePairDefaultName, true
	}
	return name, true
}

// mobilePairUpdateFailure maps a failed state change to the reply of 7.2: a
// code that did not match stays pair_failed, an unreadable state stays
// auth_failed, and anything else that kept the device from being stored is
// pair_store_failed (7.2 の 4).
func mobilePairUpdateFailure(err error) error {
	var failure *mobileFailure
	if errors.As(err, &failure) && (failure.code == "pair_failed" || failure.code == "auth_failed") {
		return err
	}
	return mobileFail("pair_store_failed", err)
}

// mobilePairFail writes the failure reply of POST /pair (7.2). The cause stays
// on the output (8.2); the code of the request and the token never do (T13).
func mobilePairFail(w http.ResponseWriter, output io.Writer, err error) {
	fmt.Fprintf(output, "mobile: pairing failed: %v\n", err)
	status, reply := mobileErrorReplyFor(err)
	mobileReply(w, output, status, reply)
}
