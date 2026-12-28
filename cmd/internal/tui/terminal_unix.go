//go:build linux || darwin

package tui

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// Terminal owns a separate /dev/tty descriptor so cancellation never closes the
// embedding application's stdin and raw mode is restored on every return path.
func Terminal(ctx context.Context, c Config) error {
	fd, err := unix.Open("/dev/tty", unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), "/dev/tty")
	defer f.Close()
	state, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer term.Restore(fd, state)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	keys := make(chan Key, 64)
	done := make(chan struct{})
	pause := make(chan chan struct{})
	go func() {
		defer close(done)
		defer close(keys)
		var decoder Decoder
		buffer := make([]byte, 4096)
		defer clear(buffer)
		for ctx.Err() == nil {
			select {
			case resume := <-pause:
				decoder = Decoder{}
				select {
				case <-resume:
				case <-ctx.Done():
					return
				}
				continue
			default:
			}
			ready, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 100)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil {
				return
			}
			if ready == 0 {
				for _, key := range decoder.FlushEscape() {
					select {
					case keys <- key:
					case <-ctx.Done():
						return
					}
				}
				continue
			}
			n, err := unix.Read(fd, buffer)
			if errors.Is(err, unix.EAGAIN) {
				continue
			}
			if err != nil || n == 0 {
				return
			}
			for _, key := range decoder.Feed(buffer[:n]) {
				select {
				case keys <- key:
				case <-ctx.Done():
					return
				}
			}
			clear(buffer[:n])
		}
	}()
	defer func() { cancel(); <-done }()
	c.Keys = keys
	if c.Theme == nil {
		theme := EnvironmentTheme(os.Getenv)
		c.Theme = &theme
	}
	c.Output = terminalWriter{ctx: ctx, fd: fd}
	resize := make(chan os.Signal, 1)
	signal.Notify(resize, syscall.SIGWINCH)
	defer signal.Stop(resize)
	c.Resize = resize
	c.Size = func() (int, int) {
		w, h, e := term.GetSize(fd)
		if e != nil {
			return 80, 24
		}
		return w, h
	}
	if _, err = c.Output.Write([]byte("\x1b[?1049h\x1b[?2004h\x1b[?1000h\x1b[?1006h" + keyReportsOn)); err != nil {
		return err
	}
	title := &terminalTitle{}
	c.title = title
	detached := false
	c.onDetach = func() { detached = true }
	defer func() {
		leave := terminalWriter{ctx: context.Background(), fd: fd}
		// Run restores the title itself, unless cancellation stopped its write.
		_ = title.restore(leave)
		_, _ = leave.Write([]byte(keyReportsOff + "\x1b[?1006l\x1b[?1000l\x1b[?2004l\x1b[?25h\x1b[?1049l"))
		if detached && ctx.Err() == nil {
			_, _ = leave.Write([]byte("画面だけを閉じました。実行中の作業は続きます。\r\n"))
		}
	}()
	if c.Login == nil {
		c.Login = func(loginCtx context.Context, id string) error {
			// Quiesce the decoder before relinquishing the terminal. Drain queued
			// keystrokes so a held key cannot block the decoder on a full buffer.
			resume := make(chan struct{})
		handshake:
			for {
				select {
				case <-loginCtx.Done():
					return loginCtx.Err()
				case _, ok := <-keys:
					if !ok {
						return errors.New("端末の入力が終了しました")
					}
				case pause <- resume:
					break handshake
				}
			}
			defer close(resume)
			for len(keys) > 0 {
				<-keys
			}
			if _, err := c.Output.Write([]byte(keyReportsOff + "\x1b[?1006l\x1b[?1000l\x1b[?2004l\x1b[?25h\x1b[?1049l")); err != nil {
				return err
			}
			if err := term.Restore(fd, state); err != nil {
				cancel()
				return err
			}
			err := runLoginCLI(loginCtx, id)
			if _, e := term.MakeRaw(fd); e != nil {
				cancel()
				return e
			}
			// The CLI can exit with a partial line still queued. Keep the
			// decoder paused until the private nonblocking descriptor is empty.
			if e := discardLoginInput(loginCtx, fd); e != nil {
				cancel()
				return e
			}
			if _, e := c.Output.Write([]byte("\x1b[?1049h\x1b[?2004h\x1b[?1000h\x1b[?1006h" + keyReportsOn)); e != nil {
				cancel()
				return e
			}
			return err
		}
	}
	return Run(ctx, c)
}

func discardLoginInput(ctx context.Context, fd int) error {
	var buf [4096]byte
	defer clear(buf[:])
	for ctx.Err() == nil {
		n, err := unix.Read(fd, buf[:])
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EAGAIN):
			return nil
		case err != nil:
			return err
		case n == 0:
			return nil
		}
	}
	return ctx.Err()
}

// Rendering has a bounded write wait and observes cancellation even when the
// terminal stops consuming output (for example, terminal flow control).
type terminalWriter struct {
	ctx context.Context
	fd  int
}

func (w terminalWriter) Write(data []byte) (int, error) {
	written := 0
	deadline := time.Now().Add(2 * time.Second)
	for written < len(data) {
		if err := w.ctx.Err(); err != nil {
			return written, err
		}
		if time.Now().After(deadline) {
			return written, os.ErrDeadlineExceeded
		}
		n, err := unix.Write(w.fd, data[written:])
		if n > 0 {
			written += n
		}
		if err == nil {
			continue
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if !errors.Is(err, unix.EAGAIN) {
			return written, err
		}
		if _, err = unix.Poll([]unix.PollFd{{Fd: int32(w.fd), Events: unix.POLLOUT}}, 100); err != nil && !errors.Is(err, unix.EINTR) {
			return written, err
		}
	}
	return written, nil
}

// keyReportsOn asks the terminal to report modified keys distinctly, so that
// Shift+Enter differs from Enter: the kitty keyboard protocol (disambiguate,
// pushed so it can be popped) and xterm's modifyOtherKeys level 2. Terminals
// that support neither ignore both; keyReport decodes either form.
const keyReportsOn = "\x1b[>1u\x1b[>4;2m"

// keyReportsOff restores the terminal's previous key reporting.
const keyReportsOff = "\x1b[<u\x1b[>4m"

// Only these official CLI login commands may acquire the user's TTY.
// No shell, model arguments, or transcript capture.
func loginCommand(id string) (string, []string, error) {
	switch id {
	case "codex", "copilot":
		return id, []string{"login"}, nil
	case "claude":
		return id, []string{"auth", "login"}, nil
	default:
		return "", nil, errors.New("未対応のログイン方法です")
	}
}
func runLoginCLI(ctx context.Context, id string) error {
	name, args, err := loginCommand(id)
	if err != nil {
		return err
	}
	binary, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(binary) {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		binary = filepath.Join(home, ".local", "bin", name)
		if info, err := os.Stat(binary); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return errors.New(name + " CLI が見つかりません。インストール後に /login を開いてください")
		}
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer tty.Close()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	var forward loginForward
	if desktopConnected() {
		forward = beginDesktopLogin
	}
	if err := runLoginProcess(ctx, name, cmd, forward); err != nil {
		return errors.New(name + " のログインが完了しませんでした。/login で再試行できます")
	}
	return nil
}

type loginForward func(context.Context, string) (end func(), forwarded bool)

// A remote loopback address is not the browser's loopback address.
// Ask the official CLI for device login unless the desktop has already
// reserved the Codex callback. Claude's own login handles pasted codes.
// Keep all CLI input and output on the TTY, never in the bridge or Host.
func runLoginProcess(ctx context.Context, name string, cmd *exec.Cmd, forward loginForward) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if forward != nil || remoteLoginTerminal() {
		switch name {
		case "codex":
			forwarded := false
			if forward != nil {
				var end func()
				end, forwarded = forward(ctx, name)
				if end != nil {
					defer end()
				}
			}
			if !forwarded {
				cmd.Args = append(cmd.Args, "--device-auth")
			}
		case "copilot":
			cmd.Args = append(cmd.Args, "--device-code")
		}
	}
	return cmd.Run()
}

func remoteLoginTerminal() bool {
	return os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_CLIENT") != "" ||
		os.Getenv("SSH_TTY") != "" || os.Getenv("SBX_CRED_OPENAI_MODE") != "" ||
		os.Getenv("SANDBOX_EGRESS_PROXY") != ""
}
