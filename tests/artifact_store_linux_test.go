//go:build linux

package workspace_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/artifactstore"
)

func TestArtifactStoreOpenReaderSurvivesDeleteAndReuse(t *testing.T) {
	dir := privateArtifactDirectory(t)
	first := openArtifactDirectory(t, dir)
	second := openArtifactDirectory(t, dir)
	key := artifactstore.Key{Namespace: artifactstore.Attachment, ScopeID: "a", ID: "file"}
	abc := artifactstore.Metadata{Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}
	empty := artifactstore.Metadata{SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}
	if err := first.Put(t.Context(), key, abc, strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	original, meta, err := second.Open(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	if err := first.Delete(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, second, key)
	if err := first.Put(t.Context(), key, empty, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	assertArtifact(t, second, key, empty, "")
	data, err := io.ReadAll(original)
	if err != nil || string(data) != "abc" || meta != abc {
		t.Fatalf("reader switched objects: %q, %+v, %v", data, meta, err)
	}
}

func TestArtifactStorePrivateDirectory(t *testing.T) {
	dir := t.TempDir()
	for _, mode := range []fs.FileMode{0777, 0770} {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		store, err := artifactstore.OpenLocal(dir)
		if store != nil {
			store.Close()
		}
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("accepted shared writable mode %o: %v", mode, err)
		}
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	if handle, err := artifactstore.OpenLocal(alias); err == nil {
		handle.Close()
		t.Error("accepted a symbolic link as the store root")
	}
	s := openArtifactDirectory(t, dir)
	key := artifactstore.Key{Namespace: artifactstore.RunArtifact, ScopeID: "run", ID: "file"}
	meta := artifactstore.Metadata{Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}
	if err := s.Put(t.Context(), key, meta, strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	name := singleStoredFile(t, dir)
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0077 != 0 {
		t.Fatalf("published file grants access to other accounts: %v", info.Mode())
	}
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(name, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(t.Context(), key); !errors.Is(err, artifactstore.ErrIntegrity) {
		t.Errorf("stat on a FIFO: %v", err)
	}
}

func TestArtifactStoreRootIdentity(t *testing.T) {
	parent := privateArtifactDirectory(t)
	for _, child := range []string{"release/v1", "release/store", "store"} {
		if err := os.MkdirAll(filepath.Join(parent, child), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("release/v1", filepath.Join(parent, "current")); err != nil {
		t.Fatal(err)
	}
	// The kernel follows current before '..'. Lexical cleaning selects the other store.
	other := filepath.Join(parent, "store")
	staged := filepath.Join(other, ".artifact-put-"+strings.Repeat("A", 26))
	if err := os.WriteFile(staged, []byte("reserved by another store"), 0600); err != nil {
		t.Fatal(err)
	}
	target := parent + "/current/../store"
	if s, err := artifactstore.OpenLocal(target); err == nil {
		s.Close()
		t.Error("accepted an ambiguous root")
	} else if !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("ambiguous root: %v", err)
	}
	if _, err := os.Stat(staged); err != nil {
		t.Errorf("swept staging files in the wrong directory: %v", err)
	}
	openArtifactDirectory(t, parent+"/release/v1/../store/")
	// Even when both spellings resolve to the same directory, the real
	// final component of the requested path must not be a symlink.
	if err := os.Mkdir(filepath.Join(parent, "alias"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../alias", filepath.Join(parent, "release", "alias")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/current", "/current/../alias"} {
		for _, suffix := range []string{"", "/", "/.", "/.//./"} {
			if s, err := artifactstore.OpenLocal(parent + path + suffix); err == nil {
				s.Close()
				t.Errorf("accepted final symlink in %q", path+suffix)
			}
		}
	}
}

func TestArtifactStoreOwnerAccess(t *testing.T) {
	// umask is process-wide. Apply it only in an isolated child.
	const child = "T16_TEST_OWNER_ACCESS"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestArtifactStoreOwnerAccess$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("umask child: %v\n%s", err, out)
		}
		return
	}
	dir := privateArtifactDirectory(t)
	s := openArtifactDirectory(t, dir)
	k := artifactstore.Key{Namespace: artifactstore.Attachment, ScopeID: "a", ID: "file"}
	m := artifactstore.Metadata{Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}
	mask := syscall.Umask(0477)
	err := s.Put(t.Context(), k, m, strings.NewReader("abc"))
	syscall.Umask(mask)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(singleStoredFile(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("owner mode %o", info.Mode().Perm())
	}
	assertArtifact(t, s, k, m, "abc")
}

func TestArtifactStoreCancelWaitingForRecovery(t *testing.T) {
	dir := privateArtifactDirectory(t)
	s := openArtifactDirectory(t, dir)
	lock, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	input := strings.NewReader("abc")
	k := artifactstore.Key{Namespace: artifactstore.RunArtifact, ScopeID: "run", ID: "object"}
	m := artifactstore.Metadata{Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}
	done := make(chan error, 1)
	go func() { done <- s.Put(ctx, k, m, input) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) || input.Len() != 3 {
			t.Errorf("blocked upload: %v, unread %d", err, input.Len())
		}
	case <-time.After(3 * time.Second):
		lock.Close()
		t.Fatalf("Put ignored deadline until recovery lock released: %v", <-done)
	}
	assertMissing(t, s, k)
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("staging entries: %v, %v", files, err)
	}
}

func TestArtifactStoreRetryKeepsOriginalFile(t *testing.T) {
	dir := privateArtifactDirectory(t)
	s := openArtifactDirectory(t, dir)
	key := artifactstore.Key{Namespace: artifactstore.Attachment, ScopeID: "a", ID: "original"}
	m := artifactstore.Metadata{Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}
	put := func() {
		t.Helper()
		if err := s.Put(t.Context(), key, m, strings.NewReader("abc")); err != nil {
			t.Fatal(err)
		}
	}
	put()
	name := singleStoredFile(t, dir)
	before, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate losing the writer after the final link but before cleanup.
	orphan := filepath.Join(dir, ".artifact-put-"+strings.Repeat("B", 26))
	if err := os.Link(name, orphan); err != nil {
		t.Fatal(err)
	}
	put()
	after, err := os.Stat(singleStoredFile(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Error("retry replaced the published file")
	}
	for range 8 {
		if got, err := s.Stat(t.Context(), key); err != nil || got != m {
			t.Fatalf("stat: %+v, %v", got, err)
		}
	}
	// Count only descriptors for our own record, not other testing activity.
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if path, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && path == name {
			t.Errorf("Stat or retry retained an open record descriptor %s", fd.Name())
		}
	}
	if err := os.Link(name, orphan); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, ".artifact-put-"+strings.Repeat("C", 26))
	if err := os.WriteFile(other, []byte("another upload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if got := singleStoredFile(t, dir); got != other {
		t.Fatalf("delete must only reclaim links to the deleted object, remaining entry: %s", got)
	}
}
