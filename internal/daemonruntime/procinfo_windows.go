//go:build windows

package daemonruntime

import (
	"errors"
	"math"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ProcessCreateTimeMillis returns the process start time as Unix milliseconds.
func ProcessCreateTimeMillis(pid int) (int64, error) {
	if pid <= 0 || pid > math.MaxUint32 {
		return 0, errors.New("invalid pid")
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0, err
	}
	defer func() { _ = windows.CloseHandle(handle) }()

	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return 0, err
	}
	return creation.Nanoseconds() / int64(time.Millisecond), nil
}

// ProcessNameAndPPID returns the process executable name and parent PID.
func ProcessNameAndPPID(pid int) (string, int, error) {
	if pid <= 0 || pid > math.MaxUint32 {
		return "", 0, errors.New("invalid pid")
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snapshot, &entry); err != nil {
		return "", 0, err
	}
	target := uint32(pid)
	for {
		if entry.ProcessID == target {
			return windows.UTF16ToString(entry.ExeFile[:]), int(entry.ParentProcessID), nil
		}
		if err := windows.Process32Next(snapshot, &entry); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				return "", 0, errors.New("process not found")
			}
			return "", 0, err
		}
	}
}
