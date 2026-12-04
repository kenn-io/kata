//go:build !windows

package embedding

func platformDiskFull(error) bool { return false }
