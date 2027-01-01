// BuildBerth builds selected Git sources in a stable, exclusively leased directory.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const usage = `BuildBerth · persistent local build workspaces

  buildberth run --project NAME --profile NAME [options] -- COMMAND [ARGS...]
  buildberth status
  buildberth stats [--project NAME] [--since RFC3339] [--until RFC3339] [--json]
  buildberth stats --machine NAME [--ssh NAME=HOST]... [--from NAME=FILE]...
  buildberth usage [--shared DIR]...
  buildberth prune [--days 30] [--project NAME] [--apply]
  buildberth prune --pool POOL_ID [--days 0] [--project NAME] [--apply]

Run from a clean Git checkout, select a commit with --ref, or opt into local edits with --worktree.
Set BUILDBERTH_HOME to a private directory outside your checkouts.`

type config struct {
	project, profile, ref string
	subdir                string
	paths                 []string
	keep, command         []string
	include               []string
	swift, worktree       bool
	slots                 int
	wait, timeout         float64
}

var label = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,96}$`)

func valid(s string) bool {
	return label.MatchString(s) && s != "." && s != ".." && !strings.EqualFold(s, ".git")
}

// A retained path is relative and slash-separated, with a plain name per segment.
func validKeep(path string) bool {
	return !slices.ContainsFunc(strings.Split(path, "/"), func(part string) bool { return !valid(part) })
}
func main() {
	code, err := cli(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "buildberth:", err)
	}
	os.Exit(code)
}

func cli(args []string) (int, error) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, usage)
		return 2, nil
	}
	fs := flag.NewFlagSet("buildberth "+args[0], flag.ContinueOnError)
	var c config
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Println(usage)
		return 0, nil
	case "stats":
		return statsCLI(fs, args[1:])
	case "usage":
		var shared []string
		fs.Func("shared", "include an absolute native cache directory in the report (repeatable)", func(path string) error {
			if !filepath.IsAbs(path) {
				return errors.New("expected an absolute directory")
			}
			shared = append(shared, path)
			return nil
		})
		if err := fs.Parse(args[1:]); err != nil {
			return 2, err
		}
		if fs.NArg() != 0 {
			return 2, errors.New("invalid arguments")
		}
		if err := reportUsage(shared, os.Stdout); err != nil {
			return 125, err
		}
		return 0, nil
	case "status", "prune":
		prune := args[0] == "prune"
		days := 30
		var project, pool string
		var apply bool
		if prune {
			fs.IntVar(&days, "days", 30, "minimum idle age in days")
			fs.Func("project", "limit cleanup to this project", func(name string) error {
				if !valid(name) {
					return errors.New("expected a simple project name")
				}
				project = name
				return nil
			})
			fs.Func("pool", "limit cleanup to one full pool ID from usage (defaults to --days 0)", func(name string) error {
				if pool != "" {
					return errors.New("--pool can only be supplied once")
				}
				if !poolPattern.MatchString(name) || !valid(poolProject(name)) {
					return errors.New("--pool requires a full pool ID from buildberth usage")
				}
				pool = name
				return nil
			})
			fs.BoolVar(&apply, "apply", false, "delete idle contents instead of previewing")
		}
		if err := fs.Parse(args[1:]); err != nil {
			return 2, err
		}
		if fs.NArg() != 0 || days < 0 || days > 100000 {
			return 2, errors.New("invalid arguments")
		}
		if pool != "" {
			if project != "" && project != poolProject(pool) {
				return 2, errors.New("--pool does not belong to --project")
			}
			daysSet := false
			fs.Visit(func(f *flag.Flag) { daysSet = daysSet || f.Name == "days" })
			if !daysSet {
				days = 0
			}
		}
		root, err := poolRoot()
		if err != nil {
			return 125, err
		}
		cutoff := time.Now().AddDate(0, 0, -days)
		if err := walkSlots(root, project, pool, func(slot string) error {
			if prune {
				return pruneSlot(slot, cutoff, apply, pool != "")
			}
			state, err := readState(slot)
			if err != nil || state == nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(struct {
				*record
				Pool string `json:"pool"`
			}{state, filepath.Base(filepath.Dir(slot))})
		}); err != nil {
			return 125, err
		}
		return 0, nil
	case "run":
		fs.StringVar(&c.project, "project", "", "shared project ID (required)")
		fs.StringVar(&c.profile, "profile", "", "build configuration key (required)")
		fs.StringVar(&c.ref, "ref", "", "commit to build, ignoring local edits (default clean HEAD)")
		fs.Func("subdir", "build one committed directory, relative to the Git root", func(path string) error {
			if c.subdir != "" {
				return errors.New("--subdir can only be supplied once")
			}
			if err := validateInputPath(path); err != nil {
				return fmt.Errorf("--subdir: %w", err)
			}
			c.subdir = path
			return nil
		})
		fs.Func("path", "select a committed file or directory and preserve its repo-relative path (repeatable)", func(path string) error {
			if err := validateInputPath(path); err != nil {
				return fmt.Errorf("--path: %w", err)
			}
			c.paths = append(c.paths, path)
			return nil
		})
		fs.BoolVar(&c.worktree, "worktree", false, "build current files selected by the Git index, including local edits")
		fs.Func("include", "also build this non-ignored untracked file, relative to the Git root (repeatable)", func(path string) error {
			if err := validateInputPath(path); err != nil {
				return err
			}
			c.include = append(c.include, path)
			return nil
		})
		fs.BoolVar(&c.swift, "swift", false, "include Swift, SDK and package identity")
		fs.Func("keep", "retain an output directory, by name or committed-parent path (repeatable)", func(s string) error {
			if !validKeep(s) {
				return errors.New("expected a directory name or a relative path of plain names")
			}
			c.keep = append(c.keep, s)
			return nil
		})
		fs.IntVar(&c.slots, "slots", 1, "maximum eligible slots per pool")
		fs.Float64Var(&c.wait, "wait", 300, "queue deadline in seconds")
		fs.Float64Var(&c.timeout, "timeout", 0, "command deadline in seconds (0 disables)")
		end := slices.Index(args, "--")
		if end < 0 {
			end = len(args)
		}
		if err := fs.Parse(args[1:end]); err != nil {
			return 2, err
		}
		if fs.NArg() != 0 || end+1 >= len(args) {
			return 2, errors.New("supply -- followed by a command")
		}
		if !valid(c.project) || !valid(c.profile) {
			return 2, errors.New("supply simple names for --project and --profile")
		}
		if c.worktree && c.ref != "" {
			return 2, errors.New("--worktree and --ref are mutually exclusive")
		}
		if c.worktree && c.subdir != "" {
			return 2, errors.New("--subdir requires committed input and cannot be used with --worktree")
		}
		if len(c.paths) != 0 && (c.worktree || c.subdir != "") {
			return 2, errors.New("--path requires committed input and cannot be used with --subdir or --worktree")
		}
		slices.Sort(c.paths)
		c.paths = slices.Compact(c.paths)
		if !c.worktree && len(c.include) != 0 {
			return 2, errors.New("--include requires --worktree")
		}
		if c.slots < 1 || c.slots > 32 || !(c.wait >= 0 && c.wait <= 1e9 && c.timeout >= 0 && c.timeout <= 1e9) {
			return 2, errors.New("invalid slot count or duration")
		}
		c.command = args[end+1:]
		return run(c)
	default:
		return 2, errors.New(usage)
	}
}

func elapsed(start time.Time) float64 { return math.Round(time.Since(start).Seconds()*1000) / 1000 }
func run(c config) (code int, err error) {
	start := time.Now()
	root, repo, err := checkoutStorage()
	if err != nil {
		return 125, err
	}
	tree, commit, captured, err := selectInput(c, root, repo)
	if err != nil {
		return 125, err
	}
	if captured != nil {
		defer func() {
			if captured != nil {
				captured.Close()
			}
		}()
	}
	pool, err := poolPath(c, tree, root)
	if err != nil {
		return 125, err
	}
	event := runEvent{Pool: filepath.Base(pool), Profile: c.profile}
	defer func() {
		event.Finished = time.Now().UTC()
		event.Total = elapsed(start)
		event.Exit = code
		if err := appendHistory(root, event); err != nil {
			fmt.Fprintln(os.Stderr, "buildberth: could not record usage history:", err)
		}
	}()
	queued := time.Now()
	slot, lock, err := acquire(pool, c.slots, time.Duration(c.wait*1e9))
	event.Wait = elapsed(queued)
	if err != nil {
		return 125, err
	}
	defer lock.Close()
	acquired := time.Now()
	src := filepath.Join(slot, "src")
	previous, err := readState(slot)
	if err != nil {
		return 125, err
	}
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		if previous == nil {
			return 125, errors.New("refusing unmanaged slot")
		}
		if err := checkDir(src); err != nil {
			return 125, err
		}
	}
	state := record{
		Format: 1, Project: c.project, Profile: c.profile, Slot: slotNumber(slot),
		Commit: commit, Subdir: c.subdir, Paths: c.paths, Wait: event.Wait,
		PoolConfig: &poolConfig{Keep: append([]string{}, c.keep...), Swift: c.swift},
	}
	inputLabel := commit
	if c.worktree {
		state.Input = "worktree"
		inputLabel += " + worktree"
	}
	var keep []string
	var writeAfter time.Time
	if previous != nil {
		state.Previous = &previous.Commit
		if previous.Clean {
			keep = c.keep
		}
		if c.worktree && len(keep) != 0 {
			if previous.savedAt.After(time.Now()) {
				keep = nil
			} else {
				writeAfter = previous.savedAt.Truncate(time.Second).Add(time.Second)
			}
		}
	}
	// A crash at any point after this write makes the next run drop all outputs.
	if err := state.save(slot); err != nil {
		return 125, err
	}
	if err := makeDir(src); err != nil {
		return 125, err
	}
	syncErr := syncTree(src, tree, keep, captured, writeAfter, &state)
	event.Sync = new(float64)
	*event.Sync = elapsed(acquired)
	if syncErr != nil {
		return 125, syncErr
	}
	if captured != nil {
		captured.Close()
		captured = nil
	}
	state.Sync = elapsed(acquired)
	*event.Sync = state.Sync
	event.Synced = true
	event.Written, event.Unchanged, event.Retained = state.Written, state.Unchanged, state.retained
	fmt.Fprintf(os.Stderr, "buildberth: %s slot=%d written=%d unchanged=%d\n", inputLabel, state.Slot, state.Written, state.Unchanged)
	ready := time.Now()
	code, err = execute(c, src, lock, commit)
	state.Command = elapsed(ready)
	event.Command = &state.Command
	state.Total = elapsed(start)
	state.Exit = &code
	state.Clean = code == 0 && err == nil
	if saveErr := state.save(slot); saveErr != nil {
		return 125, saveErr
	}
	if encodeErr := json.NewEncoder(os.Stderr).Encode(state); encodeErr != nil {
		return 125, encodeErr
	}
	return code, err
}

func execute(c config, src string, lock *os.File, commit string) (int, error) {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	cmd := exec.Command(c.command[0], c.command[1:]...)
	cmd.Dir = src
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "PWD=") &&
			!strings.HasPrefix(kv, "BUILDBERTH_COMMIT=") && !strings.HasPrefix(kv, "BUILDBERTH_INPUT=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "PWD="+src, "BUILDBERTH_COMMIT="+commit)
	if c.worktree {
		cmd.Env = append(cmd.Env, "BUILDBERTH_INPUT=worktree")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{lock}
	if err := cmd.Start(); err != nil {
		return 125, err
	}
	var timeout <-chan time.Time
	if c.timeout > 0 {
		timer := time.NewTimer(time.Duration(c.timeout * 1e9))
		defer timer.Stop()
		timeout = timer.C
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var code int
	select {
	case err := <-done:
		done = nil
		if err != nil {
			if cmd.ProcessState == nil {
				return 125, err
			}
			status := cmd.ProcessState.Sys().(syscall.WaitStatus)
			code = status.ExitStatus()
			if status.Signaled() {
				code = 128 + int(status.Signal())
			}
		}
	case sig := <-signals:
		code = 128 + int(sig.(syscall.Signal))
	case <-timeout:
		code = 124
	}
	// Wait reaps the leader concurrently. Only probe the group after it was reaped.
	pgid := -cmd.Process.Pid
	if err := syscall.Kill(pgid, syscall.SIGTERM); err != syscall.ESRCH {
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			select {
			case <-done:
				done = nil
			case <-time.After(25 * time.Millisecond):
			}
			if done == nil && syscall.Kill(pgid, 0) == syscall.ESRCH {
				return code, nil
			}
		}
		if err := syscall.Kill(pgid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
			return 125, err
		}
	}
	if done != nil {
		<-done
	}
	return code, nil
}
