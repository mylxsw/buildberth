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
	path := filepath.Join(f.repo, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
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
	var report storageUsage
	if got := f.check(f.cmd("usage"), 0); json.Unmarshal([]byte(got), &report) != nil ||
		len(report.Slots) != 1 || report.Slots[0].Project != "sample" {
		t.Fatalf("unexpected usage: %s", got)
	}
	if out := f.check(f.cmd("prune", "--days", "0", "--apply"), 0); out != "" {
		t.Fatal("pruned a busy slot")
	}
	if out := f.check(f.cmd("prune", "--pool", report.Slots[0].Pool, "--apply"), 0); out != "" {
		t.Fatal("pruned a busy slot by pool ID")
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
	history, err := collectStats(statsWindow{Since: time.Now().Add(-time.Hour), Until: time.Now()})
	if err != nil || len(history.Runs) != 4 {
		t.Fatalf("lease and cancellation history: %v, %v", history.Runs, err)
	}
	exits := make(map[int]int)
	for _, event := range history.Runs {
		exits[event.Exit]++
		if event.Exit == 125 && event.Sync != nil {
			t.Fatalf("busy run reported sync timing: %+v", event)
		}
	}
	if exits[125] != 1 || exits[143] != 1 || exits[0] != 2 {
		t.Fatalf("unexpected historical exits: %v", exits)
	}
	if out := f.check(f.cmd("prune", "--days", "0"), 0); strings.Count(out, "would purge") != 2 {
		t.Fatal(out)
	}
	f.check(f.cmd("prune", "--days", "0", "--apply"), 0)
	if out := f.check(f.cmd("status"), 0); out != "" {
		t.Fatal(out)
	}
	f.check(f.build("true"), 0)
}

func TestUsageAndProjectPrune(t *testing.T) {
	f := newFixture(t)
	shared := filepath.Join(f.base, "native-cache")
	if err := os.Mkdir(shared, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NATIVE_CACHE", shared)
	f.check(f.build(`mkdir .build; cp input .build/obj; ln -s "$NATIVE_CACHE" .build/cache-link`), 0)
	f.check(f.build(`test ! -e .build; mkdir .build; cp input .build/other`, "--project", "sample-other"), 0)
	content := filepath.Join(shared, "content")
	if err := os.WriteFile(content, []byte(strings.Repeat("cached content\n", 4096)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(content, filepath.Join(shared, "same-content")); err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Stat(shared)
	if err != nil {
		t.Fatal(err)
	}
	fileInfo, err := os.Stat(content)
	if err != nil {
		t.Fatal(err)
	}
	wantShared := (int64(dirInfo.Sys().(*syscall.Stat_t).Blocks) + int64(fileInfo.Sys().(*syscall.Stat_t).Blocks)) * 512
	root, err := poolRoot()
	if err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(root, "sample-0123456789abcdef01234567", "1")
	if err := os.MkdirAll(filepath.Join(unknown, "src"), 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(unknown, "src", "unmanaged")
	if err := os.WriteFile(sentinel, []byte("outside any recorded slot"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unknown, "lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	report := func() storageUsage {
		t.Helper()
		var value storageUsage
		if err := json.Unmarshal([]byte(f.check(f.cmd("usage", "--shared", shared), 0)), &value); err != nil {
			t.Fatal(err)
		}
		if len(value.Shared) != 1 || value.SharedBytes != wantShared ||
			value.Shared[0].AllocatedBytes != wantShared || value.AllocatedBytes != value.SlotBytes+wantShared {
			t.Fatalf("unexpected shared usage: %+v", value)
		}
		return value
	}
	before := report()
	if len(before.Slots) != 2 || before.SlotBytes <= 0 {
		t.Fatalf("unexpected slot usage: %+v", before)
	}
	f.check(f.cmd("usage", "--shared", "."), 2)
	f.check(f.cmd("usage", "--shared", shared, "--shared", shared), 125)
	f.check(f.cmd("usage", "--shared", f.home), 125)
	f.check(f.cmd("prune", "--days", "0", "--project", "", "--apply"), 2)
	f.check(f.cmd("prune", "--days", "1", "--project", "sample", "--apply"), 0)
	if out := f.check(f.cmd("prune", "--days", "0", "--project", "sample"), 0); !strings.HasPrefix(out, "would purge sample-") || strings.Contains(out, "sample-other") {
		t.Fatal(out)
	}
	if again := report(); again.SlotBytes != before.SlotBytes {
		t.Fatalf("preview changed slot usage: %+v", again)
	}
	f.check(f.cmd("prune", "--days", "0", "--project", "sample", "--apply"), 0)
	after := report()
	if len(after.Slots) != 1 || after.Slots[0].Project != "sample-other" || after.SlotBytes >= before.SlotBytes {
		t.Fatalf("unexpected remaining slots: %+v", after)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatal(err)
	}
	f.check(f.build("test ! -e .build"), 0)
	f.check(f.build("test -f .build/other", "--project", "sample-other"), 0)
}

func TestPruneExactPool(t *testing.T) {
	f := newFixture(t)
	shared := filepath.Join(f.base, "native-cache")
	if err := os.WriteFile(shared, []byte("shared downloads"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NATIVE_CACHE", shared)
	old := strings.TrimSpace(f.check(f.build(`mkdir .build
ln "$NATIVE_CACHE" .build/hard-link
ln -s "$NATIVE_CACHE" .build/symlink
pwd`), 0))
	newKeep := []string{"--keep", "extra"}
	current := strings.TrimSpace(f.check(f.build("mkdir extra; cp input extra/obj; pwd", newKeep...), 0))
	f.check(f.build("mkdir .build; cp input .build/obj", "--project", "sample-other"), 0)
	slot := filepath.Dir(old)
	pool := filepath.Base(filepath.Dir(slot))
	currentPool := filepath.Base(filepath.Dir(filepath.Dir(current)))
	if pool == currentPool {
		t.Fatal("new keep configuration used the old pool")
	}

	var report storageUsage
	if err := json.Unmarshal([]byte(f.check(f.cmd("usage"), 0)), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Slots) != 3 {
		t.Fatalf("unexpected slots: %+v", report.Slots)
	}
	for _, opts := range [][]string{
		{"--pool", ""}, {"--pool", "sample"}, {"--pool", pool[:len(pool)-1]},
		{"--pool", "../" + pool}, {"--pool", pool, "--pool", currentPool},
		{"--project", "sample-other", "--pool", pool},
	} {
		f.check(f.cmd(append([]string{"prune", "--apply"}, opts...)...), 2)
	}
	f.check(f.cmd("prune", "--pool", "SAMPLE"+pool[len("sample"):], "--apply"), 125)
	f.check(f.cmd("prune", "--pool", "absent-0123456789abcdef01234567", "--apply"), 125)
	f.check(f.cmd("prune", "--pool", pool, "--days", "30", "--apply"), 0)
	if out := f.check(f.cmd("prune", "--pool", pool, "--project", "sample"), 0); out != "would purge "+pool+" 1\n" {
		t.Fatal(out)
	}
	lock, err := tryLock(slot, false)
	if err != nil || lock == nil {
		t.Fatalf("hold old slot lock: %v", err)
	}
	defer lock.Close()
	f.check(f.cmd("prune", "--pool", pool, "--apply"), 0)
	if _, err := os.Stat(filepath.Join(old, ".build", "hard-link")); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}

	lockPath := filepath.Join(slot, "lock")
	before, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if out := f.check(f.cmd("prune", "--pool", pool, "--apply"), 0); out != "purged "+pool+" 1\n" {
		t.Fatal(out)
	}
	if after, err := os.Stat(lockPath); err != nil || !os.SameFile(before, after) {
		t.Fatalf("slot lock was replaced: %v", err)
	}
	for _, path := range []string{old, filepath.Join(slot, "state.json")} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed: %v", path, err)
		}
	}
	if got, err := os.ReadFile(shared); err != nil || string(got) != "shared downloads" {
		t.Fatalf("shared cache changed: %q, %v", got, err)
	}
	if out := f.check(f.cmd("prune", "--pool", pool, "--apply"), 0); out != "" {
		t.Fatal(out)
	}
	f.check(f.build("test -f extra/obj", newKeep...), 0)
	f.check(f.build("test -f .build/obj", "--project", "sample-other"), 0)
	f.check(f.build("test ! -e .build"), 0)
}

func TestPruneExactPoolRejectsUnsafePaths(t *testing.T) {
	for _, tc := range []struct {
		path string
		code int
	}{
		{"pool", 125}, {"slot", 125}, {"lock", 125}, {"state.json", 125}, {"src", 125},
		{"missing-lock", 0}, {"missing-state", 0}, {"invalid-state", 125}, {"fifo-lock", 125},
	} {
		t.Run(tc.path, func(t *testing.T) {
			f := newFixture(t)
			src := strings.TrimSpace(f.check(f.build("pwd"), 0))
			slot := filepath.Dir(src)
			pool := filepath.Dir(slot)
			path := filepath.Join(slot, tc.path)
			switch tc.path {
			case "pool":
				path = pool
			case "slot":
				path = slot
			case "missing-lock", "fifo-lock":
				path = filepath.Join(slot, "lock")
			case "missing-state", "invalid-state":
				path = filepath.Join(slot, "state.json")
			}
			moved := filepath.Join(f.base, "moved")
			if err := os.Rename(path, moved); err != nil {
				t.Fatal(err)
			}
			switch tc.path {
			case "missing-lock", "missing-state":
			case "invalid-state":
				if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			case "fifo-lock":
				if err := syscall.Mkfifo(path, 0600); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.Symlink(moved, path); err != nil {
					t.Fatal(err)
				}
			}
			if out := f.check(f.cmd("prune", "--pool", filepath.Base(pool), "--apply"), tc.code); out != "" {
				t.Fatal(out)
			}
			input := filepath.Join(src, "input")
			if within(input, path) {
				rel, err := filepath.Rel(path, input)
				if err != nil {
					t.Fatal(err)
				}
				input = filepath.Join(moved, rel)
			}
			if got, err := os.ReadFile(input); err != nil || string(got) != "one" {
				t.Fatalf("workspace changed: %q, %v", got, err)
			}
		})
	}
}

func TestFailedPruneInvalidatesSlot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires directory permissions to be enforced")
	}
	f := newFixture(t)
	src := strings.TrimSpace(f.check(f.build("mkdir .build; touch .build/obj; chmod 500 .build; pwd"), 0))
	output := filepath.Join(src, ".build")
	t.Cleanup(func() { _ = os.Chmod(output, 0700) })
	pool := filepath.Base(filepath.Dir(filepath.Dir(src)))
	f.check(f.cmd("prune", "--pool", pool, "--apply"), 125)
	if state := f.state(); state.Clean {
		t.Fatalf("partially pruned slot is still clean: %+v", state)
	}
	if err := os.Chmod(output, 0700); err != nil {
		t.Fatal(err)
	}
	f.check(f.build("test ! -e .build"), 0)
}

func TestPruneRequiresValidV1State(t *testing.T) {
	f := newFixture(t)
	src := strings.TrimSpace(f.check(f.build("pwd"), 0))
	marker := filepath.Join(filepath.Dir(src), "state.json")
	commit := f.state().Commit
	const identity = `{"format":1,"project":"sample","profile":"debug","slot":1`
	commitField := `,"commit":"` + commit + `"`
	for _, tc := range []struct {
		name, fields string
	}{
		{"identity only", ""},
		{"missing commit", `,"clean":true`},
		{"short commit", `,"commit":"` + strings.Repeat("a", 39) + `","clean":true`},
		{"nonhex commit", `,"commit":"z` + commit[1:] + `","clean":true`},
		{"missing clean", commitField},
		{"null clean", commitField + `,"clean":null`},
		{"string clean", commitField + `,"clean":"false"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := *f
			sub.t = t
			data := []byte(identity + tc.fields + "}")
			if err := os.WriteFile(marker, data, 0600); err != nil {
				t.Fatal(err)
			}
			if out := sub.check(sub.cmd("prune", "--days", "0", "--project", "sample"), 125); out != "" {
				t.Fatalf("invalid state appeared in preview: %q", out)
			}
			sub.check(sub.cmd("prune", "--days", "0", "--project", "sample", "--apply"), 125)
			if got, err := os.ReadFile(marker); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("invalid state changed: %s, %v", got, err)
			}
			if got, err := os.ReadFile(filepath.Join(src, "input")); err != nil || string(got) != "one" {
				t.Fatalf("workspace input changed: %s, %v", got, err)
			}
		})
	}
	// An interrupted v1 build has an explicit false value but no exit code.
	sha256State := identity + `,"commit":"` + strings.Repeat("a", 64) + `","clean":false}`
	if err := os.WriteFile(marker, []byte(sha256State), 0600); err != nil {
		t.Fatal(err)
	}
	f.check(f.cmd("prune", "--days", "0", "--apply"), 0)
	for _, path := range []string{src, marker} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed: %v", path, err)
		}
	}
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

func TestNestedKeep(t *testing.T) {
	f := newFixture(t)
	f.write("web/app/input", "one")
	f.commit()
	keep := []string{"--keep", "web/app/cache"}
	f.check(f.build(`mkdir -p web/app/cache web/app/other; printf kept > web/app/cache/out; touch web/stray`, keep...), 0)

	clone := filepath.Join(f.base, "clone")
	f.git("clone", "-q", "--no-local", ".", clone)
	original := f.repo
	f.repo = clone
	f.write("web/app/input", "two")
	f.commit()
	// Only the retained directory survives next to the refreshed inputs.
	f.check(f.build(`test "$(cat web/app/input)" = two; test "$(cat web/app/cache/out)" = kept
test ! -e web/app/other; test ! -e web/stray`, keep...), 0)

	// A failed job invalidates the nested directory for the next one.
	f.check(f.build(`exit 3`, keep...), 3)
	f.check(f.build(`test ! -e web/app/cache`, keep...), 0)

	// Links left in place of the retained directory or one of its parents are
	// dropped without following them.
	outside := filepath.Join(f.base, "outside")
	for _, name := range []string{"app/cache/precious", "cache/precious", "precious"} {
		path := filepath.Join(outside, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("safe"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("OUTSIDE", outside)
	for _, script := range []string{
		`mkdir -p web/app; ln -s "$OUTSIDE" web/app/cache`,
		`rm -rf web/app; ln -s "$OUTSIDE" web/app`,
		`rm -rf web; ln -s "$OUTSIDE" web`,
	} {
		f.check(f.build(script, keep...), 0)
		f.check(f.build(`test ! -L web; test ! -L web/app; test ! -L web/app/cache; test ! -e web/app/cache/precious`, keep...), 0)
	}
	for _, name := range []string{"app/cache/precious", "cache/precious", "precious"} {
		if data, err := os.ReadFile(filepath.Join(outside, name)); err != nil || string(data) != "safe" {
			t.Fatalf("link target %s changed: %q %v", name, data, err)
		}
	}

	f.repo = original
	f.check(f.build(`test "$(cat web/app/input)" = one`, keep...), 0)
}

func TestKeepBoundaries(t *testing.T) {
	f := newFixture(t)
	f.write("web/input", "one")
	f.commit()
	for _, tc := range []struct {
		keep string
		code int
	}{
		{"web", 125}, {"web/input", 125}, {"web/input/cache", 125}, {"input/cache", 125},
		{"web/INPUT", 125}, {"WEB/cache", 125}, {"missing/cache", 125},
		{"web/missing/cache", 125}, {"web/../cache", 2}, {"../cache", 2}, {"/tmp/cache", 2},
		{"web/cache/", 2}, {"web//cache", 2}, {"./cache", 2}, {"web/.git", 2}, {"web/.GIT/x", 2},
		{`web\cache`, 2}, {"", 2},
		{"web/cache", 0}, {"web/.next", 0},
	} {
		f.check(f.build("true", "--keep", tc.keep), tc.code)
	}
}

func TestNestedKeepWorktree(t *testing.T) {
	f := newFixture(t)
	f.write("web/input", "one")
	f.commit()
	keep := []string{"--worktree", "--keep", "web/cache"}
	f.check(f.build(`mkdir -p web/cache; printf kept > web/cache/out`, keep...), 0)

	// Uncommitted edits reach the slot next to the retained directory.
	f.write("web/input", "edited")
	f.check(f.build(`test "$(cat web/input)" = edited; test "$(cat web/cache/out)" = kept`, keep...), 0)

	// Parents and overlaps are judged against the selected files.
	f.write("extra/new", "untracked")
	f.check(f.build("true", "--worktree", "--keep", "extra/cache"), 125)
	f.check(f.build("true", "--worktree", "--include", "extra/new", "--keep", "extra/cache"), 0)
	f.check(f.build("true", "--worktree", "--include", "extra/new", "--keep", "extra/new"), 125)
}

func TestNestedKeepSubdir(t *testing.T) {
	f := newFixture(t)
	f.write("app/web/input", "one")
	f.commit()
	keep := []string{"--subdir", "app", "--keep", "web/cache"}
	f.check(f.build(`mkdir -p web/cache; printf kept > web/cache/out; touch web/stray`, keep...), 0)
	f.write("app/web/input", "two")
	f.commit()
	f.check(f.build(`test "$(cat web/input)" = two; test "$(cat web/cache/out)" = kept; test ! -e web/stray`, keep...), 0)

	// Retention paths are relative to the selected directory, not the Git root.
	f.check(f.build("exit 99", "--subdir", "app", "--keep", "app/web/cache"), 125)
	f.check(f.build("exit 99", "--subdir", "app", "--keep", "web/input"), 125)

	f.check(f.build(`exit 3`, keep...), 3)
	f.check(f.build(`test ! -e web/cache`, keep...), 0)
}
