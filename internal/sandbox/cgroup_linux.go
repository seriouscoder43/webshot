package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func CurrentCgroup() (string, error) {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}

	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.HasPrefix(line, "0::/") {
			return filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(line, "0::")), nil
		}
	}

	return "", fmt.Errorf("a delegated cgroup v2 layout is required")
}

func ValidateRoot(root string) error {
	if !filepath.IsAbs(root) ||
		!strings.HasPrefix(filepath.Clean(root), "/sys/fs/cgroup/") {
		return fmt.Errorf(
			"cgroup_root must be a delegated directory below /sys/fs/cgroup",
		)
	}

	b, err := os.ReadFile(filepath.Join(root, "cgroup.subtree_control"))
	if err != nil {
		return err
	}

	fields := " " + strings.TrimSpace(string(b)) + " "

	for _, c := range []string{
		"cpu",
		"memory",
	} {
		if !strings.Contains(fields, " "+c+" ") {
			return fmt.Errorf("cgroup_root lacks enabled %s controller", c)
		}
	}

	return nil
}

// PrepareRoot runs only inside a caller-provided delegated scope. It does not
// discover or control systemd units and never moves unrelated parent processes.
func PrepareRoot() (string, error) {
	current, err := CurrentCgroup()
	if err != nil {
		return "", err
	}

	b, err := os.ReadFile(filepath.Join(current, "cgroup.controllers"))
	if err != nil {
		return "", err
	}

	for _, c := range []string{
		"cpu",
		"memory",
	} {
		if !strings.Contains(" "+strings.TrimSpace(string(b))+" ", " "+c+" ") {
			return "", fmt.Errorf(
				"run inside a delegated cgroup with cpu and memory controllers",
			)
		}
	}

	supervisor := filepath.Join(current, "supervisor")
	if err = os.MkdirAll(supervisor, 0755); err != nil {
		return "", fmt.Errorf("cgroup is not writable/delegated: %w", err)
	}
	// Move this process only. The launcher must place it in its own delegated scope.
	if err = os.WriteFile(
		filepath.Join(supervisor, "cgroup.procs"),
		[]byte(strconv.Itoa(os.Getpid())),
		0644,
	); err != nil {
		return "", err
	}

	if err = os.WriteFile(
		filepath.Join(current, "cgroup.subtree_control"),
		[]byte("+cpu +memory"),
		0644,
	); err != nil {
		return "", fmt.Errorf("delegated scope must contain no other processes: %w", err)
	}

	return current, ValidateRoot(current)
}

func KillGroup(path string, timeout time.Duration) error {
	if err := os.WriteFile(
		filepath.Join(path, "cgroup.kill"),
		[]byte("1"),
		0644,
	); err != nil && !os.IsNotExist(err) {
		return err
	}

	deadline := time.Now().Add(timeout)

	for {
		err := os.Remove(path)
		if err == nil || os.IsNotExist(err) {
			return nil
		}

		if time.Now().After(deadline) {
			return err
		}

		time.Sleep(20 * time.Millisecond)
	}
}
