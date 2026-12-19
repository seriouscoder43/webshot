package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

// forwardRunning checks the start time and executable as well as the PID
// because the host can recycle a PID after the runner exits.
func forwardRunning(state string) (forwardPID, bool) {
	var record forwardPID
	if err := readJSON(filepath.Join(state, "pid.json"), &record); err != nil || record.PID <= 0 {
		return record, false
	}
	start, err := processStartTime(record.PID)
	if err != nil || start != record.StartTime {
		return record, false
	}
	exe, _, err := processCommand(record.PID)
	return record, err == nil && exe == filepath.Join(state, "runner")
}

func stopForward(ctx context.Context, state string) error {
	record, running := forwardRunning(state)
	if !running {
		return nil
	}
	same := func() bool {
		current, running := forwardRunning(state)
		return running && current == record
	}
	if err := signalChecked(record.PID, same, unix.SIGTERM); err != nil {
		return err
	}
	return retry(ctx, 10*time.Second, 100*time.Millisecond, func(context.Context) error {
		if _, running := forwardRunning(state); running {
			return fmt.Errorf("timed out stopping the dev port-forwards")
		}
		return nil
	})
}

// forwardCommand serializes start and stop with the control lock. The detached
// port-forward process holds a separate lock until it exits.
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
		// port-forward executable in the state directory so it survives that cleanup.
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

// runForward retries interrupted port-forwards after a successful startup.
// Before the first ready cycle, failure ends startup so the caller sees it.
func runForward(ctx context.Context, root, state, kubeContext string) error {
	lock, err := lockFile(ctx, filepath.Join(state, "run.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	readyPath := filepath.Join(state, "ready")
	if err := removeFile(readyPath); err != nil {
		return err
	}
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
	everReady := false
	for {
		ready, err := forwardCycle(ctx, root, state, kubeContext)
		// A concurrent start must wait for the next set of listeners.
		if removeErr := removeFile(readyPath); removeErr != nil {
			return errors.Join(err, removeErr)
		}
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

// forwardCycle owns one set of kubectl children. Failure of any child cancels
// the others and waits for them to release their ports before another cycle.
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

// forwardLogsReady uses each child's bind messages to confirm that the
// forwarding process owns every requested port.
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
