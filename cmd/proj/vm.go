package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type vmSettings struct {
	SSHPort      int `json:"sshPort"`
	APIPort      int `json:"apiPort"`
	RegistryPort int `json:"registryPort"`
	MemoryMiB    int `json:"memoryMiB"`
	Cores        int `json:"cores"`
	DiskMiB      int `json:"diskMiB"`
}

type devVM struct {
	root     string
	state    string
	settings vmSettings
}

func newVM(root string) (*devVM, error) {
	vm := &devVM{
		root:  root,
		state: filepath.Join(root, "build/dev/vm"),
	}
	if err := readJSON(filepath.Join(root, "deploy/cluster/vm.json"), &vm.settings); err != nil {
		return nil, err
	}
	ports := []int{vm.settings.SSHPort, vm.settings.APIPort, vm.settings.RegistryPort}
	for i, port := range ports {
		if port < 1 || port > 65535 || slices.Contains(ports[:i], port) {
			return nil, fmt.Errorf("VM ports must be distinct and between 1 and 65535")
		}
	}
	if err := os.MkdirAll(vm.state, 0700); err != nil {
		return nil, err
	}
	return vm, nil
}

func vmCommand(ctx context.Context, root string, args []string) error {
	const usage = "usage: go run ./cmd/proj vm start|stop|delete|exec [ARGS]"
	args, err := parsePositionals("vm", usage, args)
	if err != nil {
		return err
	}
	if len(args) == 0 {
		return errors.New(usage)
	}
	action := args[0]
	switch action {
	case "start":
		if len(args) != 2 {
			return fmt.Errorf("vm start requires the built VM runner")
		}
	case "stop", "delete":
		if len(args) != 1 {
			return fmt.Errorf("vm %s takes no arguments", action)
		}
	case "exec":
		if len(args) < 2 {
			return fmt.Errorf("vm exec requires a command")
		}
	default:
		return fmt.Errorf("unknown VM action %q", action)
	}

	vm, err := newVM(root)
	if err != nil {
		return err
	}
	if action == "exec" {
		return vm.guest(ctx, os.Stdout, os.Stderr, args[1:]...)
	}
	// Serialize lifecycle changes so startup and shutdown cannot both
	// manipulate the same persistent disk and runtime directory.
	lock, err := lockFile(ctx, filepath.Join(vm.state, "control.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	if action == "start" {
		return vm.start(ctx, args[1])
	}
	if err := vm.stop(ctx); err != nil {
		return err
	}
	if action == "delete" {
		for _, name := range []string{
			"disk.qcow2", "generation", "id_ed25519", "id_ed25519.pub",
			"ssh_host_ed25519_key", "ssh_host_ed25519_key.pub", "known_hosts",
		} {
			if err := removeFile(filepath.Join(vm.state, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func removeFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// sshArgs uses a pinned guest host key and a dedicated client identity.
// The connection is independent of the user's SSH config and agent.
func (vm *devVM) sshArgs() []string {
	return []string{
		"-F", "/dev/null", "-p", strconv.Itoa(vm.settings.SSHPort), "-i", filepath.Join(vm.state, "id_ed25519"),
		"-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "ForwardAgent=no",
		"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile=" + filepath.Join(vm.state, "known_hosts"), "-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "ConnectTimeout=5", "-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=3",
		"-o", "ControlPath=" + filepath.Join(vm.state, "ssh.sock"),
	}
}

func (vm *devVM) ssh(ctx context.Context, stdout, stderr io.Writer, args ...string) error {
	cmd := command(ctx, vm.root, append([]string{"ssh"}, append(vm.sshArgs(), args...)...)...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func (vm *devVM) guest(ctx context.Context, stdout, stderr io.Writer, args ...string) error {
	if !vm.running() {
		return fmt.Errorf("the dev VM is stopped; run proj:devVM first")
	}
	text := "cd /var/lib/webshot-dev && exec " + shellQuote(args...)
	return vm.ssh(ctx, stdout, stderr, "root@127.0.0.1", text)
}

// running checks that the recorded PID belongs to QEMU with this VM's
// pidfile in its command line.
func (vm *devVM) running() bool {
	data, err := os.ReadFile(filepath.Join(vm.state, "qemu.pid"))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false
	}
	exe, args, err := processCommand(pid)
	if err != nil {
		return false
	}
	name := filepath.Base(exe)
	if !strings.HasPrefix(name, "qemu-") && !strings.HasPrefix(name, ".qemu-") {
		return false
	}
	return slices.Contains(args, filepath.Join(vm.state, "qemu.pid"))
}

// runtime holds temporary VM files, including the guest store image
// it creates on every start.
func (vm *devVM) runtime() string {
	return filepath.Join(vm.state, "runtime")
}

func (vm *devVM) cleanRuntime() error {
	return os.RemoveAll(vm.runtime())
}

// stop shuts down the guest before clearing runtime files. The disk and SSH
// keys survive for the next start.
func (vm *devVM) stop(ctx context.Context) error {
	if err := forwardCommand(ctx, vm.root, []string{"stop"}); err != nil {
		return err
	}
	if vm.running() {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(vm.state, "monitor.sock"))
		if err != nil {
			return err
		}
		_, writeErr := io.WriteString(conn, "system_powerdown\n")
		closeErr := conn.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return err
		}
		if err := retry(ctx, 60*time.Second, 100*time.Millisecond, func(context.Context) error {
			if vm.running() {
				return fmt.Errorf("the dev VM is still shutting down; its disk was preserved")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(vm.state, "ssh.sock")); err == nil {
		if err := vm.ssh(ctx, io.Discard, io.Discard, "-O", "check", "root@127.0.0.1"); err == nil {
			if err := vm.ssh(ctx, os.Stdout, os.Stderr, "-O", "exit", "root@127.0.0.1"); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, name := range []string{"qemu.pid", "monitor.sock", "ssh.sock"} {
		if err := removeFile(filepath.Join(vm.state, name)); err != nil {
			return err
		}
	}
	return vm.cleanRuntime()
}

func (vm *devVM) start(ctx context.Context, path string) error {
	runner, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	runner, err = filepath.Abs(runner)
	if err != nil {
		return err
	}
	if err := unix.Access(runner, unix.X_OK); err != nil {
		return fmt.Errorf("VM runner must be executable: %w", err)
	}
	if os.Geteuid() == 0 {
		return fmt.Errorf("run the dev VM as your ordinary host user")
	}
	if err := checkAccelerator(); err != nil {
		return err
	}
	if vm.running() {
		// A running guest keeps the definition it booted with until stopped.
		data, err := os.ReadFile(filepath.Join(vm.state, "generation"))
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(data)) != runner {
			return fmt.Errorf("the VM definition changed; run proj:devVMStop before starting it again")
		}
	} else {
		if err := vm.cleanRuntime(); err != nil {
			return err
		}
		if err := os.Mkdir(vm.runtime(), 0700); err != nil {
			return err
		}
		for _, key := range []string{"id_ed25519", "ssh_host_ed25519_key"} {
			path := filepath.Join(vm.state, key)
			if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
				if err := execute(ctx, vm.root, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", path); err != nil {
					return err
				}
			} else if err != nil {
				return err
			}
		}
		key, err := output(
			ctx,
			vm.root,
			"ssh-keygen",
			"-y",
			"-f",
			filepath.Join(vm.state, "ssh_host_ed25519_key"),
		)
		if err != nil {
			return err
		}
		// Pin the generated host key before the guest's first SSH connection.
		host := fmt.Sprintf("[127.0.0.1]:%d %s\n", vm.settings.SSHPort, strings.TrimSpace(string(key)))
		if err := atomicWrite(filepath.Join(vm.state, "known_hosts"), []byte(host), 0600); err != nil {
			return err
		}
		if err := atomicWrite(filepath.Join(vm.state, "generation"), []byte(runner+"\n"), 0600); err != nil {
			return err
		}
		cmd := command(ctx, vm.state, runner,
			"-daemonize", "-pidfile", filepath.Join(vm.state, "qemu.pid"),
			"-serial", "file:"+filepath.Join(vm.state, "console.log"),
			"-monitor", "unix:"+filepath.Join(vm.state, "monitor.sock")+",server=on,wait=off",
			"-fw_cfg", "name=opt/webshot.host-key,file="+filepath.Join(vm.state, "id_ed25519.pub"),
			"-fw_cfg", "name=opt/webshot.guest-key,file="+filepath.Join(vm.state, "ssh_host_ed25519_key"),
		)
		withoutEnv(
			cmd,
			"NIX_DISK_IMAGE",
			"SHARED_DIR",
			"QEMU_OPTS",
			"QEMU_NET_OPTS",
			"QEMU_KERNEL_PARAMS",
			"NIXPKGS_QEMU_KERNEL_webshot_dev",
			"TMPDIR",
			"USE_TMPDIR",
		)
		// Without USE_TMPDIR the runner creates its own directory under TMPDIR.
		cmd.Env = append(cmd.Env, "TMPDIR="+vm.runtime(), "USE_TMPDIR=1")
		if err := cmd.Run(); err != nil {
			return err
		}
		if !vm.running() {
			return fmt.Errorf("QEMU exited before VM startup completed")
		}
	}
	fmt.Println("Waiting for the dev VM")
	if err := retry(ctx, 180*time.Second, time.Second, func(ctx context.Context) error {
		attempt, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var stderr bytes.Buffer
		err := vm.guest(attempt, io.Discard, &stderr, "true")
		if writeErr := atomicWrite(filepath.Join(vm.state, "ssh.log"), stderr.Bytes(), 0600); writeErr != nil {
			return writeErr
		}
		if err != nil {
			return fmt.Errorf(
				"VM not ready; inspect %s: %w\n%s",
				filepath.Join(vm.state, "console.log"),
				err,
				&stderr,
			)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := vm.ssh(ctx, io.Discard, io.Discard, "-O", "check", "root@127.0.0.1"); err != nil {
		if err := vm.ssh(ctx, os.Stdout, os.Stderr,
			"-MNf", "-o", "ControlMaster=yes", "-o", "ExitOnForwardFailure=yes",
			"-L", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:6443", vm.settings.APIPort),
			"-L", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:5001", vm.settings.RegistryPort),
			"root@127.0.0.1",
		); err != nil {
			return err
		}
	}
	fmt.Println("The dev VM is ready")
	return nil
}
