//go:build !unix

package credentialfile

import "os"

// CheckRootExposure does nothing: elsewhere safefileio.OpenSecretFile already
// requires a private file.
func CheckRootExposure(*os.File, string) error { return nil }
