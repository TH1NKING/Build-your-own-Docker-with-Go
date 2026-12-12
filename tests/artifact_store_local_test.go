package workspace_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/artifactstore"
)

func TestArtifactStoreRejectsSubstitutedFiles(t *testing.T) {
	key := artifactstore.Key{Namespace: artifactstore.Attachment, ScopeID: "conversation-a", ID: "data"}
	meta := artifactstore.Metadata{Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))}
	kinds := []string{"directory", "other-key"}
	if runtime.GOOS != "windows" {
		kinds = append(kinds, "symlink", "dangling")
	}
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			dir := privateArtifactDirectory(t)
			s := openArtifactDirectory(t, dir)
			if err := s.Put(t.Context(), key, meta, strings.NewReader("abc")); err != nil {
				t.Fatal(err)
			}
			name := singleStoredFile(t, dir)
			switch kind {
			case "other-key":
				other := key
				other.ScopeID = "conversation-b"
				if err := s.Delete(t.Context(), key); err != nil {
					t.Fatal(err)
				}
				if err := s.Put(t.Context(), other, meta, strings.NewReader("abc")); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(singleStoredFile(t, dir), name); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Remove(name); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(name, 0700); err != nil {
					t.Fatal(err)
				}
			case "symlink", "dangling":
				target := filepath.Join(dir, "target")
				if err := os.Rename(name, target); err != nil {
					t.Fatal(err)
				}
				if kind == "dangling" {
					target += ".missing"
				}
				if err := os.Symlink(filepath.Base(target), name); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.Stat(t.Context(), key); !errors.Is(err, artifactstore.ErrIntegrity) {
				t.Errorf("unexpected stat result: %v", err)
			}
			ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
			defer stop()
			if err := s.Put(ctx, key, meta, strings.NewReader("abc")); !errors.Is(err, artifactstore.ErrIntegrity) {
				t.Errorf("publishing over %s: %v", kind, err)
			}
			if kind != "other-key" {
				if err := s.Delete(t.Context(), key); !errors.Is(err, artifactstore.ErrIntegrity) {
					t.Errorf("removed a %s: %v", kind, err)
				}
			}
		})
	}
}

// Only the local fault tests touch storage directly. Locate the sole object
// in a private fixture without deriving its filename from an internal key.
func singleStoredFile(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected one published file: %d entries, %v", len(entries), err)
	}
	return filepath.Join(dir, entries[0].Name())
}

func TestArtifactStoreEarlierUploadCannotReplaceWinner(t *testing.T) {
	dir := privateArtifactDirectory(t)
	first := openArtifactDirectory(t, dir)
	second := openArtifactDirectory(t, dir)
	key := artifactstore.Key{Namespace: artifactstore.Attachment, ScopeID: "a", ID: "contended"}
	abc := artifactstore.Metadata{Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}
	empty := artifactstore.Metadata{SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}
	// Publish another payload between the first writer's last byte and EOF.
	input := io.MultiReader(strings.NewReader("abc"), artifactInput(func([]byte) (int, error) {
		assertMissing(t, second, key)
		if err := second.Put(t.Context(), key, empty, strings.NewReader("")); err != nil {
			t.Fatal(err)
		}
		return 0, io.EOF
	}))
	if err := first.Put(t.Context(), key, abc, input); !errors.Is(err, artifactstore.ErrConflict) {
		t.Fatalf("earlier upload: %v", err)
	}
	assertArtifact(t, first, key, empty, "")
	singleStoredFile(t, dir)
}

func TestArtifactStoreRetryDuringKeyReuse(t *testing.T) {
	dir := privateArtifactDirectory(t)
	first := openArtifactDirectory(t, dir)
	second := openArtifactDirectory(t, dir)
	key := artifactstore.Key{Namespace: artifactstore.Attachment, ScopeID: "a", ID: "reuse"}
	abc := artifactstore.Metadata{Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}
	empty := artifactstore.Metadata{SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}
	if err := first.Put(t.Context(), key, abc, strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	// A retry can use the verified original without staging a second copy.
	// Reuse the key while the retry is still waiting for EOF.
	input := io.MultiReader(strings.NewReader("abc"), artifactInput(func([]byte) (int, error) {
		singleStoredFile(t, dir)
		if err := second.Delete(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		if err := second.Put(t.Context(), key, empty, strings.NewReader("")); err != nil {
			t.Fatal(err)
		}
		return 0, io.EOF
	}))
	if err := first.Put(t.Context(), key, abc, input); err != nil {
		t.Fatal(err)
	}
	assertArtifact(t, first, key, empty, "")
	singleStoredFile(t, dir)
}

func TestArtifactStoreDetectsDamagedObject(t *testing.T) {
	const data = "a complete binary payload\x00\xff"
	meta := artifactstore.Metadata{Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
	key := artifactstore.Key{Namespace: artifactstore.RunArtifact, ScopeID: "run-a", ID: "output"}
	for _, fault := range []string{"same-size", "short-header", "truncated", "extended"} {
		t.Run(fault, func(t *testing.T) {
			dir := privateArtifactDirectory(t)
			s, err := artifactstore.OpenLocal(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Put(t.Context(), key, meta, strings.NewReader(data)); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			name := singleStoredFile(t, dir)
			raw, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "same-size":
				raw[len(raw)-1] ^= 1
			case "short-header":
				raw = raw[:1]
			case "truncated":
				raw = raw[:len(raw)-1]
			case "extended":
				raw = append(raw, 1)
			}
			if err := os.WriteFile(name, raw, 0600); err != nil {
				t.Fatal(err)
			}
			reopened := openArtifactDirectory(t, dir)
			r, _, err := reopened.Open(t.Context(), key)
			if r != nil {
				r.Close()
				t.Error("returned a reader for a damaged object")
			}
			if !errors.Is(err, artifactstore.ErrIntegrity) {
				t.Errorf("open: %v", err)
			}
			if _, err := reopened.Stat(t.Context(), key); !errors.Is(err, artifactstore.ErrIntegrity) {
				t.Errorf("stat: %v", err)
			}
			if err := reopened.Put(t.Context(), key, meta, strings.NewReader(data)); !errors.Is(err, artifactstore.ErrIntegrity) {
				t.Errorf("retry concealed corruption: %v", err)
			}
			if err := reopened.Delete(t.Context(), key); err != nil {
				t.Fatal(err)
			}
			assertMissing(t, reopened, key)
		})
	}
}
