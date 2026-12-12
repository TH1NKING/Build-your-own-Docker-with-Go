//go:build !linux

package artifactstore

import "os"

// Only the Linux adapter coordinates crash cleanup with directory flock.
// Other platforms still sync the file and atomically link the complete object.
func holdUpload(*os.File) error     { return nil }
func syncDirectory(*os.File) error  { return nil }
func recoverStaging(*os.Root) error { return nil }
