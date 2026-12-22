package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func checkAccelerator() error {
	if err := unix.Access("/dev/kvm", unix.R_OK|unix.W_OK); err != nil {
		return fmt.Errorf("the dev VM requires read/write access to /dev/kvm: %w", err)
	}
	return nil
}

func processStartTime(pid int) (string, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", err
	}
	// The executable name in parentheses may itself contain spaces or parentheses.
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return "", fmt.Errorf("invalid process stat for %d", pid)
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 20 || fields[0] == "Z" {
		return "", fmt.Errorf("process %d has exited", pid)
	}
	return fields[19], nil
}

// processCommand returns the resolved executable and the arguments of a process.
func processCommand(pid int) (string, []string, error) {
	process := filepath.Join("/proc", strconv.Itoa(pid))
	exe, err := os.Readlink(filepath.Join(process, "exe"))
	if err != nil {
		return "", nil, err
	}
	data, err := os.ReadFile(filepath.Join(process, "cmdline"))
	if err != nil {
		return "", nil, err
	}
	// Linux appends this suffix if the executable was replaced while running.
	return strings.TrimSuffix(exe, " (deleted)"), strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00"), nil
}

// signalChecked sends sig to pid when same still identifies the process. The
// process descriptor pins the process, so a check after opening it applies to
// the process that receives the signal.
func signalChecked(pid int, same func() bool, sig unix.Signal) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if !same() {
		return nil
	}
	if err := unix.PidfdSendSignal(fd, sig, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	return nil
}
