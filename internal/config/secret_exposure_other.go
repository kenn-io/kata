//go:build !unix

package config

import "os"

// Elsewhere safefileio.OpenSecretFile already requires a private file.
func checkRootSecretExposure(*os.File, string) error { return nil }
