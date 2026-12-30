package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPathSnapshotLayoutAndReuse(t *testing.T) {
	f := newFixture(t)
	f.write("Package.swift", "manifest")
	f.write("packages/app/source", "old")
	f.write("packages/app/obsolete", "obsolete")
	f.write("packages/app-other/source", "other")
	f.write("scripts/build script", "script")
	f.commit()

	sha := f.git("rev-parse", "HEAD")
	other := filepath.Join(f.base, "other")
	f.git("worktree", "add", "-q", "--detach", other, sha)
	f.check(f.build("mkdir .build; touch .build/full"), 0)
	f.check(f.build("mkdir .build; touch .build/subdir", "--subdir", "packages"), 0)

	options := []string{"--path", "Package.swift", "--path", "packages/app", "--path", "scripts/build script"}
	slot := f.check(f.build(`
		test "$(cat Package.swift)" = manifest
		test "$(cat packages/app/source)" = old
		test "$(cat 'scripts/build script')" = script
		test ! -e packages/app-other
		test ! -e input
		test ! -e .git
		mkdir .build
		cp packages/app/source .build/obj
		pwd
	`, options...), 0)

	repo := f.repo
	f.repo = filepath.Join(other, "packages", "app")
	reordered := []string{"--path", "packages/app", "--path", "scripts/build script", "--path", "Package.swift", "--path", "Package.swift"}
	if got := f.check(f.build(`cmp packages/app/source .build/obj; pwd`, reordered...), 0); got != slot {
		t.Fatal("reordered paths from a linked worktree did not reuse the slot")
	}
	state, err := readState(filepath.Dir(strings.TrimSpace(slot)))
	expectedPaths := []string{"Package.swift", "packages/app", "scripts/build script"}
	if err != nil || state == nil || !state.Clean || state.Written != 0 || state.Unchanged != 4 ||
		!slices.Equal(state.Paths, expectedPaths) {
		t.Fatalf("unexpected warm state: %+v, %v", state, err)
	}

	f.repo = repo
	f.check(f.build("test ! -e .build; test ! -e packages", "--path", "Package.swift"), 0)
	f.write("packages/app/source", "new")
	f.git("rm", "-q", "packages/app/obsolete")
	f.commit()
	f.check(f.build(`
		test "$(cat packages/app/source)" = new
		test ! -e packages/app/obsolete
		test -f .build/obj
		echo slot-only > packages/app/source
		touch .build/partial
		exit 7
	`, options...), 7)
	if data, err := os.ReadFile(filepath.Join(repo, "packages/app/source")); err != nil || string(data) != "new" {
		t.Fatalf("slot changed checkout: %q, %v", data, err)
	}
	f.check(f.build(`test "$(cat packages/app/source)" = new && test ! -e .build`, options...), 0)
	f.check(f.build(`test -f .build/full`), 0)
	f.check(f.build(`test -f .build/subdir`, "--subdir", "packages"), 0)
}

func TestPathSnapshotGuards(t *testing.T) {
	f := newFixture(t)
	f.write("app/source", "source")
	f.write(":(glob)literal*", "literal")
	if err := os.Symlink("app", filepath.Join(f.repo, "link")); err != nil {
		t.Fatal(err)
	}
	f.commit()
	for _, path := range []string{"", ".", "../app", "/app", "app/", "app/../app", "app/.Git/input"} {
		f.check(f.build("exit 99", "--path", path), 2)
	}
	f.check(f.build("exit 99", "--path", "app", "--worktree"), 2)
	f.check(f.build("exit 99", "--path", "app", "--subdir", "app"), 2)
	for _, path := range []string{"missing", "APP", "app*", "link", "link/source", "app/missing"} {
		f.check(f.build("exit 99", "--path", "app", "--path", path), 125)
	}
	f.check(f.build("exit 99", "--path", "app", "--keep", "app/SOURCE"), 125)
	f.write("input", "dirty outside scope")
	f.check(f.build("exit 99", "--path", "app"), 125)
	if _, err := os.Stat(f.home); !os.IsNotExist(err) {
		t.Fatalf("invalid inputs created storage: %v", err)
	}
	f.check(f.build(`
		test "$(cat ':(glob)literal*')" = literal
		test "$(cat app/source)" = source
		test ! -e link
		test ! -e input
	`, "--path", ":(glob)literal*", "--path", "app", "--path", "app/source", "--ref", "HEAD"), 0)
}
