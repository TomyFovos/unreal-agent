package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/credential"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/host/gateway"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

type launchOptions struct {
	openaiKeyFile, anthropicKeyFile, openaiKeyEnv, anthropicKeyEnv string
	config, state, sessions, socket, credentials, codexFile        string
	id                                                             session.ID
	timeout                                                        time.Duration
	help                                                           bool
	normal                                                         bool
	bootstrapDocker                                                bool
	bootstrapAuto                                                  bool
	bootstrapClaude                                                string
	bootstrapMaxActiveChildren                                     int
	bootstrapCodexDisabled, bootstrapClaudeDisabled                bool
	// defaultCredentials is <sharedState or state>/credentials. Common and
	// folders launchers share the store /login names. It is not part of the
	// Host binding: discovery rereads it, so saving a key needs no restart.
	defaultCredentials string
	// subagentModel is <sharedState or state>/subagent-model.json, the initial
	// default for Session role selections.
	subagentModel string
	// displayFile is <sharedState or state>/display.json, holding the short
	// model display names the work cards show.
	displayFile string
	// modelVersions is <sharedState or state>/model-versions.json, the
	// latest/all switch for older model versions (Job 4, DESIGN section 2).
	modelVersions string
	// subscriptionUsage is <sharedState or state>/subscription-usage.json, the latest live subscription usage shared across Sessions and folders.
	subscriptionUsage string
	// sharedState overrides where defaultCredentials and subagentModel live so
	// every folder reads one login and the same initial role defaults.
	sharedState string
}

// Dependency hooks are local composition, not Host or gateway state.
type launcher struct {
	start  func(launchOptions) (*backgroundHost, error)
	attach func(context.Context, *gateway.Client, session.ID, string) error
	choose initialProviderChooser
}

func runLauncher(ctx context.Context, args []string, output io.Writer) error {
	return (launcher{start: startBackgroundHost, attach: attachViewer}).run(ctx, args, output)
}

func (l launcher) run(ctx context.Context, args []string, output io.Writer) (err error) {
	o, err := parseLaunchOptions(args, output, os.Getenv)
	if err != nil || o.help {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		var normal *normalRuntimeError
		var presented *launchError
		if errors.As(err, &normal) {
			text := normal.Code
			for _, p := range normal.Providers {
				text += "; " + p.ID + ": " + string(p.Reason)
			}
			for _, diagnostic := range normal.Diagnostics {
				text += "\n" + diagnostic
			}
			appendLauncherDiagnostic(o, text)
			return
		}
		if errors.As(err, &presented) {
			appendLauncherDiagnostic(o, presented.cause.Error())
			return
		}
		message := "起動できませんでした。設定と外部 CLI のログイン状態を確認して unreal を起動し直してください。"
		var auth *credential.Error
		if errors.As(err, &auth) {
			message = "Codex へのログインが必要です。codex login の後に unreal を起動してください。"
		}
		if errors.Is(err, fs.ErrNotExist) {
			message = "起動設定が見つかりません。インストール手順を確認して unreal を起動し直してください。"
		}
		if errors.Is(err, buildfeatures.ErrOpenCodeGoDisabled) {
			message = buildfeatures.OpenCodeGoDisabledMessage
		}
		if strings.Contains(err.Error(), "Host configuration does not match") {
			message = "別の設定で起動中です。起動オプションを合わせて unreal を実行してください。"
		}
		appendLauncherDiagnostic(o, err.Error())
		err = launcherStartupError(o, message, err)
	}()
	if o.sharedState != "" {
		if err = migrateSubagentModel(filepath.Join(o.state, "subagent-model.json"), o.subagentModel); err != nil {
			return err
		}
	}
	client := gateway.NewClient(o.socket)
	defer client.Close()
	profileTUIClient(ctx, client)
	if l.choose == nil {
		l.choose = chooseInitialProvider(output)
	}
	// Human first-run selection is not gateway readiness work. Finish it under
	// the same startup lock before waiting for gateway readiness.
	if err = l.prepareNormalConfig(ctx, client, o); err != nil {
		return err
	}
	startup, cancel := context.WithCancel(ctx)
	if o.timeout > 0 {
		cancel()
		startup, cancel = context.WithTimeout(ctx, o.timeout)
	}
	err = l.ensureHost(startup, client, o)
	cancel()
	if err != nil {
		return err
	}
	if err = checkLauncherHost(ctx, client, o); err != nil {
		return err
	}
	view, err := openLauncherSession(ctx, client, o.id)
	if err != nil {
		return err
	}
	// An explicit runtime can opt into the same discovery as a normal
	// launch. Never offer to write a key to an unrelated default store.
	managed := o.normal
	if !managed {
		if cfg, e := readServeConfiguration(o.config); e == nil && cfg.Launcher != nil {
			managed = cfg.Launcher.DiscoverProviders == nil || *cfg.Launcher.DiscoverProviders
		}
	}
	if managed {
		dir := o.credentials
		if dir == "" {
			dir = o.defaultCredentials
		}
		if dir != "" {
			scope := subagentModelScope{defaultFile: o.subagentModel, sessionDirectory: o.sessions}
			ctx = context.WithValue(ctx, launcherConnectionKey{}, launcherConnections{
				connectionDirectory: connectionDirectory(dir), scope: scope,
				currentFile: scope.file(view.Session.Session.ID), configFile: o.config,
			})
		}
	}
	ctx = context.WithValue(ctx, launcherSubscriptionKey{}, o.subscriptionUsage)
	return l.attach(ctx, client, view.Session.Session.ID, o.displayFile)
}

func (l launcher) prepareNormalConfig(ctx context.Context, client *gateway.Client, o launchOptions) error {
	if !o.normal {
		return nil
	}
	if _, err := os.Lstat(o.config); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if probeHost(ctx, client) == nil {
		return nil // an existing owner keeps its original startup configuration
	}
	if err := makePrivateDirectory(filepath.Dir(o.socket)); err != nil {
		return err
	}
	waitCtx, cancel := context.WithCancel(ctx)
	if o.timeout > 0 {
		cancel()
		waitCtx, cancel = context.WithTimeout(ctx, o.timeout)
	}
	defer cancel()
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	for {
		lock, err := tryStartupLock(o.socket + ".start.lock")
		if err != nil {
			return err
		}
		if lock != nil {
			defer lock.Close()
			if probeHost(ctx, client) == nil {
				return nil // an owner became ready while this launcher waited
			}
			_, err = resolveLauncherConfig(ctx, o, l.choose)
			return err
		}
		select {
		case <-waitCtx.Done():
			return waitCtx.Err()
		case <-tick.C:
		}
	}
}

func parseLaunchOptions(args []string, output io.Writer, getenv func(string) string) (launchOptions, error) {
	o := launchOptions{id: "default"}
	flags := flag.NewFlagSet("unreal", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&o.config, "config", "", "operator runtime JSON (default ~/.config/unreal-agent/runtime.json)")
	flags.StringVar(&o.state, "state-directory", "", "private state (default ~/.local/state/unreal-agent)")
	flags.StringVar(&o.sessions, "session-directory", "", "canonical sessions (default STATE/sessions)")
	flags.StringVar(&o.socket, "socket", "", "private socket (default XDG_RUNTIME_DIR/unreal-agent/host.sock or STATE/run/host.sock)")
	flags.StringVar(&o.credentials, "credential-directory", "", "optional managed API-key store")
	flags.StringVar(&o.sharedState, "shared-state-directory", "", "share this directory's credentials and initial role defaults (default STATE)")
	flags.StringVar(&o.codexFile, "codex-auth-file", "", "external Codex auth file; uses existing Codex discovery by default")
	flags.BoolVar(&o.bootstrapCodexDisabled, "bootstrap-codex-disabled", false, "first-run discovery: operator declines Codex")
	flags.BoolVar(&o.bootstrapClaudeDisabled, "bootstrap-claude-disabled", false, "first-run discovery: operator declines Claude")
	flags.BoolVar(&o.bootstrapDocker, "bootstrap-codex-docker-oauth", false, "first-run discovery: explicitly use Docker Sandbox OAuth and validated forward proxy")
	flags.BoolVar(&o.bootstrapAuto, "bootstrap-codex-auto", false, "first-run discovery: validate native Codex routing; never fall back from an intended Docker source")
	flags.StringVar(&o.bootstrapClaude, "bootstrap-claude-binary", "", "first-run discovery: optional external Claude executable")
	flags.IntVar(&o.bootstrapMaxActiveChildren, "bootstrap-max-active-children", 0, "first-run maximum running child Sessions (0 is unlimited)")
	apiKeyFlags(flags, &o)
	flags.DurationVar(&o.timeout, "startup-timeout", o.timeout, "optional maximum wait for gateway readiness (0 waits until canceled)")
	flags.BoolVar(&o.help, "help", false, "show usage")
	flags.BoolVar(&o.help, "h", false, "show usage")
	flags.Usage = func() {
		fmt.Fprintln(output, "usage: unreal [options] [SESSION_NAME]\n\nNo name uses session default. Existing sessions attach or resume automatically.")
		flags.PrintDefaults()
	}
	// Keep SESSION_NAME positional while permitting known options on either side.
	var options, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") {
			positional = append(positional, a)
			continue
		}
		options = append(options, a)
		name, _, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		f := flags.Lookup(name)
		isBool := false
		if f != nil {
			if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok {
				isBool = b.IsBoolFlag()
			}
		}
		if f != nil && !isBool && !hasValue && i+1 < len(args) {
			i++
			options = append(options, args[i])
		}
	}
	if err := flags.Parse(options); err != nil {
		return o, err
	}
	if o.help {
		flags.Usage()
		return o, nil
	}
	if len(positional) > 1 {
		return o, errors.New("usage: unreal [options] [SESSION_NAME]; provide at most one session name")
	}
	if len(positional) == 1 {
		o.id = session.ID(positional[0])
	}
	if o.timeout < 0 {
		return o, errors.New("startup-timeout must not be negative")
	}
	if err := validateBootstrapChoices(o); err != nil {
		return o, err
	}
	home := getenv("HOME")
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return o, err
		}
	}
	base := func(key, fallback string) (string, error) {
		value := getenv(key)
		if value == "" {
			value = fallback
		}
		if !filepath.IsAbs(value) {
			return "", fmt.Errorf("%s must be an absolute directory", key)
		}
		return value, nil
	}
	if o.config == "" {
		o.normal = true
		root, err := base("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		if err != nil {
			return o, err
		}
		o.config = filepath.Join(root, "unreal-agent", "runtime.json")
	}
	if o.state == "" {
		root, err := base("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
		if err != nil {
			return o, err
		}
		o.state = filepath.Join(root, "unreal-agent")
	}
	if o.sessions == "" {
		o.sessions = filepath.Join(o.state, "sessions")
	}
	if o.socket == "" {
		runtime := getenv("XDG_RUNTIME_DIR")
		if runtime != "" {
			if !filepath.IsAbs(runtime) {
				return o, errors.New("XDG_RUNTIME_DIR must be absolute")
			}
			if _, err := os.Lstat(runtime); err == nil {
				if err = checkPrivateDirectory(runtime); err != nil {
					return o, err
				}
				o.socket = filepath.Join(runtime, "unreal-agent", "host.sock")
			} else if !errors.Is(err, fs.ErrNotExist) {
				return o, err
			}
		}
		if o.socket == "" {
			o.socket = filepath.Join(o.state, "run", "host.sock")
		}
	}
	for _, path := range []*string{&o.config, &o.state, &o.sessions, &o.socket, &o.credentials, &o.codexFile, &o.sharedState} {
		if *path == "" {
			continue
		}
		absolute, err := filepath.Abs(*path)
		if err != nil {
			return o, err
		}
		*path = absolute
	}
	o.defaultCredentials = filepath.Join(o.state, "credentials")
	o.subagentModel = filepath.Join(o.state, "subagent-model.json")
	o.displayFile = filepath.Join(o.state, "display.json")
	o.modelVersions = filepath.Join(o.state, "model-versions.json")
	o.subscriptionUsage = filepath.Join(o.state, "subscription-usage.json")
	if o.sharedState != "" {
		o.defaultCredentials = filepath.Join(o.sharedState, "credentials")
		o.subagentModel = filepath.Join(o.sharedState, "subagent-model.json")
		o.displayFile = filepath.Join(o.sharedState, "display.json")
		o.modelVersions = filepath.Join(o.sharedState, "model-versions.json")
		o.subscriptionUsage = filepath.Join(o.sharedState, "subscription-usage.json")
	}
	return o, nil
}

func probeHost(ctx context.Context, client *gateway.Client) error {
	methods, err := client.Methods(ctx) // Existing bounded, read-only gateway method.
	if err == nil && len(methods) == 0 {
		return errors.New("Host did not return a valid gateway readiness response")
	}
	return err
}

func (l launcher) ensureHost(ctx context.Context, client *gateway.Client, o launchOptions) error {
	if err := makePrivateDirectory(filepath.Dir(o.socket)); err != nil {
		return err
	}
	if info, err := os.Lstat(o.socket); err == nil && info.Mode()&os.ModeSocket == 0 {
		return errors.New("refusing to replace a non-socket at the Host socket path")
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var lock *os.File
	defer func() {
		if lock != nil {
			lock.Close()
		}
	}()
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	var child *backgroundHost
	for {
		if err := ctx.Err(); err != nil {
			return launcherStartupError(o, "起動に時間がかかっています。少し待ってから unreal を起動し直してください。", err)
		}
		if probeHost(ctx, client) == nil {
			return checkPrivateSocket(o.socket)
		}
		if lock == nil {
			var err error
			lock, err = tryStartupLock(o.socket + ".start.lock")
			if err != nil {
				return err
			}
		}
		if lock != nil && child == nil {
			owned, err := gatewaySocketOwned(o.socket + ".lock")
			if err != nil {
				return err
			}
			if !owned {
				config, err := resolveLauncherConfig(ctx, o, l.choose)
				if errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("runtime configuration is missing at %s; place an explicit runtime and permission policy there, or use --config (see docs/architecture.md): %w", o.config, err)
				}
				if err != nil {
					return fmt.Errorf("cannot load runtime configuration: %w", err)
				}
				if needsExternalCodex(config) && !o.normal && config.Launcher == nil && len(config.Providers) == 0 {
					codexPath, e := externalCodexAuthFile(o.codexFile, os.Getenv)
					err = e
					if err != nil {
						return err
					}
					// Inspect metadata only. Credential parsing/refresh ownership stays
					// with ExternalCodex, which rereads material on each request.
					info, e := os.Stat(codexPath)
					if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
						return fmt.Errorf("Codex credentials at %s must be an existing private regular file; use codex login and private permissions: %w", codexPath, &credential.Error{Code: "external_reauth_required"})
					}
				}
				if err = makePrivateDirectory(o.state); err != nil {
					return err
				}
				if err = makePrivateDirectory(o.sessions); err != nil {
					return err
				}
				child, err = l.start(o)
				if err != nil {
					return launcherStartupError(o, "起動できませんでした。インストール状態を確認して unreal を起動し直してください。", err)
				}
			}
		}
		if child != nil {
			select {
			case <-child.done:
				err := child.waitErr
				// A manual serve may have won the authoritative gateway lock.
				if probeHost(ctx, client) == nil {
					return checkPrivateSocket(o.socket)
				}
				owned, lockErr := gatewaySocketOwned(o.socket + ".lock")
				if lockErr != nil {
					return lockErr
				}
				if !owned {
					if err == nil {
						err = errors.New("serve exited before readiness")
					}
					return launcherStartupError(o, "起動できませんでした。外部 CLI の起動・ログイン状態を確認して unreal を起動し直してください。", err)
				}
				child = &backgroundHost{} // Existing owner is starting; just wait.
			default:
			}
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}

func openLauncherSession(ctx context.Context, client *gateway.Client, id session.ID) (host.View, error) {
	for attempt := 0; attempt < 4; attempt++ {
		view, err := client.Inspect(ctx, id, 0, 128)
		if err == nil && view.Running {
			return view, nil
		}
		mode := host.Resume
		if errors.Is(err, fs.ErrNotExist) {
			// Inspect covers sessions loaded by this Host. Existing atomic open
			// distinguishes a new session from saved state after a Host restart.
			mode = host.CreateOrResume
		} else if err != nil {
			return host.View{}, launcherSessionError(id, err)
		}
		view, err = client.Open(ctx, mode, id)
		if err == nil {
			return view, nil
		}
		if errors.Is(err, localfile.ErrWriterOwned) {
			current, e := client.Inspect(ctx, id, 0, 128)
			if e == nil && current.Running {
				return current, nil
			}
			if e == nil {
				continue
			}
			return host.View{}, launcherSessionError(id, err)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return host.View{}, launcherSessionError(id, err)
		}
	}
	return host.View{}, launcherSessionError(id, localfile.ErrWriterOwned)
}

func launcherSessionError(id session.ID, cause error) error {
	message := "会話を開けませんでした。設定と接続先を確認して unreal を起動し直してください。"
	if errors.Is(cause, localfile.ErrWriterOwned) {
		message = "別の画面で使用中です。その画面を閉じてから unreal を起動し直してください。"
	}
	if errors.Is(cause, host.ErrStopped) {
		message = "接続中に会話が停止しました。unreal を起動し直してください。"
	}
	return &launchError{message: message, cause: cause}
}

func launcherStartupError(o launchOptions, message string, cause error) error {
	// The private startup log retains the safe cause; ordinary output has no
	// internal paths, process names, status codes or configuration identifiers.

	return &launchError{message: message, cause: cause}
}

type launchError struct {
	message string
	cause   error
}

func (e *launchError) Error() string { return e.message }
func (e *launchError) Unwrap() error { return e.cause }
