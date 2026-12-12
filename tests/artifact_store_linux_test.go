//go:build linux

package workspace_test

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/artifactstore"
)

func TestArtifactStoreOpenReaderSurvivesDeleteAndReuse(t *testing.T) {
	dir := t.TempDir()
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
