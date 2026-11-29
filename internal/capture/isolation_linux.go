package capture

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// CheckIsolation verifies process privileges and expected kernel denials
// before the worker can fetch an assignment.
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

	calls := []uintptr{
		unix.SYS_BPF,
		unix.SYS_KEYCTL,
		unix.SYS_PTRACE,
		unix.SYS_SETNS,
		unix.SYS_UNSHARE,
		unix.SYS_PERF_EVENT_OPEN,
		unix.SYS_PROCESS_VM_READV,
		unix.SYS_PROCESS_VM_WRITEV,
		unix.SYS_ADD_KEY,
		unix.SYS_REQUEST_KEY,
		unix.SYS_MOUNT,
		unix.SYS_UMOUNT2,
		unix.SYS_PIVOT_ROOT,
		unix.SYS_CHROOT,
		unix.SYS_OPEN_BY_HANDLE_AT,
		unix.SYS_NAME_TO_HANDLE_AT,
		unix.SYS_INIT_MODULE,
		unix.SYS_FINIT_MODULE,
		unix.SYS_DELETE_MODULE,
		unix.SYS_KEXEC_LOAD,
		unix.SYS_KEXEC_FILE_LOAD,
		unix.SYS_REBOOT,
		unix.SYS_SWAPON,
		unix.SYS_SWAPOFF,
		unix.SYS_USERFAULTFD,
		unix.SYS_IO_URING_SETUP,
		unix.SYS_IO_URING_ENTER,
		unix.SYS_IO_URING_REGISTER,
		unix.SYS_FSOPEN,
		unix.SYS_FSCONFIG,
		unix.SYS_FSMOUNT,
		unix.SYS_FSPICK,
		unix.SYS_OPEN_TREE,
		unix.SYS_MOVE_MOUNT,
		unix.SYS_MOUNT_SETATTR,
	}
	for _, call := range append(calls, architectureCalls()...) {
		_, _, errno := unix.RawSyscall(call, ^uintptr(0), 0, 0)
		if errno != unix.EPERM {
			return fmt.Errorf("syscall %d is not blocked: %v", call, errno)
		}
	}
	// Invalid extra arguments keep a weakened profile from creating a child.
	for _, namespace := range []uintptr{
		unix.CLONE_NEWUSER, unix.CLONE_NEWNS, unix.CLONE_NEWCGROUP,
		unix.CLONE_NEWUTS, unix.CLONE_NEWIPC, unix.CLONE_NEWNET,
		unix.CLONE_NEWPID, unix.CLONE_NEWTIME,
	} {
		_, _, errno := unix.RawSyscall6(unix.SYS_CLONE, namespace|unix.CLONE_PIDFD|uintptr(unix.SIGCHLD), 0, ^uintptr(0), 0, 0, 0)
		if errno != unix.EPERM {
			return fmt.Errorf("clone namespace flag %x is not blocked: %v", namespace, errno)
		}
	}

	// ENOSYS makes clone3 appear unavailable so ordinary process creation
	// goes through the filtered clone interface.
	_, _, errno := unix.RawSyscall(unix.SYS_CLONE3, 0, 0, 0)
	if errno != unix.ENOSYS {
		return fmt.Errorf("clone3 must be blocked: %v", errno)
	}

	return nil
}
