//go:build linux

package runtimelab

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestChildStatus(t *testing.T) {
	for _, test := range []struct {
		command string
		want    int
	}{
		{"exit 0", 0},
		{"exit 7", 7},
		{"kill -TERM $$", 143},
	} {
		status, err := childStatus(exec.Command("/bin/sh", "-c", test.command).Run())
		if err != nil || status != test.want {
			t.Fatalf("%q: got %d, %v, want %d", test.command, status, err, test.want)
		}
	}
	waitErr := errors.New("wait failed")
	if status, err := childStatus(waitErr); status != 1 || !errors.Is(err, waitErr) {
		t.Fatalf("lost wait error: %d, %v", status, err)
	}
}

func TestFailedSetupRollsBackNewDirectoryDespiteCleanupError(t *testing.T) {
	root := t.TempDir()
	_, dir, err := allocateContainerDirectory(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, subdir := range []string{"upper", "work/work", "merged"} {
		if err := os.MkdirAll(filepath.Join(dir, subdir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// An ordinary non-empty directory models a cgroup that refuses rmdir.
	busy := t.TempDir()
	sentinel := filepath.Join(busy, "keep")
	if err := os.WriteFile(sentinel, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	resources := runResources{rollbackDir: dir, cgroupDir: busy}
	if err := resources.cleanup(); err == nil || !strings.Contains(err.Error(), busy) {
		t.Fatalf("missing cgroup cleanup error: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("removed unrelated cgroup contents: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("new container survived setup failure: %v", err)
	}
}

func TestUnmountFailurePreservesContainerDirectory(t *testing.T) {
	dir := t.TempDir()
	// A nonexistent target deterministically fails without a privileged mount.
	target := filepath.Join(dir, "missing")
	resources := runResources{rollbackDir: dir, mergedDir: target}
	if err := resources.cleanup(); err == nil || !strings.Contains(err.Error(), target) {
		t.Fatalf("missing unmount failure: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("container removed after failed unmount: %v", err)
	}
}
