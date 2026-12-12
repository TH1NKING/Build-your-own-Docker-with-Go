//go:build linux && artifactstore_sync

package workspace_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/artifactstore"
)

// Opt in with -tags=artifactstore_sync on a Linux host with strace.
// Inject a real syscall error in our own child, without hooks in Local.
func TestArtifactStoreSync(t *testing.T) {
	const child = "T16_SYNC_CASE"
	if phase := os.Getenv(child); phase != "" {
		// strace counts calls per thread. Keep all three barriers on one.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		testArtifactSyncFailure(t, phase)
		return
	}
	for i, phase := range []string{"file", "publish", "delete"} {
		t.Run(phase, func(t *testing.T) {
			trace := filepath.Join(t.TempDir(), "fsync.log")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "strace", "-f", "-q", "-e", "trace=fsync",
				"-e", "inject=fsync:error=EIO:when="+strconv.Itoa(i+1), "-o", trace,
				os.Args[0], "-test.run=^TestArtifactStoreSync$")
			cmd.Env = append(os.Environ(), child+"="+phase)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child: %v\n%s", err, out)
			}
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			_, retry, injected := strings.Cut(string(data), "INJECTED")
			if !injected || !strings.Contains(retry, "fsync(") {
				t.Fatalf("expected a failed sync followed by another sync on retry:\n%s", data)
			}
		})
	}
}

func testArtifactSyncFailure(t *testing.T, phase string) {
	dir := privateArtifactDirectory(t)
	s := openArtifactDirectory(t, dir)
	key := artifactstore.Key{Namespace: artifactstore.Attachment, ScopeID: "a", ID: "sync"}
	m := artifactstore.Metadata{Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}
	op := func() error { return s.Put(t.Context(), key, m, strings.NewReader("abc")) }
	if phase == "delete" {
		if err := op(); err != nil {
			t.Fatal(err)
		}
		op = func() error { return s.Delete(t.Context(), key) }
	}
	if err := op(); !errors.Is(err, syscall.EIO) {
		t.Fatalf("%s sync failure: %v", phase, err)
	}
	if phase == "publish" {
		assertArtifact(t, s, key, m, "abc")
	} else {
		assertMissing(t, s, key)
	}
	if err := op(); err != nil {
		t.Fatalf("%s retry: %v", phase, err)
	}
	if phase == "delete" {
		assertMissing(t, s, key)
	} else {
		assertArtifact(t, s, key, m, "abc")
		singleStoredFile(t, dir)
	}
}
