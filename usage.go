package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

type slotUsage struct {
	Project        string `json:"project"`
	Profile        string `json:"profile"`
	Pool           string `json:"pool"`
	Slot           int    `json:"slot"`
	AllocatedBytes int64  `json:"allocated_bytes"`
}

type sharedUsage struct {
	Path           string `json:"path"`
	AllocatedBytes int64  `json:"allocated_bytes"`
}

type storageUsage struct {
	PoolRoot       string        `json:"pool_root"`
	Slots          []slotUsage   `json:"slots"`
	Shared         []sharedUsage `json:"shared"`
	SlotBytes      int64         `json:"slot_bytes"`
	SharedBytes    int64         `json:"shared_bytes"`
	AllocatedBytes int64         `json:"allocated_bytes"`
}

type fileID struct {
	device uint64
	inode  uint64
}

func reportUsage(paths []string, out io.Writer) error {
	root, err := poolRoot()
	if err != nil {
		return err
	}
	shared, err := sharedPaths(root, paths)
	if err != nil {
		return err
	}
	report := storageUsage{PoolRoot: root, Slots: []slotUsage{}, Shared: []sharedUsage{}}
	links := make(map[fileID]struct{})
	err = scanSlotUsage(root, "", links, func(slot slotUsage, _ *record) {
		report.SlotBytes += slot.AllocatedBytes
		report.Slots = append(report.Slots, slot)
	})
	if err != nil {
		return err
	}
	for _, path := range shared {
		size, err := allocatedBytes(path, links)
		if err != nil {
			return err
		}
		report.SharedBytes += size
		report.Shared = append(report.Shared, sharedUsage{Path: path, AllocatedBytes: size})
	}
	report.AllocatedBytes = report.SlotBytes + report.SharedBytes
	return json.NewEncoder(out).Encode(report)
}

func scanSlotUsage(root, project string, links map[fileID]struct{}, visit func(slotUsage, *record)) error {
	return walkSlots(root, project, "", func(slot string) error {
		state, err := readState(slot)
		if err != nil || state == nil {
			return err
		}
		size, err := allocatedBytes(filepath.Join(slot, "src"), links)
		if err != nil {
			return err
		}
		visit(slotUsage{
			Project: state.Project, Profile: state.Profile,
			Pool: filepath.Base(filepath.Dir(slot)), Slot: state.Slot, AllocatedBytes: size,
		}, state)
		return nil
	})
}

func sharedPaths(root string, paths []string) ([]string, error) {
	resolved := []string{root}
	for _, arg := range paths {
		path, err := filepath.EvalSymlinks(arg)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("shared cache path must be a directory: %s", arg)
		}
		for _, other := range resolved {
			a, b := canonical(path), canonical(other)
			if within(a, b) || within(b, a) {
				return nil, fmt.Errorf("overlapping cache directories: %s and %s", path, other)
			}
		}
		resolved = append(resolved, path)
	}
	return resolved[1:], nil
}

// Count allocated blocks, passing the same set across roots to count hard
// links once. A running build or native cache may remove files during the walk.
func allocatedBytes(root string, links map[fileID]struct{}) (int64, error) {
	var size int64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		stat := info.Sys().(*syscall.Stat_t)
		if info.Mode().IsRegular() && stat.Nlink > 1 {
			id := fileID{device: uint64(stat.Dev), inode: uint64(stat.Ino)}
			if _, counted := links[id]; counted {
				return nil
			}
			links[id] = struct{}{}
		}
		size += int64(stat.Blocks) * 512
		return nil
	})
	return size, err
}
