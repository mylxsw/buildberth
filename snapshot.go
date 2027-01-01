package main

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

type entry struct {
	oid      string
	offset   int64
	size     int64
	mode     os.FileMode
	children map[string]*entry
	names    map[string]string
}

func git(args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"--no-replace-objects"}, args...)...)
	cmd.Stderr = os.Stderr
	return cmd
}

func canonical(s string) string { return cases.Fold().String(norm.NFD.String(s)) }
func snapshot(c config, repo string) (*entry, string, error) {
	if c.ref == "" {
		if err := checkCleanCheckout(repo); err != nil {
			return nil, "", err
		}
		c.ref = "HEAD"
	}
	commit, err := resolveCommit(c.ref)
	if err != nil {
		return nil, "", err
	}
	tree := commit
	if c.subdir != "" {
		tree, err = resolveSubdir(commit, c.subdir)
		if err != nil {
			return nil, "", err
		}
	}
	args := []string{"--literal-pathspecs", "ls-tree", "--full-tree", "-rz", tree}
	if len(c.paths) != 0 {
		args = append(append(args, "--"), c.paths...)
	}
	data, err := git(args...).Output()
	if err != nil {
		return nil, "", err
	}
	root := &entry{}
	missing := make(map[string]bool, len(c.paths))
	for _, path := range c.paths {
		missing[path] = true
	}
	for _, line := range bytes.Split(data, []byte{0}) {
		if len(line) == 0 {
			continue
		}
		header, path, ok := strings.Cut(string(line), "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
			return nil, "", fmt.Errorf("unsupported Git entry (symlink or submodule): %q", path)
		}
		e := &entry{oid: fields[2], mode: 0644}
		if fields[0] == "100755" {
			e.mode = 0755
		}
		if err := root.add(path, e); err != nil {
			return nil, "", err
		}
		for selected := path; len(missing) != 0 && selected != "."; selected = filepath.Dir(selected) {
			delete(missing, selected)
		}
	}
	for _, path := range c.paths {
		if missing[path] {
			return nil, "", fmt.Errorf("--path %q has no tracked files in commit %s", path, commit)
		}
	}
	return root, commit, root.checkKeep(c.keep, "committed")
}

func checkCleanCheckout(repo string) error {
	status := git("--no-optional-locks", "status", "--porcelain", "--untracked-files=normal")
	status.Dir = repo
	changes, err := status.Output()
	if err != nil {
		return fmt.Errorf("check Git status: %w", err)
	}
	if len(changes) > 0 {
		return errors.New("dirty checkout: use --worktree for local edits or --ref HEAD for committed input")
	}

	// Status can ignore working files with these index bits. Read the bits
	// even in sparse mode, where Git normally hides a skip bit on a present file.
	index := git("-c", "core.sparseCheckout=false", "-c", "advice.sparseIndexExpanded=false", "ls-files", "-v", "-z")
	index.Dir = repo
	list, err := index.Output()
	if err != nil {
		return fmt.Errorf("check Git index flags: %w", err)
	}
	var skipped []string
	for len(list) != 0 {
		line, rest, ok := bytes.Cut(list, []byte{0})
		if !ok || len(line) < 3 || line[1] != ' ' {
			return errors.New("invalid Git index listing")
		}
		list = rest
		switch tag := line[0]; {
		case tag >= 'a' && tag <= 'z': // -v lowercases assume-unchanged entries, including 's'.
			return fmt.Errorf("cannot verify clean checkout: assume-unchanged path %q. Clear the flag with git update-index --no-assume-unchanged from the repository root, use --worktree for local edits, or use --ref HEAD for committed input", line[2:])
		case tag == 'S':
			skipped = append(skipped, string(line[2:]))
		}
	}
	if len(skipped) == 0 {
		return nil
	}
	return checkSparsePaths(repo, skipped)
}

func checkSparsePaths(repo string, skipped []string) error {
	hidden := func(path string) error {
		return fmt.Errorf("cannot verify clean checkout: skip-worktree path %q. Clear the flag with git update-index --no-skip-worktree from the repository root before using --worktree, or use --ref HEAD for committed input", path)
	}
	config := git("config", "--bool", "--get", "core.sparseCheckout")
	config.Dir = repo
	enabled, err := config.Output()
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return fmt.Errorf("check Git sparse-checkout config: %w", err)
		}
	}
	if string(enabled) != "true\n" {
		return hidden(skipped[0])
	}

	// Accept an omission only if the sparse rules exclude it and the path
	// is absent on disk. A manual skip bit alone does not prove either.
	rules := git("sparse-checkout", "check-rules", "-z")
	rules.Dir = repo
	rules.Stdin = strings.NewReader(strings.Join(skipped, "\x00") + "\x00")
	included, err := rules.Output()
	if err != nil {
		return fmt.Errorf("cannot verify sparse-checkout rules for %q: %w. Use --ref HEAD for committed input", skipped[0], err)
	}
	if len(included) > 0 {
		path, _, _ := bytes.Cut(included, []byte{0})
		return hidden(string(path))
	}

	// Many skipped files share a parent directory that is absent.
	missingParents := make(map[string]bool)
	for _, path := range skipped {
		if !filepath.IsLocal(path) || filepath.Clean(path) != path {
			return hidden(path)
		}
		parent := filepath.Dir(path)
		missing, checked := missingParents[parent]
		if !checked {
			_, err := os.Lstat(filepath.Join(repo, parent))
			missing = errors.Is(err, os.ErrNotExist)
			missingParents[parent] = missing
		}
		if missing {
			continue
		}
		if _, err := os.Lstat(filepath.Join(repo, path)); !errors.Is(err, os.ErrNotExist) {
			return hidden(path)
		}
	}
	return nil
}

// Select the directory by Git mode so a symlink or gitlink cannot select
// another tree. Listing the tree object makes all file paths scope-relative.
func resolveSubdir(commit, path string) (string, error) {
	data, err := git("--literal-pathspecs", "ls-tree", "--full-tree", "-z", commit, "--", path).Output()
	if err != nil {
		return "", fmt.Errorf("resolve --subdir %q: %w", path, err)
	}
	header, name, ok := strings.Cut(string(data), "\t")
	fields := strings.Fields(header)
	if !ok || name != path+"\x00" || len(fields) != 3 || fields[0] != "040000" || fields[1] != "tree" {
		return "", fmt.Errorf("--subdir %q is not a Git directory in commit %s", path, commit)
	}
	return fields[2], nil
}

func resolveCommit(ref string) (string, error) {
	id, err := git("rev-parse", "--verify", "--end-of-options", ref+"^{commit}").Output()
	return strings.TrimSpace(string(id)), err
}

func validateInputPath(path string) error {
	if !utf8.ValidString(path) || !filepath.IsLocal(path) || filepath.Clean(path) != path {
		return fmt.Errorf("unsupported Git path %q", path)
	}
	for _, name := range strings.Split(path, "/") {
		key := canonical(name)
		if key == "" || key == "." || key == ".." || key == ".git" {
			return fmt.Errorf("unsupported Git path %q", path)
		}
	}
	return nil
}

func (root *entry) add(path string, file *entry) error {
	if err := validateInputPath(path); err != nil {
		return err
	}
	node := root
	names := strings.Split(path, "/")
	for i, name := range names {
		if node.oid != "" {
			return fmt.Errorf("file and directory overlap at %q", path)
		}
		if node.children == nil {
			node.children = make(map[string]*entry)
			node.names = make(map[string]string)
		}
		key := canonical(name)
		if old := node.names[key]; old != "" && old != name {
			return fmt.Errorf("case or normalization collision at %q", path)
		}
		node.names[key] = name
		if i == len(names)-1 {
			if node.children[name] != nil {
				return fmt.Errorf("duplicate or overlapping Git input %q", path)
			}
			node.children[name] = file
			break
		}
		if node.children[name] == nil {
			node.children[name] = &entry{}
		}
		node = node.children[name]
	}
	return nil
}

// checkKeep rejects a retained path that touches selected input. Every parent
// of a nested path must be an input directory, spelled exactly, so that sync
// creates it and checks it before reaching the retained directory.
func (root *entry) checkKeep(keep []string, input string) error {
next:
	for _, path := range keep {
		parts := strings.Split(path, "/")
		node := root
		for i, part := range parts {
			last := i == len(parts)-1
			name := node.names[canonical(part)]
			if name == "" {
				if last {
					continue next
				}
				return fmt.Errorf("retained path %q needs parent directories in the %s input", path, input)
			}
			node = node.children[name]
			if last || name != part || node.oid != "" {
				break
			}
		}
		return fmt.Errorf("retained path %q overlaps %s input", path, input)
	}
	return nil
}

func blobHash(size int64, useSHA256 bool) hash.Hash {
	var h hash.Hash = sha1.New()
	if useSHA256 {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d%c", size, 0)
	return h
}

// Match Git's blob digest, including its object header. An unchanged file
// never gets opened for writing, even when the source clone changes.
func (e *entry) matches(path string, info os.FileInfo) (bool, error) {
	if info.Mode() != e.mode {
		return false, nil
	}
	h := blobHash(info.Size(), len(e.oid) == 64)
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if _, err = io.Copy(h, f); err != nil {
		return false, err
	}
	return fmt.Sprintf("%x", h.Sum(nil)) == e.oid, nil
}

type blobs struct {
	in  io.Writer
	out *bufio.Reader
}

func (b blobs) copy(w io.Writer, e *entry) error {
	if _, err := fmt.Fprintln(b.in, e.oid); err != nil {
		return err
	}
	line, err := b.out.ReadString('\n')
	if err != nil {
		return err
	}
	h := strings.Fields(line)
	if len(h) != 3 || h[0] != e.oid || h[1] != "blob" {
		return fmt.Errorf("cannot read blob %s", e.oid)
	}
	size, err := strconv.ParseInt(h[2], 10, 64)
	if err != nil || size < 0 {
		return errors.New("invalid Git blob size")
	}
	if _, err := io.CopyN(w, b.out, size); err != nil {
		return err
	}
	if end, err := b.out.ReadByte(); err != nil || end != '\n' {
		return errors.New("truncated Git blob")
	}
	return nil
}

type blobSource struct {
	copy       func(io.Writer, *entry) error
	writeAfter time.Time
}

func (source blobSource) write(path string, e *entry) error {
	// Some build tools compare mtimes at whole-second precision. Wait only
	// when changing a file while reusing outputs from this same second.
	if delay := time.Until(source.writeAfter); delay > 0 {
		time.Sleep(delay)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".input-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = source.copy(tmp, e)
	if err == nil {
		err = tmp.Chmod(e.mode)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if !source.writeAfter.IsZero() {
		if err := ensureMtime(tmp.Name(), source.writeAfter); err != nil {
			return fmt.Errorf("sync timestamp for %q: %w", path, err)
		}
	}
	return os.Rename(tmp.Name(), path)
}

// A filesystem can timestamp a write using a clock that lags time.Now().
// Check the stored timestamp before publishing the file.
func ensureMtime(path string, floor time.Time) error {
	info, err := os.Stat(path)
	if err != nil || !info.ModTime().Before(floor) {
		return err
	}
	if time.Now().Before(floor) {
		return fmt.Errorf("clock moved back before %s", floor)
	}
	if err := os.Chtimes(path, floor, floor); err != nil {
		return err
	}
	info, err = os.Stat(path)
	if err != nil {
		return err
	}
	if info.ModTime().Before(floor) {
		return fmt.Errorf("filesystem recorded %s, need %s or later", info.ModTime(), floor)
	}
	return nil
}

func syncTree(src string, root *entry, keep []string, captured *os.File, writeAfter time.Time, state *record) error {
	if captured != nil {
		source := blobSource{
			copy: func(w io.Writer, e *entry) error {
				_, err := io.CopyN(w, io.NewSectionReader(captured, e.offset, e.size), e.size)
				return err
			},
			writeAfter: writeAfter,
		}
		return source.syncDir(src, root, keep, state)
	}
	cmd := git("cat-file", "--batch")
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	b := blobs{in, bufio.NewReader(out)}
	source := blobSource{copy: b.copy}
	err = source.syncDir(src, root, keep, state)
	in.Close()
	if err != nil {
		out.Close()
		cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if err != nil {
		return err
	}
	return waitErr
}

func (source blobSource) syncDir(dir string, node *entry, keep []string, s *record) error {
	items, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, item := range items {
		name := item.Name()
		child := node.children[name]
		if item.IsDir() {
			if slices.Contains(keep, name) {
				s.retained++
				continue
			}
			if child != nil && child.oid == "" {
				continue
			}
		}
		if child != nil && child.oid != "" && item.Type().IsRegular() {
			continue
		}
		// RemoveAll does not follow symlinks, including output links left by a build.
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return err
		}
		s.Removed++
	}
	for name, e := range node.children {
		path := filepath.Join(dir, name)
		if e.oid == "" {
			if err := makeDir(path); err != nil {
				return err
			}
			var nested []string
			for _, kept := range keep {
				if rest, ok := strings.CutPrefix(kept, name+"/"); ok {
					nested = append(nested, rest)
				}
			}
			if err := source.syncDir(path, e, nested, s); err != nil {
				return err
			}
			continue
		}
		if info, err := os.Lstat(path); err == nil {
			same, err := e.matches(path, info)
			if err != nil {
				return err
			}
			if same {
				s.Unchanged++
				continue
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := source.write(path, e); err != nil {
			return err
		}
		s.Written++
	}
	return nil
}
