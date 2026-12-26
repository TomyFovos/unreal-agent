package tui

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"github.com/unreallabsai/unreal-agent/cmd/internal/tui/terminaltext"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"
)

// One private socket per terminal. Neither the Host nor the conversation
// carries desktop messages, URL clicks or authentication callbacks.
type desktopMessage struct {
	Root  string `json:"root,omitempty"`
	Type  string `json:"type"`
	ID    string `json:"id,omitempty"`
	Value string `json:"value,omitempty"`
}

type desktopClient struct {
	conn    net.Conn
	out     chan desktopMessage
	events  chan desktopMessage
	replies chan desktopMessage
	done    chan struct{}
	once    sync.Once
}

var pairedDesktop atomic.Pointer[desktopClient]

func desktopConnected() bool { return pairedDesktop.Load() != nil }

func startDesktop(path string) *desktopClient {
	if path == "" || !filepath.IsAbs(path) {
		return nil
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return nil
	}
	c := &desktopClient{conn: conn, out: make(chan desktopMessage, 16), events: make(chan desktopMessage, 32), replies: make(chan desktopMessage, 4), done: make(chan struct{})}
	if !pairedDesktop.CompareAndSwap(nil, c) {
		conn.Close()
		return nil
	}
	go c.read()
	go c.write()
	return c
}
func (c *desktopClient) close() {
	if c != nil {
		c.once.Do(func() { pairedDesktop.CompareAndSwap(c, nil); close(c.done); c.conn.Close() })
	}
}
func (c *desktopClient) send(m desktopMessage) bool {
	if c == nil || pairedDesktop.Load() != c {
		return false
	}
	select {
	case c.out <- m:
		return true
	default:
		return false
	}
}
func (c *desktopClient) write() {
	defer c.close()
	for {
		select {
		case <-c.done:
			return
		case m := <-c.out:
			b, err := json.Marshal(m)
			if err != nil {
				return
			}
			c.conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if _, err = c.conn.Write(append(b, '\n')); err != nil {
				return
			}
		}
	}
}
func (c *desktopClient) read() {
	defer c.close()
	scanner := bufio.NewScanner(c.conn)
	for scanner.Scan() {
		var m desktopMessage
		if json.Unmarshal(scanner.Bytes(), &m) != nil {
			return
		}
		dest := c.events
		switch m.Type {
		case "login-ready", "login-unavailable":
			dest = c.replies
		case "attached", "transfer-error", "saved", "uploading":
		default:
			continue
		}
		select {
		case dest <- m:
		case <-c.done:
			return
		}
	}
}

func requestDesktopURL(url string) bool {
	dest, ok := terminaltext.ParseURL(url)
	return ok && pairedDesktop.Load().send(desktopMessage{Type: "url", Value: dest.Target()})
}

func beginDesktopLogin(ctx context.Context, provider string) (func(), bool) {
	nop := func() {}
	if provider != "codex" && provider != "openai-codex" {
		return nop, false
	}
	c := pairedDesktop.Load()
	id := uuid.New().String()
	if !c.send(desktopMessage{Type: "login", ID: id, Value: "codex"}) {
		return nop, false
	}
	end := sync.OnceFunc(func() {
		if !c.send(desktopMessage{Type: "login-end", ID: id}) {
			c.close()
		}
	})
	t := time.NewTimer(12 * time.Second)
	defer t.Stop()
	for {
		select {
		case result := <-c.replies:
			if result.ID != id {
				continue
			}
			if result.Type == "login-ready" {
				return end, true
			}
			end()
			return nop, false
		case <-ctx.Done():
			end()
			return nop, false
		case <-t.C:
			end()
			return nop, false
		case <-c.done:
			return nop, false
		}
	}
}

func validAttachment(id, p string) bool {
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		return false
	}
	base := filepath.Base(p)
	return base != "." && base != ".." && base != "/" && !strings.ContainsAny(base, "\\\r\n") && SafeText(base) == base && p == filepath.Join(DropDirectory(), id, base) && filepath.IsAbs(p)
}

func connectDesktopFromEnv() *desktopClient {
	return startDesktop(os.Getenv("UNREAL_DESKTOP_SOCKET"))
}
