package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// SZOMB from <sys/proc.h>.
const processZombie = 5

func checkAccelerator() error {
	supported, err := unix.SysctlUint32("kern.hv_support")
	if err != nil {
		return fmt.Errorf("cannot query Hypervisor.framework support: %w", err)
	}
	if supported != 1 {
		return fmt.Errorf("the dev VM requires Hypervisor.framework, which this Mac does not support")
	}
	return nil
}

func processStartTime(pid int) (string, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", err
	}
	if int(info.Proc.P_pid) != pid || info.Proc.P_stat == processZombie {
		return "", fmt.Errorf("process %d has exited", pid)
	}
	start := info.Proc.P_starttime
	return fmt.Sprintf("%d.%06d", start.Sec, start.Usec), nil
}

// processCommand returns the executable path given to exec and the arguments
// of a process. kern.procargs2 holds argc, the executable path, NUL padding,
// then the arguments and the environment.
func processCommand(pid int) (string, []string, error) {
	data, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", nil, err
	}
	if len(data) < 4 {
		return "", nil, fmt.Errorf("invalid process arguments for %d", pid)
	}
	argc := int(binary.NativeEndian.Uint32(data[:4]))
	exe, rest, found := bytes.Cut(data[4:], []byte{0})
	if !found {
		return "", nil, fmt.Errorf("invalid process arguments for %d", pid)
	}
	rest = bytes.TrimLeft(rest, "\x00")
	args := make([]string, 0, argc)
	for range argc {
		arg, next, found := bytes.Cut(rest, []byte{0})
		if !found {
			return "", nil, fmt.Errorf("invalid process arguments for %d", pid)
		}
		args = append(args, string(arg))
		rest = next
	}
	return string(exe), args, nil
}

// signalChecked sends sig to pid when same still identifies the process. macOS
// has no process descriptors, so the PID may be reused between the check and
// the signal.
func signalChecked(pid int, same func() bool, sig unix.Signal) error {
	if !same() {
		return nil
	}
	if err := unix.Kill(pid, sig); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	return nil
}
