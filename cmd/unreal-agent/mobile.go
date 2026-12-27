//go:build linux || darwin

package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/internal/usertext"
)

// mobileErrorReply is the shared error body of every route (4.3).
type mobileErrorReply struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// mobileSessionsReply is the body of GET /sessions (6.1).
type mobileSessionsReply struct {
	Sessions []mobileSessionView `json:"sessions"`
}

// mobileOpenReply is the body of POST /sessions/{id}/open (6.3).
type mobileOpenReply struct {
	ID string `json:"id"`
}

// The kind of each part of a 4.5 response.
const (
	mobilePartSent      = "sent"
	mobilePartNotice    = "notice"
	mobilePartSheet     = "sheet"
	mobilePartPicker    = "picker"
	mobilePartShare     = "share"
	mobilePartClipboard = "clipboard"
	mobilePartDone      = "done"
)

// The levels of a notice (4.5).
const (
	mobileLevelInfo    = "info"
	mobileLevelWarning = "warning"
	mobileLevelError   = "error"
)

// mobileSentReply is the part of a chat that reached the Host (4.5).
type mobileSentReply struct {
	Kind string `json:"kind"`
}

// mobileNoticeReply is the notice part of 4.5.
type mobileNoticeReply struct {
	Kind  string `json:"kind"`
	Level string `json:"level"`
	Text  string `json:"text"`
	Retry bool   `json:"retry"`
}

// mobileSheetReply is the sheet part of 4.5.
type mobileSheetReply struct {
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// mobilePickerReply is the picker part of 4.5 (6.2).
type mobilePickerReply struct {
	Kind      string   `json:"kind"`
	Picker    string   `json:"picker"`
	Title     string   `json:"title"`
	Hint      string   `json:"hint,omitzero"`
	Detail    string   `json:"detail,omitzero"`
	Options   []string `json:"options"`
	Selection int      `json:"selection"`
	Back      bool     `json:"back"`
}

// mobileShareReply is the share part of 4.5.
type mobileShareReply struct {
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// mobileClipboardReply is the clipboard part of 4.5.
type mobileClipboardReply struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// mobileDoneReply is the done part of 4.5 (10.3). It has nothing but its kind.
type mobileDoneReply struct {
	Kind string `json:"kind"`
}

// mobileSent is the part of a chat that reached the Host (4.5).
func mobileSent() mobileSentReply { return mobileSentReply{Kind: mobilePartSent} }

// mobileDone is the part that closes the open picker and shows nothing (10.3).
func mobileDone() mobileDoneReply { return mobileDoneReply{Kind: mobilePartDone} }

// mobileNotice builds the notice part of 4.5.
func mobileNotice(level, text string, retry bool) mobileNoticeReply {
	return mobileNoticeReply{Kind: mobilePartNotice, Level: level, Text: text, Retry: retry}
}

// mobileFailureText is the wording of a failed Host exchange (4.6).
func mobileFailureText(err error, provider string) string {
	return usertext.Failure("", err.Error(), provider)
}

// mobileBridge is the state of the bridge: the http.Handler of every route,
// holding one client per socket and one view per opened session (12).
type mobileBridge struct {
	streams mobileDeviceStreams
	home    string
	output  io.Writer

	// Hooks the tests replace (12).
	binary        func(home string) (string, []string, error)
	getenv        func(string) string
	keepalive     time.Duration
	orchestration time.Duration
	approval      time.Duration

	// 3.1: the watch of GET /notifications, running only while one is
	// connected.
	notify *mobileNotifier
	// The sender of push notifications; nil unless startAPNs started it.
	apns *mobileAPNs

	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	clients map[string]*gateway.Client
	views   map[string]*mobileView
}

// newMobileBridge builds the bridge with the defaults of 12.
func newMobileBridge(home string, output io.Writer) *mobileBridge {
	ctx, cancel := context.WithCancel(context.Background())
	bridge := &mobileBridge{
		home:   home,
		output: output,
		// 5.3: the wrapper's own binary, resolved only when a Host is started.
		binary: mobileDefaultHostBinary,
		// 4.1: the operator's environment, with the bridge's home standing in
		// for HOME, so the folders are the ones the TUI finds.
		getenv: func(key string) string {
			if key == "HOME" {
				return home
			}
			return os.Getenv(key)
		},
		keepalive:     15 * time.Second, // 9.6
		orchestration: time.Second,      // 5.1, 10章
		approval:      time.Second,      // 7.4
		ctx:           ctx,
		cancel:        cancel,
		clients:       map[string]*gateway.Client{},
		views:         map[string]*mobileView{},
	}
	// 3.1: built here so that the route always has its watch; it starts no
	// loop until the first connection.
	bridge.notify = newMobileNotifier(bridge)
	return bridge
}

// client returns the one client of a socket (5.5).
func (b *mobileBridge) client(socket string) *gateway.Client {
	b.mu.Lock()
	defer b.mu.Unlock()
	if client, ok := b.clients[socket]; ok {
		return client
	}
	client := gateway.NewClient(socket)
	b.clients[socket] = client
	return client
}

// view returns the view of a session ID, or nil when it was not opened.
func (b *mobileBridge) view(id string) *mobileView {
	b.mu.Lock()
	view := b.views[id]
	b.mu.Unlock()
	if view != nil {
		view.touch()
	}
	return view
}

// keepView returns the view of a session, creating it on the first open (6.1).
func (b *mobileBridge) keepView(target mobileTarget, client *gateway.Client) *mobileView {
	id := target.state + "." + target.name
	b.mu.Lock()
	defer b.mu.Unlock()
	if view, ok := b.views[id]; ok {
		view.touch()
		return view
	}
	view := mobileNewView(b.ctx, id, session.ID(target.name), client, b.approval)
	view.host = client
	view.permissions = client
	view.displayFile = mobileTargetDisplayFile(target)
	// 5.4: the display and its viewer client are made together, the host
	// being set before the client reads it.
	view.mobileNewViewer()
	b.views[id] = view
	return view
}

// close stops every view and closes every client; the Host and its sessions
// keep running (7.2).
func (b *mobileBridge) close() {
	b.cancel()
	if b.apns != nil {
		b.apns.close()
	}
	b.mu.Lock()
	views, clients := maps.Clone(b.views), maps.Clone(b.clients)
	b.mu.Unlock()
	for _, view := range views {
		view.stop()
	}
	for _, client := range clients {
		client.Close()
	}
}

// mobileTailnet is the tailnet part of the bridge (3.7): it joins the tailnet
// and serves the bridge over HTTPS there.
type mobileTailnet interface {
	// Listen joins the tailnet and returns the TLS listener of :443 and the
	// https URL. It does not return while the login is pending. A closed ctx
	// returns ctx.Err().
	Listen(ctx context.Context) (net.Listener, string, error)
	Close() error
}

const mobileNoTailnet = "this build omits Tailscale. Use the loopback bridge or install a Tailscale-enabled build"

// mobileUsage is the one usage line of the command (6.4).
const mobileUsage = "usage: unreal-agent mobile [--port <n>] [--tailscale <名前>] [--apns-key-id <ID> --apns-team-id <ID> --apns-key-file <パス>] | unreal-agent mobile pair [--url <URL>] | unreal-agent mobile devices | unreal-agent mobile revoke <id> | unreal-agent mobile setup [--name <名前>] [--port <n>] | unreal-agent mobile uninstall"

// runMobile serves the mobile bridge on the loopback interface until ctx is
// canceled. --tailscale also serves it on the tailnet (3.1). The first argument
// selects a state command when it names one (6.4), and the command never reads
// standard input.
func runMobile(ctx context.Context, args []string, output io.Writer) error {
	// 3.2, 3.4: setup takes --name and --port, uninstall takes nothing; both
	// exist on Linux and macOS.
	if len(args) > 0 && (args[0] == "setup" || args[0] == "uninstall") {
		home, err := mobileHome(os.Getenv)
		if err != nil {
			return err
		}
		if args[0] == "setup" {
			return mobileRunSetup(ctx, home, args[1:], output)
		}
		return mobileRunUninstall(ctx, home, args[1:], output)
	}
	// 3.2: pair takes no argument or one --url <URL>.
	if len(args) > 0 && args[0] == "pair" {
		urlFlag := ""
		switch len(args) {
		case 1:
		case 3:
			if args[1] != "--url" || args[2] == "" {
				return errors.New(mobileUsage)
			}
			urlFlag = args[2]
		default:
			return errors.New(mobileUsage)
		}
		home, err := mobileHome(os.Getenv)
		if err != nil {
			return err
		}
		return mobileRunPair(mobileAuthFor(home), urlFlag, output)
	}
	// 6.4: devices takes no argument, revoke takes one ID, and neither takes a
	// flag.
	if len(args) > 0 && (args[0] == "devices" || args[0] == "revoke") {
		command := args[0]
		arguments := 1
		if command == "revoke" {
			arguments = 2
		}
		if len(args) != arguments {
			return errors.New(mobileUsage)
		}
		home, err := mobileHome(os.Getenv)
		if err != nil {
			return err
		}
		auth := mobileAuthFor(home)
		if command == "devices" {
			return mobileRunDevices(auth, output)
		}
		return mobileRunRevoke(auth, args[1], output)
	}
	flags := flag.NewFlagSet("unreal-agent mobile", flag.ContinueOnError)
	flags.SetOutput(output)
	port := flags.Int("port", 8787, "loopback port; 0 lets the OS choose")
	// 3.1: an empty name keeps the bridge off the tailnet.
	tailscale := flags.String("tailscale", "", "tailnet device name; empty keeps the bridge on loopback only")
	// The APNs settings; any flag given selects the flag source alone.
	apnsKeyID := flags.String("apns-key-id", "", "APNs Key ID")
	apnsTeamID := flags.String("apns-team-id", "", "Apple Team ID")
	apnsKeyFile := flags.String("apns-key-file", "", "path of the APNs .p8 private key")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New(mobileUsage)
	}
	home, err := mobileHome(os.Getenv)
	if err != nil {
		return err
	}
	var apnsFlags *mobileAPNsConfig
	flags.Visit(func(given *flag.Flag) {
		switch given.Name {
		case "apns-key-id", "apns-team-id", "apns-key-file":
			apnsFlags = &mobileAPNsConfig{KeyID: *apnsKeyID, TeamID: *apnsTeamID, KeyFile: *apnsKeyFile}
		}
	})
	apnsSigner, err := mobileLoadAPNs(home, apnsFlags, os.Getenv, output)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		return err
	}
	defer listener.Close()
	if _, err = fmt.Fprintln(output, "listening on http://"+listener.Addr().String()); err != nil {
		return err
	}
	// The server gets the guard, and the bridge stays here so that the cleanup
	// is the same as before (8.1).
	bridge := newMobileBridge(home, output)
	defer bridge.close()
	auth := mobileAuthFor(home)
	if apnsSigner != nil {
		bridge.startAPNs(newMobileAPNs(bridge, auth, apnsSigner))
	}
	server := &http.Server{Handler: mobileGuard{auth: auth, bridge: bridge, output: output}}
	// 3.3: the one server serves the loopback listen and, with --tailscale, the
	// tailnet listen too.
	served := make(chan error, 2)
	var serving sync.WaitGroup
	serve := func(listen net.Listener) {
		serving.Add(1)
		go func() {
			defer serving.Done()
			served <- server.Serve(listen)
		}()
	}
	// 3.4: every stop closes the listens of the server and then the tailnet.
	stop := func(tailnet mobileTailnet) {
		_ = server.Close()
		serving.Wait()
		if tailnet != nil {
			_ = tailnet.Close()
		}
	}
	// 3.1: the loopback listen stays, so that the simulator and tailscale serve
	// keep their way.
	serve(listener)
	loopbackPort := listener.Addr().(*net.TCPAddr).Port
	warnListen := func(writeErr error) {
		_, _ = fmt.Fprintf(output, "警告: 接続の仕方を保存できませんでした: %v\n", writeErr)
	}
	var tailnet mobileTailnet
	if *tailscale != "" {
		tailnet, err = newMobileTailnet(home, *tailscale, output)
		if err != nil {
			stop(nil)
			return fmt.Errorf("tailscale: %w", err)
		}
		// 3.7: the login wait ends on ctx, and the stop is not an error (3.4).
		tailListener, tailURL, listenErr := tailnet.Listen(ctx)
		if listenErr != nil {
			stop(tailnet)
			if errors.Is(listenErr, ctx.Err()) {
				return nil
			}
			return fmt.Errorf("tailscale: %w", listenErr)
		}
		// 3.7: the URL is complete, and its listen starts after the line.
		if _, err = fmt.Fprintln(output, "listening on "+tailURL); err != nil {
			stop(tailnet)
			return err
		}
		serve(tailListener)
		if writeErr := auth.mobileWriteListen(loopbackPort, tailURL); writeErr != nil {
			warnListen(writeErr)
		}
	} else if writeErr := auth.mobileWriteListen(loopbackPort, ""); writeErr != nil {
		warnListen(writeErr)
	}
	select {
	case err = <-served:
		stop(tailnet)
	case <-ctx.Done():
		// Ctrl+C and SIGTERM stop the bridge without an error.
		stop(tailnet)
		return nil
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// mobileHome resolves the home directory whose kit the bridge reads (5.2).
func mobileHome(getenv func(string) string) (string, error) {
	home := getenv("HOME")
	if home == "" {
		resolved, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("mobile cannot determine the home directory: %w", err)
		}
		home = resolved
	}
	absolute, err := filepath.Abs(home)
	if err != nil {
		return "", fmt.Errorf("mobile cannot make home directory %s absolute: %w", home, err)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", fmt.Errorf("mobile cannot resolve home directory %s: %w", absolute, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("mobile cannot read home directory %s: %w", resolved, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("mobile home directory %s is not a directory", resolved)
	}
	return resolved, nil
}

// newMobileHandler builds the HTTP routes for the bridge (4), behind the guard
// that checks the device token of every request (8.1).
func newMobileHandler(home string, output io.Writer) http.Handler {
	return mobileGuard{auth: mobileAuthFor(home), bridge: newMobileBridge(home, output), output: output}
}

// ServeHTTP routes the four paths of 3章.
func (b *mobileBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/sessions" {
		if r.Method != http.MethodGet {
			mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では GET だけを使えます"})
			return
		}
		b.serveSessions(w, r)
		return
	}
	if r.URL.Path == "/notifications" {
		if r.Method != http.MethodGet {
			mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では GET だけを使えます"})
			return
		}
		b.serveNotifications(w, r)
		return
	}
	if r.URL.Path == "/notifications/push-token" {
		b.servePushToken(w, r)
		return
	}
	if r.URL.Path == "/commands" {
		if r.Method != http.MethodGet {
			mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では GET だけを使えます"})
			return
		}
		b.serveCommands(w, r)
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, "/sessions/"); ok {
		if id, action, found := strings.Cut(rest, "/"); found && id != "" {
			// The operation is the rest of the route (7章). net/http has
			// decoded the path already, so it is passed on as it is.
			if operation, ok := strings.CutPrefix(action, "approvals/"); ok {
				b.serveApproval(w, r, id, operation)
				return
			}
			// The detail of one tool part is the rest of the route (5.2).
			// net/http has decoded the path already, so it is passed on as it is.
			if part, ok := strings.CutPrefix(action, "tools/"); ok {
				b.serveToolDetail(w, r, id, part)
				return
			}
			switch action {
			case "open":
				b.serveOpen(w, r, id)
				return
			case "orchestration":
				b.serveOrchestration(w, r, id)
				return
			case "stream":
				b.serveStream(w, r, id)
				return
			case "history":
				b.serveHistory(w, r, id)
				return
			case "input":
				b.serveInput(w, r, id)
				return
			case "pick":
				b.servePick(w, r, id)
				return
			case "export":
				b.serveExport(w, r, id)
				return
			}
		}
	}
	mobileReply(w, b.output, http.StatusNotFound, mobileErrorReply{Error: "not_found", Message: "この経路はありません"})
}

// serveSessions answers GET /sessions, unchanged from stage 1 (11).
func (b *mobileBridge) serveSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := b.listSessions(r.Context())
	if err != nil {
		// Details stay on the output; the body carries no paths (4.3).
		fmt.Fprintf(b.output, "mobile: building the session list failed: %v\n", err)
		mobileReply(w, b.output, http.StatusInternalServerError, mobileErrorReply{Error: "ledger_failed", Message: "セッションの一覧を作れませんでした"})
		return
	}
	mobileReply(w, b.output, http.StatusOK, mobileSessionsReply{Sessions: mobileSessionViews(sessions)})
}

// serveOpen answers POST /sessions/{id}/open (6).
func (b *mobileBridge) serveOpen(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		mobileReply(w, b.output, http.StatusMethodNotAllowed, mobileErrorReply{Error: "method_not_allowed", Message: "この経路では POST だけを使えます"})
		return
	}
	if err := b.open(r, id); err != nil {
		b.fail(w, r, err)
		return
	}
	mobileReply(w, b.output, http.StatusOK, mobileOpenReply{ID: id})
}

// open runs the steps of 6.1 up to a running session and its view.
func (b *mobileBridge) open(r *http.Request, id string) error {
	state, name, err := mobileParseID(id)
	if err != nil {
		return err
	}
	target, err := b.findTarget(r.Context(), state, name)
	if err != nil {
		return err
	}
	client, err := b.ensureHost(r.Context(), target)
	if err != nil {
		return err
	}
	if err = mobileOpenSession(r.Context(), client, session.ID(name)); err != nil {
		return err
	}
	b.keepView(target, client)
	return nil
}

// fail keeps the cause on the output and writes the error reply of 3章. A
// request that was cut ends without an answer (5.5).
func (b *mobileBridge) fail(w http.ResponseWriter, r *http.Request, err error) {
	fmt.Fprintf(b.output, "mobile: %s %s failed: %v\n", r.Method, r.URL.Path, err)
	if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	status, reply := mobileErrorReplyFor(err)
	mobileReply(w, b.output, status, reply)
}

// mobileFailure is an internal failure carrying the code of 3章. The handler
// is the one place that turns the code into a status and a message.
type mobileFailure struct {
	code  string
	cause error
}

func (e *mobileFailure) Error() string {
	if e.cause == nil {
		return e.code
	}
	return e.code + ": " + e.cause.Error()
}

func (e *mobileFailure) Unwrap() error { return e.cause }

// mobileFail builds the internal failure of a code.
func mobileFail(code string, cause error) error { return &mobileFailure{code: code, cause: cause} }

// mobileErrorTable is the one place a code becomes a status and a message (3).
var mobileErrorTable = map[string]struct {
	status  int
	message string
}{
	"invalid_id":        {http.StatusBadRequest, "セッションの指定が正しくありません"},
	"invalid_before":    {http.StatusBadRequest, "履歴の位置の指定が正しくありません"},
	"session_not_found": {http.StatusNotFound, "セッションが見つかりません"},
	"config_missing":    {http.StatusConflict, "PC でこのワークスペースを一度開いてください"},
	"host_mismatch":     {http.StatusConflict, "別の設定で起動中です。PC で確認してください"},
	"session_in_use":    {http.StatusConflict, "別の画面で使用中です"},
	"not_open":          {http.StatusConflict, "先にセッションを開いてください"},
	"host_failed":       {http.StatusBadGateway, "Host を起動できませんでした。PC で確認してください"},
	"open_failed":       {http.StatusBadGateway, "セッションを開けませんでした。PC で確認してください"},
	"history_failed":    {http.StatusBadGateway, "履歴を読み込めませんでした"},
	"invalid_input":     {http.StatusBadRequest, "入力が正しくありません"},
	"invalid_choice":    {http.StatusBadRequest, "選択肢の指定が正しくありません"},
	"invalid_part":      {http.StatusBadRequest, "部品の指定が正しくありません"},
	"picker_changed":    {http.StatusConflict, "選択肢が変わりました。コマンドを開き直してください"},
	"not_exportable":    {http.StatusConflict, "この発言は共有もコピーもできません"},
	"tool_not_found":    {http.StatusNotFound, "このツール実行は見つかりません"},
	"tool_failed":       {http.StatusBadGateway, "ツール実行の詳細を読み込めませんでした"},
	"unauthorized":      {http.StatusUnauthorized, "この端末はペアリングされていないか、PC で無効にされています。PC で unreal-agent mobile pair を実行して、ペアリングし直してください"},
	"pair_failed":       {http.StatusUnauthorized, "ペアリングコードが違うか、期限が切れています。PC で unreal-agent mobile pair を実行し直してください"},
	"pair_store_failed": {http.StatusInternalServerError, "端末を登録できませんでした。PC で確かめてから、unreal-agent mobile pair を実行し直してください"},
	"auth_failed":       {http.StatusInternalServerError, "端末の一覧を読めませんでした。PC で確かめてください"},
}

// mobileErrorReplyFor maps a failure to the wire error of 3章.
func mobileErrorReplyFor(err error) (int, mobileErrorReply) {
	var failure *mobileFailure
	if errors.As(err, &failure) {
		if entry, ok := mobileErrorTable[failure.code]; ok {
			return entry.status, mobileErrorReply{Error: failure.code, Message: entry.message}
		}
	}
	return http.StatusInternalServerError, mobileErrorReply{Error: "internal_failed", Message: "ブリッジの内部でエラーが起きました"}
}

// mobileSessionViews maps the ledger entries to their response shape (6.1).
func mobileSessionViews(sessions []mobileSession) []mobileSessionView {
	views := make([]mobileSessionView, 0, len(sessions))
	for _, item := range sessions {
		views = append(views, mobileSessionView{
			ID:        mobileSessionID(item.state, item.name),
			Name:      item.name,
			Workspace: item.workspace,
			Instance:  item.instance,
			UpdatedAt: item.updatedAt.UTC().Format(time.RFC3339),
		})
	}
	return views
}

// mobileReply writes one JSON response with the headers every route shares.
func mobileReply(w http.ResponseWriter, output io.Writer, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	encoded, err := json.Marshal(value)
	if err != nil {
		// json/v2 refuses a string that is not valid UTF-8, so a resolved
		// workspace path holding such bytes fails here. Keep the body JSON
		// and answer 500 ledger_failed, as for a ledger that could not build.
		fmt.Fprintf(output, "mobile: encoding the reply failed: %v\n", err)
		status, encoded = http.StatusInternalServerError, []byte(`{"error":"ledger_failed","message":"セッションの一覧を作れませんでした"}`)
	}
	w.WriteHeader(status)
	if _, err = w.Write(encoded); err != nil {
		fmt.Fprintf(output, "mobile: writing the reply failed: %v\n", err)
	}
}
