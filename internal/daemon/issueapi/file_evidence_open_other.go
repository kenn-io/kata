//go:build !unix

package issueapi

import (
	"os"
)

func openLocalFile(root *os.Root, name string) (*os.File, error) { return root.Open(name) }

func isInvalidLocalFileErr(error) bool { return false }
