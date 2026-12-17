package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Re-enter the real CLI in a child, including exit codes and signal handling.
func TestMain(m *testing.M) {
	if os.Getenv("BB_TEST_PROCESS") == "1" {
		os.Unsetenv("BB_TEST_PROCESS")
		main()
		return
	}
	os.Exit(m.Run())
}

type fixture struct {
	t                     *testing.T
	repo, base, home, bin string
}

func newFixture(t *testing.T) *fixture {
	root := t.TempDir()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t, filepath.Join(root, "repo"), root, filepath.Join(root, "pool"), bin}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("BUILDBERTH_HOME", f.home)
	if err := os.Mkdir(f.repo, 0700); err != nil {
		t.Fatal(err)
	}
	f.git("init", "-q")
	f.write("input", "one")
	f.commit()
	return f
}
func (f *fixture) write(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.repo, name), []byte(content), 0644); err != nil {
		f.t.Fatal(err)
	}
}
func (f *fixture) git(args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = f.repo
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("%v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
func (f *fixture) commit() {
	f.git("add", "-A")
	f.git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "fixture")
}
func (f *fixture) cmd(args ...string) *exec.Cmd {
	cmd := exec.Command(f.bin, args...)
	cmd.Dir = f.repo
	cmd.Env = append(os.Environ(), "BB_TEST_PROCESS=1")
	return cmd
}
func (f *fixture) check(cmd *exec.Cmd, want int) string {
	f.t.Helper()
	var out, log bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &log
	err := cmd.Run()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
		f.t.Fatalf("expected %d from %v; got %v\n%s", want, cmd.Args, err, log.String())
	}
	return out.String()
}
func (f *fixture) build(script string, opts ...string) *exec.Cmd {
	args := []string{"run", "--project", "sample", "--profile", "debug", "--keep", ".build"}
	args = append(args, opts...)
	return f.cmd(append(args, "--", "sh", "-ec", script)...)
}
func (f *fixture) state() record {
	f.t.Helper()
	var state record
	if err := json.Unmarshal([]byte(f.check(f.cmd("status"), 0)), &state); err != nil {
		f.t.Fatal(err)
	}
	return state
}

func TestClonesAndRollback(t *testing.T) {
	f := newFixture(t)
	original := f.repo
	clone := filepath.Join(f.base, "clone")
	f.git("clone", "-q", "--no-local", ".", clone)
	sha := f.git("rev-parse", "HEAD")
	cwd := f.check(f.build(`mkdir .build; cp input .build/obj; touch extra; pwd`), 0)
	path := filepath.Join(strings.TrimSpace(cwd), "input")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f.repo = clone
	if got := f.check(f.build(`test ! -e extra; cmp .build/obj input; pwd`), 0); got != cwd {
		t.Fatal("unexpected slot switch")
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("unchanged input was rewritten")
	}
	if s := f.state(); s.Written != 0 || s.Unchanged != 1 || s.Commit != sha || s.Previous == nil || *s.Previous != sha {
		t.Fatalf("%+v", s)
	}
	f.write("input", "two")
	f.write("other", "branch")
	f.commit()
	f.check(f.build(`test "$(cat input)" = two; test -f other; echo bad > input`), 0)
	f.repo = original
	if got := f.check(f.build(`test ! -e other; test "$(cat input)" = one; printf %s "$BUILDBERTH_COMMIT"`), 0); got != sha {
		t.Fatal(got)
	}
	f.check(f.build("test ! -e .build", "--profile", "release"), 0)
}

func TestDirtyAndPathGuards(t *testing.T) {
	f := newFixture(t)
	f.write("input", "dirty")
	f.check(f.build("true"), 125)
	f.check(f.build(`test "$(cat input)" = one`, "--ref", "HEAD"), 0)
	f.check(f.build("true", "--keep", "INPUT", "--ref", "HEAD"), 125)
	f.check(f.build("true", "--keep", "../bad"), 2)
	f.check(f.build("true", "--timeout", "NaN"), 2)
	f.check(f.build("true", "--slots", "0"), 2)
	nested := filepath.Join(f.repo, "not-storage")
	t.Setenv("BUILDBERTH_HOME", nested)
	f.check(f.build("true", "--ref", "HEAD"), 125)
	if _, err := os.Stat(nested); !os.IsNotExist(err) {
		t.Fatal("storage created inside checkout")
	}
}

func TestLinksAndFileKinds(t *testing.T) {
	f := newFixture(t)
	f.check(f.build("ln -s .. .build; rm input; ln -s .. input"), 0)
	f.check(f.build("test ! -L .build; test -f input"), 0)
	sha := f.git("rev-parse", "HEAD")
	f.git("rm", "-q", "input")
	if err := os.Mkdir(filepath.Join(f.repo, "input"), 0700); err != nil {
		t.Fatal(err)
	}
	f.write("input/a b", "hi")
	if err := os.Chmod(filepath.Join(f.repo, "input/a b"), 0755); err != nil {
		t.Fatal(err)
	}
	f.commit()
	f.check(f.build(`test -x "input/a b"`), 0)
	f.check(f.build("test -f input", "--ref", sha), 0)
	if err := os.Symlink("input", filepath.Join(f.repo, "link")); err != nil {
		t.Fatal(err)
	}
	f.commit()
	f.check(f.build("true"), 125)
}

func TestFailureRecovery(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		script string
		code   int
	}{
		{"exit 7", 7}, {"exec sleep 10", 124}, {"trap '' TERM; exec sleep 10", 124},
	} {
		f.check(f.build("mkdir .build; touch .build/partial; "+tc.script, "--timeout", "0.2"), tc.code)
		if s := f.state(); s.Clean || s.Exit == nil || *s.Exit != tc.code {
			t.Fatalf("%+v", s)
		}
		f.check(f.build("test ! -e .build", "--wait", "0"), 0)
	}
}

func TestLeaseCancellationAndPrune(t *testing.T) {
	f := newFixture(t)
	ready := filepath.Join(f.base, "ready")
	t.Setenv("READY", ready)
	worker := f.build(`mkdir .build; touch "$READY"; exec sleep 20`)
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if worker.ProcessState == nil {
			worker.Process.Signal(syscall.SIGTERM)
			worker.Wait()
		}
	}()
	until := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("worker not ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.check(f.build("exit 42", "--wait", "0.05"), 125)
	if out := f.check(f.cmd("prune", "--days", "0", "--apply"), 0); out != "" {
		t.Fatal("pruned a busy slot")
	}
	f.check(f.build("test ! -e .build", "--slots", "2", "--wait", "0"), 0)
	if err := worker.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := worker.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 143 {
		t.Fatalf("cancel: %v", err)
	}
	if got := f.check(f.cmd("status"), 0); !strings.Contains(got, `"exit_code":143`) {
		t.Fatal(got)
	}
	f.check(f.build("test ! -e .build", "--wait", "0"), 0)
	if out := f.check(f.cmd("prune", "--days", "0"), 0); strings.Count(out, "would purge") != 2 {
		t.Fatal(out)
	}
	f.check(f.cmd("prune", "--days", "0", "--apply"), 0)
	if out := f.check(f.cmd("status"), 0); out != "" {
		t.Fatal(out)
	}
	f.check(f.build("true"), 0)
}

func TestSwiftIdentity(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"swift", "xcrun"} {
		if err := os.WriteFile(filepath.Join(f.base, name), []byte("#!/bin/sh\necho \"$VERSION\"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", f.base+":"+os.Getenv("PATH"))
	t.Setenv("VERSION", "one")
	f.check(f.build("mkdir .build", "--swift"), 0)
	f.check(f.build("test -d .build", "--swift"), 0)
	t.Setenv("VERSION", "two")
	f.check(f.build("mkdir .build", "--swift"), 0)
	f.write("Package.resolved", "new")
	f.commit()
	f.check(f.build("test ! -e .build", "--swift"), 0)
}
func TestV1PoolKey(t *testing.T) {
	got := keyJSON([]any{"sample", []any{}, "路径\n", []any{"a", true}, nil})
	if got != `["sample", [], "\u8def\u5f84\n", ["a", true], null]` {
		t.Fatal(got)
	}
	if canonical("café") != canonical("CAFE\u0301") {
		t.Fatal("ambiguous path")
	}
}
