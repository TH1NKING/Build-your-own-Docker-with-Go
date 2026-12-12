package artifactstore

import (
	"errors"
	"io"
	"os"
	"regexp"
	"syscall"
)

// Each Put holds a shared lock on its own directory descriptor from before
// staging through unlink. A process exit releases that lock automatically.
func holdUpload(dir *os.File) error {
	return syscall.Flock(int(dir.Fd()), syscall.LOCK_SH)
}

func syncDirectory(dir *os.File) error { return dir.Sync() }

var stagingName = regexp.MustCompile(`^\.artifact-put-[A-Z2-7]{26,}$`)

// Sweep only private staging names when no upload is live. A concurrent
// opener or writer can defer recovery until the next OpenLocal.
func recoverStaging(root *os.Root) error {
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
			if info.Mode().IsRegular() {
				if err := root.Remove(name); err != nil {
					return err
				}
			}
		}
	}
}
