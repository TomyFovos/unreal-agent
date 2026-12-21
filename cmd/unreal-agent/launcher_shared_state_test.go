//go:build linux || darwin

package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/unreallabsai/unreal-agent/internal/buildfeatures"
)

func TestLauncherSharedStateDirectory(t *testing.T) {
	root := privateCLIDirectory(t)
	env := map[string]string{"HOME": root}
	getenv := func(key string) string { return env[key] }
	state := filepath.Join(root, "state")
	shared := filepath.Join(root, "shared")

	// Without the flag the login and the subagent model choice stay in STATE.
	o, err := parseLaunchOptions([]string{"name", "--state-directory", state}, io.Discard, getenv)
	if err != nil || o.defaultCredentials != filepath.Join(state, "credentials") || o.subagentModel != filepath.Join(state, "subagent-model.json") {
		t.Fatal(o, err)
	}

	// The flag moves both into the shared directory; state stays per folder.
	withFlag, err := parseLaunchOptions([]string{"name", "--state-directory", state, "--shared-state-directory", shared}, io.Discard, getenv)
	if err != nil || withFlag.defaultCredentials != filepath.Join(shared, "credentials") || withFlag.subagentModel != filepath.Join(shared, "subagent-model.json") || withFlag.state != state {
		t.Fatal(withFlag, err)
	}
	// The credentials stay lookup-only: --credential-directory is not set.
	if withFlag.credentials != "" || withFlag.config != o.config || withFlag.sessions != o.sessions || withFlag.socket != o.socket || withFlag.codexFile != o.codexFile || withFlag.normal != o.normal {
		t.Fatalf("shared state changed the Host binding: %+v vs %+v", withFlag, o)
	}

	// A relative shared directory becomes absolute.
	t.Chdir(root)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := parseLaunchOptions([]string{"name", "--state-directory", state, "--shared-state-directory", "shared"}, io.Discard, getenv)
	if err != nil || relative.defaultCredentials != filepath.Join(cwd, "shared", "credentials") || relative.subagentModel != filepath.Join(cwd, "shared", "subagent-model.json") {
		t.Fatal(relative, err)
	}
}

func TestLauncherMigratesPerRepoSubagentModel(t *testing.T) {
	for _, choice := range []string{
		`{"Version":1,"Provider":"opencode-go","Model":"deepseek-v4.1-flash"}`,
		`{"Version":2,"Roles":{"worker":{"Provider":"opencode-go","Model":"deepseek-v4.1-flash","Effort":"max"},"collector":{"Provider":"openai-codex","Model":"gpt-6-luna","Effort":"medium"}}}`,
	} {
		t.Run(choice[:12], func(t *testing.T) {
			root := privateCLIDirectory(t)
			legacy := filepath.Join(root, "subagent-model.json")
			shared := filepath.Join(root, "shared", "subagent-model.json")
			if err := os.WriteFile(legacy, []byte(choice), 0600); err != nil {
				t.Fatal(err)
			}
			if err := migrateSubagentModel(legacy, shared); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{legacy, shared} {
				data, err := os.ReadFile(path)
				if err != nil || string(data) != choice {
					t.Fatalf("choice lost at %s: %v", path, err)
				}
			}
			if _, err := readSubagentModel(shared); err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(shared); err != nil || info.Mode().Perm() != 0600 {
				t.Fatal("shared model permissions", err)
			}
			// A later shared choice wins, including on subsequent launches of
			// the original repo. The legacy file is retained unchanged.
			updated := []byte(`{"Version":1,"Provider":"openai-codex"}`)
			if err := os.WriteFile(shared, updated, 0600); err != nil {
				t.Fatal(err)
			}
			if err := migrateSubagentModel(legacy, shared); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(shared); err != nil || !bytes.Equal(data, updated) {
				t.Fatal("existing shared choice overwritten", err)
			}
			if data, err := os.ReadFile(legacy); err != nil || string(data) != choice {
				t.Fatal("legacy choice changed", err)
			}
		})
	}
}

func TestLauncherSubagentModelMigrationConcurrentAndMissing(t *testing.T) {
	root := privateCLIDirectory(t)
	shared := filepath.Join(root, "shared", "subagent-model.json")
	if err := migrateSubagentModel(filepath.Join(root, "missing.json"), shared); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(shared); !os.IsNotExist(err) {
		t.Fatal("missing legacy choice created a shared choice", err)
	}
	choices := []string{`{"Version":1,"Provider":"openai-codex"}`, `{"Version":1,"Provider":"opencode-go","Model":"deepseek-v4.1-flash"}`}
	var group sync.WaitGroup
	for i, choice := range choices {
		legacy := filepath.Join(root, string(rune('a'+i))+".json")
		if err := os.WriteFile(legacy, []byte(choice), 0600); err != nil {
			t.Fatal(err)
		}
		group.Go(func() {
			if err := migrateSubagentModel(legacy, shared); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	data, err := os.ReadFile(shared)
	if err != nil || string(data) != choices[0] && string(data) != choices[1] {
		t.Fatal("concurrent migration lost both choices", err)
	}
}

// --subscription-usage-file follows STATE, moves to the shared state, is not
// part of the Host binding, and is passed to the background Host.
func TestLauncherSubscriptionUsageFileSharedStateAndBackgroundArguments(t *testing.T) {
	root := privateCLIDirectory(t)
	env := map[string]string{"HOME": root}
	getenv := func(key string) string { return env[key] }
	state := filepath.Join(root, "state")
	shared := filepath.Join(root, "shared")

	bindingOf := func(o launchOptions) launcherHostBinding {
		return launcherHostBinding{Configuration: o.config, Sessions: o.sessions, Credentials: o.credentials, CodexFile: o.codexFile, Normal: o.normal, OpenCodeGoDisabled: !buildfeatures.OpenCodeGoEnabled}
	}
	argumentValue := func(args []string, option string) (string, bool) {
		for index, arg := range args {
			if arg == option && index+1 < len(args) {
				return args[index+1], true
			}
		}
		return "", false
	}

	o, err := parseLaunchOptions([]string{"name", "--state-directory", state}, io.Discard, getenv)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(state, "subscription-usage.json")
	args := backgroundArguments(o)
	value, ok := argumentValue(args, "--subscription-usage-file")
	if o.subscriptionUsage != file || !ok || value != file {
		t.Fatalf("state path: subscriptionUsage=%q args=%q", o.subscriptionUsage, args)
	}
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		t.Fatalf("the launcher wrote the usage file: %v", err)
	}

	withFlag, err := parseLaunchOptions([]string{"name", "--state-directory", state, "--shared-state-directory", shared}, io.Discard, getenv)
	if err != nil {
		t.Fatal(err)
	}
	sharedFile := filepath.Join(shared, "subscription-usage.json")
	sharedArgs := backgroundArguments(withFlag)
	value, ok = argumentValue(sharedArgs, "--subscription-usage-file")
	if withFlag.subscriptionUsage != sharedFile || !ok || value != sharedFile {
		t.Fatalf("shared path: subscriptionUsage=%q args=%q", withFlag.subscriptionUsage, sharedArgs)
	}
	if withFlag.state != state {
		t.Fatalf("shared state changed the per-folder state: %q", withFlag.state)
	}
	if bindingOf(withFlag) != bindingOf(o) {
		t.Fatalf("shared subscription usage changed the Host binding: %+v vs %+v", bindingOf(withFlag), bindingOf(o))
	}

	// A relative shared state becomes absolute before the usage path is built.
	t.Chdir(root)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := parseLaunchOptions([]string{"name", "--state-directory", state, "--shared-state-directory", "shared"}, io.Discard, getenv)
	if err != nil {
		t.Fatal(err)
	}
	relativeFile := filepath.Join(cwd, "shared", "subscription-usage.json")
	relativeArgs := backgroundArguments(relative)
	value, ok = argumentValue(relativeArgs, "--subscription-usage-file")
	if relative.subscriptionUsage != relativeFile || !ok || value != relativeFile {
		t.Fatalf("relative shared path: subscriptionUsage=%q args=%q", relative.subscriptionUsage, relativeArgs)
	}
	if bindingOf(relative) != bindingOf(o) {
		t.Fatalf("relative shared subscription usage changed the Host binding: %+v vs %+v", bindingOf(relative), bindingOf(o))
	}
}
