package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultSnapshotRejectsHiddenIndexPaths(t *testing.T) {
	for _, flag := range []string{"assume-unchanged", "skip-worktree"} {
		t.Run(flag, func(t *testing.T) {
			f := newFixture(t)
			const hidden = "-hidden file\nsource"
			t.Setenv("HIDDEN", hidden)
			f.write(hidden, "original")
			f.write("app/source", "app")
			f.commit()
			f.git("update-index", "--"+flag, "--", hidden)
			f.write(hidden, "modified")
			if status := f.git("--no-optional-locks", "status", "--porcelain"); status != "" {
				t.Fatalf("Git did not hide the edit: %s", status)
			}

			index := filepath.Join(f.repo, ".git", "index")
			before, err := os.ReadFile(index)
			if err != nil {
				t.Fatal(err)
			}
			f.repo = filepath.Join(f.repo, "app")
			for _, opts := range [][]string{nil, {"--path", "input"}, {"--subdir", "app"}} {
				out, err := f.build("exit 99", opts...).CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 125 ||
					!strings.Contains(string(out), fmt.Sprintf("%s path %q", flag, hidden)) ||
					!strings.Contains(string(out), "--no-"+flag) ||
					!strings.Contains(string(out), "--ref HEAD") {
					t.Fatalf("default snapshot %v: %v, %s", opts, err, out)
				}
			}
			if _, err := os.Stat(f.home); !os.IsNotExist(err) {
				t.Fatalf("rejected snapshot touched build storage: %v", err)
			}
			after, err := os.ReadFile(index)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("rejected snapshot changed the Git index: %v", err)
			}
			f.check(f.build(`test "$(cat -- "$HIDDEN")" = original`, "--ref", "HEAD"), 0)
			if flag == "skip-worktree" {
				f.check(f.build("exit 99", "--worktree"), 125)
				f.repo = filepath.Dir(f.repo)
				f.git("update-index", "--no-skip-worktree", "--", hidden)
			}
			f.check(f.build(`test "$(cat -- "$HIDDEN")" = modified`, "--worktree"), 0)
		})
	}
}

func TestDefaultSnapshotSparseCheckout(t *testing.T) {
	f := newFixture(t)
	f.write("app/source", "app")
	f.write("other/absent", "also omitted")
	f.write("other/path", "committed")
	f.commit()
	probe := exec.Command("git", "sparse-checkout", "check-rules", "-h")
	probe.Dir = f.repo
	if help, _ := probe.CombinedOutput(); !bytes.Contains(help, []byte("check-rules [")) {
		t.Skip("Git lacks sparse-checkout check-rules")
	}

	f.git("sparse-checkout", "set", "--cone", "--sparse-index", "app")
	f.check(f.build(`test "$(cat other/path)" = committed`), 0)
	f.check(f.build(`test "$(cat source)" = app && test ! -e other`, "--subdir", "app"), 0)
	f.check(f.build(`test "$(cat other/path)" = committed && test ! -e app`, "--path", "other"), 0)
	f.check(f.build("exit 99", "--worktree"), 125)

	// A deletion inside the sparse rules is still a local edit.
	f.git("update-index", "--skip-worktree", "app/source")
	if err := os.Remove(filepath.Join(f.repo, "app/source")); err != nil {
		t.Fatal(err)
	}
	f.check(f.build("exit 99"), 125)
	f.check(f.build(`test "$(cat app/source)" = app`, "--ref", "HEAD"), 0)

	f.git("update-index", "--no-skip-worktree", "app/source")
	f.git("restore", "app/source")
	// Keep Git from clearing skip-worktree in memory for a present path.
	f.git("config", "sparse.expectFilesOutsideOfPatterns", "true")
	f.write("other/path", "modified")
	f.check(f.build("exit 99"), 125)
}
