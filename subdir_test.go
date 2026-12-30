package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSubdirSnapshots(t *testing.T) {
	f := newFixture(t)
	for _, dir := range []string{"apps/web", "apps/web-old", "apps/shared"} {
		if err := os.MkdirAll(filepath.Join(f.repo, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.write("apps/web/source", "web one")
	f.write("apps/web/obsolete", "remove me")
	f.write("apps/web-old/source", "other app")
	f.write("apps/shared/value", "shared")
	f.commit()
	original := f.repo
	sha := f.git("rev-parse", "HEAD")
	other := filepath.Join(f.base, "other")
	f.git("worktree", "add", "-q", "--detach", other, sha)

	full := f.check(f.build(`mkdir .build; touch .build/full; pwd`), 0)
	web := f.check(f.build(`
		test "$(cat source)" = 'web one'
		test ! -e apps
		test ! -e input
		test ! -e .git
		test ! -e .build
		mkdir .build; cp source .build/web; pwd
	`, "--subdir", "apps/web"), 0)
	sibling := f.check(f.build(`
		test "$(cat source)" = 'other app'
		test ! -e .build
		test ! -e obsolete
		mkdir .build; cp source .build/sibling; pwd
	`, "--subdir", "apps/web-old"), 0)
	if web == full || web == sibling || full == sibling {
		t.Fatal("full and scoped builds shared a slot")
	}

	// Paths are relative to the Git root even when invoked inside a linked worktree.
	f.repo = filepath.Join(other, "apps", "web")
	if got := f.check(f.build(`cmp source .build/web; pwd`, "--subdir", "apps/web"), 0); got != web {
		t.Fatal("linked worktree did not reuse the scoped slot")
	}
	lines := strings.Split(strings.TrimSpace(f.check(f.cmd("status"), 0)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected three v1 records, got %v", lines)
	}
	states := make(map[string]record)
	for _, line := range lines {
		var state record
		if err := json.Unmarshal([]byte(line), &state); err != nil {
			t.Fatal(err)
		}
		states[state.Subdir] = state
	}
	if state := states["apps/web"]; !state.Clean || state.Format != 1 || state.Commit != sha ||
		state.Previous == nil || *state.Previous != sha || state.Written != 0 || state.Unchanged != 2 {
		t.Fatalf("unexpected warm snapshot: %+v", state)
	}
	if !states[""].Clean || !states["apps/web-old"].Clean {
		t.Fatalf("missing full or sibling record: %+v", states)
	}

	f.repo = original
	f.write("apps/web/source", "web two")
	f.git("rm", "-q", "apps/web/obsolete")
	f.commit()
	f.check(f.build(`test "$(cat source)" = 'web two'; test ! -e obsolete; touch .build/partial; echo bad > source; exit 7`,
		"--subdir", "apps/web"), 7)
	if got := f.check(f.build(`test "$(cat source)" = 'web two'; test ! -e obsolete; test ! -e .build; pwd`,
		"--subdir", "apps/web", "--wait", "0"), 0); got != web {
		t.Fatal("recovery did not reuse the scoped slot")
	}
	f.check(f.build(`test "$(cat source)" = 'web one' && test -f obsolete`, "--ref", sha, "--subdir", "apps/web"), 0)
	f.check(f.build(`cmp source .build/sibling`, "--subdir", "apps/web-old"), 0)

	// A single app lacks access to sibling inputs. Select the common parent
	// or retain the original repository layout for builds that need them.
	f.check(f.build(`cat ../shared/value`, "--subdir", "apps/web"), 1)
	f.check(f.build(`cd web && test "$(cat ../shared/value)" = shared`, "--subdir", "apps"), 0)
	if got := f.check(f.build(`test -f .build/full; cd apps/web; test "$(cat ../shared/value)" = shared; cd ../..; pwd`), 0); got != full {
		t.Fatal("full snapshot did not reuse its slot")
	}
}

func TestSubdirGuards(t *testing.T) {
	f := newFixture(t)
	for _, dir := range []string{"app", ":(glob)literal*"} {
		if err := os.Mkdir(filepath.Join(f.repo, dir), 0700); err != nil {
			t.Fatal(err)
		}
		f.write(dir+"/source", dir)
	}
	if err := os.Symlink("app", filepath.Join(f.repo, "link")); err != nil {
		t.Fatal(err)
	}
	f.commit()
	sha := f.git("rev-parse", "HEAD")
	f.git("update-index", "--add", "--cacheinfo", "160000,"+sha+",gitlink")
	f.git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "gitlink")
	if err := os.Mkdir(filepath.Join(f.repo, "gitlink"), 0700); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"", ".", "..", "/app", "../app", "./app", "app/", "app//src", "app/../app", "app/.GiT/file"} {
		f.check(f.build("exit 99", "--subdir", path), 2)
	}
	f.check(f.build("exit 99", "--subdir", "app", "--subdir", "other"), 2)
	f.check(f.build("exit 99", "--subdir", "app", "--worktree"), 2)
	for _, path := range []string{"missing", "APP", "input", "app/source", "link", "link/source", "gitlink", "gitlink/app", "app*"} {
		f.check(f.build("exit 99", "--subdir", path, "--ref", "HEAD"), 125)
	}
	f.check(f.build("exit 99", "--subdir", "app", "--keep", "SOURCE", "--ref", "HEAD"), 125)
	if _, err := os.Stat(f.home); !os.IsNotExist(err) {
		t.Fatalf("invalid selections must not create storage, stat error: %v", err)
	}
	f.check(f.build(`test "$(cat source)" = ':(glob)literal*'`, "--subdir", ":(glob)literal*", "--ref", "HEAD"), 0)

	f.check(f.build(`test "$(cat source)" = app; mkdir .build; touch .build/good`, "--subdir", "app"), 0)
	f.write("input", "dirty outside app")
	f.check(f.build("exit 99", "--subdir", "app"), 125)
	f.check(f.build(`test -f .build/good; test "$(cat source)" = app`, "--subdir", "app", "--ref", "HEAD"), 0)

	f.git("rm", "-q", "app/source")
	f.git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "remove app")
	f.check(f.build("exit 99", "--subdir", "app", "--ref", "HEAD"), 125)
	f.check(f.build(`test -f .build/good; test "$(cat source)" = app`, "--subdir", "app", "--ref", sha), 0)
}
