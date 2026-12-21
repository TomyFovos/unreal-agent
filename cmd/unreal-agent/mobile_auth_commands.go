//go:build linux || darwin

package main

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"text/tabwriter"
	"time"

	"github.com/unreallabsai/unreal-agent/cmd/internal/tui"
)

// mobileRunPair writes a waiting pairing code and prints it for the phone
// (6.1). The bridge may be stopped; a bridge started later within the lifetime
// takes the code. With a connection target (3.1) it also prints the pairing
// QR code for the phone.
func mobileRunPair(auth mobileAuth, urlFlag string, output io.Writer) error {
	baseURL, found, err := mobileResolvePairBaseURL(urlFlag, auth)
	if err != nil {
		return errors.New(mobileUsage)
	}
	code, err := auth.mobilePairCode()
	if err != nil {
		return err
	}
	expires := auth.now().Add(10 * time.Minute)
	err = auth.mobileUpdateState(func(state *mobileState) error {
		state.Pairing = &mobilePairing{CodeHash: mobilePairHash(code), ExpiresAt: expires.UTC()}
		return nil
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "ペアリングコード: %s\n"+
		"期限: %s まで（10分）\n"+
		"iPhone のアプリに、接続先の URL とこのコードを入れてください。\n"+
		"URL は、Tailscale を動かしている側で tailscale serve status を実行すると出る https の URL です。\n"+
		"ブリッジを --tailscale で起動したときは、ブリッジが起動時に出す https の URL です。\n",
		mobilePairDisplay(code), expires.In(time.Local).Format("15:04"))
	if err != nil {
		return err
	}
	if !found {
		_, err = fmt.Fprintln(output, "接続先が分からないため QR を出せません。--url <接続先の URL> を付けて実行してください")
		return err
	}
	qrText, err := mobileQRCode(mobileQRPairLink(baseURL, mobilePairDisplay(code)))
	if err != nil {
		return err
	}
	if _, err = fmt.Fprint(output, qrText); err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "QR の接続先: %s\n", baseURL)
	return err
}

// mobileRunDevices prints one line per paired device, oldest pairing first
// (6.2). It prints neither the token nor its hash.
func mobileRunDevices(auth mobileAuth, output io.Writer) error {
	state, err := auth.mobileReadState()
	if err != nil {
		return err
	}
	if len(state.Devices) == 0 {
		_, err = fmt.Fprintln(output, "ペアリングした端末はありません")
		return err
	}
	devices := slices.Clone(state.Devices)
	slices.SortStableFunc(devices, func(left, right mobileDevice) int {
		return left.PairedAt.Compare(right.PairedAt)
	})
	writer := tabwriter.NewWriter(output, 0, 0, 2, ' ', 0)
	for _, device := range devices {
		_, err = fmt.Fprintf(writer, "%s\t%s\t%s\n", device.ID, tui.SafeText(device.Name),
			device.PairedAt.In(time.Local).Format("2006-01-02 15:04"))
		if err != nil {
			return err
		}
	}
	return writer.Flush()
}

// mobileRunRevoke removes one device from devices.json and prints it (6.3). An
// unknown ID leaves the state unchanged and returns its error.
func mobileRunRevoke(auth mobileAuth, id string, output io.Writer) error {
	var revoked mobileDevice
	err := auth.mobileUpdateState(func(state *mobileState) error {
		index := slices.IndexFunc(state.Devices, func(device mobileDevice) bool {
			return device.ID == id
		})
		if index < 0 {
			return fmt.Errorf("端末 %s はありません。unreal-agent mobile devices で ID を確かめてください", id)
		}
		revoked = state.Devices[index]
		state.Devices = slices.Delete(state.Devices, index, index+1)
		return nil
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "%s（%s）を無効にしました。\n"+
		"この端末の配信は次の登録確認時に終了します。\n",
		revoked.ID, tui.SafeText(revoked.Name))
	return err
}
