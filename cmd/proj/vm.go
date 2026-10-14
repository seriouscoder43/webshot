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
	if len(args) == 0 {
		return fmt.Errorf("usage: go run ./cmd/proj vm start|stop|delete|exec [ARGS]")
	}
	vm, err := newVM(root)
	if err != nil {
		return err
	}
	if args[0] == "exec" {
		if len(args) < 2 {
			return fmt.Errorf("vm exec requires a command")
		}
		return vm.guest(ctx, os.Stdout, os.Stderr, args[1:]...)
	}
	lock, err := lockFile(ctx, filepath.Join(vm.state, "control.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	switch args[0] {
	case "start":
		if len(args) != 2 {
			return fmt.Errorf("vm start requires the built VM runner")
		}
		return vm.start(ctx, args[1])
	case "stop", "delete":
		if len(args) != 1 {
			return fmt.Errorf("vm %s takes no arguments", args[0])
		}
		if err := vm.stop(ctx); err != nil {
			return err
		}
		if args[0] == "delete" {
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
	default:
		return fmt.Errorf("unknown VM action %q", args[0])
	}
}

func removeFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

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
	text := "cd /var/lib/webshot-dev && exec env -u DOCKER_HOST -u DOCKER_CONTEXT " + shellQuote(args...)
	return vm.ssh(ctx, stdout, stderr, "root@127.0.0.1", text)
}

func (vm *devVM) running() bool {
	data, err := os.ReadFile(filepath.Join(vm.state, "qemu.pid"))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false
	}
	process := filepath.Join("/proc", strconv.Itoa(pid))
	exe, err := os.Readlink(filepath.Join(process, "exe"))
	if err != nil {
		return false
	}
	name := filepath.Base(exe)
	if !strings.HasPrefix(name, "qemu-") && !strings.HasPrefix(name, ".qemu-") {
		return false
	}
	data, err = os.ReadFile(filepath.Join(process, "cmdline"))
	return err == nil && slices.Contains(
		strings.Split(string(data), "\x00"),
		filepath.Join(vm.state, "qemu.pid"),
	)
}

func (vm *devVM) recordRuntime() error {
	data, err := os.ReadFile(filepath.Join(vm.state, "qemu.pid"))
	if err != nil {
		return err
	}
	pid := strings.TrimSpace(string(data))
	data, err = os.ReadFile(filepath.Join("/proc", pid, "cmdline"))
	if err != nil {
		return err
	}
	for arg := range strings.SplitSeq(string(data), "\x00") {
		if image, ok := strings.CutPrefix(arg, "file="); ok {
			path, _, found := strings.Cut(image, ",format=raw,")
			if found && filepath.Base(path) == "store.img" {
				return atomicWrite(filepath.Join(vm.state, "runtime"), []byte(filepath.Dir(path)+"\n"), 0600)
			}
		}
	}
	return fmt.Errorf("QEMU has no declared guest store image")
}

func (vm *devVM) cleanRuntime() error {
	data, err := os.ReadFile(filepath.Join(vm.state, "runtime"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	path := strings.TrimSpace(string(data))
	if !filepath.IsAbs(path) || !strings.HasPrefix(filepath.Base(path), "nix-vm.") {
		return fmt.Errorf("unexpected VM runtime directory; refusing to remove it")
	}
	if info, err := os.Lstat(path); err == nil && !info.IsDir() {
		return fmt.Errorf("VM runtime path is not a directory")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	return removeFile(filepath.Join(vm.state, "runtime"))
}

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
	if err := unix.Access("/dev/kvm", unix.R_OK|unix.W_OK); err != nil {
		return fmt.Errorf("the dev VM requires read/write access to /dev/kvm: %w", err)
	}
	if vm.running() {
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
			"USE_TMPDIR",
		)
		if err := cmd.Run(); err != nil {
			return err
		}
		if !vm.running() {
			return fmt.Errorf("QEMU exited before VM startup completed")
		}
		if err := vm.recordRuntime(); err != nil {
			return err
		}
	}
	fmt.Println("Waiting for the dev VM and Docker")
	if err := retry(ctx, 180*time.Second, time.Second, func(ctx context.Context) error {
		attempt, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var stdout, stderr bytes.Buffer
		err := vm.guest(attempt, &stdout, &stderr, "docker", "info", "--format", "{{json .SecurityOptions}}")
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
		if err := atomicWrite(filepath.Join(vm.state, "docker.json"), stdout.Bytes(), 0600); err != nil {
			return err
		}
		return rootful(stdout.Bytes())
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
