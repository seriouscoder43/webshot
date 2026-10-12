package capture

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// CheckABI proves that an available compatibility ABI cannot execute under the profile.
func CheckABI() error {
	const path = "/bin/capture-abi-probe"
	if _, err := os.Stat(path); err != nil {
		return err
	}
	err := exec.Command(path).Run()
	if errors.Is(err, syscall.ENOEXEC) {
		// A kernel without this ABI cannot execute it even before applying seccomp.
		return checkX32()
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return fmt.Errorf("compatibility ABI was not rejected: %v", err)
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || status.Signal() != syscall.SIGSYS {
		return fmt.Errorf("compatibility ABI did not trigger seccomp: %v", err)
	}
	return checkX32()
}
