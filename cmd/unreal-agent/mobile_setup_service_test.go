//go:build (linux || darwin) && !disable_tailscale

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMobileSetupProtectServiceFiles(t *testing.T) {
	for _, kind := range []string{"unrelated", "edited", "symlink", "hardlink", "dangling"} {
		t.Run(kind, func(t *testing.T) {
			home := mobileTestHome(t)
			fake := mobileTestSetupReplace(t, home)
			path, prior := mobileTestServiceFixture(home)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			original := filepath.Join(home, "other")
			if err := os.WriteFile(original, []byte(prior), 0600); err != nil {
				t.Fatal(err)
			}
			var err error
			switch kind {
			case "unrelated":
				err = os.WriteFile(path, []byte("not ours"), 0600)
			case "edited":
				err = os.WriteFile(path, []byte(prior+"# custom\n"), 0600)
			case "symlink":
				err = os.Symlink(original, path)
			case "hardlink":
				err = os.Link(original, path)
			case "dangling":
				err = os.Symlink(original+".missing", path)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, command := range []string{"setup", "uninstall"} {
				if _, err := mobileTestSetupRun(t, home, command); err == nil {
					t.Fatal(command, "accepted", kind)
				}
				after, err := os.Lstat(path)
				if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() {
					t.Fatal(command, "changed", kind)
				}
			}
			if calls := fake.callList(); len(calls) > 0 {
				t.Fatal("service was touched", calls)
			}
			if got, err := os.ReadFile(original); err != nil || string(got) != prior {
				t.Fatal("other file was changed")
			}
		})
	}
}

func TestMobileSetupRefusesChangedServiceDuringLogin(t *testing.T) {
	home := mobileTestHome(t)
	path, old := mobileTestServiceFixture(home)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("edited during login"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, before := range []string{"", old} {
		if err := mobilePublishService(home, path, before, old); err == nil {
			t.Fatal("overwrote changed file")
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != "edited during login" {
			t.Fatal("lost changed file")
		}
	}
}
