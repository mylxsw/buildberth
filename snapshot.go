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
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

type entry struct {
	oid      string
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
func snapshot(c config) (*entry, string, error) {
	if c.ref == "" {
		changes, err := git("--no-optional-locks", "status", "--porcelain", "--untracked-files=normal").Output()
		if err != nil {
			return nil, "", err
		}
		if len(changes) > 0 {
			return nil, "", errors.New("dirty checkout: commit first or choose --ref HEAD to ignore edits")
		}
		c.ref = "HEAD"
	}
	id, err := git("rev-parse", "--verify", "--end-of-options", c.ref+"^{commit}").Output()
	if err != nil {
		return nil, "", err
	}
	commit := strings.TrimSpace(string(id))
	data, err := git("ls-tree", "--full-tree", "-rz", commit).Output()
	if err != nil {
		return nil, "", err
	}
	root := &entry{}
	for _, line := range bytes.Split(data, []byte{0}) {
		if len(line) == 0 {
			continue
		}
		header, path, ok := strings.Cut(string(line), "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
			return nil, "", fmt.Errorf("unsupported Git entry (symlink or submodule): %q", path)
		}
		node := root
		for _, name := range strings.Split(path, "/") {
			key := canonical(name)
			if !utf8.ValidString(name) || key == "" || key == "." || key == ".." || key == ".git" {
				return nil, "", fmt.Errorf("unsupported Git path %q", path)
			}
			if node.children == nil {
				node.children = make(map[string]*entry)
				node.names = make(map[string]string)
			}
			if old := node.names[key]; old != "" && old != name {
				return nil, "", fmt.Errorf("case or normalization collision at %q", path)
			}
			node.names[key] = name
			if node.children[name] == nil {
				node.children[name] = &entry{}
			}
			node = node.children[name]
		}
		node.oid = fields[2]
		node.mode = 0644
		if fields[0] == "100755" {
			node.mode = 0755
		}
	}
	for _, name := range c.keep {
		if root.names[canonical(name)] != "" {
			return nil, "", fmt.Errorf("retained path %q overlaps committed input", name)
		}
	}
	return root, commit, nil
}

// Match Git's blob digest, including its object header. An unchanged file
// never gets opened for writing, even when the source clone changes.
func (e *entry) matches(path string, info os.FileInfo) (bool, error) {
	if info.Mode() != e.mode {
		return false, nil
	}
	var h hash.Hash = sha1.New()
	if len(e.oid) == 64 {
		h = sha256.New()
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fmt.Fprintf(h, "blob %d%c", info.Size(), 0)
	if _, err = io.Copy(h, f); err != nil {
		return false, err
	}
	return fmt.Sprintf("%x", h.Sum(nil)) == e.oid, nil
}

type blobs struct {
	in  io.Writer
	out *bufio.Reader
}

func (b blobs) write(path string, e *entry) error {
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
	tmp, err := os.CreateTemp(filepath.Dir(path), ".input-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.CopyN(tmp, b.out, size)
	if err == nil {
		err = tmp.Chmod(e.mode)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if end, err := b.out.ReadByte(); err != nil || end != '\n' {
		return errors.New("truncated Git blob")
	}
	return os.Rename(tmp.Name(), path)
}

func syncTree(src string, root *entry, keep []string, state *record) error {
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
	err = b.syncDir(src, root, keep, state)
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

func (b blobs) syncDir(dir string, node *entry, keep []string, s *record) error {
	items, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, item := range items {
		name := item.Name()
		child := node.children[name]
		if item.IsDir() && (slices.Contains(keep, name) || (child != nil && child.oid == "")) {
			continue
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
			if err := b.syncDir(path, e, nil, s); err != nil {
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
		if err := b.write(path, e); err != nil {
			return err
		}
		s.Written++
	}
	return nil
}
