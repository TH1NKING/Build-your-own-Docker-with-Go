package artifactstore

import (
	"context"
	"errors"
	"io"
	"os"
	"regexp"
	"syscall"
	"time"
)

// Each new upload holds a shared lock on its own directory descriptor from before
// staging through unlink. A process exit releases that lock automatically.
func holdUpload(ctx context.Context, dir *os.File) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(dir.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			return ctx.Err()
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		// Only recovery takes an exclusive lock. Do not tie up a thread
		// in flock past the caller's deadline while it scans the directory.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func syncDirectory(dir *os.File) error { return dir.Sync() }

var stagingName = regexp.MustCompile(`^\.artifact-put-[A-Z2-7]{26,}$`)

// OpenLocal sweeps all abandoned staging names. A retry or delete only
// needs to reclaim extra links to its own record left after publication.
// A live upload defers recovery until the next uncontended attempt.
func recoverStaging(ctx context.Context, root *os.Root, record os.FileInfo) error {
	if record != nil && record.Sys().(*syscall.Stat_t).Nlink <= 1 {
		return nil
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0022 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return os.ErrPermission
	}
	err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil
	}
	if err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := dir.Readdirnames(128)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		for _, name := range names {
			if !stagingName.MatchString(name) {
				continue
			}
			info, err := root.Lstat(name)
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() && (record == nil || os.SameFile(record, info)) {
				if err := root.Remove(name); err != nil {
					return err
				}
			}
		}
	}
}
