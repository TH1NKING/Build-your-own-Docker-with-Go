// Package artifactstore stores immutable Attachments and Run Artifacts for
// trusted Control Plane callers. A key is independent of any display filename.
package artifactstore

import (
	"context"
	"errors"
	"io"
)

var ErrIntegrity = errors.New("artifact size or SHA-256 mismatch")
var ErrConflict = errors.New("artifact key already has different content")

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

type Store interface {
	Put(ctx context.Context, key Key, want Metadata, src io.Reader) error
	Open(ctx context.Context, key Key) (io.ReadCloser, Metadata, error)
	Stat(ctx context.Context, key Key) (Metadata, error)
	Delete(ctx context.Context, key Key) error
}
