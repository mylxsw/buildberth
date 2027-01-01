package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
)

type record struct {
	Format    int      `json:"format"`
	Project   string   `json:"project"`
	Profile   string   `json:"profile"`
	Slot      int      `json:"slot"`
	Commit    string   `json:"commit"`
	Input     string   `json:"input,omitempty"`
	Subdir    string   `json:"subdir,omitempty"`
	Paths     []string `json:"paths,omitempty"`
	Previous  *string  `json:"previous"`
	Clean     bool     `json:"clean"`
	Written   int      `json:"written"`
	Unchanged int      `json:"unchanged"`
	Removed   int      `json:"removed"`
	Wait      float64  `json:"wait_s"`
	Sync      float64  `json:"sync_s"`
	Command   float64  `json:"command_s"`
	Total     float64  `json:"total_s"`
	Exit      *int     `json:"exit_code,omitempty"`

	PoolConfig *poolConfig `json:"pool_config,omitempty"`
	savedAt    time.Time
	retained   int
}

type poolConfig struct {
	Keep  []string `json:"keep"`
	Swift bool     `json:"swift"`
}

// Keep the v1 pool key byte-for-byte stable. The original format uses
// comma-space separators and ASCII escapes for non-ASCII string values.
func keyJSON(items []any) string {
	var buf bytes.Buffer
	for i, v := range items {
		if i == 0 {
			buf.WriteByte('[')
		} else {
			buf.WriteString(", ")
		}
		switch x := v.(type) {
		case []any:
			buf.WriteString(keyJSON(x))
		case string:
			var tmp bytes.Buffer
			enc := json.NewEncoder(&tmp)
			enc.SetEscapeHTML(false)
			_ = enc.Encode(x)
			for _, r := range strings.TrimSuffix(tmp.String(), "\n") {
				if r < 127 {
					buf.WriteRune(r)
				} else {
					for _, u := range utf16.Encode([]rune{r}) {
						fmt.Fprintf(&buf, "\\u%04x", u)
					}
				}
			}
		case bool:
			buf.WriteString(strconv.FormatBool(x))
		case nil:
			buf.WriteString("null")
		default:
			panic("invalid pool key value")
		}
	}
	if len(items) == 0 {
		return "[]"
	}
	buf.WriteByte(']')
	return buf.String()
}

func poolName(c config, tree *entry) (string, error) {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x86_64"
	} else if arch == "arm64" && runtime.GOOS == "linux" {
		arch = "aarch64"
	}
	system := strings.ToUpper(runtime.GOOS[:1]) + runtime.GOOS[1:]
	sort.Strings(c.keep)
	var keep []any
	for _, s := range c.keep {
		keep = append(keep, s)
	}
	parts := []any{c.project, c.profile, system, arch, keep}
	if c.worktree {
		parts = append(parts, "worktree")
	}
	if c.subdir != "" {
		parts = append(parts, []any{"subdir", c.subdir})
	}
	if len(c.paths) != 0 {
		scope := []any{"paths"}
		for _, path := range c.paths {
			scope = append(scope, path)
		}
		parts = append(parts, scope)
	}
	if c.swift {
		swift, err := exec.LookPath("swift")
		if err != nil {
			return "", err
		}
		version, err := exec.Command(swift, "--version").Output()
		if err != nil {
			return "", err
		}
		parts = append(parts, swift, string(version))
		for _, name := range []string{"Package.swift", "Package.resolved"} {
			e := tree.children[name]
			if e == nil {
				parts = append(parts, nil)
			} else if e.oid == "" {
				return "", fmt.Errorf("expected file %s", name)
			} else {
				parts = append(parts, []any{e.oid, e.mode == 0755})
			}
		}
		if runtime.GOOS == "darwin" {
			for _, flag := range []string{"--show-sdk-path", "--show-sdk-version"} {
				output, err := exec.Command("xcrun", flag).Output()
				if err != nil {
					return "", err
				}
				parts = append(parts, string(output))
			}
		}
		var env []any
		for _, name := range []string{"SDKROOT", "DEVELOPER_DIR", "TOOLCHAINS", "MACOSX_DEPLOYMENT_TARGET"} {
			if value, ok := os.LookupEnv(name); ok {
				env = append(env, value)
			} else {
				env = append(env, nil)
			}
		}
		parts = append(parts, env)
	}
	sum := sha256.Sum256([]byte(keyJSON(parts)))
	return fmt.Sprintf("%s-%x", c.project, sum[:12]), nil
}

func checkDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || int(info.Sys().(*syscall.Stat_t).Uid) != os.Getuid() || info.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("expected a private owned directory at %s", path)
	}
	return nil
}
func makeDir(path string) error {
	if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	return checkDir(path)
}

// Resolve existing ancestors before deciding whether a new path overlaps a checkout.
func resolve(path string) (string, error) {
	result, err := filepath.EvalSymlinks(path)
	if !os.IsNotExist(err) || path == filepath.Dir(path) {
		return result, err
	}
	if _, e := os.Lstat(path); !os.IsNotExist(e) {
		return "", err
	}
	parent, err := resolve(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}
func poolRoot() (string, error) {
	home, ok := os.LookupEnv("BUILDBERTH_HOME")
	if !ok {
		base, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = filepath.Join(base, ".buildberth")
	}
	if !filepath.IsAbs(home) {
		return "", errors.New("BUILDBERTH_HOME must be absolute")
	}
	home = filepath.Clean(home)
	if info, err := os.Lstat(home); err == nil && !info.IsDir() {
		return "", errors.New("invalid build storage")
	}
	path, err := resolve(home)
	if err != nil {
		return "", err
	}
	return filepath.Join(path, "pools-v1"), nil
}

func within(path, base string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}
func checkoutStorage() (string, string, error) {
	root, err := poolRoot()
	if err != nil {
		return "", "", err
	}
	data, err := git("rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", "", err
	}
	repo, err := filepath.EvalSymlinks(strings.TrimSuffix(string(data), "\n"))
	if err != nil {
		return "", "", err
	}
	if within(canonical(root), canonical(repo)) || within(canonical(repo), canonical(root)) {
		return "", "", errors.New("build storage and checkout must be separate")
	}
	return root, repo, nil
}

func makeStorage(root string) error {
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return err
	}
	if err := checkDir(filepath.Dir(root)); err != nil {
		return err
	}
	return makeDir(root)
}

func poolPath(c config, tree *entry, root string) (string, error) {
	name, err := poolName(c, tree)
	if err != nil {
		return "", err
	}
	if err := makeStorage(root); err != nil {
		return "", err
	}
	pool := filepath.Join(root, name)
	return pool, makeDir(pool)
}

func tryLock(slot string, create bool) (*os.File, error) {
	flags := os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(filepath.Join(slot, "lock"), flags, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		if err == nil {
			err = fmt.Errorf("unsafe slot lock at %s", f.Name())
		}
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}
func acquire(pool string, slots int, wait time.Duration) (string, *os.File, error) {
	deadline := time.Now().Add(wait)
	for {
		for i := 1; i <= slots; i++ {
			slot := filepath.Join(pool, strconv.Itoa(i))
			if err := makeDir(slot); err != nil {
				return "", nil, err
			}
			f, err := tryLock(slot, true)
			if err != nil || f != nil {
				return slot, f, err
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", nil, errors.New("no free slot before wait deadline")
		}
		time.Sleep(min(100*time.Millisecond, remaining))
	}
}

func slotNumber(slot string) int { n, _ := strconv.Atoi(filepath.Base(slot)); return n }

var commitIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}([0-9a-fA-F]{24})?$`)

func readState(slot string) (*record, error) {
	path := filepath.Join(slot, "state.json")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("unsafe slot state")
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Keep the record's bool for writes, but require an explicit value on disk.
	var s struct {
		record
		Clean *bool `json:"clean"`
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	pool := filepath.Base(filepath.Dir(slot))
	if s.Format != 1 || s.Slot != slotNumber(slot) || !valid(s.Project) || !valid(s.Profile) ||
		len(pool) != len(s.Project)+25 || !strings.HasPrefix(pool, s.Project+"-") ||
		!commitIDPattern.MatchString(s.Commit) || s.Clean == nil {
		return nil, fmt.Errorf("invalid slot state at %s", path)
	}
	s.record.Clean = *s.Clean
	s.record.savedAt = info.ModTime()
	return &s.record, nil
}

func (s *record) save(slot string) error {
	f, err := os.CreateTemp(slot, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(s)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if s.Clean && s.Input == "worktree" {
		// Future syncs use this record's mtime as the previous build's
		// completion time. Keep its second aligned with the wall clock.
		if err := ensureMtime(f.Name(), time.Now().Truncate(time.Second)); err != nil {
			return fmt.Errorf("save worktree completion timestamp: %w", err)
		}
	}
	return os.Rename(f.Name(), filepath.Join(slot, "state.json"))
}

var poolPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,96}-[0-9a-f]{24}$`)

// Call only on names that match poolPattern.
func poolProject(name string) string { return name[:len(name)-25] }

func walkSlots(root, project, selected string, visit func(string) error) error {
	notFound := func() error {
		if selected == "" {
			return nil
		}
		return fmt.Errorf("pool %q not found under %s", selected, root)
	}
	if err := checkDir(root); os.IsNotExist(err) {
		return notFound()
	} else if err != nil {
		return err
	}
	if err := checkDir(filepath.Dir(root)); err != nil {
		return err
	}
	pools, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, p := range pools {
		// Match the actual directory entry, even on a case-insensitive volume.
		if selected != "" {
			if p.Name() != selected {
				continue
			}
		} else if !p.IsDir() || !poolPattern.MatchString(p.Name()) ||
			(project != "" && poolProject(p.Name()) != project) {
			continue
		}
		pool := filepath.Join(root, p.Name())
		if err := checkDir(pool); err != nil {
			return err
		}
		slots, err := os.ReadDir(pool)
		if err != nil {
			return err
		}
		for _, s := range slots {
			slot := filepath.Join(pool, s.Name())
			number := slotNumber(slot)
			if number < 1 || number > 32 || s.Name() != strconv.Itoa(number) || (selected == "" && !s.IsDir()) {
				continue
			}
			if err := checkDir(slot); err != nil {
				return err
			}
			if err := visit(slot); err != nil {
				return err
			}
		}
		if selected != "" {
			return nil
		}
	}
	return notFound()
}
func pruneSlot(slot string, cutoff time.Time, apply, selected bool) error {
	skip := func(reason string) error {
		if selected {
			fmt.Fprintf(os.Stderr, "buildberth: skipped %s %d: %s\n",
				filepath.Base(filepath.Dir(slot)), slotNumber(slot), reason)
		}
		return nil
	}
	lock, err := tryLock(slot, false)
	if os.IsNotExist(err) {
		return skip("missing lock")
	}
	if err != nil {
		return err
	}
	if lock == nil {
		return skip("slot is locked")
	}
	defer lock.Close()
	state, err := readState(slot)
	if err != nil {
		return err
	}
	if state == nil {
		if _, err := os.Lstat(filepath.Join(slot, "src")); os.IsNotExist(err) {
			return nil
		}
		return skip("missing state")
	}
	if state.savedAt.After(cutoff) {
		return nil
	}
	src := filepath.Join(slot, "src")
	if err := checkDir(src); err != nil && !os.IsNotExist(err) {
		return err
	}
	action := "would purge"
	if apply {
		// An interrupted or partial removal must invalidate retained outputs.
		if state.Clean {
			state.Clean = false
			if err := state.save(slot); err != nil {
				return err
			}
		}
		if err := os.RemoveAll(src); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(slot, "state.json")); err != nil {
			return err
		}
		action = "purged"
	}
	fmt.Println(action, filepath.Base(filepath.Dir(slot)), state.Slot)
	return nil
}
