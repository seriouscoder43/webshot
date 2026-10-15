package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type devForward struct {
	namespace string
	service   string
	ports     []string
	log       string
}

var devForwards = []devForward{
	{
		namespace: "webshot",
		service:   "webshotd",
		ports:     []string{"18080:8080", "18081:8081"},
		log:       "forward.log",
	},
	{
		namespace: "webshot",
		service:   "seaweedfs",
		ports:     []string{"8333:8333"},
		log:       "storage.log",
	},
	{
		namespace: "webshot-observability",
		service:   "lgtm",
		ports:     []string{"13000:3000"},
		log:       "grafana.log",
	},
}

type forwardPID struct {
	PID       int    `json:"pid"`
	StartTime string `json:"startTime"`
	Context   string `json:"context"`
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

func forwardRunning(state string) (forwardPID, bool) {
	var record forwardPID
	if err := readJSON(filepath.Join(state, "pid.json"), &record); err != nil || record.PID <= 0 {
		return record, false
	}
	start, err := processStartTime(record.PID)
	if err != nil || start != record.StartTime {
		return record, false
	}
	exe, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(record.PID), "exe"))
	return record, err == nil && exe == filepath.Join(state, "runner")
}

func stopForward(ctx context.Context, state string) error {
	record, running := forwardRunning(state)
	if !running {
		return nil
	}
	fd, err := unix.PidfdOpen(record.PID, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if current, running := forwardRunning(state); !running || current != record {
		return nil
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGTERM, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	return retry(ctx, 10*time.Second, 100*time.Millisecond, func(context.Context) error {
		if _, running := forwardRunning(state); running {
			return fmt.Errorf("timed out stopping the dev port-forwards")
		}
		return nil
	})
}

func forwardCommand(ctx context.Context, root string, args []string) error {
	if len(args) == 0 || (args[0] == "run" && len(args) != 2) || (args[0] != "run" && len(args) != 1) {
		return fmt.Errorf("usage: go run ./cmd/proj forward start|stop")
	}
	state := filepath.Join(root, "build/dev/webshotd-forward")
	if args[0] == "run" {
		return runForward(ctx, root, state, args[1])
	}
	if args[0] != "start" && args[0] != "stop" {
		return fmt.Errorf("unknown forward action %q", args[0])
	}
	lock, err := lockFile(ctx, filepath.Join(state, "control.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	if args[0] == "stop" {
		return stopForward(ctx, state)
	}
	kubeContext, err := modeContext(root, "dev")
	if err != nil {
		return err
	}
	var exited <-chan error
	var launched *exec.Cmd
	if record, running := forwardRunning(state); running {
		if record.Context != kubeContext {
			return fmt.Errorf("the dev port-forwards are running for a different context; stop them first")
		}
	} else {
		if err := removeFile(filepath.Join(state, "ready")); err != nil {
			return err
		}
		for _, forward := range devForwards {
			if err := removeFile(filepath.Join(state, forward.log)); err != nil {
				return err
			}
		}
		// go run removes its temporary executable on exit. Keep the detached
		// runner in the state directory so it survives that cleanup.
		self, err := os.Executable()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(self)
		if err != nil {
			return err
		}
		executable := filepath.Join(state, "runner")
		if err := atomicWrite(executable, data, 0700); err != nil {
			return err
		}
		log, err := os.OpenFile(filepath.Join(state, "runner.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer log.Close()
		input, err := os.Open(os.DevNull)
		if err != nil {
			return err
		}
		defer input.Close()
		launched = exec.Command(executable, "forward", "run", kubeContext)
		launched.Dir = root
		launched.Stdin = input
		launched.Stdout = log
		launched.Stderr = log
		launched.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := launched.Start(); err != nil {
			return err
		}
		done := make(chan error, 1)
		go func() {
			done <- launched.Wait()
		}()
		exited = done
	}
	startup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		if _, running := forwardRunning(state); running {
			if _, err := os.Stat(filepath.Join(state, "ready")); err == nil {
				fmt.Println("webshotd: http://127.0.0.1:18080 (public), http://127.0.0.1:18081 (admin)")
				fmt.Println("Archives: http://127.0.0.1:8333/webshot")
				fmt.Println("Grafana: http://127.0.0.1:13000")
				return nil
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		select {
		case err := <-exited:
			data, readErr := os.ReadFile(filepath.Join(state, "runner.log"))
			return errors.Join(fmt.Errorf("initial dev port-forwards failed: %v\n%s", err, data), readErr)
		default:
		}
		if err := pause(startup, 100*time.Millisecond); err != nil {
			cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			if launched != nil {
				_ = launched.Process.Signal(syscall.SIGTERM)
			}
			return errors.Join(
				fmt.Errorf("dev port-forwards did not become ready: %w", err),
				stopForward(cleanup, state),
			)
		}
	}
}

func runForward(ctx context.Context, root, state, kubeContext string) error {
	lock, err := lockFile(ctx, filepath.Join(state, "run.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	start, err := processStartTime(os.Getpid())
	if err != nil {
		return err
	}
	if err := writeJSON(
		filepath.Join(state, "pid.json"),
		forwardPID{PID: os.Getpid(), StartTime: start, Context: kubeContext},
	); err != nil {
		return err
	}
	defer removeFile(filepath.Join(state, "pid.json"))
	defer removeFile(filepath.Join(state, "ready"))
	everReady := false
	for {
		if err := removeFile(filepath.Join(state, "ready")); err != nil {
			return err
		}
		ready, err := forwardCycle(ctx, root, state, kubeContext)
		everReady = everReady || ready
		if ctx.Err() != nil {
			return nil
		}
		if !everReady {
			return fmt.Errorf("initial dev port-forwards failed: %w", err)
		}
		fmt.Printf("Dev port-forward exited (%v); reconnecting in two seconds\n", err)
		if err := pause(ctx, 2*time.Second); err != nil {
			return nil
		}
	}
}

func forwardCycle(ctx context.Context, root, state, kubeContext string) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	exited := make(chan error, len(devForwards))
	for _, forward := range devForwards {
		log, err := os.OpenFile(filepath.Join(state, forward.log), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return false, err
		}
		cmd := command(ctx, root, append([]string{
			"kubectl", "--context", kubeContext, "-n", forward.namespace, "port-forward", "--address", "127.0.0.1", "service/" + forward.service,
		}, forward.ports...)...)
		cmd.Stdin = nil
		cmd.Stdout = log
		cmd.Stderr = log
		if err := cmd.Start(); err != nil {
			log.Close()
			return false, err
		}
		workers.Go(func() {
			err := cmd.Wait()
			log.Close()
			exited <- err
		})
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	ready := false
	for {
		select {
		case <-ctx.Done():
			return ready, ctx.Err()
		case err := <-exited:
			for _, forward := range devForwards {
				if data, readErr := os.ReadFile(filepath.Join(state, forward.log)); readErr == nil {
					fmt.Print(string(data))
				}
			}
			if err == nil {
				err = fmt.Errorf("kubectl exited")
			}
			return ready, err
		case <-ticker.C:
			if !ready && forwardLogsReady(state) {
				if err := atomicWrite(filepath.Join(state, "ready"), []byte(kubeContext+"\n"), 0600); err != nil {
					return false, err
				}
				ready = true
			}
		}
	}
}

func forwardLogsReady(state string) bool {
	for _, forward := range devForwards {
		data, err := os.ReadFile(filepath.Join(state, forward.log))
		if err != nil {
			return false
		}
		for _, ports := range forward.ports {
			local, remote, _ := strings.Cut(ports, ":")
			line := "Forwarding from 127.0.0.1:" + local + " -> " + remote
			if !strings.Contains("\n"+string(data), "\n"+line+"\n") {
				return false
			}
		}
	}
	return true
}
