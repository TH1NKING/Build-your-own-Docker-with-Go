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
	"path/filepath"
	"regexp"
	"strings"
)

type Local struct{ root *os.Root }

// OpenLocal opens an existing, private directory owned by the Control Plane.
func OpenLocal(dir string) (*Local, error) {
	if dir == "" {
		return nil, fs.ErrInvalid
	}
	dir = trimRootSuffix(dir)
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fs.ErrInvalid
	}
	// Cleaning a parent symlink followed by ".." can select a different
	// directory. Reject ambiguity before opening or sweeping either one.
	clean := filepath.Clean(dir)
	if clean != dir {
		normalized, err := os.Lstat(clean)
		if err != nil {
			return nil, err
		}
		if !os.SameFile(normalized, info) {
			return nil, fs.ErrInvalid
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if err := recoverStaging(context.Background(), root, nil); err != nil {
		root.Close()
		return nil, err
	}
	return &Local{root: root}, nil
}

// Make Lstat see the last component even for "link/" and "link/.".
// Preserve ".." and the volume root so the OS resolves the original path.
func trimRootSuffix(dir string) string {
	for {
		parent, base := filepath.Split(dir)
		if (base != "" && base != ".") || len(parent) <= len(filepath.VolumeName(dir))+1 {
			return dir
		}
		dir = parent[:len(parent)-1]
	}
}

func (s *Local) Close() error { return s.root.Close() }

func (s *Local) Stat(ctx context.Context, key Key) (Metadata, error) {
	name, err := key.name(ctx)
	if err != nil {
		return Metadata{}, err
	}
	meta, _, err := s.statRecord(ctx, name)
	return meta, err
}

func (s *Local) statRecord(ctx context.Context, name string) (Metadata, os.FileInfo, error) {
	info, err := s.recordInfo(name)
	if err != nil {
		return Metadata{}, nil, err
	}
	r, meta, err := s.openRegular(ctx, name)
	if err != nil {
		return Metadata{}, nil, err
	}
	return meta, info, r.Close()
}

func (s *Local) Delete(ctx context.Context, key Key) error {
	name, err := key.name(ctx)
	if err != nil {
		return err
	}
	info, err := s.recordInfo(name)
	if err == nil {
		if err := recoverStaging(ctx, s.root, info); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err = s.root.Remove(name)
	}
	// A previous unlink may have succeeded while its directory sync failed.
	// Even an absent key needs the persistence barrier on retry.
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dir, err := s.root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return syncDirectory(dir)
}

// Never follow a local object alias or unlink a substituted directory.
func (s *Local) recordInfo(name string) (os.FileInfo, error) {
	info, err := s.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrIntegrity
	}
	return info, nil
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

// Bind the record to its key so a different object's otherwise valid file
// cannot be substituted. Both digests and the payload publish together.
type header struct {
	KeyHash [sha256.Size]byte
	Size    int64
	Digest  [sha256.Size]byte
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

func (s *Local) Put(ctx context.Context, key Key, want Metadata, src io.Reader) (err error) {
	name, err := key.name(ctx)
	if err != nil {
		return err
	}
	h := header{KeyHash: sha256.Sum256([]byte(name)), Size: want.Size}
	if src == nil || want.Size < 0 || want.Size > math.MaxInt64-int64(binary.Size(h)) ||
		len(want.SHA256) != sha256.Size*2 || strings.ToLower(want.SHA256) != want.SHA256 {
		return fs.ErrInvalid
	}
	if _, err := hex.Decode(h.Digest[:], []byte(want.SHA256)); err != nil {
		return fs.ErrInvalid
	}
	dir, err := s.root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	// An already published object can satisfy a retry even on a full volume.
	// Verify both streams. The existing file is our snapshot for this Put,
	// just as an Open reader survives a concurrent Delete and key reuse.
	got, info, err := s.statRecord(ctx, name)
	if err == nil {
		if err := h.verify(ctx, src, io.Discard); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if got != want {
			return ErrConflict
		}
		if err := recoverStaging(ctx, s.root, info); err != nil {
			return err
		}
		return syncDirectory(dir)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := holdUpload(ctx, dir); err != nil {
		return err
	}
	tmp := ".artifact-put-" + rand.Text()
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	// Unlink only our own staging entry. If publication succeeded, sync
	// both directory changes before reporting success to the caller.
	defer func() {
		removeErr := s.root.Remove(tmp)
		if err == nil {
			err = syncDirectory(dir)
		}
		if removeErr != nil {
			err = errors.Join(err, removeErr)
		}
	}()
	if err := h.write(ctx, f, src); err != nil {
		return err
	}
	return s.publish(ctx, tmp, name, want)
}

func (h header) write(ctx context.Context, f *os.File, src io.Reader) (err error) {
	defer func() { err = errors.Join(err, f.Close()) }()
	// The creating process's umask can remove even the owner's read bit.
	if err := f.Chmod(0600); err != nil {
		return err
	}
	if err := binary.Write(f, binary.BigEndian, h); err != nil {
		return err
	}
	if err := h.verify(ctx, src, f); err != nil {
		return err
	}
	return f.Sync()
}

func (s *Local) publish(ctx context.Context, tmp, name string, want Metadata) error {
	// Link publishes without replacing a racing writer. Another handle
	// may delete the winner before we can compare its verified contents.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.root.Link(tmp, name); !errors.Is(err, fs.ErrExist) {
			return err
		}
		got, _, err := s.statRecord(ctx, name)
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
	if _, err := s.recordInfo(name); err != nil {
		return nil, Metadata{}, err
	}
	return s.openRegular(ctx, name)
}

func (s *Local) openRegular(ctx context.Context, name string) (io.ReadCloser, Metadata, error) {
	f, err := s.root.Open(name)
	if err != nil {
		return nil, Metadata{}, err
	}
	h, err := verifyFile(ctx, f, name)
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
func verifyFile(ctx context.Context, f *os.File, name string) (header, error) {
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
	if h.Size != info.Size()-size || h.KeyHash != sha256.Sum256([]byte(name)) {
		return h, ErrIntegrity
	}
	return h, h.verify(ctx, f, io.Discard)
}
