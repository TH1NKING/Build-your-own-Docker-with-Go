//go:build !linux

package artifactstore

import (
	"context"
	"os"
)

// Only the Linux adapter coordinates crash cleanup with directory flock.
// Other platforms still sync the file and atomically link the complete object.
func holdUpload(ctx context.Context, _ *os.File) error            { return ctx.Err() }
func syncDirectory(*os.File) error                                { return nil }
func recoverStaging(context.Context, *os.Root, os.FileInfo) error { return nil }
