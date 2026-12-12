package workspace_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/artifactstore"
)

func TestArtifactStoreLocal(t *testing.T) {
	artifactStoreContract(t, func(t *testing.T) artifactstore.Store {
		return openArtifactDirectory(t, privateArtifactDirectory(t))
	})
}

type artifactInput func([]byte) (int, error)

func (read artifactInput) Read(p []byte) (int, error) { return read(p) }

func privateArtifactDirectory(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func openArtifactDirectory(t *testing.T, dir string) *artifactstore.Local {
	t.Helper()
	store, err := artifactstore.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

// The same observable guarantees apply to every adapter. Each subtest
// receives an isolated store and never looks up the provider's internal names.
func artifactStoreContract(t *testing.T, create func(*testing.T) artifactstore.Store) {
	key := artifactstore.Key{Namespace: artifactstore.Attachment, ScopeID: "conversation-1", ID: "object_1"}
	// Standard SHA-256 test vector.
	abc := artifactstore.Metadata{Size: 3, SHA256: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}
	empty := artifactstore.Metadata{Size: 0, SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}
	t.Run("length_independent_of_digest", func(t *testing.T) {
		s := create(t)
		wrong := abc
		wrong.Size++
		if err := s.Put(t.Context(), key, wrong, strings.NewReader("abc")); !errors.Is(err, artifactstore.ErrIntegrity) {
			t.Fatalf("correct digest but wrong length: %v", err)
		}
		assertMissing(t, s, key)
	})
	t.Run("last_read", func(t *testing.T) {
		s := create(t)
		for _, existing := range []bool{false, true} {
			if existing {
				if err := s.Put(t.Context(), key, abc, strings.NewReader("abc")); err != nil {
					t.Fatal(err)
				}
			}
			failure := errors.New("final chunk failed")
			for _, expected := range []error{failure, context.Canceled} {
				ctx, cancel := context.WithCancel(t.Context())
				input := strings.NewReader("abc")
				src := artifactInput(func(p []byte) (int, error) {
					n, err := input.Read(p)
					if input.Len() != 0 || err != nil {
						return n, err
					}
					if expected == context.Canceled {
						cancel()
						return n, io.EOF
					}
					return n, failure
				})
				err := s.Put(ctx, key, abc, src)
				cancel()
				if !errors.Is(err, expected) {
					t.Errorf("existing=%t: got %v, want %v", existing, err, expected)
				}
				if existing {
					assertArtifact(t, s, key, abc, "abc")
				} else {
					assertMissing(t, s, key)
				}
			}
		}
	})
	t.Run("independent_run_and_object_ids", func(t *testing.T) {
		s := create(t)
		long := strings.Repeat("a", 64)
		a := artifactstore.Key{Namespace: artifactstore.RunArtifact, ScopeID: long, ID: long}
		b, c := a, a
		b.ScopeID = "b"
		c.ID = "0"
		for _, k := range []artifactstore.Key{a, b, c} {
			if err := s.Put(t.Context(), k, abc, strings.NewReader("abc")); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Delete(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		assertMissing(t, s, a)
		assertArtifact(t, s, b, abc, "abc")
		assertArtifact(t, s, c, abc, "abc")
	})
	t.Run("competing_puts", func(t *testing.T) {
		s := create(t)
		const writers = 12
		start := make(chan struct{})
		outcomes := make([]error, writers)
		var wg sync.WaitGroup
		for i := range writers {
			wg.Go(func() {
				<-start
				if i%2 == 0 {
					outcomes[i] = s.Put(t.Context(), key, abc, strings.NewReader("abc"))
				} else {
					outcomes[i] = s.Put(t.Context(), key, empty, strings.NewReader(""))
				}
			})
		}
		close(start)
		wg.Wait()
		got, err := s.Stat(t.Context(), key)
		if err != nil || (got != abc && got != empty) {
			t.Fatalf("neither submitted object won: %+v, %v", got, err)
		}
		for i, err := range outcomes {
			won := (i%2 == 0) == (got == abc)
			if (won && err != nil) || (!won && !errors.Is(err, artifactstore.ErrConflict)) {
				t.Errorf("writer %d: %v, winning content=%t", i, err, won)
			}
		}
		if got == abc {
			assertArtifact(t, s, key, abc, "abc")
		} else {
			assertArtifact(t, s, key, empty, "")
		}
	})
	t.Run("binary_across_chunks", func(t *testing.T) {
		data := bytes.Repeat([]byte{0, 255, 128, 42, 10}, 30001)
		meta := artifactstore.Metadata{Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
		s := create(t)
		if err := s.Put(t.Context(), key, meta, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		assertArtifact(t, s, key, meta, string(data))
	})
	t.Run("stream_failure_after_declared_bytes", func(t *testing.T) {
		s := create(t)
		failure := errors.New("source disconnected")
		// All advertised bytes arrived. The source has not confirmed EOF.
		src, w := io.Pipe()
		timeout := time.AfterFunc(10*time.Second, func() { w.CloseWithError(context.DeadlineExceeded) })
		defer timeout.Stop()
		defer src.Close()
		defer w.Close()
		done := make(chan error, 1)
		go func() { defer src.Close(); done <- s.Put(t.Context(), key, abc, src) }()
		if _, err := io.WriteString(w, "abc"); err != nil {
			t.Fatal(err)
		}
		assertMissing(t, s, key)
		w.CloseWithError(failure)
		if err := <-done; !errors.Is(err, failure) {
			t.Errorf("lost source error: %v", err)
		}
		assertMissing(t, s, key)
		if err := s.Put(t.Context(), key, abc, strings.NewReader("abc")); err != nil {
			t.Fatal(err)
		}
		assertArtifact(t, s, key, abc, "abc")
	})
	t.Run("separate_lifetimes", func(t *testing.T) {
		s := create(t)
		temporary := key
		temporary.Namespace = artifactstore.RunArtifact
		other := key
		other.ScopeID = "conversation-2"
		for _, k := range []artifactstore.Key{temporary, key} {
			if err := s.Put(t.Context(), k, abc, strings.NewReader("abc")); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Put(t.Context(), other, empty, strings.NewReader("")); err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(t.Context(), temporary); err != nil {
			t.Fatal(err)
		}
		assertMissing(t, s, temporary)
		assertArtifact(t, s, key, abc, "abc")
		assertArtifact(t, s, other, empty, "")
	})
	t.Run("cancel_between_chunks", func(t *testing.T) {
		s := create(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		input := artifactInput(func(p []byte) (int, error) {
			if ctx.Err() != nil {
				return 0, errors.New("read from the source after cancellation")
			}
			cancel()
			return copy(p, "a"), nil
		})
		if err := s.Put(ctx, key, abc, input); !errors.Is(err, context.Canceled) {
			t.Errorf("interrupted write: %v", err)
		}
		assertMissing(t, s, key)
		if err := s.Put(t.Context(), key, abc, strings.NewReader("abc")); err != nil {
			t.Fatal(err)
		}
		readCtx, stop := context.WithCancel(t.Context())
		r, _, err := s.Open(readCtx, key)
		stop()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if n, err := r.Read(make([]byte, 3)); n != 0 || !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled read returned %d bytes, %v", n, err)
		}
	})
	t.Run("cancellation_never_publishes_or_deletes", func(t *testing.T) {
		s := create(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		unused := strings.NewReader("abc")
		if err := s.Put(ctx, key, abc, unused); !errors.Is(err, context.Canceled) || unused.Len() != 3 {
			t.Errorf("cancelled put: %v (%d unread)", err, unused.Len())
		}
		assertMissing(t, s, key)
		if err := s.Put(t.Context(), key, abc, strings.NewReader("abc")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Stat(ctx, key); !errors.Is(err, context.Canceled) {
			t.Errorf("stat: %v", err)
		}
		r, _, err := s.Open(ctx, key)
		if r != nil {
			r.Close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("open: %v", err)
		}
		if err := s.Delete(ctx, key); !errors.Is(err, context.Canceled) {
			t.Errorf("delete: %v", err)
		}
		assertArtifact(t, s, key, abc, "abc")
	})
	t.Run("closed_key_space", func(t *testing.T) {
		s := create(t)
		invalid := []artifactstore.Key{{Namespace: "unknown", ScopeID: "run", ID: "file"}}
		for _, bad := range []string{"", "A", "-id", "a.b", "..", "a/b", "../../outside", "/tmp/file", `C:\temp\id`, "a\x00b", strings.Repeat("x", 65)} {
			k := key
			k.ScopeID = bad
			invalid = append(invalid, k)
			k = key
			k.ID = bad
			invalid = append(invalid, k)
		}
		for _, k := range invalid {
			src := strings.NewReader("abc")
			if err := s.Put(t.Context(), k, abc, src); !errors.Is(err, fs.ErrInvalid) || src.Len() != 3 {
				t.Errorf("invalid write %+v: %v", k, err)
			}
			r, _, err := s.Open(t.Context(), k)
			if r != nil {
				r.Close()
			}
			if !errors.Is(err, fs.ErrInvalid) {
				t.Errorf("invalid read %+v: %v", k, err)
			}
			if _, err := s.Stat(t.Context(), k); !errors.Is(err, fs.ErrInvalid) {
				t.Errorf("invalid stat %+v: %v", k, err)
			}
			if err := s.Delete(t.Context(), k); !errors.Is(err, fs.ErrInvalid) {
				t.Errorf("invalid delete %+v: %v", k, err)
			}
		}
	})
	t.Run("immutable_and_idempotent", func(t *testing.T) {
		s := create(t)
		for range 2 {
			if err := s.Put(t.Context(), key, abc, strings.NewReader("abc")); err != nil {
				t.Errorf("identical write: %v", err)
			}
		}
		if err := s.Put(t.Context(), key, abc, strings.NewReader("xyz")); !errors.Is(err, artifactstore.ErrIntegrity) {
			t.Errorf("wrong retry body: %v", err)
		}
		if err := s.Put(t.Context(), key, empty, strings.NewReader("")); !errors.Is(err, artifactstore.ErrConflict) {
			t.Errorf("replace: %v", err)
		}
		xyz := artifactstore.Metadata{Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("xyz")))}
		if err := s.Put(t.Context(), key, xyz, strings.NewReader("xyz")); !errors.Is(err, artifactstore.ErrConflict) {
			t.Errorf("same length, different valid digest: %v", err)
		}
		assertArtifact(t, s, key, abc, "abc")
	})
	t.Run("bad_metadata_rejected_before_read", func(t *testing.T) {
		s := create(t)
		for _, m := range []artifactstore.Metadata{
			{Size: -1, SHA256: abc.SHA256}, {Size: math.MaxInt64, SHA256: abc.SHA256},
			{Size: 3}, {Size: 3, SHA256: strings.ToUpper(abc.SHA256)},
			{Size: 3, SHA256: "zz" + abc.SHA256[2:]}, {Size: 3, SHA256: abc.SHA256 + "aa"},
		} {
			input := strings.NewReader("abc")
			err := s.Put(t.Context(), key, m, input)
			if !errors.Is(err, fs.ErrInvalid) || input.Len() != 3 {
				t.Errorf("invalid metadata %+v: %v, %d unread", m, err, input.Len())
			}
		}
		if err := s.Put(t.Context(), key, abc, nil); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("nil input: %v", err)
		}
		assertMissing(t, s, key)
	})
	t.Run("verify_before_publish", func(t *testing.T) {
		for _, body := range []string{"ab", "abcde", "abd"} {
			s := create(t)
			input := strings.NewReader(body)
			err := s.Put(t.Context(), key, abc, input)
			if !errors.Is(err, artifactstore.ErrIntegrity) {
				t.Errorf("put %q: %v, want integrity failure", body, err)
				continue
			}
			assertMissing(t, s, key)
			if body == "abcde" && input.Len() < 1 {
				t.Error("consumed more than the declared size plus one byte")
			}
			if err := s.Put(t.Context(), key, abc, strings.NewReader("abc")); err != nil {
				t.Fatalf("retry: %v", err)
			}
		}
	})
	t.Run("metadata_and_repeat_delete", func(t *testing.T) {
		s := create(t)
		assertMissing(t, s, key)
		if err := s.Put(t.Context(), key, abc, strings.NewReader("abc")); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Stat(t.Context(), key); err != nil || got != abc {
			t.Fatalf("stat = %+v, %v", got, err)
		}
		for range 2 {
			if err := s.Delete(t.Context(), key); err != nil {
				t.Fatal(err)
			}
			assertMissing(t, s, key)
		}
	})
	t.Run("round_trip", func(t *testing.T) {
		s := create(t)
		if err := s.Put(t.Context(), key, abc, strings.NewReader("abc")); err != nil {
			t.Fatal(err)
		}
		assertArtifact(t, s, key, abc, "abc")
	})
}

func assertArtifact(t *testing.T, s artifactstore.Store, key artifactstore.Key, want artifactstore.Metadata, body string) {
	t.Helper()
	reader, meta, err := s.Open(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	got, err := io.ReadAll(reader)
	if err != nil || string(got) != body || meta != want {
		t.Fatalf("read %d bytes, metadata %+v, error %v", len(got), meta, err)
	}
}

func assertMissing(t *testing.T, s artifactstore.Store, key artifactstore.Key) {
	t.Helper()
	if _, err := s.Stat(t.Context(), key); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing metadata: %v", err)
	}
	r, _, err := s.Open(t.Context(), key)
	if r != nil {
		r.Close()
		t.Fatal("missing object returned a reader")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing body: %v", err)
	}
}
