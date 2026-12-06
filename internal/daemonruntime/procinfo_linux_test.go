//go:build linux

package daemonruntime

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseLinuxProcStat_HandlesParensAndSpacesInComm(t *testing.T) {
	// Fields after ") ": state(3), ppid(4), pgrp(5)..num_threads(20), itrealvalue(21), starttime(22).
	stat := []byte("42 (my (weird) proc) S 17 42 42 0 -1 4194304 1 0 0 0 0 0 0 0 20 0 1 0 987654 12345 100\n")

	name, ppid, ticks, err := parseLinuxProcStat(stat)
	require.NoError(t, err)
	assert.Equal(t, "my (weird) proc", name)
	assert.Equal(t, 17, ppid)
	assert.Equal(t, uint64(987654), ticks)
}

func TestParseLinuxAuxvClkTck(t *testing.T) {
	buf64 := make([]byte, 48)
	binary.NativeEndian.PutUint64(buf64[0:8], 6)
	binary.NativeEndian.PutUint64(buf64[8:16], 4096)
	binary.NativeEndian.PutUint64(buf64[16:24], linuxATClkTck)
	binary.NativeEndian.PutUint64(buf64[24:32], 250)
	binary.NativeEndian.PutUint64(buf64[32:40], 0)
	binary.NativeEndian.PutUint64(buf64[40:48], 0)

	tck, ok := parseLinuxAuxvClkTck(buf64, 8)
	require.True(t, ok)
	assert.Equal(t, uint64(250), tck)

	buf32 := make([]byte, 16)
	binary.NativeEndian.PutUint32(buf32[0:4], linuxATClkTck)
	binary.NativeEndian.PutUint32(buf32[4:8], 128)
	tck, ok = parseLinuxAuxvClkTck(buf32, 4)
	require.True(t, ok)
	assert.Equal(t, uint64(128), tck)

	_, ok = parseLinuxAuxvClkTck(buf64[32:], 8)
	assert.False(t, ok)
}

func TestReadLinuxBootTimeSec_HandlesLongPrecedingLines(t *testing.T) {
	statPath := filepath.Join(t.TempDir(), "stat")
	longIntr := "intr " + strings.Repeat("0 ", 40000) + "0\n"
	require.Greater(t, len(longIntr), 64*1024)
	content := "cpu  1 2 3 4 5 6 7 8 9 10\n" + longIntr + "ctxt 12345\nbtime 1700000123\nprocesses 42\n"
	require.NoError(t, os.WriteFile(statPath, []byte(content), 0o600))

	btime, err := readLinuxBootTimeSec(statPath)
	require.NoError(t, err)
	assert.Equal(t, uint64(1700000123), btime)
}
