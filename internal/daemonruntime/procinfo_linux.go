//go:build linux

package daemonruntime

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"unsafe"
)

const (
	linuxATClkTck      = 17
	defaultLinuxClkTck = 100
)

type linuxClockBasis struct {
	bootTimeSec uint64
	clkTck      uint64
}

var readLinuxClockBasis = sync.OnceValues(func() (linuxClockBasis, error) {
	btime, err := readLinuxBootTimeSec("/proc/stat")
	if err != nil {
		return linuxClockBasis{}, err
	}
	return linuxClockBasis{
		bootTimeSec: btime,
		clkTck:      readLinuxClkTck("/proc/self/auxv"),
	}, nil
})

// ProcessCreateTimeMillis returns the process start time as Unix milliseconds.
func ProcessCreateTimeMillis(pid int) (int64, error) {
	if pid <= 0 {
		return 0, errors.New("invalid pid")
	}
	_, _, startTicks, err := readLinuxProcStat("/proc", pid)
	if err != nil {
		return 0, err
	}
	basis, err := readLinuxClockBasis()
	if err != nil {
		return 0, err
	}
	return int64(basis.bootTimeSec)*1000 + int64((startTicks*1000)/basis.clkTck), nil //nolint:gosec // G115: Unix epoch milliseconds fit comfortably in int64.
}

// ProcessNameAndPPID returns the process short name and parent PID.
func ProcessNameAndPPID(pid int) (string, int, error) {
	if pid <= 0 {
		return "", 0, errors.New("invalid pid")
	}
	name, ppid, _, err := readLinuxProcStat("/proc", pid)
	if err != nil {
		return "", 0, err
	}
	return name, ppid, nil
}

func readLinuxProcStat(procRoot string, pid int) (name string, ppid int, startTicks uint64, err error) {
	path := procRoot + "/" + strconv.Itoa(pid) + "/stat"
	data, err := os.ReadFile(path) //nolint:gosec // G304: procfs stat path for a validated positive PID.
	if err != nil {
		return "", 0, 0, err
	}
	return parseLinuxProcStat(data)
}

func parseLinuxProcStat(data []byte) (name string, ppid int, startTicks uint64, err error) {
	openIdx := bytes.IndexByte(data, '(')
	closeIdx := bytes.LastIndexByte(data, ')')
	if openIdx < 0 || closeIdx <= openIdx {
		return "", 0, 0, errors.New("malformed proc stat")
	}
	name = string(data[openIdx+1 : closeIdx])
	fields := bytes.Fields(data[closeIdx+1:])
	// Field 3 (state) is fields[0], field 4 (ppid) is fields[1], and field 22
	// (starttime in clock ticks since boot) is fields[19].
	if len(fields) <= 19 {
		return "", 0, 0, errors.New("truncated proc stat")
	}
	ppidVal, err := strconv.Atoi(string(fields[1]))
	if err != nil {
		return "", 0, 0, fmt.Errorf("parse ppid: %w", err)
	}
	ticks, err := strconv.ParseUint(string(fields[19]), 10, 64)
	if err != nil {
		return "", 0, 0, fmt.Errorf("parse starttime: %w", err)
	}
	return name, ppidVal, ticks, nil
}

func readLinuxBootTimeSec(statPath string) (uint64, error) {
	f, err := os.Open(statPath) //nolint:gosec // G304: fixed /proc/stat or test fixture path.
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()

	reader := bufio.NewReader(f)
	inContinuation := false
	for {
		line, err := reader.ReadSlice('\n')
		if !inContinuation && len(line) > 0 {
			if after, ok := bytes.CutPrefix(line, []byte("btime ")); ok {
				btime, parseErr := strconv.ParseUint(strings.TrimSpace(string(after)), 10, 64)
				if parseErr != nil {
					return 0, fmt.Errorf("parse btime: %w", parseErr)
				}
				return btime, nil
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			inContinuation = true
			continue
		}
		inContinuation = false
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	return 0, errors.New("btime missing from /proc/stat")
}

func readLinuxClkTck(auxvPath string) uint64 {
	data, err := os.ReadFile(auxvPath) //nolint:gosec // G304: fixed /proc/self/auxv or test fixture path.
	if err != nil {
		return defaultLinuxClkTck
	}
	if tck, ok := parseLinuxAuxvClkTck(data, int(unsafe.Sizeof(uintptr(0)))); ok {
		return tck
	}
	return defaultLinuxClkTck
}

func parseLinuxAuxvClkTck(data []byte, wordSize int) (uint64, bool) {
	if wordSize != 4 && wordSize != 8 {
		return 0, false
	}
	stride := wordSize * 2
	for i := 0; i+stride <= len(data); i += stride {
		var tag, val uint64
		if wordSize == 8 {
			tag = binary.NativeEndian.Uint64(data[i : i+8])
			val = binary.NativeEndian.Uint64(data[i+8 : i+16])
		} else {
			tag = uint64(binary.NativeEndian.Uint32(data[i : i+4]))
			val = uint64(binary.NativeEndian.Uint32(data[i+4 : i+8]))
		}
		if tag == 0 {
			break
		}
		if tag == linuxATClkTck && val > 0 {
			return val, true
		}
	}
	return 0, false
}
