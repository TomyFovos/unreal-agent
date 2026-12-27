//go:build linux || darwin

package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"golang.org/x/sys/unix"
)

// mobilePairAlphabet is the Crockford base32 alphabet of a pairing code (4.1).
const mobilePairAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// mobilePairEncoding writes 40 random bits as eight Crockford base32 characters.
var mobilePairEncoding = base32.NewEncoding(mobilePairAlphabet).WithPadding(base32.NoPadding)

// mobilePairConfusions maps the Crockford letters to the digits they stand for (4.2).
var mobilePairConfusions = strings.NewReplacer("O", "0", "I", "1", "L", "1")

// mobilePairing is the waiting pairing code stored in pairing.json (3.2).
type mobilePairing struct {
	CodeHash  string    `json:"codeHash"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// mobileDevice is one paired device stored in devices.json (3.2).
type mobileDevice struct {
	ID        string           `json:"id"`
	Name      string           `json:"name"`
	TokenHash string           `json:"tokenHash"`
	PairedAt  time.Time        `json:"pairedAt"`
	PushToken *mobilePushToken `json:"pushToken,omitempty"`
}

// mobilePushToken is the push registration of one device. RegisteredAt
// is the Unix time in milliseconds when the app registered it.
type mobilePushToken struct {
	Token        string `json:"token"`
	Environment  string `json:"environment"`
	BundleID     string `json:"bundleId"`
	RegisteredAt int64  `json:"registeredAt,omitzero"`
}

// same reports whether both registrations address the same app installation,
// ignoring when the device registered it.
func (p mobilePushToken) same(other mobilePushToken) bool {
	return p.Token == other.Token && p.Environment == other.Environment && p.BundleID == other.BundleID
}

// mobileState is the content of the state directory (3.2).
type mobileState struct {
	Pairing *mobilePairing
	Devices []mobileDevice
}

// mobileDevicesFile is the object written to devices.json (3.2).
type mobileDevicesFile struct {
	Devices []mobileDevice `json:"devices"`
}

// mobileAuth reads and writes the state directory of the bridge (10章).
type mobileAuth struct {
	home string
	now  func() time.Time
	rand io.Reader
}

// mobileAuthFor returns the state of the bridge running for a home directory.
func mobileAuthFor(home string) mobileAuth {
	return mobileAuth{home: home, now: time.Now, rand: rand.Reader}
}

// mobileStateDirectory is the state directory under a home directory (3.1).
func mobileStateDirectory(home string) string {
	return filepath.Join(home, ".local", "state", "unreal-agent-mobile")
}

// mobileCheckPrivateDirectory checks the conditions of the state directory
// (3.1). The launcher's checkPrivateDirectory is the model.
func mobileCheckPrivateDirectory(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var info unix.Stat_t
	if err = unix.Fstat(fd, &info); err != nil {
		return err
	}
	if info.Uid != uint32(os.Geteuid()) || info.Mode&0777 != 0700 {
		return fmt.Errorf("mobile state directory %s must belong to the current user with permissions 0700", path)
	}
	return nil
}

// mobileMakePrivateDirectory creates the state directory the way the launcher's
// makePrivateDirectory does (3.1).
func mobileMakePrivateDirectory(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	return mobileCheckPrivateDirectory(path)
}

// mobilePrivateFile opens one state file under the launcher's privateLaunchFile
// conditions (3.3): no symlink, a regular file of the current user, one link,
// permissions 0600.
func mobilePrivateFile(path string, flags int) (*os.File, error) {
	fd, err := unix.Open(path, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	var info unix.Stat_t
	if err = unix.Fstat(fd, &info); err != nil {
		file.Close()
		return nil, err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG || info.Uid != uint32(os.Geteuid()) ||
		info.Nlink != 1 || info.Mode&0777 != 0600 {
		file.Close()
		return nil, fmt.Errorf("unsafe mobile state file %s; a current-user regular file with permissions 0600 is required", path)
	}
	return file, nil
}

// mobileTimestamp cuts a time to whole seconds in UTC (3.2).
func mobileTimestamp(value time.Time) time.Time {
	return value.UTC().Truncate(time.Second)
}

// mobileReadState returns the state of the bridge (3.3). A missing directory or
// file is empty state; an unreadable or invalid one is auth_failed.
func (a mobileAuth) mobileReadState() (mobileState, error) {
	state, err := a.mobileLoadState()
	if err != nil {
		return mobileState{}, mobileFail("auth_failed", err)
	}
	return state, nil
}

// mobileLoadState reads the state without mapping its error.
func (a mobileAuth) mobileLoadState() (mobileState, error) {
	var state mobileState
	directory := mobileStateDirectory(a.home)
	if err := mobileCheckPrivateDirectory(directory); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return mobileState{}, nil
		}
		return mobileState{}, err
	}
	data, found, err := mobileReadStateFile(filepath.Join(directory, "pairing.json"))
	if err != nil {
		return mobileState{}, err
	}
	if found {
		var pairing *mobilePairing
		if err = json.Unmarshal(data, &pairing); err != nil {
			return mobileState{}, fmt.Errorf("mobile state file pairing.json is not valid JSON: %w", err)
		}
		state.Pairing = pairing
	}
	data, found, err = mobileReadStateFile(filepath.Join(directory, "devices.json"))
	if err != nil {
		return mobileState{}, err
	}
	if found {
		var devices mobileDevicesFile
		if err = json.Unmarshal(data, &devices); err != nil {
			// json/v2 errors quote input, which may now hold a push token.
			return mobileState{}, errors.New("mobile state file devices.json is not valid JSON")
		}
		state.Devices = devices.Devices
	}
	return state, nil
}

// mobileReadStateFile reads one private state file; found is false when it does
// not exist (3.3). Reading takes no lock.
func mobileReadStateFile(path string) (data []byte, found bool, err error) {
	file, err := mobilePrivateFile(path, unix.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("mobile cannot open %s: %w", path, err)
	}
	defer file.Close()
	data, err = io.ReadAll(file)
	if err != nil {
		return nil, false, fmt.Errorf("mobile cannot read %s: %w", path, err)
	}
	return data, true, nil
}

// mobileUpdateState changes the state under the state directory's lock (3.3).
// The content fn leaves is written even when fn fails, then fn's error is
// returned. Reading a broken or unsafe state is auth_failed; writing a file is
// a plain error.
func (a mobileAuth) mobileUpdateState(fn func(*mobileState) error) error {
	directory := mobileStateDirectory(a.home)
	if err := mobileMakePrivateDirectory(directory); err != nil {
		return fmt.Errorf("mobile cannot prepare state directory %s: %w", directory, err)
	}
	lock, err := mobilePrivateFile(filepath.Join(directory, "state.lock"), unix.O_CREAT|unix.O_RDWR)
	if err != nil {
		return fmt.Errorf("mobile cannot open the state lock: %w", err)
	}
	defer lock.Close()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return fmt.Errorf("mobile cannot lock state directory %s: %w", directory, err)
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	state, err := a.mobileLoadState()
	if err != nil {
		return mobileFail("auth_failed", err)
	}
	changeErr := fn(&state)
	if err = a.mobileStoreState(state); err != nil {
		return err
	}
	return changeErr
}

// mobileStoreState replaces pairing.json and devices.json (3.3).
func (a mobileAuth) mobileStoreState(state mobileState) error {
	directory := mobileStateDirectory(a.home)
	if err := mobileWritePairing(directory, state.Pairing); err != nil {
		return err
	}
	return mobileWriteDevices(directory, state.Devices)
}

// mobileWritePairing replaces or removes pairing.json (3.2).
func mobileWritePairing(directory string, pairing *mobilePairing) error {
	path := filepath.Join(directory, "pairing.json")
	if pairing == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("mobile cannot remove %s: %w", path, err)
		}
		return nil
	}
	stored := *pairing
	stored.ExpiresAt = mobileTimestamp(stored.ExpiresAt)
	return mobileWriteStateFile(path, stored)
}

// mobileWriteDevices replaces devices.json (3.2).
func mobileWriteDevices(directory string, devices []mobileDevice) error {
	stored := mobileDevicesFile{Devices: make([]mobileDevice, len(devices))}
	for index, device := range devices {
		device.PairedAt = mobileTimestamp(device.PairedAt)
		stored.Devices[index] = device
	}
	return mobileWriteStateFile(filepath.Join(directory, "devices.json"), stored)
}

// mobileWriteStateFile writes a new temporary file next to path and renames it
// into place (3.3). A failed write leaves the previous file untouched.
func mobileWriteStateFile(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("mobile cannot encode %s: %w", path, err)
	}
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("mobile cannot create a temporary file for %s: %w", path, err)
	}
	name := temp.Name()
	replaced := false
	defer func() {
		if !replaced {
			temp.Close()
			os.Remove(name)
		}
	}()
	if _, err = temp.Write(data); err != nil {
		return fmt.Errorf("mobile cannot write %s: %w", name, err)
	}
	if err = temp.Close(); err != nil {
		return fmt.Errorf("mobile cannot close %s: %w", name, err)
	}
	if err = os.Rename(name, path); err != nil {
		return fmt.Errorf("mobile cannot replace %s: %w", path, err)
	}
	replaced = true
	return nil
}

// mobilePairCode returns a new pairing code in its canonical eight-character
// form; mobilePairDisplay adds the hyphen (4.1).
func (a mobileAuth) mobilePairCode() (string, error) {
	var raw [5]byte
	if _, err := io.ReadFull(a.rand, raw[:]); err != nil {
		return "", fmt.Errorf("mobile cannot read a pairing code: %w", err)
	}
	return mobilePairEncoding.EncodeToString(raw[:]), nil
}

// mobileNormalizePairCode reads a typed pairing code the way 4.2 says.
func mobileNormalizePairCode(input string) (string, bool) {
	var normalized strings.Builder
	for _, character := range input {
		if unicode.IsSpace(character) || character == '-' {
			continue
		}
		normalized.WriteRune(unicode.ToUpper(character))
	}
	code := mobilePairConfusions.Replace(normalized.String())
	if len(code) != 8 {
		return "", false
	}
	for _, character := range code {
		if !strings.ContainsRune(mobilePairAlphabet, character) {
			return "", false
		}
	}
	return code, true
}

// mobilePairDisplay writes a pairing code as the two groups of 4.1.
func mobilePairDisplay(code string) string {
	if len(code) != 8 {
		return code
	}
	return code[:4] + "-" + code[4:]
}

// mobilePairHash is the SHA-256 of a canonical pairing code (4.2).
func mobilePairHash(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// mobileTokenHash is the SHA-256 of a device token (5.2).
func mobileTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// mobileHashEqual compares two hashes in constant time (4.2).
func mobileHashEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// mobileToken returns a new device token: 32 random bytes written as 43
// base64url characters without padding (5.1).
func (a mobileAuth) mobileToken() (string, error) {
	var raw [32]byte
	if _, err := io.ReadFull(a.rand, raw[:]); err != nil {
		return "", fmt.Errorf("mobile cannot read a device token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// mobileDeviceID returns a device ID that devices does not hold yet: eight
// hexadecimal characters from random bytes (5.1).
func (a mobileAuth) mobileDeviceID(devices []mobileDevice) (string, error) {
	var raw [4]byte
	for {
		if _, err := io.ReadFull(a.rand, raw[:]); err != nil {
			return "", fmt.Errorf("mobile cannot read a device ID: %w", err)
		}
		id := hex.EncodeToString(raw[:])
		taken := false
		for _, device := range devices {
			if device.ID == id {
				taken = true
				break
			}
		}
		if !taken {
			return id, nil
		}
	}
}

// mobileAuthenticate returns the device of an Authorization header, reading
// devices.json on every request (5.2). A missing, malformed or unknown token is
// no device and no error; an unreadable state is auth_failed.
func (a mobileAuth) mobileAuthenticate(header string) (mobileDevice, bool, error) {
	token, ok := mobileBearerToken(header)
	if !ok {
		return mobileDevice{}, false, nil
	}
	state, err := a.mobileReadState()
	if err != nil {
		return mobileDevice{}, false, err
	}
	hash := mobileTokenHash(token)
	for _, device := range state.Devices {
		if mobileHashEqual(hash, device.TokenHash) {
			return device, true, nil
		}
	}
	return mobileDevice{}, false, nil
}

// mobileBearerToken reads a Bearer header without caring about the case of
// `Bearer` (5.2).
func mobileBearerToken(header string) (string, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || !mobileTokenShape(token) {
		return "", false
	}
	return token, true
}

// mobileTokenShape reports whether token is 43 base64url characters (5.1).
func mobileTokenShape(token string) bool {
	if len(token) != 43 {
		return false
	}
	for _, character := range token {
		switch {
		case character >= 'A' && character <= 'Z',
			character >= 'a' && character <= 'z',
			character >= '0' && character <= '9',
			character == '-', character == '_':
		default:
			return false
		}
	}
	return true
}
