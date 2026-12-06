//go:build darwin

package daemonruntime

import (
	"errors"

	"golang.org/x/sys/unix"
)

// ProcessCreateTimeMillis returns the process start time as Unix milliseconds.
func ProcessCreateTimeMillis(pid int) (int64, error) {
	if pid <= 0 {
		return 0, errors.New("invalid pid")
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, err
	}
	tv := kp.Proc.P_starttime
	return int64(tv.Sec)*1000 + int64(tv.Usec)/1000, nil
}

// ProcessNameAndPPID returns the process short name and parent PID.
func ProcessNameAndPPID(pid int) (string, int, error) {
	if pid <= 0 {
		return "", 0, errors.New("invalid pid")
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", 0, err
	}
	comm := make([]byte, 0, len(kp.Proc.P_comm))
	for _, c := range kp.Proc.P_comm {
		if c == 0 {
			break
		}
		comm = append(comm, byte(c))
	}
	return string(comm), int(kp.Eproc.Ppid), nil
}
