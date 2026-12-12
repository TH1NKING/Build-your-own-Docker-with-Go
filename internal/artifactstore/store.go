// Package artifactstore stores immutable Attachments and Run Artifacts for
// trusted Control Plane callers. A key is independent of any display filename.
package artifactstore

import (
	"context"
	"errors"
	"io"
)

var (
	// ErrIntegrity indicates that either the source or a stored record failed verification.
	ErrIntegrity = errors.New("artifact integrity check failed")
	// ErrConflict means a different, valid object already owns the key.
	ErrConflict = errors.New("artifact key already has different content")
)

type Namespace string

const (
	Attachment  Namespace = "attachment"
	RunArtifact Namespace = "run-artifact"
)

// ScopeID is the Conversation ID for an Attachment and the Agent Run ID
// for a Run Artifact. The caller owns authorization and retention decisions.
type Key struct {
	Namespace Namespace
	ScopeID   string
	ID        string
}

type Metadata struct {
	Size   int64
	SHA256 string // lowercase hexadecimal
}

// Store is safe for concurrent use. IDs use 1–64 lowercase ASCII letters,
// digits, underscores or hyphens, starting with a letter or digit.
// Use errors.Is for fs.ErrInvalid, fs.ErrNotExist and the errors above.
type Store interface {
	// Put verifies the complete input, including retries. It never replaces
	// an existing object. The caller retains ownership of src.
	Put(ctx context.Context, key Key, want Metadata, src io.Reader) error
	// Open verifies the object before returning a reader. The caller must
	// close the reader and keep ctx alive until done reading.
	Open(ctx context.Context, key Key) (io.ReadCloser, Metadata, error)
	// Stat returns verified metadata. It can require reading the whole object.
	Stat(ctx context.Context, key Key) (Metadata, error)
	// Delete succeeds if the object is already absent.
	Delete(ctx context.Context, key Key) error
}
