package capture

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

func architectureCalls() []uintptr {
	return []uintptr{unix.SYS_IOPL, unix.SYS_IOPERM}
}

// checkX32 verifies the amd64 x32 ABI separately from the 32-bit executable
// used by CheckABI.
func checkX32() error {
	err := exec.Command("/bin/capture-x32-probe").Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return fmt.Errorf("x32 probe did not terminate: %v", err)
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || status.Signal() != syscall.SIGSYS {
		return fmt.Errorf("x32 ABI did not trigger seccomp: %v", err)
	}
	return nil
}
