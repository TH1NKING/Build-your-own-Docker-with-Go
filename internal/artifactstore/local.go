package artifactstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"regexp"
	"strings"
)

type Local struct{ root *os.Root }

// OpenLocal opens an existing, private directory owned by the Control Plane.
func OpenLocal(dir string) (*Local, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Local{root: root}, nil
}

func (s *Local) Close() error { return s.root.Close() }

func (s *Local) Stat(ctx context.Context, key Key) (Metadata, error) {
	r, meta, err := s.Open(ctx, key)
	if err != nil {
		return Metadata{}, err
	}
	return meta, r.Close()
}

func (s *Local) Delete(ctx context.Context, key Key) error {
	name, err := key.name(ctx)
	if err != nil {
		return err
	}
	err = s.root.Remove(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

var identifier = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func (k Key) name(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if (k.Namespace != Attachment && k.Namespace != RunArtifact) || !identifier.MatchString(k.ScopeID) || !identifier.MatchString(k.ID) {
		return "", fs.ErrInvalid
	}
	return string(k.Namespace) + "." + k.ScopeID + "." + k.ID, nil
}

// Size, raw SHA-256 and payload share one file and one publication point.
type header struct {
	Size   int64
	Digest [sha256.Size]byte
}

type contextReader struct {
	ctx context.Context
	src io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

func (h header) verify(ctx context.Context, src io.Reader, dst io.Writer) error {
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(contextReader{ctx, src}, h.Size+1))
	if err != nil {
		return err
	}
	if n != h.Size || !bytes.Equal(hash.Sum(nil), h.Digest[:]) {
		return ErrIntegrity
	}
	return nil
}

func (s *Local) Put(ctx context.Context, key Key, want Metadata, src io.Reader) error {
	name, err := key.name(ctx)
	if err != nil {
		return err
	}
	h := header{Size: want.Size}
	if src == nil || want.Size < 0 || want.Size > math.MaxInt64-int64(binary.Size(h)) ||
		len(want.SHA256) != sha256.Size*2 || strings.ToLower(want.SHA256) != want.SHA256 {
		return fs.ErrInvalid
	}
	if _, err := hex.Decode(h.Digest[:], []byte(want.SHA256)); err != nil {
		return fs.ErrInvalid
	}
	tmp := ".put-" + rand.Text()
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer s.root.Remove(tmp)
	defer f.Close()
	if err := binary.Write(f, binary.BigEndian, h); err != nil {
		return err
	}
	if err := h.verify(ctx, src, f); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// Link publishes without replacing a racing writer. Another handle
	// may delete the winner before we can compare its verified contents.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.root.Link(tmp, name); !errors.Is(err, fs.ErrExist) {
			return err
		}
		got, err := s.Stat(ctx, key)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if got != want {
			return ErrConflict
		}
		return nil
	}
}

func (s *Local) Open(ctx context.Context, key Key) (io.ReadCloser, Metadata, error) {
	name, err := key.name(ctx)
	if err != nil {
		return nil, Metadata{}, err
	}
	f, err := s.root.Open(name)
	if err != nil {
		return nil, Metadata{}, err
	}
	h, err := verifyFile(ctx, f)
	if err != nil {
		f.Close()
		return nil, Metadata{}, err
	}
	body := io.NewSectionReader(f, int64(binary.Size(h)), h.Size)
	return struct {
		io.Reader
		io.Closer
	}{contextReader{ctx, body}, f}, Metadata{Size: h.Size, SHA256: hex.EncodeToString(h.Digest[:])}, nil
}

// Verify before handing out a reader, using the same open descriptor for
// the subsequent read even if the key is deleted or published again.
func verifyFile(ctx context.Context, f *os.File) (header, error) {
	var h header
	info, err := f.Stat()
	if err != nil {
		return h, err
	}
	size := int64(binary.Size(h))
	if info.Size() < size {
		return h, ErrIntegrity
	}
	if err := binary.Read(f, binary.BigEndian, &h); err != nil {
		return h, err
	}
	if h.Size != info.Size()-size {
		return h, ErrIntegrity
	}
	return h, h.verify(ctx, f, io.Discard)
}
