package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorktreeInputSelection(t *testing.T) {
	f := newFixture(t)
	f.write(".gitignore", "ignored\n")
	f.write("staged-delete", "base")
	f.write("unstaged-delete", "base")
	f.commit()
	commit := f.git("rev-parse", "HEAD")
	f.write("input", "staged")
	f.write("staged-new", "staged addition")
	f.git("add", "input", "staged-new")
	f.write("input", "on disk")
	if err := os.Chmod(filepath.Join(f.repo, "input"), 0755); err != nil {
		t.Fatal(err)
	}
	f.git("rm", "-q", "staged-delete")
	f.write("staged-delete", "recreated but untracked")
	if err := os.Remove(filepath.Join(f.repo, "unstaged-delete")); err != nil {
		t.Fatal(err)
	}
	f.write("intent", "intent to add")
	f.git("add", "-N", "intent")
	f.write("new [file]", "explicit addition")
	f.write("unrelated", "untracked")
	f.write("ignored", "ignored")
	f.write(".git/info/exclude", "private\n")
	f.write("private", "exclude file entry")
	index := filepath.Join(f.repo, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	objects := f.git("count-objects", "-v")

	t.Setenv("BUILDBERTH_INPUT", "inherited")
	f.check(f.build(`test "$BUILDBERTH_INPUT" = worktree
		test "$(cat input)" = 'on disk' && test -x input
		test "$(cat staged-new)" = 'staged addition'
		test "$(cat intent)" = 'intent to add'
		test "$(cat 'new [file]')" = 'explicit addition'
		for path in .git staged-delete unstaged-delete unrelated ignored private; do test ! -e "$path"; done
		echo slot-only > input
		printf '%s' "$BUILDBERTH_COMMIT"`, "--worktree", "--include", "new [file]"), 0)
	if s := f.state(); s.Commit != commit || s.Input != "worktree" || !s.Clean {
		t.Fatalf("%+v", s)
	}
	after, err := os.ReadFile(index)
	if err != nil || !bytes.Equal(before, after) || objects != f.git("count-objects", "-v") {
		t.Fatal("worktree build changed the index or Git object store", err)
	}
	live, err := os.ReadFile(filepath.Join(f.repo, "input"))
	if err != nil || string(live) != "on disk" {
		t.Fatal("build command changed the caller's file", err)
	}

	f.check(f.build("exit 99"), 125)
	f.check(f.build(`test "${BUILDBERTH_INPUT-unset}" = unset
		test "$(cat input)" = one && test ! -x input
		test "$(cat staged-delete)" = base && test "$(cat unstaged-delete)" = base
		test ! -e staged-new && test ! -e intent && test ! -e 'new [file]'`, "--ref", commit), 0)
}

func TestWorktreeGuards(t *testing.T) {
	f := newFixture(t)
	f.write(".gitignore", "ignored\n")
	f.write("ignored", "private")
	for _, args := range [][]string{
		{"--worktree", "--ref", "HEAD"},
		{"--include", "ignored"},
		{"--worktree", "--include", "../outside"},
		{"--worktree", "--include", ".git/index"},
	} {
		f.check(f.build("exit 99", args...), 2)
	}
	for _, name := range []string{"input", "ignored", "absent"} {
		f.check(f.build("exit 99", "--worktree", "--include", name), 125)
	}
	f.check(f.build("exit 99", "--worktree", "--keep", "input"), 125)
	f.git("update-index", "--skip-worktree", "input")
	f.check(f.build("exit 99", "--worktree"), 125)
	f.git("update-index", "--no-skip-worktree", "input")

	dir := filepath.Join(f.repo, "dir")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f.write("dir/file", "indexed")
	f.git("add", "dir/file")
	if err := os.Rename(dir, filepath.Join(f.base, "outside")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.base, "outside"), dir); err != nil {
		t.Fatal(err)
	}
	f.check(f.build("exit 99", "--worktree"), 125)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	f.write("dir", "replaces parent directory")
	f.check(f.build(`test ! -e dir`, "--worktree"), 0)
	f.check(f.build(`test "$(cat dir)" = 'replaces parent directory'`, "--worktree", "--include", "dir"), 0)
}

func TestWorktreeIncrementalRecovery(t *testing.T) {
	f := newFixture(t)
	f.write("stable", "unchanged")
	f.commit()
	second := filepath.Join(f.base, "second")
	f.git("worktree", "add", "-q", "--detach", second)
	f.write("input", "first")
	editTime := time.Unix(1700000000, 0)
	if err := os.Chtimes(filepath.Join(f.repo, "input"), editTime, editTime); err != nil {
		t.Fatal(err)
	}
	cwd := f.check(f.build(`mkdir .build; cp input .build/result; pwd`, "--worktree"), 0)
	slot := strings.TrimSpace(cwd)
	stable := filepath.Join(slot, "stable")
	result := filepath.Join(slot, ".build", "result")
	before, err := os.Stat(stable)
	if err != nil {
		t.Fatal(err)
	}
	oldResult, err := os.Stat(result)
	if err != nil {
		t.Fatal(err)
	}
	f.repo = second
	f.write("input", "other")
	if err := os.Chtimes(filepath.Join(f.repo, "input"), editTime, editTime); err != nil {
		t.Fatal(err)
	}
	f.write("only-once", "temporary")
	got := f.check(f.build(`test "$(cat .build/result)" = first
		test -f only-once
		if [ input -nt .build/result ]; then cp input .build/result; fi
		test "$(cat .build/result)" = other
		pwd`, "--worktree", "--include", "only-once"), 0)
	if got != cwd {
		t.Fatal("linked worktree changed slot")
	}
	after, err := os.Stat(stable)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("unchanged source was rewritten", err)
	}
	if s := f.state(); s.Written != 2 || s.Unchanged != 1 {
		t.Fatalf("%+v", s)
	}
	changed, err := os.Stat(filepath.Join(slot, "input"))
	if err != nil || changed.ModTime().Unix() <= oldResult.ModTime().Unix() {
		t.Fatal("changed input did not advance past the previous artifact's second", err)
	}
	built, err := os.Stat(result)
	if err != nil {
		t.Fatal(err)
	}
	f.check(f.build(`test ! -e only-once && test "$(cat .build/result)" = other
		test ! input -nt .build/result`, "--worktree"), 0)
	reused, err := os.Stat(result)
	if err != nil || !os.SameFile(built, reused) || !built.ModTime().Equal(reused.ModTime()) {
		t.Fatal("unchanged input did not reuse the result", err)
	}
	if s := f.state(); s.Written != 0 || s.Unchanged != 2 {
		t.Fatalf("%+v", s)
	}
	f.check(f.build(`test ! -e only-once
		test "$(cat .build/result)" = other
		touch .build/partial; exit 7`, "--worktree"), 7)
	if s := f.state(); s.Clean || s.Exit == nil || *s.Exit != 7 {
		t.Fatalf("%+v", s)
	}
	f.check(f.build(`test ! -e .build; mkdir .build; cp input .build/result
		test "$(cat .build/result)" = other`, "--worktree"), 0)
	f.check(f.build(`test ! -e .build && test "$(cat input)" = one`, "--ref", "HEAD"), 0)
	f.check(f.build(`test ! -e .build && test "$(cat input)" = other`, "--worktree", "--project", "unrelated"), 0)
}

func TestWorktreeCaptureBeforeSync(t *testing.T) {
	f := newFixture(t)
	dir, err := os.Open(f.repo)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	captured, err := os.CreateTemp(f.base, "capture")
	if err != nil {
		t.Fatal(err)
	}
	defer captured.Close()
	f.write("input", "captured")
	tree, err := captureWorktree(int(dir.Fd()), captured, []worktreePath{{name: "input"}}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	f.write("input", "edited again")
	src := filepath.Join(f.base, "slot")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	if err := syncTree(src, tree, nil, captured, time.Time{}, &record{}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(src, "input"))
	if err != nil || string(data) != "captured" {
		t.Fatal("slot did not receive the captured bytes", err)
	}
}

func TestWorktreeWriteAfterTimestampBoundary(t *testing.T) {
	dir := t.TempDir()
	floor := time.Unix(1700000000, 0)
	previous := floor.Add(-time.Second)
	source := blobSource{
		writeAfter: floor,
		copy: func(w io.Writer, _ *entry) error {
			if _, err := io.WriteString(w, "new"); err != nil {
				return err
			}
			// Reproduce a filesystem write stamped in the previous second
			// even though the wall-clock deadline has passed.
			return os.Chtimes(w.(*os.File).Name(), previous, previous)
		},
	}
	path := filepath.Join(dir, "input")
	if err := source.write(path, &entry{mode: 0644}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Unix() <= previous.Unix() {
		t.Fatalf("mtime %s is not newer than the retained artifact's second %s", info.ModTime(), previous)
	}
}
