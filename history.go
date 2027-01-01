package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	historyDir     = ".history-v1"
	historyCurrent = "runs.jsonl"
	historyOlder   = "runs.previous.jsonl"
	historyLimit   = 4 << 20 // Per generation.
	eventLimit     = 1024
)

type runEvent struct {
	Finished  time.Time `json:"finished_at"`
	Pool      string    `json:"pool"`
	Profile   string    `json:"profile"`
	Exit      int       `json:"exit_code"`
	Total     float64   `json:"total_s"`
	Wait      float64   `json:"wait_s"`
	Sync      *float64  `json:"sync_s,omitempty"`
	Command   *float64  `json:"command_s,omitempty"`
	Synced    bool      `json:"synced,omitempty"`
	Written   int       `json:"written,omitempty"`
	Unchanged int       `json:"unchanged,omitempty"`
	Retained  int       `json:"retained_dirs,omitempty"`
}

func (e runEvent) valid() bool {
	return poolPattern.MatchString(e.Pool) && valid(poolProject(e.Pool)) && valid(e.Profile) &&
		!e.Finished.IsZero() && e.Exit >= 0 && e.Exit <= 255 && e.Total >= 0 && e.Wait >= 0 &&
		(e.Sync == nil || *e.Sync >= 0) && (!e.Synced || e.Sync != nil) &&
		(e.Command == nil || (e.Synced && *e.Command >= 0)) && (e.Exit != 0 || e.Command != nil) &&
		e.Written >= 0 && e.Unchanged >= 0 && e.Retained >= 0 &&
		(e.Synced || (e.Written == 0 && e.Unchanged == 0 && e.Retained == 0))
}

func openHistoryFile(dir, name string, flags int) (*os.File, int64, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	stat := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || int(stat.Uid) != os.Getuid() || stat.Nlink != 1 ||
		info.Mode().Perm()&0077 != 0 || info.Size() > historyLimit {
		f.Close()
		return nil, 0, fmt.Errorf("unsafe history file %s", name)
	}
	return f, info.Size(), nil
}

func historyLock(root string, write bool) (*os.File, error) {
	dir := filepath.Join(root, historyDir)
	if write {
		if err := makeDir(dir); err != nil {
			return nil, err
		}
	}
	if err := checkDir(dir); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("history directory must be private")
	}
	flags, mode := os.O_RDONLY, syscall.LOCK_SH
	if write {
		flags, mode = os.O_RDWR|os.O_CREATE, syscall.LOCK_EX
	}
	lock, _, err := openHistoryFile(dir, "lock", flags)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(lock.Fd()), mode)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func appendHistory(root string, event runEvent) error {
	line, err := json.Marshal(event)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if len(line) > eventLimit {
		return errors.New("history record exceeds size limit")
	}
	lock, err := historyLock(root, true)
	if err != nil {
		return err
	}
	defer lock.Close()
	dir := filepath.Dir(lock.Name())
	current, size, err := openHistoryFile(dir, historyCurrent, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return err
	}
	size, err = repairHistoryTail(current, size)
	if err != nil {
		current.Close()
		return err
	}
	if size+int64(len(line)) > historyLimit {
		if err := current.Close(); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(dir, historyCurrent), filepath.Join(dir, historyOlder)); err != nil {
			return err
		}
		current, size, err = openHistoryFile(dir, historyCurrent, os.O_RDWR|os.O_CREATE|os.O_EXCL)
		if err != nil {
			return err
		}
	}
	_, err = current.WriteAt(line, size)
	if closeErr := current.Close(); err == nil {
		err = closeErr
	}
	return err
}

func repairHistoryTail(f *os.File, size int64) (int64, error) {
	if size == 0 {
		return 0, nil
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		return 0, err
	}
	if last[0] == '\n' {
		return size, nil
	}
	// A killed writer can leave part of its final line. Keep every complete line.
	tail := make([]byte, min(size, eventLimit))
	offset := size - int64(len(tail))
	if _, err := f.ReadAt(tail, offset); err != nil {
		return 0, err
	}
	end := bytes.LastIndexByte(tail, '\n') + 1
	if end == 0 && offset != 0 {
		return 0, errors.New("history tail exceeds record size limit")
	}
	size = offset + int64(end)
	return size, f.Truncate(size)
}

func readHistory(root string, visit func(runEvent)) (rotated bool, err error) {
	lock, err := historyLock(root, false)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer lock.Close()
	for _, name := range []string{historyOlder, historyCurrent} {
		f, _, err := openHistoryFile(filepath.Dir(lock.Name()), name, os.O_RDONLY)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return rotated, err
		}
		rotated = rotated || name == historyOlder
		err = scanHistory(f, visit)
		f.Close()
		if err != nil {
			return rotated, fmt.Errorf("read %s: %w", name, err)
		}
	}
	return rotated, nil
}

func scanHistory(r io.Reader, visit func(runEvent)) error {
	reader := bufio.NewReaderSize(r, eventLimit)
	for {
		line, err := reader.ReadSlice('\n')
		if err == io.EOF {
			return nil // A trailing fragment is uncommitted.
		}
		if err != nil {
			return err
		}
		var event runEvent
		if err := json.Unmarshal(line, &event); err != nil || !event.valid() {
			return errors.New("invalid usage history record")
		}
		visit(event)
	}
}
