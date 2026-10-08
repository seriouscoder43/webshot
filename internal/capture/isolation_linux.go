package capture

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// CheckIsolation refuses even assignment retrieval without the expected kernel controls.
func CheckIsolation() error {
	if os.Getuid() == 0 {
		return fmt.Errorf("capture must run as non-root")
	}

	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return err
	}

	for _, field := range []string{
		"NoNewPrivs:\t1",
		"Seccomp:\t2",
		"CapEff:\t0000000000000000",
	} {
		if !strings.Contains(string(status), field) {
			return fmt.Errorf("missing capture isolation: %s", field)
		}
	}

	if err := unix.Unshare(unix.CLONE_NEWUSER); err != unix.EPERM {
		return fmt.Errorf("user namespace creation is not blocked: %v", err)
	}

	if err := unix.Unshare(unix.CLONE_NEWNS); err != unix.EPERM {
		return fmt.Errorf("mount namespace creation is not blocked: %v", err)
	}

	for _, call := range []uintptr{
		unix.SYS_BPF,
		unix.SYS_KEYCTL,
		unix.SYS_PTRACE,
		unix.SYS_SETNS,
	} {
		_, _, errno := unix.RawSyscall(call, ^uintptr(0), 0, 0)
		if errno != unix.EPERM {
			return fmt.Errorf("syscall %d is not blocked: %v", call, errno)
		}
	}

	_, _, errno := unix.RawSyscall(unix.SYS_CLONE3, 0, 0, 0)
	if errno != unix.ENOSYS {
		return fmt.Errorf("clone3 must be blocked: %v", errno)
	}

	return nil
}
