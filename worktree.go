package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

type worktreePath struct {
	name    string
	include bool
}

func selectInput(c config, storage, repo string) (*entry, string, *os.File, error) {
	if !c.worktree {
		tree, commit, err := snapshot(c, repo)
		return tree, commit, nil, err
	}
	commit, err := resolveCommit("HEAD")
	if err != nil {
		return nil, "", nil, err
	}
	paths, err := worktreePaths(repo, c.include)
	if err != nil {
		return nil, "", nil, err
	}
	if err := makeStorage(storage); err != nil {
		return nil, "", nil, err
	}
	dir, err := unix.Open(repo, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", nil, err
	}
	defer unix.Close(dir)

	// Unlink the private capture before writing any input bytes. It has no
	// retained name even if BuildBerth exits while capturing or queueing.
	captured, err := os.CreateTemp(storage, ".worktree-*")
	if err != nil {
		return nil, "", nil, err
	}
	if err := os.Remove(captured.Name()); err != nil {
		captured.Close()
		return nil, "", nil, err
	}
	tree, err := captureWorktree(dir, captured, paths, c.keep, len(commit) == 64)
	if err != nil {
		captured.Close()
		return nil, "", nil, err
	}
	return tree, commit, captured, nil
}

func worktreePaths(repo string, includes []string) ([]worktreePath, error) {
	cmd := git("ls-files", "--cached", "--stage", "-t", "--full-name", "-z")
	cmd.Dir = repo
	data, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var paths []worktreePath
	for _, line := range bytes.Split(data, []byte{0}) {
		if len(line) == 0 {
			continue
		}
		header, path, ok := strings.Cut(string(line), "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 4 {
			return nil, errors.New("invalid Git index entry")
		}
		if fields[3] != "0" {
			return nil, fmt.Errorf("unmerged index path %q; resolve it before using --worktree", path)
		}
		if fields[0] == "S" {
			return nil, fmt.Errorf("skip-worktree path %q. Use a full checkout with skip-worktree flags cleared, or --ref HEAD for committed input", path)
		}
		if fields[1] != "100644" && fields[1] != "100755" {
			return nil, fmt.Errorf("unsupported Git entry (symlink or submodule): %q", path)
		}
		if err := validateInputPath(path); err != nil {
			return nil, err
		}
		paths = append(paths, worktreePath{name: path})
	}
	seen := make(map[string]bool)
	for _, path := range includes {
		if seen[path] {
			continue
		}
		seen[path] = true
		cmd := git("--literal-pathspecs", "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--", path)
		cmd.Dir = repo
		result, err := cmd.Output()
		if err != nil {
			return nil, err
		}
		if string(result) != path+"\x00" {
			return nil, fmt.Errorf("--include %q must name a single non-ignored untracked file", path)
		}
		paths = append(paths, worktreePath{name: path, include: true})
	}
	return paths, nil
}

func captureWorktree(dir int, captured *os.File, paths []worktreePath, keep []string, useSHA256 bool) (*entry, error) {
	tree := &entry{}
	var offset int64
	for _, path := range paths {
		f, err := openWorktreeFile(dir, path.name)
		if errors.Is(err, os.ErrNotExist) && !path.include {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read worktree path %q: %w", path.name, err)
		}
		file, err := captureFile(f, captured, offset, useSHA256)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("read worktree path %q: %w", path.name, err)
		}
		if err := tree.add(path.name, file); err != nil {
			return nil, err
		}
		offset += file.size
	}
	return tree, tree.checkKeep(keep, "worktree")
}

// Open from the checkout descriptor, refusing to follow links in every
// component. A path replaced by a directory (or hidden by a regular file
// replacing its parent) no longer names the indexed file.
func openWorktreeFile(dir int, path string) (*os.File, error) {
	parent := -1
	defer func() {
		if parent >= 0 {
			unix.Close(parent)
		}
	}()
	names := strings.Split(path, "/")
	for i, name := range names {
		var stat unix.Stat_t
		if err := unix.Fstatat(dir, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return nil, err
		}
		kind := stat.Mode & unix.S_IFMT
		last := i == len(names)-1
		if last && kind == unix.S_IFDIR || !last && kind == unix.S_IFREG {
			return nil, os.ErrNotExist
		}
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
		switch {
		case last && kind == unix.S_IFREG:
			fd, err := unix.Openat(dir, name, flags, 0)
			if err != nil {
				return nil, err
			}
			return os.NewFile(uintptr(fd), path), nil
		case !last && kind == unix.S_IFDIR:
			fd, err := unix.Openat(dir, name, flags|unix.O_DIRECTORY, 0)
			if err != nil {
				return nil, err
			}
			if parent >= 0 {
				unix.Close(parent)
			}
			parent, dir = fd, fd
		default:
			return nil, errors.New("symlink or unsupported file type")
		}
	}
	return nil, os.ErrNotExist
}

func captureFile(f *os.File, captured io.Writer, offset int64, useSHA256 bool) (*entry, error) {
	before, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	size := before.Size()
	h := blobHash(size, useSHA256)
	if _, err := io.CopyN(io.MultiWriter(captured, h), f, size); err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if after.Size() != size || !after.ModTime().Equal(before.ModTime()) || after.Mode() != before.Mode() {
		return nil, errors.New("file changed during capture; retry after edits finish")
	}
	file := &entry{oid: fmt.Sprintf("%x", h.Sum(nil)), offset: offset, size: size, mode: 0644}
	if before.Mode()&0100 != 0 {
		file.mode = 0755
	}
	return file, nil
}
