//go:build linux || darwin

package native

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/unreallabsai/unreal-agent/harness/mutation"
)

func TestScopedSearchPrunesOnlyUnreachableDirectories(t *testing.T) {
	root := t.TempDir()
	// The unfiltered files in the breadth-first order of the file tools.
	paths := []string{"a.go", "src/a.go", "src/z.txt", "test/b.go", "src/api/c.go", "src/lib/d.go", "test/api/e.go", "src/api/impl/f.go"}
	for _, path := range paths {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("needle\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("src", filepath.Join(root, "same")); err != nil {
		t.Fatal(err)
	}
	var visited []string
	files, err := mutation.New(mutation.Config{Root: root, StateDir: t.TempDir(), Authorize: func(_ context.Context, path string, _ bool) error {
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			name, _ := filepath.Rel(root, path)
			visited = append(visited, name)
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	all := []string{".", "src", "test", "src/api", "src/lib", "test/api", "src/api/impl"}
	for _, tc := range []struct {
		glob string
		want []string
	}{
		{"*.go", []string{"."}},
		{"src/*.go", []string{".", "src"}},
		{"s?c/[al]*/*.go", []string{".", "src", "src/api", "src/lib"}},
		{"*/api/*.go", []string{".", "src", "test", "src/api", "test/api"}},
		{"src/**/f.go", []string{".", "src", "src/api", "src/lib", "src/api/impl"}},
		{"a.go/**", []string{"."}},
		{"missing/**/*.go", []string{"."}},
		{"**", all},
		{"**/*.go", all},
		{"**/api/**", all},
		{"**/**/api/**/?.go", all},
	} {
		for _, action := range []string{"glob", "grep"} {
			t.Run(action+"/"+tc.glob, func(t *testing.T) {
				visited = nil
				var want []Match
				for _, path := range paths {
					if ok, err := MatchGlob(tc.glob, path); err != nil {
						t.Fatal(err)
					} else if ok {
						m := Match{Path: path}
						if action == "grep" {
							m.Text, m.Line = "needle", 1
						}
						want = append(want, m)
					}
				}
				got := execute(Executor{Files: files}, t, Request{Action: action, Path: ".", Glob: tc.glob, Pattern: "needle"})
				if got.Code != "ok" || got.Skipped != 0 || got.Truncated || !reflect.DeepEqual(got.Matches, want) {
					t.Fatalf("result %+v, want matches %+v", got, want)
				}
				if !reflect.DeepEqual(visited, tc.want) {
					t.Fatalf("visited %v, want %v", visited, tc.want)
				}
			})
		}
	}
}

func BenchmarkScopedSearch(b *testing.B) {
	root := b.TempDir()
	for i := range 64 {
		dir := filepath.Join(root, fmt.Sprintf("pkg%02d", i), "src")
		if err := os.MkdirAll(dir, 0700); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file.go"), []byte("needle\n"), 0600); err != nil {
			b.Fatal(err)
		}
	}
	files, err := mutation.New(mutation.Config{Root: root, StateDir: b.TempDir(), Authorize: func(context.Context, string, bool) error { return nil }})
	if err != nil {
		b.Fatal(err)
	}
	e := Executor{Files: files}
	for _, action := range []string{"glob", "grep"} {
		b.Run(action, func(b *testing.B) {
			r := Request{Version: Version, Action: action, Path: ".", Glob: "pkg20/src/*.go", Pattern: "needle"}
			b.ReportAllocs()
			for b.Loop() {
				if got := e.Execute(b.Context(), "search", r); got.Code != "ok" || len(got.Matches) != 1 {
					b.Fatal(got)
				}
			}
		})
	}
}

func TestScopedSearchRetainsAuthorizationAndCancellation(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "src")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(child, "a.go"), []byte("needle\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"glob", "grep"} {
		for _, code := range []string{"permission_denied", "canceled"} {
			t.Run(action+"/"+code, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				files, err := mutation.New(mutation.Config{Root: root, StateDir: t.TempDir(), Authorize: func(_ context.Context, path string, _ bool) error {
					if path == child {
						if code == "permission_denied" {
							return denial{}
						}
						cancel()
					}
					return nil
				}})
				if err != nil {
					t.Fatal(err)
				}
				r := Request{Version: Version, Action: action, Path: root, Glob: "src/*.go", Pattern: "needle"}
				if got := (Executor{Files: files}).Execute(ctx, "restricted", r); got.Code != code || len(got.Matches) != 0 {
					t.Fatalf("got %+v, want %s", got, code)
				}
			})
		}
	}
}
