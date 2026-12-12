package workspace_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/artifactstore"
)

// The child blocks inside the source's second Read. At that point the first
// chunk has been consumed by the store, but the upload cannot have completed.
func TestArtifactStoreWriterProcess(t *testing.T) {
	const childDir = "T16_ARTIFACTSTORE_TEST_CHILD"
	key := artifactstore.Key{Namespace: artifactstore.RunArtifact, ScopeID: "run", ID: "partial"}
	meta := artifactstore.Metadata{Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}
	if dir := os.Getenv(childDir); dir != "" {
		store := openArtifactDirectory(t, dir)
		src := io.MultiReader(strings.NewReader("a"), artifactInput(func(p []byte) (int, error) {
			io.WriteString(os.Stdout, "writing\n")
			return os.Stdin.Read(p)
		}))
		if err := store.Put(t.Context(), key, meta, src); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, mode := range []string{"finish", "kill"} {
		t.Run(mode, func(t *testing.T) {
			dir := privateArtifactDirectory(t)
			path, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, path, "-test.run=^TestArtifactStoreWriterProcess$")
			cmd.Env = append(os.Environ(), childDir+"="+dir)
			cmd.Stderr = os.Stderr
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := false
			defer func() {
				if !waited {
					cancel()
					_ = cmd.Wait()
				}
			}()
			if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "writing\n" {
				t.Fatalf("start: %q, %v", line, err)
			}
			// Reopening must neither expose partial bytes nor remove a live upload.
			observer := openArtifactDirectory(t, dir)
			assertMissing(t, observer, key)
			if runtime.GOOS == "linux" {
				partial, err := os.ReadFile(singleStoredFile(t, dir))
				if err != nil || !bytes.HasSuffix(partial, []byte("a")) {
					t.Fatalf("first chunk missing from live upload: %v", err)
				}
			}
			if mode == "kill" {
				if err := cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := io.WriteString(in, "bc"); err != nil {
					t.Fatal(err)
				}
			}
			in.Close()
			err = cmd.Wait()
			waited = true
			if ctx.Err() != nil || (mode == "finish" && err != nil) || (mode == "kill" && err == nil) {
				t.Fatalf("writer %s: %v, %v", mode, err, ctx.Err())
			}
			if mode == "kill" && runtime.GOOS == "linux" {
				if status := cmd.ProcessState.Sys().(syscall.WaitStatus); status.Signal() != syscall.SIGKILL {
					t.Fatalf("expected SIGKILL, got %v", cmd.ProcessState)
				}
			}
			next := openArtifactDirectory(t, dir)
			if mode == "kill" {
				assertMissing(t, next, key)
				if err := next.Put(t.Context(), key, meta, strings.NewReader("abc")); err != nil {
					t.Fatal(err)
				}
			}
			assertArtifact(t, next, key, meta, "abc")
			if runtime.GOOS == "linux" {
				singleStoredFile(t, dir)
			}
		})
	}
}

func TestArtifactStoreFailedWriteCleansStaging(t *testing.T) {
	dir := privateArtifactDirectory(t)
	s := openArtifactDirectory(t, dir)
	k := artifactstore.Key{Namespace: artifactstore.Attachment, ScopeID: "one", ID: "failed"}
	m := artifactstore.Metadata{Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}
	failure := errors.New("source failed")
	src := io.MultiReader(strings.NewReader("ab"), artifactInput(func([]byte) (int, error) { return 0, failure }))
	if err := s.Put(t.Context(), k, m, src); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed write left staging entries: %v %v", entries, err)
	}
}
