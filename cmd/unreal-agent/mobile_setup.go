//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
)

// The fixed values of setup and uninstall (3.2, 3.4). The defaults of the name
// and the port live with each OS.
const (
	mobileUnitName = "unreal-agent-mobile.service"
)

// The commands of setup and uninstall (6). The tests replace them, so that no
// test calls the real systemctl, loginctl or a busy port.
var (
	mobileSystemctl = func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "systemctl", args...).CombinedOutput()
	}
	mobileLoginctl = func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "loginctl", args...).CombinedOutput()
	}
	mobileCheckPort = func(port int) error {
		listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			return err
		}
		return listener.Close()
	}
)

// mobileRunSetup runs `unreal-agent mobile setup [--name <名前>] [--port <n>]`
// (3.2).
func mobileRunSetup(ctx context.Context, home string, args []string, output io.Writer) error {
	flags := flag.NewFlagSet("unreal-agent mobile setup", flag.ContinueOnError)
	flags.SetOutput(output)
	name := flags.String("name", mobileSetupDefaultName, "tailnet device name")
	port := flags.Int("port", mobileSetupDefaultPort, "bridge port")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New(mobileUsage)
	}
	if !mobileTailnetEnabled {
		return errors.New(mobileNoTailnet)
	}
	return mobileSetup(ctx, home, *name, *port, output)
}

// mobileRunUninstall runs `unreal-agent mobile uninstall` (3.4).
func mobileRunUninstall(ctx context.Context, home string, args []string, output io.Writer) error {
	if len(args) != 0 {
		return errors.New(mobileUsage)
	}
	return mobileUninstall(ctx, home, output)
}

// A reserved name is not proof of ownership. Read only an ordinary private
// file of this user, and keep the exact old contents across interactive login.
func mobileServiceFile(home, path string) (string, error) {
	file, err := mobilePrivateFile(path, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("自動起動設定を確認できないため変更しません: %w", err)
	}
	defer file.Close()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return "", err
	}
	if len(data) > limit || !mobileOwnService(home, string(data)) {
		return "", fmt.Errorf("既存の自動起動設定を保持しました。Unreal Agent が登録した内容と異なります: %s", path)
	}
	return string(data), nil
}

func mobileServiceUnchanged(home, path, old string) error {
	current, err := mobileServiceFile(home, path)
	if err != nil {
		return err
	}
	if current != old {
		return fmt.Errorf("操作中に自動起動設定が変わったため変更しません: %s", path)
	}
	return nil
}

// Publish a complete private file in the same directory. A first installation
// must not replace a file that appeared while the user was signing in.
func mobilePublishService(home, path, old, content string) error {
	if !mobileOwnService(home, content) {
		return fmt.Errorf("自動起動設定を検証できません。登録先と端末名を確認してください")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".unreal-agent-mobile-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(content)
	if err = file.Close(); err != nil {
		return err
	}
	if writeErr != nil {
		return writeErr
	}
	if old == "" {
		return os.Link(file.Name(), path)
	}
	if err = mobileServiceUnchanged(home, path, old); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
