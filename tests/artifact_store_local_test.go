package workspace_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/artifactstore"
)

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

func TestArtifactStoreDetectsDamagedObject(t *testing.T) {
	const data = "a complete binary payload\x00\xff"
	meta := artifactstore.Metadata{Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
	key := artifactstore.Key{Namespace: artifactstore.RunArtifact, ScopeID: "run-a", ID: "output"}
	for _, fault := range []string{"same-size", "short-header", "truncated", "extended"} {
		t.Run(fault, func(t *testing.T) {
			dir := t.TempDir()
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
