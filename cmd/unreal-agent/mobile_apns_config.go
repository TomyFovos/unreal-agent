//go:build linux || darwin

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"golang.org/x/sys/unix"
)

// mobileAPNsKeyIDPattern is the shape of an APNs Key ID (10 ASCII letters or digits).
var mobileAPNsKeyIDPattern = regexp.MustCompile(`^[A-Za-z0-9]{10}$`)

// mobileAPNsTeamIDPattern is the shape of an Apple Team ID (ASCII letters or digits).
var mobileAPNsTeamIDPattern = regexp.MustCompile(`^[A-Za-z0-9]+$`)

// mobileAPNsConfig is the settings of one source: flags, environment or apns.json.
type mobileAPNsConfig struct {
	KeyID   string `json:"keyId"`
	TeamID  string `json:"teamId"`
	KeyFile string `json:"keyFile"`
}

// mobileLoadAPNs builds the signer from the first source that has settings:
// flags (when any was given), the environment (when any is non-empty) or
// apns.json. Sources are never mixed. A problem with flags is returned; a
// problem with the environment or apns.json prints one warning and returns
// (nil, nil), so the bridge runs without push notifications.
func mobileLoadAPNs(home string, flags *mobileAPNsConfig, getenv func(string) string, output io.Writer) (*mobileAPNsSigner, error) {
	var config mobileAPNsConfig
	source := "apns.json"
	switch {
	case flags != nil:
		source = "コマンドの引数"
		config = *flags
	case getenv("UNREAL_MOBILE_APNS_KEY_ID") != "" ||
		getenv("UNREAL_MOBILE_APNS_TEAM_ID") != "" ||
		getenv("UNREAL_MOBILE_APNS_KEY_FILE") != "":
		source = "環境変数"
		config = mobileAPNsConfig{
			KeyID:   getenv("UNREAL_MOBILE_APNS_KEY_ID"),
			TeamID:  getenv("UNREAL_MOBILE_APNS_TEAM_ID"),
			KeyFile: getenv("UNREAL_MOBILE_APNS_KEY_FILE"),
		}
	default:
		path := filepath.Join(mobileStateDirectory(home), "apns.json")
		data, found, err := mobileReadStateFile(path)
		if err != nil {
			// The cause names apns.json and what is wrong with its owner or
			// permissions, never its content.
			mobileAPNsWarn(output, source, err.Error())
			return nil, nil
		}
		if !found {
			return nil, nil
		}
		if err = json.Unmarshal(data, &config); err != nil {
			// json/v2 errors quote input, which may hold the key or a token.
			mobileAPNsWarn(output, source, "apns.json が正しい JSON ではありません")
			return nil, nil
		}
	}
	signer, err := mobileAPNsSignerFromConfig(config, output)
	if err != nil {
		if flags != nil {
			return nil, fmt.Errorf("APNs の設定（%s）を使えません: %s", source, err)
		}
		mobileAPNsWarn(output, source, err.Error())
		return nil, nil
	}
	return signer, nil
}

// mobileAPNsWarn prints the one warning line of an unusable settings source.
func mobileAPNsWarn(output io.Writer, source, reason string) {
	fmt.Fprintf(output, "警告: APNs の設定（%s）を使えないため、プッシュ通知を送りません: %s\n", source, reason)
}

// mobileAPNsSignerFromConfig checks the three values and loads the key. Every
// reason is a fixed text: it never holds the key file or its path.
func mobileAPNsSignerFromConfig(config mobileAPNsConfig, output io.Writer) (*mobileAPNsSigner, error) {
	if config.KeyID == "" || config.TeamID == "" || config.KeyFile == "" {
		return nil, errors.New("keyId、teamId、keyFile の 3 つが必要です")
	}
	if !mobileAPNsKeyIDPattern.MatchString(config.KeyID) {
		return nil, errors.New("keyId は英数字 10 文字で指定してください")
	}
	if !mobileAPNsTeamIDPattern.MatchString(config.TeamID) {
		return nil, errors.New("teamId は英数字で指定してください")
	}
	key, err := mobileReadAPNsKey(config.KeyFile, output)
	if err != nil {
		return nil, err
	}
	return newMobileAPNsSigner(config.KeyID, config.TeamID, key), nil
}

// mobileAPNsKeyLimit is the largest key file read.
const mobileAPNsKeyLimit = 64 << 10

// mobileReadAPNsKey reads and parses the PKCS#8 P-256 private key at path. The
// file is opened non-blocking so a FIFO cannot hang the bridge, and symlinks
// to a regular file are fine. Errors name only the errno or a fixed reason.
func mobileReadAPNsKey(path string, output io.Writer) (*ecdsa.PrivateKey, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("APNs の秘密鍵ファイルを開けません: %v", err)
	}
	file := os.NewFile(uintptr(fd), "apns-key")
	defer file.Close()
	var info unix.Stat_t
	if err = unix.Fstat(fd, &info); err != nil {
		return nil, fmt.Errorf("APNs の秘密鍵ファイルを調べられません: %v", err)
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, errors.New("APNs の秘密鍵ファイルは通常のファイルではありません")
	}
	if info.Mode&0077 != 0 {
		fmt.Fprintln(output, "警告: APNs の秘密鍵ファイルを他の利用者も読めます。chmod 600 で権限を絞ってください")
	}
	data, err := io.ReadAll(io.LimitReader(file, mobileAPNsKeyLimit+1))
	if err != nil {
		return nil, fmt.Errorf("APNs の秘密鍵ファイルを読めません: %v", err)
	}
	if len(data) > mobileAPNsKeyLimit {
		return nil, errors.New("APNs の秘密鍵ファイルが大きすぎます")
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("APNs の秘密鍵ファイルは PEM の PRIVATE KEY ではありません")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		// Parse errors are not wrapped: fixed text only.
		return nil, errors.New("APNs の秘密鍵ファイルを PKCS#8 として読めません")
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("APNs の秘密鍵ファイルは P-256 の ECDSA 鍵ではありません")
	}
	return key, nil
}

// mobileLockAPNs takes the exclusive lock that lets one bridge per home send
// push notifications. A second bridge gets a fixed error.
func mobileLockAPNs(home string) (*os.File, error) {
	directory := mobileStateDirectory(home)
	if err := mobileMakePrivateDirectory(directory); err != nil {
		return nil, err
	}
	file, err := mobilePrivateFile(filepath.Join(directory, "apns.lock"), unix.O_CREAT|unix.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errors.New("別のブリッジがプッシュ通知を送信中です")
		}
		return nil, err
	}
	return file, nil
}
